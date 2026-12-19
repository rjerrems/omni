package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
	"github.com/rjerrems/omni/internal/telemetry"
	"github.com/rjerrems/omni/internal/verify"
	"github.com/rjerrems/omni/internal/workspace"
)

var (
	slugPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	armPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]{0,95}$`)
)

// slugOr returns s when it is a valid telemetry slug, else fallback.
func slugOr(s, fallback string) string {
	if slugPattern.MatchString(s) {
		return s
	}
	return fallback
}

// armOr returns s when it is a valid telemetry arm identifier, else fallback.
func armOr(s, fallback string) string {
	if armPattern.MatchString(s) {
		return s
	}
	return fallback
}

// enumOf maps s onto the telemetry enum shape.
func enumOf(s, fallback string) string {
	s = strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' {
			return r
		}
		return '_'
	}, strings.ToLower(s))
	if len(s) > 48 {
		s = s[:48]
	}
	if s == "" {
		return fallback
	}
	return s
}

// allocateWorkflowIDs fills WorkflowID, RootWorkflowID and ParentWorkflowID.
func allocateWorkflowIDs(req Request) Request {
	if req.WorkflowID == "" {
		req.WorkflowID = newWorkflowID()
	}
	if req.RootWorkflowID == "" {
		req.RootWorkflowID = slugOr(os.Getenv("OMNI_ROOT_WORKFLOW_ID"), req.WorkflowID)
	}
	if req.ParentWorkflowID == "" {
		req.ParentWorkflowID = slugOr(os.Getenv("OMNI_PARENT_WORKFLOW_ID"), "")
	}
	return req
}

// emitTelemetry is best-effort: write failures never affect the run.
func (r *Runner) emitTelemetry(env telemetry.Envelope) {
	if r.Telemetry != nil {
		_ = r.Telemetry.Emit(env)
		return
	}
	_ = telemetry.Emit(env)
}

func telemetryEnvelope(req Request, typ string) telemetry.Envelope {
	root := req.RootWorkflowID
	if root == "" {
		root = req.WorkflowID
	}
	return telemetry.Envelope{
		Type:             typ,
		WorkflowID:       slugOr(req.WorkflowID, ""),
		RootWorkflowID:   slugOr(root, ""),
		ParentWorkflowID: slugOr(req.ParentWorkflowID, ""),
		PhaseID:          slugOr(req.phaseID, ""),
	}
}

func (r *Runner) emitDecisionEvaluated(req Request, p telemetry.DecisionEvaluatedPayload) {
	if p.Hook == "" || p.Provider == "" {
		return
	}
	p.Hook = enumOf(p.Hook, "other")
	p.Provider = slugOr(p.Provider, "other")
	p.Model = slugOr(p.Model, "")
	p.Outcome = enumOf(p.Outcome, "error")
	p.Action = enumOf(p.Action, "none")
	env := telemetryEnvelope(req, telemetry.EventDecisionEvaluated)
	env.DecisionEvaluated = &p
	r.emitTelemetry(env)
}

func (r *Runner) emitWorkflowStarted(req Request, subcommand string) {
	env := telemetryEnvelope(req, telemetry.EventWorkflowStarted)
	payload := &telemetry.WorkflowStartedPayload{
		Subcommand:           slugOr(subcommand, "other"),
		ExperimentID:         slugOr(strings.ToLower(req.ExperimentID), ""),
		Arm:                  armOr(strings.ToLower(req.Arm), ""),
		SelectionProbability: req.selectionProbability,
	}
	if req.OuterHarness != "" {
		payload.OuterHarness = &telemetry.OuterHarness{
			Name:   slugOr(strings.ToLower(req.OuterHarness), "other"),
			Source: enumOf(req.OuterHarnessSource, "unknown"),
		}
	}
	payload.TaskKeyFP = hexOr(req.taskKeyFP, "")
	payload.ExperimentVersion = req.experimentVersion
	payload.IneligibleReason = enumOf(req.ineligibleReason, "")
	payload.ConfigHash = hexOr(req.configHash, "")
	payload.WorkspaceFingerprint = canonicalWorkspaceFingerprint(req.Dir)
	env.WorkflowStarted = payload
	r.emitTelemetry(env)
}

// canonicalWorkspaceFingerprint fingerprints the absolute, symlink-resolved
// workspace directory (the working directory when dir is empty).
func canonicalWorkspaceFingerprint(dir string) string {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	if dir == "" {
		return ""
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		dir = resolved
	}
	return telemetry.Fingerprint("workspace", dir)
}

var hexPattern = regexp.MustCompile(`^[0-9a-f]{1,64}$`)

// hexOr returns s when it is lowercase hex of 1-64 characters, else fallback.
func hexOr(s, fallback string) string {
	if hexPattern.MatchString(s) {
		return s
	}
	return fallback
}

// refineFinishedPayload derives the workflow_finished payload for a refine run.
func refineFinishedPayload(s *refinement, ctxCancelled bool, durationMS int64) telemetry.WorkflowFinishedPayload {
	resp := s.out.Response
	p := finishedPayload(resp, ctxCancelled, durationMS)
	p.Rounds = s.out.RoundsCompleted
	p.Degraded = s.out.Degraded || strings.Contains(resp.Error, "degraded output")
	p.VerifyConfigured = len(s.req.Verify) > 0
	p.RealizedBuilder = slugOr(s.out.Builder, "")
	p.RealizedBuilderModel = slugOr(s.out.BuilderModel, "")
	p.RealizedCritic = slugOr(s.out.Critic, "")
	p.RealizedCriticModel = slugOr(s.out.CriticModel, "")
	p.FirstPassVerifyPassed = s.firstPassVerifyPassed
	p.SelfRepairs = s.selfRepairs
	p.ConfigHash = hexOr(s.req.Request.configHash, "")
	return p
}

func (r *Runner) emitWorkflowFinished(req Request, p telemetry.WorkflowFinishedPayload) {
	env := telemetryEnvelope(req, telemetry.EventWorkflowFinished)
	env.WorkflowFinished = &p
	r.emitTelemetry(env)
}

// finishedPayload derives the workflow_finished payload from a Response.
func finishedPayload(resp Response, ctxCancelled bool, durationMS int64) telemetry.WorkflowFinishedPayload {
	state, outcome := "completed", "ok"
	switch {
	case resp.RollbackFailed:
		state, outcome = "rollback_failed", "failed"
	case ctxCancelled:
		state, outcome = "cancelled", "failed"
	case !resp.OK:
		state, outcome = "failed", "failed"
	}
	p := telemetry.WorkflowFinishedPayload{
		Outcome: outcome, ExecutionState: state, StopReason: enumOf(resp.StopReason, ""),
		OK: resp.OK, ReturnCode: resp.ReturnCode, RollbackFailed: resp.RollbackFailed,
		FallbackUsed: resp.FallbackUsed, Degraded: strings.Contains(resp.Error, "degraded output"),
		DurationMS: durationMS, Attempts: len(resp.Attempts),
	}
	if !resp.OK {
		p.ErrorCode = telemetry.NormalizeErrorCode(resp.Error, "", resp.ReturnCode, resp.ReturnCode == 124, resp.StopReason)
	}
	return p
}

func (r *Runner) emitVerifyFinished(req Request, phase string, round int, command string, result verify.Result, verifyErr error, durationMS int64) {
	if result.DurationSeconds > 0 {
		durationMS = int64(result.DurationSeconds * 1000)
	}
	p := &telemetry.VerifyFinishedPayload{
		Program:            telemetry.SanitizeProgramName(command),
		CommandFingerprint: telemetry.Fingerprint("verify_cmd", command),
		Passed:             verifyErr == nil,
		DurationMS:         durationMS,
		Phase:              enumOf(phase, ""),
		Round:              round,
	}
	if verifyErr != nil {
		timedOut := result.ReturnCode == 124 || errors.Is(verifyErr, context.DeadlineExceeded)
		p.ErrorCode = telemetry.NormalizeErrorCode(verifyErr.Error(), "", result.ReturnCode, timedOut, StopReasonVerifyFailed)
	}
	env := telemetryEnvelope(req, telemetry.EventVerifyFinished)
	env.VerifyFinished = p
	r.emitTelemetry(env)
}

func (r *Runner) emitRouteDecided(req Request, objective string, task router.Task, explain router.RouteExplain) {
	purpose := req.routePurpose
	if purpose == "" {
		purpose = "execution"
	}
	p := &telemetry.RouteDecidedPayload{
		Role:              slugOr(req.Role, ""),
		Purpose:           enumOf(purpose, ""),
		ClassifierVersion: router.ClassifierVersion,
		ConfigHash:        router.ConfigHash(*r.modelConfig()),
		PromptBytesBucket: promptBucket(len(objective)),
		RouterPrefixFP:    telemetry.Fingerprint("router_prefix", task.PrefixHash),
	}
	for i, c := range explain.Candidates {
		p.Candidates = append(p.Candidates, telemetry.RouteCandidate{
			Provider:             slugOr(c.Provider, "other"),
			Model:                slugOr(c.Model, "other"),
			Rank:                 i + 1,
			SelectionProbability: c.SelectionProbability,
			Arm:                  armOr(strings.ToLower(c.Arm), ""),
		})
	}
	for _, e := range explain.Excluded {
		p.Exclusions = append(p.Exclusions, telemetry.RouteExclusion{Provider: slugOr(e.Provider, "other"), Model: slugOr(e.Model, ""), Reason: enumOf(string(e.Reason), "other")})
	}
	env := telemetryEnvelope(req, telemetry.EventRouteDecided)
	env.RouteDecided = p
	r.emitTelemetry(env)
}

func promptBucket(n int) string {
	switch {
	case n < 1<<10:
		return "lt_1k"
	case n < 10<<10:
		return "1k_10k"
	case n < 100<<10:
		return "10k_100k"
	}
	return "gte_100k"
}

func (r *Runner) emitAttemptStarted(req Request, attemptID, providerName, model string, attempt int) {
	env := telemetryEnvelope(req, telemetry.EventAttemptStarted)
	env.AttemptID = attemptID
	env.AttemptStarted = &telemetry.AttemptStartedPayload{
		Role: slugOr(req.Role, ""), Provider: slugOr(providerName, "other"), Model: slugOr(model, "other"),
		Phase: enumOf(req.phaseName, ""), Effort: enumOf(req.Effort, ""), Tier: enumOf(req.Tier, ""),
		Round: req.Round, Attempt: attempt,
	}
	r.emitTelemetry(env)
}

func (r *Runner) emitAttemptFinished(req Request, attemptID string, a Attempt, stat workspace.DiffStat, rolledBack bool) {
	p := &telemetry.AttemptFinishedPayload{
		RolledBack: rolledBack,
		Provider:   slugOr(a.Provider, "other"), Model: slugOr(a.Model, "other"),
		OK: a.OK, ReturnCode: a.ProviderReturnCode, DurationMS: int64(a.DurationSeconds * 1000),
		WSChangedFiles: stat.Files, WSLinesAdded: stat.Added, WSLinesRemoved: stat.Removed, WSTestFilesModified: stat.TestFiles,
	}
	if !a.OK {
		p.ErrorCode = telemetry.NormalizeErrorCode(a.Error, string(a.ErrorClass), a.ProviderReturnCode, a.ProviderReturnCode == 124, a.StopReason)
	}
	if u := a.TokenUsage; u != nil || a.TokensUsed > 0 {
		nu := &telemetry.NormalizedUsage{TotalTokens: a.TokensUsed, CostUSD: a.CostUSD}
		if u != nil {
			_, uncached, _, _, _, _, _, _ := provider.NormalizeTokenUsage(a.Provider, u)
			nu.InputTokens, nu.OutputTokens, nu.CachedTokens, nu.ReasoningTokens = uncached, u.OutputTokens, u.CacheReadTokens, u.ThinkingTokens
			nu.InputUncached = true
		}
		p.Usage = nu
	}
	env := telemetryEnvelope(req, telemetry.EventAttemptFinished)
	env.AttemptID = attemptID
	env.AttemptFinished = p
	r.emitTelemetry(env)
}

// quotaHook returns an OnTransition callback that chains prev and emits
// quota_transitioned events labeled with req's workflow.
func (r *Runner) quotaHook(req Request, prev func(quota.Transition)) func(quota.Transition) {
	return func(t quota.Transition) {
		if prev != nil {
			prev(t)
		}
		prov, model, _ := strings.Cut(t.CircuitKey, "/")
		if model == "*" {
			model = ""
		}
		to := string(t.NewClass)
		if to == "" {
			to = t.Transition
		}
		code := ""
		if t.NewClass != "" {
			code = telemetry.NormalizeErrorCode("", string(t.NewClass), 0, false, "")
		}
		env := telemetryEnvelope(req, telemetry.EventQuotaTransitioned)
		env.QuotaTransitioned = &telemetry.QuotaTransitionedPayload{
			Provider: slugOr(prov, "other"), Model: slugOr(model, ""),
			From: enumOf(string(t.PrevClass), "none"), To: enumOf(to, "none"),
			ErrorCode: code,
		}
		r.emitTelemetry(env)
	}
}

func newAttemptID() string { return "at-" + newWorkflowID()[3:] }

// beginComposed opens the single workflow lifecycle owned by a composed
// workflow (dual, refine, review). The returned request is marked nested so
// internal Run/Route calls emit no lifecycle events of their own; finish emits
// workflow.finished once, after all attempts and cleanup.
func (r *Runner) beginComposed(req Request, subcommand string) (Request, func(resp Response, ctxCancelled bool)) {
	req, finish := r.beginComposedRounds(req, subcommand)
	return req, func(resp Response, ctxCancelled bool) { finish(resp, ctxCancelled, 0) }
}

// beginComposedRounds is beginComposed with a rounds count on finish.
func (r *Runner) beginComposedRounds(req Request, subcommand string) (Request, func(resp Response, ctxCancelled bool, rounds int)) {
	req = allocateWorkflowIDs(req)
	if req.nestedExecution {
		return req, func(Response, bool, int) {}
	}
	start := time.Now()
	r.emitWorkflowStarted(req, subcommand)
	owner := req
	req.nestedExecution = true
	return req, func(resp Response, ctxCancelled bool, rounds int) {
		p := finishedPayload(resp, ctxCancelled, time.Since(start).Milliseconds())
		p.Rounds = rounds
		r.emitWorkflowFinished(owner, p)
	}
}

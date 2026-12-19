package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rjerrems/omni/internal/decision2"
	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/telemetry"
)

const (
	researchPhaseDiscover = "research_discover"
	researchPhaseAudit    = "research_audit"
)

// ResearchRequest is a research run request.
type ResearchRequest struct {
	Request
	// NoAudit skips Stage 2 and emits the canonicalized Stage 1 report.
	NoAudit bool
}

// ResearchResponse is the result of a research run. Synthesizer fields are
// legacy: they stay for saved runs from the former 3-stage pipeline and are
// empty for new runs.
type ResearchResponse struct {
	Response
	Families         []string         `json:"families,omitempty"`
	FailedFamilies   []string         `json:"failed_families,omitempty"`
	Auditor          string           `json:"auditor,omitempty"`
	AuditorModel     string           `json:"auditor_model,omitempty"`
	Synthesizer      string           `json:"synthesizer,omitempty"`
	SynthesizerModel string           `json:"synthesizer_model,omitempty"`
	Sources          []ResearchSource `json:"sources,omitempty"`
	Briefs           []ResearchBrief  `json:"briefs,omitempty"`
	AuditErrata      string           `json:"audit_errata,omitempty"`
	Degraded         bool             `json:"degraded,omitempty"`
}

// researchStageRequest derives one stage request from the isolated base.
// When explicit is false, effort is left unpinned so routing and execution
// honor provider role_tiers suffixes before falling back to tier defaults.
func researchStageRequest(base Request, phase, role, tier, effort string, explicit bool) Request {
	req := base
	req.phaseName, req.Role, req.Tier, req.Effort = phase, role, tier, effort
	req.explicitEffort, req.normalizedEffort = explicit, true
	return req
}

// researchDiscoverEffort returns the fallback Stage 1 discovery effort for a tier.
func researchDiscoverEffort(tier string) string {
	switch tier {
	case "fast":
		return "low"
	case "deep":
		return "high"
	default:
		return "medium"
	}
}

// researchAGYEffort returns an unpinned effort when AGY has a role_tiers suffix
// for (role, tier), or the stage fallback effort otherwise.
func researchAGYEffort(cfg *provider.ModelConfig, role, tier, fallback string, exclude []string) (string, bool) {
	if !slices.Contains(exclude, "agy") {
		if rtm, ok := cfg.RoleTierModel(role, tier, "agy"); ok && provider.ModelEffortSuffix(rtm) != "" {
			return "", false
		}
	}
	return fallback, true
}

// researchAuditStep is one planned Stage 2 attempt.
type researchAuditStep struct {
	provider, tier, effort string
	noFallback, explicit   bool
}

// researchAuditSteps plans the non-AGY Stage 2 attempts for the eligible
// orthogonal families. Deep prefers claude (opus) then codex capped at
// balanced/high (sol); balanced lets the router pick at balanced/medium.
func researchAuditSteps(tier string, families []string) []researchAuditStep {
	if len(families) == 0 {
		return nil
	}
	if tier != "deep" {
		return []researchAuditStep{{tier: "balanced", effort: "medium"}}
	}
	var steps []researchAuditStep
	if slices.Contains(families, "claude") {
		steps = append(steps, researchAuditStep{provider: "claude", tier: "deep", effort: "high", noFallback: true})
	}
	if slices.Contains(families, "codex") {
		steps = append(steps, researchAuditStep{provider: "codex", tier: "balanced", effort: "high", noFallback: true})
	}
	if len(steps) == 0 {
		steps = append(steps, researchAuditStep{tier: "deep", effort: "high"})
	}
	return steps
}

func singleLineWarning(msg string) string {
	return strings.Join(strings.Fields(msg), " ")
}

// Research runs a 2-stage research workflow: one live-web decision-first
// discovery call, then (balanced/deep unless NoAudit) a strictly orthogonal
// delta-only audit, merged by deterministic Go assembly.
func (r *Runner) Research(ctx context.Context, request ResearchRequest) (out ResearchResponse) {
	start := time.Now()
	var (
		attempts []Attempt
		tokens   int
		cost     *float64
	)
	absorb := func(resp Response) {
		for _, w := range resp.Warnings {
			if msg := singleLineWarning(w); msg != "" {
				out.Warnings = append(out.Warnings, msg)
			}
		}
		if resp.FallbackUsed && resp.OK && strings.TrimSpace(resp.Response) != "" {
			out.FallbackUsed = true
		}
		for _, a := range resp.Attempts {
			a.Attempt = len(attempts) + 1
			attempts = append(attempts, a)
		}
		tokens += resp.TokensUsed
		if resp.CostUSD != nil {
			if cost == nil {
				cost = new(float64)
			}
			*cost += *resp.CostUSD
		}
	}
	var finishWorkflow func(Response, bool)
	request.Request, finishWorkflow = r.beginComposed(request.Request, "research")
	defer func() {
		if out.StopReason == "" {
			out.StopReason = StopReason(out.ReturnCode)
		}
		if ctx.Err() != nil {
			code := proc.CancellationCode(ctx)
			out.OK, out.ReturnCode, out.StopReason, out.Error = false, code, StopReason(code), context.Cause(ctx).Error()
		}
		out.DurationSeconds = seconds(start)
		out.TokensUsed, out.CostUSD = tokens, cost
		if attempts == nil {
			attempts = []Attempt{}
		}
		out.Attempts = attempts
		finResp := out.Response
		if out.Degraded && !strings.Contains(finResp.Error, "degraded output") {
			finResp.Error = "degraded output: " + finResp.Error
		}
		finishWorkflow(finResp, ctx.Err() != nil)
	}()

	fail := func(code int, err error) ResearchResponse {
		out.OK, out.ReturnCode, out.StopReason, out.Error = false, code, StopReason(code), err.Error()
		return out
	}
	req, err := normalize(request.Request)
	if err != nil {
		out.Response = failure(req, int(ExitContractError), err)
		return out
	}
	switch strings.ToLower(strings.TrimSpace(req.Tier)) {
	case "", "auto":
		req.Tier = "balanced"
	case "fast", "balanced", "deep":
		req.Tier = strings.ToLower(strings.TrimSpace(req.Tier))
	default:
		out.Response = failure(req, int(ExitContractError), fmt.Errorf("invalid tier %q (use fast, balanced, or deep)", req.Tier))
		return out
	}
	if req.WebSearch == "" {
		req.WebSearch = "live"
	}
	var contractErr error
	switch {
	case req.Sandbox != "read-only":
		contractErr = fmt.Errorf("research requires a read-only sandbox, got %q", req.Sandbox)
	case req.WebSearch != "live":
		contractErr = fmt.Errorf("research requires live web search, got %q", req.WebSearch)
	case req.StrictSandbox:
		contractErr = errors.New("research does not support strict sandbox")
	case req.Schema != nil:
		contractErr = errors.New("research does not accept a custom schema")
	case req.GitDiff:
		contractErr = errors.New("research does not accept git diff context")
	case len(req.ContextFiles) > 0:
		contractErr = errors.New("research does not accept context files")
	}
	if contractErr != nil {
		out.Response = failure(req, int(ExitContractError), contractErr)
		return out
	}
	parentDir, err := os.MkdirTemp("", "agent-runner-research-*")
	if err != nil {
		out.Response = failure(req, int(ExitProviderError), fmt.Errorf("create research workspace: %w", err))
		return out
	}
	defer func() { _ = os.RemoveAll(parentDir) }()
	// branchDir gives each stage call its own private 0700 directory.
	branchDir := func() (string, error) {
		d, mkErr := os.MkdirTemp(parentDir, "branch-*")
		if mkErr != nil {
			return "", fmt.Errorf("create research branch workspace: %w", mkErr)
		}
		return d, nil
	}
	req.Dir, req.noFileTools, req.GuardWorkspace = parentDir, true, false
	req.Provider, req.Model, req.rawModel = "", "", nil
	req.Subcommand, req.Role = "research", "research"
	cfg := r.modelConfig()
	req.Exclude = append(append([]string{}, req.Exclude...), cfg.ExcludedForRole("research")...)
	if req.WorkflowID == "" {
		req.WorkflowID = newWorkflowID()
	}
	if req.Progress != nil {
		callback := req.Progress
		var progressMu sync.Mutex
		req.Progress = func(event Event) error {
			progressMu.Lock()
			defer progressMu.Unlock()
			return callback(event)
		}
	}
	out.Response = Response{Sandbox: "read-only", Effort: req.Effort, Attempts: []Attempt{}}

	cancelled := func() bool {
		if ctx.Err() == nil {
			return false
		}
		code := proc.CancellationCode(ctx)
		out.OK, out.ReturnCode, out.StopReason, out.Error = false, code, StopReason(code), context.Cause(ctx).Error()
		return true
	}
	overBudget := func() bool {
		if req.MaxTokens > 0 && tokens > req.MaxTokens {
			fail(int(ExitMaxRounds), errors.New("token budget exceeded"))
			out.StopReason = StopReasonMaxTokens
			return true
		}
		return false
	}
	exhausted := func() bool {
		if req.MaxTokens > 0 && tokens >= req.MaxTokens {
			fail(int(ExitMaxRounds), errors.New("token budget exhausted"))
			out.StopReason = StopReasonMaxTokens
			return true
		}
		return false
	}
	budgeted := func(base Request) Request {
		if req.MaxTokens > 0 {
			base.MaxTokens = req.MaxTokens - tokens
		}
		return base
	}
	emit := func(phase, state string, code int) bool {
		if req.Progress == nil {
			return true
		}
		if eventErr := req.Progress(Event{Phase: phase, State: state, ReturnCode: code}); eventErr != nil {
			appendProgressError(&out.Response, eventErr)
			return false
		}
		return true
	}
	warn := func(format string, args ...any) {
		if msg := singleLineWarning(fmt.Sprintf(format, args...)); msg != "" {
			out.Warnings = append(out.Warnings, msg)
		}
	}
	stopped := func(resp Response) bool {
		return resp.StopReason == StopReasonMaxTokens || resp.ReturnCode == int(ExitMaxRounds)
	}
	// orchFailed propagates an orchestration-stopping failure (for example a
	// progress callback error on a nested attempt event) to the composed response.
	orchFailed := func(resp Response) bool {
		if !resp.orchestrationStopped || stopped(resp) || ctx.Err() != nil {
			return false
		}
		code := resp.ReturnCode
		if code == 0 {
			code = int(ExitProviderError)
		}
		msg := resp.Error
		if msg == "" {
			msg = "orchestration stopped"
		}
		fail(code, errors.New(msg))
		if resp.StopReason != "" {
			out.StopReason = resp.StopReason
		}
		return true
	}

	// Preflight: at least one eligible research family.
	discoverFamilies := func(tier, effort string, explicit bool, exclude []string) ([]string, error) {
		probe := researchStageRequest(req, "", "research", tier, effort, explicit)
		probe.NoFallback, probe.WebSearch, probe.ClassifyText, probe.Exclude = false, "live", "research", exclude
		probeRoute, probeErr := r.Route(ctx, probe)
		var found []string
		for _, candidate := range probeRoute.Candidates {
			if !slices.Contains(exclude, candidate.Provider) {
				found = appendUnique(found, candidate.Provider)
			}
		}
		return found, probeErr
	}
	// Codex live-web discovery at deep (astra) can blow up in agentic search
	// loops, so on deep it only ever runs as a separate balanced/high (sol)
	// step; other families run at the requested tier.
	discoverSteps := []researchAuditStep{{tier: req.Tier}}
	var families []string
	var routeErr error
	if req.Tier == "deep" {
		noCodex := append(append([]string{}, req.Exclude...), "codex")
		discoverEffort, discoverExplicit := researchAGYEffort(cfg, "research", "deep", researchDiscoverEffort("deep"), noCodex)
		families, routeErr = discoverFamilies("deep", discoverEffort, discoverExplicit, noCodex)
		discoverSteps = discoverSteps[:0]
		if len(families) > 0 {
			discoverSteps = append(discoverSteps, researchAuditStep{tier: "deep", effort: researchDiscoverEffort("deep"), explicit: discoverExplicit})
		}
		if !slices.Contains(req.Exclude, "codex") {
			codexFamilies, codexErr := discoverFamilies("balanced", "high", true, req.Exclude)
			if slices.Contains(codexFamilies, "codex") {
				families = append(families, "codex")
				discoverSteps = append(discoverSteps, researchAuditStep{provider: "codex", tier: "balanced", effort: "high", noFallback: true, explicit: true})
			} else if routeErr == nil {
				routeErr = codexErr
			}
		}
	} else {
		discoverEffort, discoverExplicit := researchAGYEffort(cfg, "research", req.Tier, researchDiscoverEffort(req.Tier), req.Exclude)
		discoverSteps[0].effort = researchDiscoverEffort(req.Tier)
		discoverSteps[0].explicit = discoverExplicit
		families, routeErr = discoverFamilies(req.Tier, discoverEffort, discoverExplicit, req.Exclude)
	}
	if cancelled() {
		return out
	}
	if routeErr != nil && len(families) == 0 {
		return fail(int(RouteErrorCode(routeErr)), routeErr)
	}
	if len(families) == 0 {
		return fail(int(ExitNoOrthogonalProvider), errors.New("research needs at least one eligible provider family, found 0"))
	}
	skipAudit := request.NoAudit || req.Tier == "fast"
	includeTargets := !skipAudit
	asOf := time.Now().UTC().Format("2006-01-02")

	// Stage 1: single live-web decision-first discovery with automatic failover.
	if !emit(researchPhaseDiscover, "start", 0) {
		return out
	}
	var discoverResp Response
	discoverPrompt := researchDiscoverPrompt(req.Prompt, req.Tier, asOf, includeTargets)
	for i, step := range discoverSteps {
		if i > 0 {
			if ctx.Err() != nil || (req.MaxTokens > 0 && tokens >= req.MaxTokens) || discoverResp.orchestrationStopped || stopped(discoverResp) ||
				discoverResp.StopReason == StopReasonContractError || discoverResp.ReturnCode == int(ExitContractError) {
				break
			}
		}
		dir, dirErr := branchDir()
		if dirErr != nil {
			discoverResp = failure(req, int(ExitProviderError), dirErr)
			absorb(discoverResp)
			break
		}
		dreq := researchStageRequest(budgeted(req), researchPhaseDiscover, "research", step.tier, step.effort, step.explicit)
		dreq.Prompt, dreq.Dir, dreq.Provider, dreq.NoFallback = discoverPrompt, dir, step.provider, step.noFallback
		dreq.internalProviderPreference = step.provider != ""
		dreq.WebSearch, dreq.ClassifyText, dreq.rejectDegraded = "live", "research", true
		if req.Tier == "deep" && step.provider == "" {
			dreq.Exclude = append(append([]string{}, req.Exclude...), "codex")
		}
		discoverResp = r.Run(ctx, dreq)
		absorb(discoverResp)
		if discoverResp.OK && strings.TrimSpace(discoverResp.Response) != "" {
			if i > 0 {
				out.FallbackUsed = true
			}
			break
		}
		if i < len(discoverSteps)-1 && discoverResp.Provider != "" {
			out.FailedFamilies = appendUnique(out.FailedFamilies, discoverResp.Provider)
		}
	}
	if !emit(researchPhaseDiscover, "end", discoverResp.ReturnCode) {
		return out
	}
	if cancelled() || orchFailed(discoverResp) || overBudget() {
		return out
	}
	if !discoverResp.OK || strings.TrimSpace(discoverResp.Response) == "" {
		if discoverResp.Provider != "" {
			out.FailedFamilies = appendUnique(out.FailedFamilies, discoverResp.Provider)
		}
		if stopped(discoverResp) {
			fail(int(ExitMaxRounds), errors.New("token budget exhausted during discovery"))
			out.StopReason = StopReasonMaxTokens
			return out
		}
		msg := discoverResp.Error
		if msg == "" {
			msg = "empty discovery output"
		}
		return fail(int(ExitProviderError), fmt.Errorf("discovery failed: %s", msg))
	}
	stage1Family := discoverResp.Provider
	if stage1Family == "" {
		stage1Family = families[0]
	}
	primaryMD := resolveMarkdownRedirects(ctx, discoverResp.Response, r.researchRedirectResolver)
	out.Families = []string{stage1Family}
	out.Briefs = []ResearchBrief{{Family: stage1Family, Model: discoverResp.Model, Lens: "primary", Brief: primaryMD}}
	out.Provider, out.Model, out.SessionID, out.Effort = discoverResp.Provider, discoverResp.Model, discoverResp.SessionID, discoverResp.Effort
	out.Sandbox = "read-only"

	// Stage 2: strictly orthogonal delta-only audit (balanced/deep unless NoAudit).
	auditMD, auditMateriality := "", ""
	if !skipAudit {
		if exhausted() {
			return out
		}
		primaryBody, targets := extractAndStripVerificationTargets(primaryMD)
		auditPrompt, promptErr := researchAuditPrompt(req.Prompt, req.Tier, asOf, primaryBody, targets)
		if promptErr != nil {
			out.Degraded = true
			warn("cross-family verification unavailable: audit prompt could not be built: %v; returning primary report", promptErr)
		} else {
			authorExclude := append(append([]string{}, req.AuthorExclude...), stage1Family)
			nonAgyExclude := append(append([]string{}, req.Exclude...), "agy")
			auditFamilies := func(tier, effort string, exclude []string) []string {
				probe := researchStageRequest(req, researchPhaseAudit, "critic", tier, effort, effort != "")
				probe.WebSearch, probe.NoFallback, probe.ClassifyText = "live", false, "research"
				probe.AuthorExclude, probe.Exclude = authorExclude, exclude
				var found []string
				if probeRoute, rErr := r.Route(ctx, probe); rErr == nil {
					for _, c := range probeRoute.Candidates {
						if c.Provider != stage1Family && !slices.Contains(exclude, c.Provider) {
							found = appendUnique(found, c.Provider)
						}
					}
				}
				return found
			}
			// Probe each candidate at the settings it will actually run with.
			var eligible []string
			if req.Tier == "deep" {
				if slices.Contains(auditFamilies("deep", "high", nonAgyExclude), "claude") {
					eligible = append(eligible, "claude")
				}
				if slices.Contains(auditFamilies("balanced", "high", nonAgyExclude), "codex") {
					eligible = append(eligible, "codex")
				}
			} else {
				eligible = auditFamilies("balanced", "medium", nonAgyExclude)
			}
			steps := researchAuditSteps(req.Tier, eligible)
			agyFallback := "medium"
			if req.Tier == "deep" {
				agyFallback = "high"
			}
			agyEffort, _ := researchAGYEffort(cfg, "critic", "deep", agyFallback, nil)
			agyStep := researchAuditStep{provider: "agy", tier: "deep", effort: agyEffort, noFallback: true}
			if stage1Family != "agy" && !slices.Contains(req.Exclude, "agy") {
				steps = append(steps, agyStep)
			}
			if cancelled() {
				return out
			}

			var auditResp Response
			auditCalls, auditOK := 0, false
			if len(steps) > 0 {
				if !emit(researchPhaseAudit, "start", 0) {
					return out
				}
				for _, step := range steps {
					if auditOK || ctx.Err() != nil || (req.MaxTokens > 0 && tokens >= req.MaxTokens) {
						break
					}
					if auditCalls > 0 {
						contractErr := auditResp.StopReason == StopReasonContractError || auditResp.ReturnCode == int(ExitContractError)
						if contractErr || auditResp.orchestrationStopped || stopped(auditResp) {
							break
						}
					}
					dir, dirErr := branchDir()
					if dirErr != nil {
						auditResp = failure(req, int(ExitProviderError), dirErr)
						break
					}
					areq := researchStageRequest(budgeted(req), researchPhaseAudit, "critic", step.tier, step.effort, step.effort != "")
					areq.Prompt, areq.Dir, areq.Provider, areq.NoFallback = auditPrompt, dir, step.provider, step.noFallback
					areq.internalProviderPreference = step.provider != ""
					areq.WebSearch, areq.ClassifyText, areq.rejectDegraded = "live", "research", true
					areq.AuthorExclude = authorExclude
					if step.provider == "agy" {
						// AGY is a last resort: only when routable for this request.
						if agyRoute, rErr := r.Route(ctx, areq); rErr != nil || len(agyRoute.Candidates) == 0 {
							continue
						}
					} else {
						areq.Exclude = nonAgyExclude
					}
					auditCalls++
					auditResp = r.Run(ctx, areq)
					absorb(auditResp)
					auditOK = auditResp.OK && strings.TrimSpace(auditResp.Response) != ""
					if !auditOK && step.provider != "" {
						out.FailedFamilies = appendUnique(out.FailedFamilies, step.provider)
					}
				}
				if !emit(researchPhaseAudit, "end", auditResp.ReturnCode) {
					return out
				}
				if cancelled() || orchFailed(auditResp) || overBudget() {
					return out
				}
				if stopped(auditResp) || (!auditOK && exhausted()) {
					fail(int(ExitMaxRounds), errors.New("token budget exhausted during audit"))
					out.StopReason = StopReasonMaxTokens
					return out
				}
			}
			if auditOK {
				if auditCalls > 1 {
					out.FallbackUsed = true
				}
				auditMD = resolveMarkdownRedirects(ctx, auditResp.Response, r.researchRedirectResolver)
				out.Auditor, out.AuditorModel = auditResp.Provider, auditResp.Model
				out.Families = appendUnique(out.Families, auditResp.Provider)
				out.AuditErrata = auditMD
				usage := Response{TokensUsed: tokens, CostUSD: cost}
				auditMateriality = r.classifyAuditMateriality(ctx, cfg, req, auditMD, &usage)
				tokens, cost = usage.TokensUsed, usage.CostUSD
				if overBudget() {
					return out
				}
			} else {
				out.Degraded = true
				msg := auditResp.Error
				if msg == "" && auditCalls > 0 {
					msg = "audit returned empty response"
				}
				if msg == "" {
					msg = "no orthogonal provider family available"
				}
				warn("cross-family verification unavailable: %s; returning primary report", msg)
			}
		}
	}

	// Assemble the report without further model calls.
	if cancelled() {
		return out
	}
	finalMD, sources := assembleResearchMarkdown(primaryMD, stage1Family, auditMD, out.Auditor, out.AuditorModel, auditMateriality)
	out.Response.Response = finalMD
	out.Sources = sources
	out.OK, out.ReturnCode, out.StopReason, out.Error = true, int(ExitOK), StopReasonOK, ""
	return out
}

func (r *Runner) classifyAuditMateriality(ctx context.Context, cfg *provider.ModelConfig, req Request, audit string, out *Response) string {
	event := telemetry.DecisionEvaluatedPayload{Hook: "classify_audit_materiality"}
	defer func() { r.emitDecisionEvaluated(req, event) }()
	answers := r.vertexAnswers(ctx, cfg, req, out, &event, map[string]decision2.Question{
		"materiality": decision2.ChoiceQuestion("Classify the most consequential correction or omission confirmed in this audit.", map[string]string{
			"clean_pass": "No substantive findings", "minor_qualification": "A qualification that leaves the result and recommendation intact",
			"material_correction": "An important claim or omission must be corrected", "verdict_reversal": "The primary recommendation or verdict should change",
		}),
	}, decisionEvidence{"audit", truncateUTF8Bytes(audit, decisionDiffLimit)})
	answer := answers["materiality"]
	if answer.Confidence < 0.70 || (answer.Choice == "clean_pass" && answer.Confidence < 0.80) {
		return ""
	}
	event.Action = "materiality_flagged"
	return answer.Choice
}

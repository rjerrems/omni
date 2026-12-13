package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/ledger"
	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
	"github.com/rjerrems/omni/internal/telemetry"
	"github.com/rjerrems/omni/internal/workspace"
)

// Executor is the provider execution contract consumed by Runner.
type Executor interface {
	Execute(ctx context.Context, request provider.Request) provider.Result
}

// Runner orchestrates routing, provider execution, workspace guards, and
// telemetry emission.
type Runner struct {
	Providers map[string]Executor
	Store     *quota.Store
	Config    *provider.ModelConfig
	Ledger    *ledger.Emitter
	// Telemetry receives workflow events; nil falls back to telemetry.Emit.
	Telemetry *telemetry.Emitter
	// ExperimentStore persists experiment enrollment and outcomes; nil disables durability.
	ExperimentStore *experiment.Store
	// researchRedirectResolver overrides grounding redirect resolution in tests; nil uses defaultGroundingRedirectResolver.
	researchRedirectResolver func(ctx context.Context, rawURL string) (string, bool)
}

// New constructs a Runner wired with the default provider CLI adapters and
// active model configuration.
func New(store *quota.Store) *Runner {
	cfg := provider.ActiveModelConfig()
	return &Runner{
		Store:  store,
		Config: &cfg,
		Providers: map[string]Executor{
			"claude": provider.Claude{Command: provider.Command{Path: "claude"}, Config: &cfg},
			"codex":  provider.Codex{Command: provider.Command{Path: "codex"}, Config: &cfg},
			"agy":    provider.AGY{Command: provider.Command{Path: "agy"}, Config: &cfg},
		},
	}
}

func (r *Runner) modelConfig() *provider.ModelConfig {
	if r.Config != nil {
		return r.Config
	}
	cfg := provider.ActiveModelConfig()
	return &cfg
}

func normalize(req Request) (Request, error) {
	if req.WebSearch != "" && req.WebSearch != "live" && req.WebSearch != "cached" && req.WebSearch != "disabled" {
		return req, fmt.Errorf("invalid web search mode %q (use live, cached, or disabled)", req.WebSearch)
	}
	if req.MaxTokens < 0 || req.PhaseTimeout < 0 {
		return req, fmt.Errorf("token budget and phase timeout must not be negative")
	}
	if strings.TrimSpace(req.Prompt) == "" {
		return req, fmt.Errorf("prompt is required (argument or stdin)")
	}
	if req.Dir != "" {
		info, err := os.Stat(req.Dir)
		if err != nil {
			return req, fmt.Errorf("invalid working directory %q: %w", req.Dir, err)
		}
		if !info.IsDir() {
			return req, fmt.Errorf("working directory %q is not a directory", req.Dir)
		}
	}
	if req.Sandbox == "" {
		req.Sandbox = "read-only"
	}
	switch req.Sandbox {
	case "read-only", "workspace-write", "danger-full-access":
	default:
		return req, fmt.Errorf("invalid sandbox %q", req.Sandbox)
	}
	speed, err := provider.NormalizeSpeed(req.Speed)
	if err != nil {
		return req, err
	}
	req.Speed = speed
	req.Effort = strings.ToLower(strings.TrimSpace(req.Effort))
	if !req.normalizedEffort {
		req.explicitEffort = req.Effort != ""
		req.normalizedEffort = true
	}
	if req.Effort != "" {
		switch req.Effort {
		case "low", "medium", "high", "xhigh", "max":
		default:
			return req, fmt.Errorf("invalid effort %q", req.Effort)
		}
	}
	return req, nil
}

// Route classifies the request and returns ranked provider candidates.
type Route struct {
	Task       router.Task        `json:"task"`
	Candidates []router.Candidate `json:"candidates"`
}

// Route normalizes req, reads quota state, and computes ranked candidates.
func (r *Runner) Route(ctx context.Context, req Request) (route Route, err error) {
	req = allocateWorkflowIDs(req)
	if req.routePurpose == "" {
		req.routePurpose = "inspection"
	}
	start := time.Now()
	route, objective, task, explain, hasDecision, err := r.routeWithExplain(ctx, req)
	req = applyRouteSelection(req, route)
	if !req.nestedExecution {
		r.emitWorkflowStarted(req, "route")
		defer func() {
			resp := Response{OK: err == nil}
			if err != nil {
				resp.ReturnCode, resp.StopReason, resp.Error = int(RouteErrorCode(err)), StopReason(int(RouteErrorCode(err))), err.Error()
			}
			r.emitWorkflowFinished(req, finishedPayload(resp, ctx.Err() != nil, time.Since(start).Milliseconds()))
		}()
	}
	if hasDecision {
		r.emitRouteDecided(req, objective, task, explain)
	}
	return route, err
}

func (r *Runner) routeWithExplain(ctx context.Context, req Request) (Route, string, router.Task, router.RouteExplain, bool, error) {
	req, err := normalize(req)
	if err != nil {
		return Route{}, "", router.Task{}, router.RouteExplain{}, false, err
	}
	if err = ctx.Err(); err != nil {
		return Route{}, "", router.Task{}, router.RouteExplain{}, false, context.Cause(ctx)
	}
	state := quota.State{}
	if r.Store != nil {
		state, err = r.Store.Snapshot(ctx)
		if err != nil {
			return Route{}, "", router.Task{}, router.RouteExplain{}, false, fmt.Errorf("read quota state: %w", err)
		}
	}
	objective := req.ClassifyText
	if objective == "" {
		objective = req.Prompt
	}
	task := router.ClassifyText(objective)
	task.PrefixHash = router.ComputePrefixHash(req.Prompt, req.Sandbox, req.WebSearch)
	task.LegacyPrefixHash = router.ComputeLegacyPrefixHash(req.Prompt)
	routeEffort := ""
	if req.explicitEffort {
		routeEffort = req.Effort
	}
	opts := router.Options{
		Exclude:               req.Exclude,
		AuthorExclude:         req.AuthorExclude,
		Provider:              req.Provider,
		Model:                 req.Model,
		WebSearch:             req.WebSearch,
		Tier:                  req.Tier,
		Effort:                routeEffort,
		AutoCriticEffort:      req.autoCriticEffort,
		RawModel:              req.rawModel,
		Sandbox:               req.Sandbox,
		StrictSandbox:         req.StrictSandbox,
		NoFallback:            req.NoFallback,
		Role:                  req.Role,
		Config:                r.modelConfig(),
		IgnoreAdapterCooldown: req.ignoreAdapterCooldown,
		ExperimentID:          req.ExperimentID,
		DisableExploration:    req.disableExploration,
		ExperimentSeed:        req.WorkflowID,
		ExploreRoll:           req.exploreRoll,
	}
	now := time.Now()
	candidates, err := router.Candidates(task, opts, state, now)
	explain, _ := router.Explain(task, opts, state, now)
	return Route{Task: task, Candidates: candidates}, objective, task, explain, true, err
}

func applyRouteSelection(req Request, route Route) Request {
	if len(route.Candidates) == 0 {
		return req
	}
	top := route.Candidates[0]
	if top.Arm != "" {
		req.Arm = top.Arm
	}
	if top.SelectionProbability > 0 {
		req.selectionProbability = top.SelectionProbability
	}
	return req
}

// Run normalizes req, routes to candidate providers, and executes with failover.
func (r *Runner) Run(ctx context.Context, req Request) (out Response) {
	start := time.Now()
	req = allocateWorkflowIDs(req)
	sub := req.Subcommand
	if sub == "" {
		sub = "run"
	}
	var startedEmitted bool
	emitStarted := func() {
		if !req.nestedExecution && !startedEmitted {
			startedEmitted = true
			r.emitWorkflowStarted(req, sub)
		}
	}
	if !req.nestedExecution {
		defer func() {
			emitStarted()
			r.emitWorkflowFinished(req, finishedPayload(out, ctx.Err() != nil, time.Since(start).Milliseconds()))
		}()
	}
	defer func() {
		if ctx.Err() != nil && !out.RollbackFailed && out.StopReason != StopReasonRollbackFailed {
			out.OK, out.ReturnCode, out.Error = false, proc.CancellationCode(ctx), context.Cause(ctx).Error()
			out.StopReason = StopReason(out.ReturnCode)
		}
	}()
	req, err := normalize(req)
	if err != nil {
		emitStarted()
		return failure(req, int(ExitInvalid), err)
	}
	if !req.nestedExecution && (len(req.ContextFiles) > 0 || req.GitDiff) {
		if req.ClassifyText == "" {
			req.ClassifyText = req.Prompt
		}
		if req.promptNonce == "" {
			nonce, nonceErr := generatePromptNonce()
			if nonceErr != nil {
				emitStarted()
				return failure(req, int(ExitContractError), nonceErr)
			}
			req.promptNonce = nonce
		}
		diff := ""
		if req.GitDiff {
			w, openErr := workspace.Open(ctx, req.Dir)
			if openErr != nil {
				emitStarted()
				return failure(req, int(ExitContractError), openErr)
			}
			diff, err = w.PromptDiffFromHead(ctx, workspace.PromptDiffOptions{})
			if err != nil {
				emitStarted()
				return failure(req, int(ExitContractError), err)
			}
		}
		req.Prompt, err = PackagePrompt(ctx, req, req.ContextFiles, diff)
		if err != nil {
			emitStarted()
			return failure(req, int(ExitContractError), err)
		}
	}
	if req.Subcommand == "" {
		req.Subcommand = "run"
	}
	if req.Role == "" {
		req.Role = "runner"
	}
	if req.phaseID == "" {
		req.phaseID = "ph-" + newWorkflowID()[3:11]
	}
	if req.routePurpose == "" {
		req.routePurpose = "execution"
	}
	routeReq := req
	routeReq.nestedExecution = true
	route, objective, task, explain, hasDecision, err := r.routeWithExplain(ctx, routeReq)
	req = applyRouteSelection(req, route)
	emitStarted()
	if hasDecision {
		r.emitRouteDecided(req, objective, task, explain)
	}
	if err != nil {
		code := int(RouteErrorCode(err))
		if ctx.Err() != nil {
			code = proc.CancellationCode(ctx)
		}
		return failure(req, code, err)
	}
	return r.execute(ctx, req, route, start)
}

// NewWorkflowID allocates an identifier callers can persist before dispatch.
func NewWorkflowID() string { return newWorkflowID() }

// newWorkflowID returns a random identifier shared by every attempt of one
// workflow, so ledger events from refine rounds or dual branches can be joined.
func newWorkflowID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("wf-%016x", uint64(time.Now().UnixNano()))
	}
	return "wf-" + hex.EncodeToString(b)
}

func hasRecordedFailure(resp Response) bool {
	return !resp.OK && (resp.ReturnCode != 0 || resp.RollbackFailed || resp.StopReason != "")
}

func appendProgressError(resp *Response, eventErr error) {
	if hasRecordedFailure(*resp) {
		if resp.Error != "" {
			resp.Error = resp.Error + "; progress callback: " + eventErr.Error()
		} else {
			resp.Error = eventErr.Error()
		}
		resp.Warnings = append(resp.Warnings, "progress callback: "+eventErr.Error())
		return
	}
	resp.OK, resp.ReturnCode, resp.StopReason, resp.Error = false, int(ExitProviderError), StopReasonProviderError, eventErr.Error()
}

// emitLedger records one attempt in the local token ledger. It is best-effort:
// a spool failure is surfaced as a warning without failing the run.
func (r *Runner) emitLedger(req Request, a Attempt, attemptID string) error {
	event := ledger.Event{
		WorkflowID:      req.WorkflowID,
		Subcommand:      req.Subcommand,
		Role:            a.Role,
		AttemptID:       attemptID,
		PhaseID:         req.phaseID,
		Phase:           req.phaseName,
		Round:           a.Round,
		Attempt:         a.Attempt,
		Provider:        a.Provider,
		Model:           a.Model,
		SessionID:       a.SessionID,
		OK:              a.OK,
		ReturnCode:      a.ProviderReturnCode,
		DurationSeconds: a.DurationSeconds,
		TokensUsed:      a.TokensUsed,
		CostUSD:         a.CostUSD,
		TokenUsage:      a.TokenUsage,
		ModelUsage:      a.ModelUsage,
	}
	if r.Ledger != nil {
		return r.Ledger.Emit(event)
	}
	return ledger.Emit(event)
}

func (r *Runner) execute(ctx context.Context, req Request, route Route, start time.Time) Response {
	response := Response{Effort: req.Effort, Sandbox: req.Sandbox, Attempts: []Attempt{}}
	if req.phaseID == "" {
		req.phaseID = "ph-" + newWorkflowID()[3:11]
	}
	store := r.Store
	if store != nil {
		scoped := *store
		hook := r.quotaHook(req, store.OnTransition)
		onCooldown := req.onQuotaCooldown
		scoped.OnTransition = func(t quota.Transition) {
			hook(t)
			if onCooldown != nil && (t.NewClass == quota.QuotaExhausted || t.NewClass == quota.RateLimited) {
				onCooldown()
			}
		}
		store = &scoped
	}
	var w *workspace.Workspace
	var retainedSnapshot workspace.Snapshot
	if req.Sandbox != "read-only" || req.GuardWorkspace {
		var openErr error
		w, openErr = workspace.Open(ctx, req.Dir)
		if openErr != nil && (req.GuardWorkspace || !strings.Contains(openErr.Error(), "not a git repository")) {
			if ctx.Err() != nil {
				resp := failure(req, proc.CancellationCode(ctx), context.Cause(ctx))
				resp.orchestrationStopped = true
				return resp
			}
			return failure(req, 2, openErr)
		}
		if w != nil && !req.workspaceLocked {
			releaseLock, lockErr := workspace.AcquireLock(ctx, w.Root, req.Sandbox == "read-only")
			if lockErr != nil {
				if ctx.Err() != nil {
					resp := failure(req, proc.CancellationCode(ctx), lockErr)
					resp.orchestrationStopped = true
					return resp
				}
				return failure(req, int(ExitContractError), lockErr)
			}
			req.workspaceLocked = true
			defer func() { _ = releaseLock() }()
		}
	}
	effectiveTier := router.ResolveTier(req.Tier, route.Task.Complexity)
	for i, candidate := range route.Candidates {
		if ctx.Err() != nil {
			break
		}
		if req.MaxTokens > 0 && response.TokensUsed >= req.MaxTokens {
			response.orchestrationStopped = true
			if failureRank(response.OK, response.RollbackFailed, response.ReturnCode, response.StopReason) < maxTokensFailureRank {
				response.OK, response.ReturnCode, response.StopReason = false, int(ExitMaxRounds), StopReasonMaxTokens
			}
			break
		}
		if req.reserveProvider != nil && !req.reserveProvider(candidate.Provider) {
			continue
		}
		fallbackUsed := i > 0 || req.Provider != "" && req.Provider != "auto" && req.Provider != candidate.Provider
		snapshot, beforeErr := beforeAttempt(ctx, req, w)
		if beforeErr != nil {
			response.orchestrationStopped = true
			candErr := fmt.Errorf("prepare %s/%s: %w", candidate.Provider, candidate.Model, beforeErr)
			if !hasRecordedFailure(response) || failureRank(response.OK, response.RollbackFailed, response.ReturnCode, response.StopReason) < failureRank(false, false, int(ExitContractError), StopReasonContractError) {
				response.OK, response.ReturnCode, response.StopReason, response.Error = false, int(ExitContractError), StopReasonContractError, candErr.Error()
			} else if response.Error != "" {
				response.Error = response.Error + "; " + candErr.Error()
			} else {
				response.Error = candErr.Error()
			}
			break
		}
		if req.Progress != nil {
			if eventErr := req.Progress(Event{Phase: "attempt", State: "start", Provider: candidate.Provider}); eventErr != nil {
				response.orchestrationStopped = true
				candErr := fmt.Errorf("attempt start %s/%s: %w", candidate.Provider, candidate.Model, eventErr)
				appendProgressError(&response, candErr)
				break
			}
		}
		response.Provider, response.Model, response.FallbackUsed = candidate.Provider, candidate.Model, fallbackUsed
		attemptReq := req
		attemptReq.Tier = effectiveTier
		if req.autoCriticEffort {
			raw := ""
			if req.rawModel != nil {
				raw = *req.rawModel
			}
			attemptReq.Effort = provider.AutomaticCriticEffort(req.Tier, raw, candidate.Model)
			attemptReq.explicitEffort = true
			response.Effort = attemptReq.Effort
		} else if !req.explicitEffort {
			attemptReq.Effort = provider.DefaultTierEffort(effectiveTier, candidate.Model)
			response.Effort = attemptReq.Effort
		}
		attemptID := newAttemptID()
		r.emitAttemptStarted(attemptReq, attemptID, candidate.Provider, candidate.Model, len(response.Attempts)+1)
		result, timedOut := r.attempt(ctx, attemptReq, candidate)
		rawCode := result.ReturnCode
		if result.ProviderReturnCode != nil {
			rawCode = *result.ProviderReturnCode
		}
		if result.ReturnCode != 0 && result.Error == nil {
			result.Error = &provider.Error{Err: fmt.Errorf("provider exited with status %d", result.ReturnCode)}
		}
		reason, stat, rolledBack, afterErr := afterAttemptStats(ctx, req, w, snapshot, &result)
		if afterErr != nil {
			joined := afterErr
			if result.Error != nil && result.Error.Err != nil && !errors.Is(afterErr, result.Error.Err) {
				joined = errors.Join(afterErr, result.Error.Err)
			}
			result.Error = &provider.Error{Class: quota.ContractError, Err: joined}
		}
		var class quota.ErrorClass
		response.Error = ""
		response.ReturnCode = 0
		if result.Error != nil {
			response.Error, class = result.Error.Error(), result.Error.Class
			if class == "" {
				class = quota.Classify(response.Error, result.ReturnCode)
			}
			response.ReturnCode = 1
			if class == quota.ContractError {
				response.ReturnCode = 2
			}
			if result.ReturnCode == 124 || result.ReturnCode == 130 || result.ReturnCode == 143 {
				response.ReturnCode = result.ReturnCode
			}
		}
		response.Response, response.StructuredOutput = result.Response, result.StructuredOutput
		response.SessionID = result.SessionID
		response.TokensUsed += result.TokensUsed
		if result.CostUSD != nil {
			if response.CostUSD == nil {
				response.CostUSD = new(float64)
			}
			*response.CostUSD += *result.CostUSD
		}
		response.OK = response.ReturnCode == 0
		if response.OK && w != nil && snapshot.Tree != "" {
			retainedSnapshot = snapshot
		} else {
			retainedSnapshot = workspace.Snapshot{}
		}
		response.StopReason = StopReason(response.ReturnCode)
		if reason != "" {
			response.StopReason = reason
			if reason == StopReasonRollbackFailed {
				response.RollbackFailed = true
			}
		}
		response.Attempts = append(response.Attempts, Attempt{Attempt: len(response.Attempts) + 1, Provider: candidate.Provider, Model: candidate.Model, OK: response.OK, StopReason: response.StopReason, ProviderReturnCode: rawCode, TokensUsed: result.TokensUsed, ErrorClass: class, DurationSeconds: result.Duration.Seconds(), Error: response.Error,
			SessionID: result.SessionID, Role: req.Role, Round: req.Round, CostUSD: result.CostUSD, TokenUsage: result.TokenUsage, ModelUsage: result.ModelUsage})
		if ledgerErr := r.emitLedger(req, response.Attempts[len(response.Attempts)-1], attemptID); ledgerErr != nil {
			response.Warnings = append(response.Warnings, "ledger emission: "+ledgerErr.Error())
		}
		r.emitAttemptFinished(req, attemptID, response.Attempts[len(response.Attempts)-1], stat, rolledBack)
		if req.Progress != nil {
			if eventErr := req.Progress(Event{Phase: "attempt", State: "end", Provider: candidate.Provider, ReturnCode: response.ReturnCode}); eventErr != nil {
				response.orchestrationStopped = true
				wasOK := response.OK
				appendProgressError(&response, eventErr)
				if wasOK {
					restoreRetainedSnapshot(ctx, w, retainedSnapshot, &response, eventErr)
					retainedSnapshot = workspace.Snapshot{}
				}
				if req.MaxTokens > 0 && response.TokensUsed > req.MaxTokens && failureRank(response.OK, response.RollbackFailed, response.ReturnCode, response.StopReason) < maxTokensFailureRank {
					response.OK = false
					response.ReturnCode = int(ExitMaxRounds)
					response.StopReason = StopReasonMaxTokens
					if response.Error != "" {
						response.Error = "token budget exceeded; " + response.Error
					} else {
						response.Error = "token budget exceeded"
					}
					if wasOK {
						response.Warnings = append(response.Warnings, "progress callback: "+eventErr.Error())
					}
				}
				break
			}
		}
		if ctx.Err() != nil {
			break
		}
		if store != nil {
			var storeErr error
			if response.OK {
				storeErr = store.Success(ctx, candidate.Provider, candidate.Model, route.Task.PrefixHash, time.Now())
			} else {
				storeErr = store.Record(ctx, candidate.Provider, candidate.Model, class, response.Error, time.Now())
			}
			if storeErr != nil {
				response.Warnings = append(response.Warnings, "quota persistence: "+storeErr.Error())
			}
		}
		if req.MaxTokens > 0 && response.TokensUsed > req.MaxTokens && failureRank(response.OK, response.RollbackFailed, response.ReturnCode, response.StopReason) < maxTokensFailureRank {
			response.orchestrationStopped = true
			response.OK, response.ReturnCode, response.StopReason, response.Error = false, int(ExitMaxRounds), StopReasonMaxTokens, "token budget exceeded"
			restoreRetainedSnapshot(ctx, w, retainedSnapshot, &response, errors.New("token budget exceeded"))
			retainedSnapshot = workspace.Snapshot{}
			break
		}
		// Request contract errors and cancellation end the run. Provider failures,
		// including malformed output and a timed-out attempt, fail over.
		if response.OK || req.NoFallback || class == quota.ContractError || response.ReturnCode >= 124 && !timedOut {
			break
		}
	}
	if ctx.Err() != nil {
		response.orchestrationStopped = true
		if retainedSnapshot.Tree != "" {
			restoreRetainedSnapshot(ctx, w, retainedSnapshot, &response, nil)
			retainedSnapshot = workspace.Snapshot{}
		}
		if response.RollbackFailed || response.StopReason == StopReasonRollbackFailed {
			response.OK = false
			response.RollbackFailed = true
			response.StopReason = StopReasonRollbackFailed
			response.ReturnCode = proc.CancellationCode(ctx)
			if cause := context.Cause(ctx); cause != nil && !strings.Contains(response.Error, cause.Error()) {
				if response.Error != "" {
					response.Error = response.Error + "; " + cause.Error()
				} else {
					response.Error = cause.Error()
				}
			}
		} else {
			response.OK, response.ReturnCode, response.Error = false, proc.CancellationCode(ctx), context.Cause(ctx).Error()
			response.StopReason = StopReason(response.ReturnCode)
		}
	}
	if response.StopReason == "" {
		response.StopReason = StopReason(response.ReturnCode)
	}
	response.DurationSeconds = seconds(start)
	return response
}

func restoreRetainedSnapshot(ctx context.Context, w *workspace.Workspace, snapshot workspace.Snapshot, response *Response, priorErr error) bool {
	if w == nil || snapshot.Tree == "" {
		return true
	}
	restoreCtx, restoreCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer restoreCancel()
	restoreErr := w.Restore(restoreCtx, snapshot)
	if restoreErr == nil {
		return true
	}
	response.OK = false
	response.RollbackFailed = true
	response.StopReason = StopReasonRollbackFailed
	if ctx.Err() != nil {
		response.ReturnCode = proc.CancellationCode(ctx)
	} else {
		response.ReturnCode = int(ExitContractError)
	}
	if priorErr != nil {
		response.Error = errors.Join(priorErr, restoreErr).Error()
	} else if response.Error != "" {
		response.Error = response.Error + "; " + restoreErr.Error()
	} else {
		response.Error = restoreErr.Error()
	}
	return false
}

// attempt executes one candidate. It reports timedOut when only the attempt's
// own PhaseTimeout expired, so the caller may fail over while the run's
// context is still live.
func (r *Runner) attempt(ctx context.Context, req Request, candidate router.Candidate) (result provider.Result, timedOut bool) {
	attemptCtx := ctx
	if req.PhaseTimeout > 0 {
		var cancel context.CancelFunc
		attemptCtx, cancel = context.WithTimeout(ctx, req.PhaseTimeout)
		defer cancel()
	}
	executor := executorWithConfig(r.Providers[candidate.Provider], r.modelConfig())
	if executor == nil {
		return provider.Result{ReturnCode: 127, Error: &provider.Error{Class: quota.AuthOrBinaryError, Err: fmt.Errorf("provider binary adapter unavailable")}}, false
	}
	rawModel := req.Model
	if req.rawModel != nil {
		rawModel = *req.rawModel
	}
	provEffort := req.Effort
	if candidate.Provider == "agy" && !req.explicitEffort {
		provEffort = ""
	}
	root := req.RootWorkflowID
	if root == "" {
		root = req.WorkflowID
	}
	result = executor.Execute(attemptCtx, provider.Request{Prompt: req.Prompt, Model: candidate.Model, RawModel: rawModel, Routed: true, WebSearch: req.WebSearch, NoFileTools: req.noFileTools, Effort: provEffort, Speed: req.Speed, Sandbox: req.Sandbox, Dir: req.Dir, Schema: req.Schema, Trace: provider.TraceEnv{RootWorkflowID: root, ParentWorkflowID: req.WorkflowID}})
	if result.ProviderReturnCode == nil {
		rawCode := result.ReturnCode
		result.ProviderReturnCode = &rawCode
	}
	switch {
	case ctx.Err() != nil:
		result.ReturnCode = proc.CancellationCode(ctx)
		result.Error = &provider.Error{Err: context.Cause(ctx)}
	case attemptCtx.Err() != nil:
		result.ReturnCode = proc.CancellationCode(attemptCtx)
		result.Error = &provider.Error{Class: quota.TransientExecError, Err: fmt.Errorf("attempt timed out after %s", req.PhaseTimeout)}
		timedOut = true
	}
	return result, timedOut
}

func executorWithConfig(executor Executor, cfg *provider.ModelConfig) Executor {
	switch adapter := executor.(type) {
	case provider.Claude:
		adapter.Config = cfg
		executor = adapter
	case *provider.Claude:
		if adapter == nil {
			return nil
		}
		copied := *adapter
		copied.Config = cfg
		executor = &copied
	case provider.Codex:
		adapter.Config = cfg
		executor = adapter
	case *provider.Codex:
		if adapter == nil {
			return nil
		}
		copied := *adapter
		copied.Config = cfg
		executor = &copied
	case provider.AGY:
		adapter.Config = cfg
		executor = adapter
	case *provider.AGY:
		if adapter == nil {
			return nil
		}
		copied := *adapter
		copied.Config = cfg
		executor = &copied
	}
	return executor
}

func beforeAttempt(ctx context.Context, _ Request, w *workspace.Workspace) (workspace.Snapshot, error) {
	if w != nil {
		return w.Capture(ctx)
	}
	return workspace.Snapshot{}, nil
}

// afterAttempt enforces workspace guards and restores the workspace after a
// failed attempt. With rejectDegraded, an apparently successful attempt that
// changed nothing and returned no meaningful content is converted into an
// adapter failure in result, so the caller fails over.
func afterAttempt(ctx context.Context, req Request, w *workspace.Workspace, before workspace.Snapshot, result *provider.Result) (string, error) {
	reason, _, _, err := afterAttemptStats(ctx, req, w, before, result)
	return reason, err
}

// afterAttemptStats is afterAttempt plus a count-only summary of workspace
// changes made by the attempt, taken before any rollback.
func afterAttemptStats(ctx context.Context, req Request, w *workspace.Workspace, before workspace.Snapshot, result *provider.Result) (string, workspace.DiffStat, bool, error) {
	var stat workspace.DiffStat
	rolledBack := false
	// Rollback must complete after cancellation, but may not hang indefinitely.
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	reason := ""
	var guardErr error
	var paths []string
	changed := false
	if w != nil {
		after, captureErr := w.Capture(cleanupCtx)
		if captureErr != nil {
			if restoreErr := w.Restore(cleanupCtx, before); restoreErr != nil {
				return StopReasonRollbackFailed, stat, false, errors.Join(captureErr, restoreErr)
			}
			return "contract_error", stat, true, captureErr
		}
		var changesErr error
		paths, changesErr = w.Changes(cleanupCtx, before, after)
		if changesErr != nil {
			if restoreErr := w.Restore(cleanupCtx, before); restoreErr != nil {
				return StopReasonRollbackFailed, stat, false, errors.Join(changesErr, restoreErr)
			}
			return "contract_error", stat, true, changesErr
		}
		changed = before.Tree != after.Tree || len(paths) != 0
		if changed {
			stat, _ = w.NumStat(cleanupCtx, before, after)
		}
	}
	if req.rejectDegraded && result.Error == nil && result.ReturnCode == 0 && !changed {
		if problem := degradedOutput(result.Response); problem != "" {
			result.ReturnCode = 1
			result.Error = &provider.Error{Class: quota.AdapterError, Err: fmt.Errorf("provider returned degraded output: %s", problem)}
		}
	}
	if w != nil {
		if req.GuardWorkspace && changed {
			reason = "critic_mutation"
			if len(paths) == 0 {
				guardErr = fmt.Errorf("critic modified workspace")
			} else if len(paths) <= 5 {
				guardErr = fmt.Errorf("critic modified workspace (%d files: %s)", len(paths), strings.Join(paths, ", "))
			} else {
				guardErr = fmt.Errorf("critic modified workspace (%d files: %s, ... +%d more)", len(paths), strings.Join(paths[:5], ", "), len(paths)-5)
			}
		}
		if req.Sandbox != "read-only" {
			for _, path := range paths {
				if workspace.Protected(path) {
					reason, guardErr = "protected_path_violation", fmt.Errorf("protected path modified: %s", path)
					break
				}
			}
		}
		if guardErr != nil || result.Error != nil || result.ReturnCode != 0 || ctx.Err() != nil {
			if restoreErr := w.Restore(cleanupCtx, before); restoreErr != nil {
				return StopReasonRollbackFailed, stat, false, errors.Join(guardErr, restoreErr)
			}
			rolledBack = true
		}
	}
	return reason, stat, rolledBack, guardErr
}

// greetingPattern matches canned openers a CLI emits when it receives no task,
// such as "How can I help you today?".
var greetingPattern = regexp.MustCompile(`(?i)\b(?:how (?:can|may) i (?:help|assist)|what (?:can|shall) i (?:help|do|assist)|what would you like (?:me )?to|feel free to share|let me know (?:what|how) i can (?:help|assist))\b`)

// degradedGreetingLimit bounds the responses checked for greetings, so a
// substantive answer that ends with a courtesy offer is not rejected.
const degradedGreetingLimit = 400

// degradedOutput describes why a response carries no task content, or returns
// an empty string for a meaningful response.
func degradedOutput(response string) string {
	trimmed := strings.TrimSpace(response)
	switch {
	case trimmed == "":
		return "empty response"
	case len(trimmed) <= degradedGreetingLimit && greetingPattern.MatchString(trimmed):
		return "canned greeting without task content"
	}
	return ""
}

// Package runner orchestrates routing, provider execution and cross-provider failover.
package runner

import (
	"errors"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
	"github.com/rjerrems/omni/internal/schema"
)

// ExitCode represents a process or runner exit status code.
type ExitCode int

// Exit codes returned by runner operations and surfaced on Response.ReturnCode
// and DualResponse.ReturnCode.
const (
	ExitOK                   ExitCode = 0
	ExitProviderError        ExitCode = 1
	ExitFailed               ExitCode = ExitProviderError
	ExitContractError        ExitCode = 2
	ExitInvalid              ExitCode = ExitContractError
	ExitVerifyFailed         ExitCode = 3
	ExitMaxRounds            ExitCode = 4
	ExitNoOrthogonalProvider ExitCode = 5
	ExitUnavailable          ExitCode = ExitNoOrthogonalProvider
	ExitTimeout              ExitCode = 124
	ExitInterrupted          ExitCode = 130
	ExitTerminated           ExitCode = 143
)

// RouteErrorCode maps a routing error to ExitUnavailable or ExitInvalid.
func RouteErrorCode(err error) ExitCode {
	var unavailable *router.UnavailableError
	if errors.As(err, &unavailable) {
		return ExitUnavailable
	}
	return ExitInvalid
}

// Wire stop-reason strings reported on Response.StopReason, Attempt.StopReason,
// and DualResponse.StopReason.
const (
	StopReasonOK                     string = "ok"
	StopReasonConverged              string = "converged"
	StopReasonProviderError          string = "provider_error"
	StopReasonFailed                 string = StopReasonProviderError
	StopReasonContractError          string = "contract_error"
	StopReasonInvalidRequest         string = StopReasonContractError
	StopReasonVerifyFailed           string = "verify_failed"
	StopReasonMaxRounds              string = "max_rounds"
	StopReasonMaxTokens              string = "max_tokens"
	StopReasonExhausted              string = StopReasonMaxTokens
	StopReasonNoOrthogonalProvider   string = "no_orthogonal_provider"
	StopReasonUnavailable            string = StopReasonNoOrthogonalProvider
	StopReasonTimeout                string = "timeout"
	StopReasonTimedOut               string = StopReasonTimeout
	StopReasonCancelled              string = "cancelled"
	StopReasonInterrupted            string = StopReasonCancelled
	StopReasonTerminated             string = StopReasonCancelled
	StopReasonRollbackFailed         string = "rollback_failed"
	StopReasonUnresolvedFindings     string = "unresolved_findings"
	StopReasonBlocked                string = StopReasonUnresolvedFindings
	StopReasonCriticMutation         string = "critic_mutation"
	StopReasonProtectedPathViolation string = "protected_path_violation"
)

// Request configures a single routed provider execution.
type Request struct {
	// reserveProvider grants exclusive ownership of a provider to a dual branch.
	reserveProvider func(string) bool
	// rejectDegraded fails over when an attempt changes nothing and returns an
	// empty or canned-greeting response, as synthesis and builder runs must not.
	rejectDegraded    bool
	rawModel          *string
	autoBuilderEffort bool
	autoCriticEffort  bool
	// effortTier is the requested critic tier for automatic effort; it survives
	// a model pin, which clears Tier for routing.
	effortTier                 string
	explicitEffort             bool
	normalizedEffort           bool
	ignoreAdapterCooldown      bool
	internalProviderPreference bool
	exploreRoll                *float64
	ClassifyText               string `json:"-"`
	classifiedTask             *router.Task
	Exclude                    []string          `json:"-"`
	AuthorExclude              []string          `json:"-"`
	GuardWorkspace             bool              `json:"-"`
	Progress                   func(Event) error `json:"-"`
	MaxTokens                  int               `json:"max_tokens,omitempty"`
	PhaseTimeout               time.Duration     `json:"-"`
	Prompt                     string            `json:"prompt"`
	Provider                   string            `json:"provider,omitempty"`
	Model                      string            `json:"model,omitempty"`
	WebSearch                  string            `json:"web_search,omitempty"`
	Tier                       string            `json:"tier,omitempty"`
	Effort                     string            `json:"effort,omitempty"`
	Speed                      string            `json:"speed,omitempty"`
	Sandbox                    string            `json:"sandbox,omitempty"`
	Dir                        string            `json:"dir,omitempty"`
	NoFallback                 bool              `json:"no_fallback,omitempty"`
	StrictSandbox              bool              `json:"strict_sandbox,omitempty"`
	ContextFiles               []string          `json:"context_files,omitempty"`
	GitDiff                    bool              `json:"git_diff,omitempty"`
	promptNonce                string
	noFileTools                bool
	Schema                     *schema.Schema `json:"-"`
	// Workflow metadata labels ledger events; it is never part of the wire format.
	WorkflowID string `json:"-"`
	Subcommand string `json:"-"`
	Role       string `json:"-"`
	Round      int    `json:"-"`

	// Outer harness and experiment labels feed telemetry only.
	OuterHarness         string `json:"-"`
	OuterHarnessSource   string `json:"-"`
	ExperimentID         string `json:"-"`
	Arm                  string `json:"-"`
	selectionProbability float64
	// ExperimentSource is "flag" when the experiment was requested explicitly.
	ExperimentSource   string                       `json:"-"`
	ActiveExperiment   *experiment.ActiveExperiment `json:"-"`
	disableExploration bool
	taskKeyFP          string
	experimentVersion  int
	ineligibleReason   string
	configHash         string
	onQuotaCooldown    func()

	RootWorkflowID   string `json:"-"`
	ParentWorkflowID string `json:"-"`

	nestedExecution bool
	workspaceLocked bool
	phaseName       string
	phaseID         string
	branchIdx       int
	routePurpose    string
	inputArtifactID string
}

// Attempt records the outcome and telemetry of a single provider invocation.
type Attempt struct {
	ProviderReturnCode int                            `json:"provider_returncode"`
	TokensUsed         int                            `json:"tokens_used"`
	Attempt            int                            `json:"attempt"`
	Provider           string                         `json:"provider"`
	Model              string                         `json:"model"`
	StopReason         string                         `json:"stop_reason"`
	OK                 bool                           `json:"ok"`
	ErrorClass         quota.ErrorClass               `json:"error_class,omitempty"`
	DurationSeconds    float64                        `json:"duration_s"`
	Error              string                         `json:"error,omitempty"`
	SessionID          string                         `json:"session_id,omitempty"`
	Role               string                         `json:"role,omitempty"`
	Round              int                            `json:"round,omitempty"`
	CostUSD            *float64                       `json:"cost_usd,omitempty"`
	TokenUsage         *provider.TokenUsage           `json:"token_usage,omitempty"`
	ModelUsage         map[string]provider.TokenUsage `json:"model_usage,omitempty"`
}

// Response is the aggregate outcome of a routed Runner.Run execution.
type Response struct {
	StopReason       string    `json:"stop_reason"`
	OK               bool      `json:"ok"`
	ReturnCode       int       `json:"returncode"`
	Provider         string    `json:"provider"`
	Model            string    `json:"model"`
	Effort           string    `json:"effort"`
	Sandbox          string    `json:"sandbox"`
	DurationSeconds  float64   `json:"duration_s"`
	SessionID        string    `json:"session_id"`
	TokensUsed       int       `json:"tokens_used"`
	CostUSD          *float64  `json:"cost_usd"`
	Response         string    `json:"response"`
	StructuredOutput any       `json:"structured_output"`
	FallbackUsed     bool      `json:"fallback_used"`
	RollbackFailed   bool      `json:"rollback_failed,omitempty"`
	Attempts         []Attempt `json:"attempts"`
	Error            string    `json:"error,omitempty"`
	Warnings         []string  `json:"warnings,omitempty"`

	orchestrationStopped bool
	workspaceDirty       bool
}

func failure(req Request, code int, err error) Response {
	return Response{
		StopReason: StopReason(code),
		ReturnCode: code,
		Provider:   req.Provider,
		Model:      req.Model,
		Effort:     req.Effort,
		Sandbox:    req.Sandbox,
		Attempts:   []Attempt{},
		Error:      err.Error(),
	}
}

// DualResponse is the aggregate outcome of a Runner.Dual execution.
type DualResponse struct {
	TotalTokens       int              `json:"total_tokens"`
	TokensUsed        int              `json:"tokens_used"`
	SynthesisAttempts int              `json:"synthesis_attempts"`
	StopReason        string           `json:"stop_reason"`
	OK                bool             `json:"ok"`
	ReturnCode        int              `json:"returncode"`
	DurationSeconds   float64          `json:"duration_s"`
	Results           []Response       `json:"results"`
	Error             string           `json:"error,omitempty"`
	Synthesis         *SynthesisResult `json:"synthesis,omitempty"`
	Degraded          bool             `json:"degraded"`
	RollbackFailed    bool             `json:"rollback_failed,omitempty"`
	Warnings          []string         `json:"warnings,omitempty"`
}

// SynthesisResult is the third provider's unified recommendation.
type SynthesisResult struct {
	Provider        string               `json:"provider"`
	Model           string               `json:"model"`
	Response        string               `json:"response"`
	DurationSeconds float64              `json:"duration_s"`
	TokensUsed      int                  `json:"tokens_used"`
	SessionID       string               `json:"session_id,omitempty"`
	CostUSD         *float64             `json:"cost_usd,omitempty"`
	TokenUsage      *provider.TokenUsage `json:"token_usage,omitempty"`
}

// Finding describes an actionable issue identified by a code review.
type Finding struct {
	ID             string `json:"id"`
	Severity       string `json:"severity"`
	Category       string `json:"category"`
	File           string `json:"file"`
	Line           int    `json:"line"`
	Title          string `json:"title"`
	Trigger        string `json:"trigger"`
	Remediation    string `json:"remediation"`
	HighConfidence bool   `json:"high_confidence,omitempty"`
}

func seconds(start time.Time) float64 { return time.Since(start).Seconds() }

// Event is emitted synchronously, so callbacks need not synchronize writers.
type Event struct {
	Phase      string `json:"phase"`
	State      string `json:"state"`
	Round      int    `json:"round,omitempty"`
	Provider   string `json:"provider,omitempty"`
	ReturnCode int    `json:"returncode"`
}

// StopReason maps an integer exit code to its wire stop-reason string.
func StopReason(code int) string {
	switch ExitCode(code) {
	case ExitOK:
		return StopReasonOK
	case ExitProviderError:
		return StopReasonProviderError
	case ExitContractError:
		return StopReasonContractError
	case ExitVerifyFailed:
		return StopReasonVerifyFailed
	case ExitMaxRounds:
		return StopReasonMaxRounds
	case ExitNoOrthogonalProvider:
		return StopReasonNoOrthogonalProvider
	case ExitTimeout:
		return StopReasonTimeout
	case ExitInterrupted, ExitTerminated:
		return StopReasonCancelled
	default:
		return StopReasonProviderError
	}
}

// mergeResponse retains all attempts and usage while exposing the last outcome.
// Usage is cumulative, so across provider families (such as a refine builder
// followed by its critic) the identity fields keep describing the primary
// target rather than being stamped with the later provider's session and model.
func mergeResponse(target *Response, next Response) {
	family, model, session := next.Provider, next.Model, next.SessionID
	if target.Provider != "" && next.Provider != "" && target.Provider != next.Provider {
		family, model, session = target.Provider, target.Model, target.SessionID
	}
	attempts := append(target.Attempts, next.Attempts...)
	tokens := target.TokensUsed + next.TokensUsed
	warnings := append(target.Warnings, next.Warnings...)
	fallback := target.FallbackUsed || next.FallbackUsed
	rollbackFailed := target.RollbackFailed || next.RollbackFailed
	orchestrationStopped := target.orchestrationStopped || next.orchestrationStopped
	cost := 0.0
	hasCost := target.CostUSD != nil || next.CostUSD != nil
	if target.CostUSD != nil {
		cost += *target.CostUSD
	}
	if next.CostUSD != nil {
		cost += *next.CostUSD
	}
	*target = next
	target.Provider, target.Model, target.SessionID = family, model, session
	target.Attempts, target.TokensUsed, target.Warnings, target.FallbackUsed = attempts, tokens, warnings, fallback
	target.RollbackFailed = rollbackFailed
	target.orchestrationStopped = orchestrationStopped
	if hasCost {
		target.CostUSD = &cost
	}
	for i := range target.Attempts {
		target.Attempts[i].Attempt = i + 1
	}
}

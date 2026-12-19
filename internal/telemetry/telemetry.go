// Package telemetry emits privacy-by-construction, allowlisted usage events.
// Every string field carries a telemetry tag naming its permitted shape.
package telemetry

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/paths"
)

// SchemaVersion is the envelope schema version.
const SchemaVersion = 1

// MaxEventBytes bounds one serialized event line, including the newline.
const MaxEventBytes = 4096

// Event types.
const (
	EventWorkflowStarted   = "workflow_started"
	EventWorkflowFinished  = "workflow_finished"
	EventRouteDecided      = "route_decided"
	EventAttemptStarted    = "attempt_started"
	EventAttemptFinished   = "attempt_finished"
	EventVerifyFinished    = "verify_finished"
	EventReviewObserved    = "review_observed"
	EventQuotaTransitioned = "quota_transitioned"
	EventHumanOutcome      = "human_outcome"
	EventDecisionEvaluated = "decision_evaluated"
)

// Envelope wraps exactly one payload pointer matching Type.
type Envelope struct {
	SchemaVersion int    `json:"schema_version"`
	Type          string `json:"type" telemetry:"enum"`
	Timestamp     string `json:"timestamp" telemetry:"rfc3339"`
	KeyID         string `json:"key_id" telemetry:"hex"`
	WorkflowID    string `json:"workflow_id,omitempty" telemetry:"slug"`
	AttemptID     string `json:"attempt_id,omitempty" telemetry:"slug"`
	PhaseID       string `json:"phase_id,omitempty" telemetry:"slug"`

	RootWorkflowID   string `json:"root_workflow_id,omitempty" telemetry:"slug"`
	ParentWorkflowID string `json:"parent_workflow_id,omitempty" telemetry:"slug"`

	WorkflowStarted   *WorkflowStartedPayload   `json:"workflow_started,omitempty"`
	WorkflowFinished  *WorkflowFinishedPayload  `json:"workflow_finished,omitempty"`
	RouteDecided      *RouteDecidedPayload      `json:"route_decided,omitempty"`
	AttemptStarted    *AttemptStartedPayload    `json:"attempt_started,omitempty"`
	AttemptFinished   *AttemptFinishedPayload   `json:"attempt_finished,omitempty"`
	VerifyFinished    *VerifyFinishedPayload    `json:"verify_finished,omitempty"`
	ReviewObserved    *ReviewObservedPayload    `json:"review_observed,omitempty"`
	QuotaTransitioned *QuotaTransitionedPayload `json:"quota_transitioned,omitempty"`
	HumanOutcome      *HumanOutcomePayload      `json:"human_outcome,omitempty"`
	DecisionEvaluated *DecisionEvaluatedPayload `json:"decision_evaluated,omitempty"`
}

// DecisionEvaluatedPayload records one decision-model attempt and its applied action.
type DecisionEvaluatedPayload struct {
	Hook       string           `json:"hook" telemetry:"enum"`
	Provider   string           `json:"provider" telemetry:"slug"`
	Model      string           `json:"model,omitempty" telemetry:"slug"`
	Outcome    string           `json:"outcome" telemetry:"enum"`
	DurationMS int64            `json:"duration_ms"`
	Usage      *NormalizedUsage `json:"usage,omitempty"`
	Action     string           `json:"action,omitempty" telemetry:"enum"`
	Count      int              `json:"count,omitempty"`
}

// HumanOutcomePayload records a closed-set label supplied by a human.
type HumanOutcomePayload struct {
	Outcome string `json:"outcome" telemetry:"human_outcome"`
}

// Validate checks the privacy constraints of an envelope.
func Validate(env Envelope) error {
	if (env.Type == EventHumanOutcome) != (env.HumanOutcome != nil) {
		return errors.New("human_outcome payload must match the event type")
	}
	if (env.Type == EventDecisionEvaluated) != (env.DecisionEvaluated != nil) {
		return errors.New("decision_evaluated payload must match the event type")
	}
	if env.HumanOutcome != nil && env.WorkflowID == "" {
		return errors.New("human_outcome requires a workflow_id")
	}
	if p := env.DecisionEvaluated; p != nil {
		switch p.Outcome {
		case "ok", "timeout", "error", "invalid":
		default:
			return errors.New("invalid decision_evaluated outcome")
		}
	}
	if env.HumanOutcome != nil || env.DecisionEvaluated != nil {
		if env.WorkflowStarted != nil || env.WorkflowFinished != nil || env.RouteDecided != nil ||
			env.AttemptStarted != nil || env.AttemptFinished != nil || env.VerifyFinished != nil ||
			env.ReviewObserved != nil || env.QuotaTransitioned != nil {
			return fmt.Errorf("%s must be the only payload", env.Type)
		}
	}
	return validate(reflect.ValueOf(env), "Envelope")
}

// OuterHarness identifies the agent harness invoking the runner.
type OuterHarness struct {
	Name    string `json:"name" telemetry:"slug"`
	Version string `json:"version,omitempty" telemetry:"version"`
	Source  string `json:"source,omitempty" telemetry:"enum"`
}

// RouteCandidate is a provider/model considered by the router.
type RouteCandidate struct {
	Provider             string  `json:"provider" telemetry:"slug"`
	Model                string  `json:"model" telemetry:"slug"`
	Rank                 int     `json:"rank"`
	SelectionProbability float64 `json:"selection_probability,omitempty"`
	Arm                  string  `json:"arm,omitempty" telemetry:"arm"`
}

// RouteExclusion is a provider/model removed from routing.
type RouteExclusion struct {
	Provider string `json:"provider" telemetry:"slug"`
	Model    string `json:"model" telemetry:"slug"`
	Reason   string `json:"reason" telemetry:"enum"`
}

// NormalizedUsage is provider-agnostic token accounting.
type NormalizedUsage struct {
	InputTokens     int      `json:"input_tokens,omitempty"`
	OutputTokens    int      `json:"output_tokens,omitempty"`
	CachedTokens    int      `json:"cached_tokens,omitempty"`
	ReasoningTokens int      `json:"reasoning_tokens,omitempty"`
	TotalTokens     int      `json:"total_tokens,omitempty"`
	CostUSD         *float64 `json:"cost_usd,omitempty"`
	// InputUncached marks events whose InputTokens already exclude cached
	// tokens (new emitter). Absent on historical events, where Codex input
	// was cache-inclusive.
	InputUncached bool `json:"input_uncached,omitempty"`
}

// FindingRef is an anonymized review finding.
type FindingRef struct {
	Fingerprint string `json:"fingerprint" telemetry:"hex"`
	Category    string `json:"category" telemetry:"slug"`
	Severity    string `json:"severity" telemetry:"enum"`
}

// WorkflowStartedPayload describes a workflow start.
type WorkflowStartedPayload struct {
	Subcommand           string        `json:"subcommand" telemetry:"slug"`
	Program              string        `json:"program,omitempty" telemetry:"slug"`
	OuterHarness         *OuterHarness `json:"outer_harness,omitempty"`
	WorkspaceFingerprint string        `json:"workspace_fingerprint,omitempty" telemetry:"hex"`
	ExperimentID         string        `json:"experiment_id,omitempty" telemetry:"slug"`
	Arm                  string        `json:"arm,omitempty" telemetry:"arm"`
	SelectionProbability float64       `json:"selection_probability,omitempty"`

	TaskKeyFP         string `json:"task_key_fp,omitempty" telemetry:"hex"`
	ExperimentVersion int    `json:"experiment_version,omitempty"`
	IneligibleReason  string `json:"ineligible_reason,omitempty" telemetry:"enum"`
	ConfigHash        string `json:"config_hash,omitempty" telemetry:"hex"`
}

// WorkflowFinishedPayload describes a workflow end.
type WorkflowFinishedPayload struct {
	Outcome    string `json:"outcome" telemetry:"enum"`
	ErrorCode  string `json:"error_code,omitempty" telemetry:"enum"`
	DurationMS int64  `json:"duration_ms"`
	Attempts   int    `json:"attempts"`
	Rounds     int    `json:"rounds,omitempty"`

	ExecutionState string `json:"execution_state,omitempty" telemetry:"enum"`
	StopReason     string `json:"stop_reason,omitempty" telemetry:"enum"`
	OK             bool   `json:"ok"`
	ReturnCode     int    `json:"return_code"`
	RollbackFailed bool   `json:"rollback_failed,omitempty"`
	FallbackUsed   bool   `json:"fallback_used,omitempty"`
	Degraded       bool   `json:"degraded,omitempty"`

	VerifyConfigured      bool   `json:"verify_configured,omitempty"`
	RealizedBuilder       string `json:"realized_builder,omitempty" telemetry:"slug"`
	RealizedBuilderModel  string `json:"realized_builder_model,omitempty" telemetry:"slug"`
	RealizedCritic        string `json:"realized_critic,omitempty" telemetry:"slug"`
	RealizedCriticModel   string `json:"realized_critic_model,omitempty" telemetry:"slug"`
	FirstPassVerifyPassed *bool  `json:"first_pass_verify_passed,omitempty"`
	SelfRepairs           int    `json:"self_repairs,omitempty"`
	ConfigHash            string `json:"config_hash,omitempty" telemetry:"hex"`
}

// RouteDecidedPayload describes a routing decision.
type RouteDecidedPayload struct {
	Role       string           `json:"role" telemetry:"slug"`
	Purpose    string           `json:"purpose,omitempty" telemetry:"enum"`
	Candidates []RouteCandidate `json:"candidates,omitempty"`
	Exclusions []RouteExclusion `json:"exclusions,omitempty"`

	ClassifierVersion string `json:"classifier_version,omitempty" telemetry:"version"`
	ConfigHash        string `json:"config_hash,omitempty" telemetry:"hex"`
	PromptBytesBucket string `json:"prompt_bytes_bucket,omitempty" telemetry:"enum"`
	RouterPrefixFP    string `json:"router_prefix_fp,omitempty" telemetry:"hex"`
}

// AttemptStartedPayload describes a provider attempt start.
type AttemptStartedPayload struct {
	Role               string `json:"role,omitempty" telemetry:"slug"`
	Provider           string `json:"provider" telemetry:"slug"`
	Model              string `json:"model" telemetry:"slug"`
	Phase              string `json:"phase,omitempty" telemetry:"enum"`
	Effort             string `json:"effort,omitempty" telemetry:"enum"`
	Tier               string `json:"tier,omitempty" telemetry:"enum"`
	Round              int    `json:"round,omitempty"`
	Attempt            int    `json:"attempt"`
	SessionFingerprint string `json:"session_fingerprint,omitempty" telemetry:"hex"`
}

// AttemptFinishedPayload describes a provider attempt end.
type AttemptFinishedPayload struct {
	Provider   string           `json:"provider" telemetry:"slug"`
	Model      string           `json:"model" telemetry:"slug"`
	OK         bool             `json:"ok"`
	ErrorCode  string           `json:"error_code,omitempty" telemetry:"enum"`
	ReturnCode int              `json:"return_code"`
	DurationMS int64            `json:"duration_ms"`
	Usage      *NormalizedUsage `json:"usage,omitempty"`

	WSChangedFiles      int `json:"ws_changed_files,omitempty"`
	WSLinesAdded        int `json:"ws_lines_added,omitempty"`
	WSLinesRemoved      int `json:"ws_lines_removed,omitempty"`
	WSTestFilesModified int `json:"ws_test_files_modified,omitempty"`

	RolledBack bool `json:"rolled_back,omitempty"`
}

// VerifyFinishedPayload describes a verification command result.
type VerifyFinishedPayload struct {
	Program            string `json:"program,omitempty" telemetry:"slug"`
	CommandFingerprint string `json:"command_fingerprint,omitempty" telemetry:"hex"`
	Passed             bool   `json:"passed"`
	ErrorCode          string `json:"error_code,omitempty" telemetry:"enum"`
	DurationMS         int64  `json:"duration_ms"`
	Phase              string `json:"phase,omitempty" telemetry:"enum"`
	Round              int    `json:"round,omitempty"`
}

// SeverityCounts tallies review findings by severity.
type SeverityCounts struct {
	Critical int `json:"critical,omitempty"`
	High     int `json:"high,omitempty"`
	Medium   int `json:"medium,omitempty"`
	Low      int `json:"low,omitempty"`
	Nit      int `json:"nit,omitempty"`
}

// CategoryCounts tallies review findings by category.
type CategoryCounts struct {
	Correctness  int `json:"correctness,omitempty"`
	Concurrency  int `json:"concurrency,omitempty"`
	Security     int `json:"security,omitempty"`
	ResourceLeak int `json:"resource_leak,omitempty"`
	Style        int `json:"style,omitempty"`
	TestGap      int `json:"test_gap,omitempty"`
	Other        int `json:"other,omitempty"`
}

// ReviewObservedPayload describes review findings.
type ReviewObservedPayload struct {
	Verdict        string          `json:"verdict" telemetry:"enum"`
	Round          int             `json:"round,omitempty"`
	Scope          string          `json:"scope,omitempty" telemetry:"enum"`
	ReviewerIdx    *int            `json:"reviewer_idx,omitempty"`
	ReportRepaired bool            `json:"report_repaired,omitempty"`
	BySeverity     *SeverityCounts `json:"by_severity,omitempty"`
	ByCategory     *CategoryCounts `json:"by_category,omitempty"`
	FindingFPs     []string        `json:"finding_fps,omitempty" telemetry:"hex"`
	Findings       []FindingRef    `json:"findings,omitempty"`
}

// QuotaTransitionedPayload describes a quota state change.
type QuotaTransitionedPayload struct {
	Provider  string `json:"provider" telemetry:"slug"`
	Model     string `json:"model,omitempty" telemetry:"slug"`
	From      string `json:"from" telemetry:"enum"`
	To        string `json:"to" telemetry:"enum"`
	ErrorCode string `json:"error_code,omitempty" telemetry:"enum"`
}

// Emitter appends telemetry events as JSON lines. When Path is empty it
// resolves the target with DefaultPath.
type Emitter struct {
	Path string
	mu   sync.Mutex

	// maxFileBytes overrides the rotation threshold; zero means defaultMaxFileBytes.
	maxFileBytes int64
}

// defaultMaxFileBytes is the size above which the events file is rotated.
const defaultMaxFileBytes int64 = 16 << 20

var defaultEmitter = &Emitter{}

// DefaultPath returns the events file, or "" when emission is disabled.
func DefaultPath() string {
	return defaultPath(testing.Testing())
}

func defaultPath(isTest bool) string {
	if disabled() {
		return ""
	}
	if p := os.Getenv("OMNI_TELEMETRY_PATH"); p != "" {
		return p
	}
	if isTest {
		return ""
	}
	if legacyDir := legacyTelemetryDir(); legacyDir != "" {
		return filepath.Join(legacyDir, "v1", "events.jsonl")
	}
	stateDir, err := paths.StateDir()
	if err != nil || stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, "telemetry", "v1", "events.jsonl")
}

func legacyTelemetryDir() string {
	if paths.FirstEnv("OMNI_HOME", "AGENT_RUNNER_HOME") != "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	dir := filepath.Join(home, ".local", "share", "token-ledger", "telemetry")
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// disabled reports whether telemetry emission is disabled via
// TOKEN_LEDGER_DISABLE=1 or OMNI_TELEMETRY / AGENT_RUNNER_TELEMETRY.
func disabled() bool {
	if os.Getenv("TOKEN_LEDGER_DISABLE") == "1" {
		return true
	}
	switch strings.ToLower(paths.FirstEnv("OMNI_TELEMETRY", "AGENT_RUNNER_TELEMETRY")) {
	case "off", "none", "false", "0":
		return true
	}
	return false
}

func (e *Emitter) target() string {
	if disabled() {
		return ""
	}
	if e.Path != "" {
		return e.Path
	}
	return DefaultPath()
}

// shrink drops bounded slice entries from the envelope; false if nothing is
// left to drop. Payloads are copied before being modified because the caller
// may share them across envelopes.
func shrink(env *Envelope) bool {
	if p := env.RouteDecided; p != nil {
		if n := len(p.Exclusions); n > 0 {
			cp := *p
			cp.Exclusions = p.Exclusions[:n/2]
			env.RouteDecided = &cp
			return true
		}
		if n := len(p.Candidates); n > 0 {
			cp := *p
			cp.Candidates = p.Candidates[:n/2]
			env.RouteDecided = &cp
			return true
		}
	}
	if p := env.ReviewObserved; p != nil {
		if n := len(p.Findings); n > 0 {
			cp := *p
			cp.Findings = p.Findings[:n/2]
			env.ReviewObserved = &cp
			return true
		}
		if n := len(p.FindingFPs); n > 0 {
			cp := *p
			cp.FindingFPs = p.FindingFPs[:n/2]
			env.ReviewObserved = &cp
			return true
		}
	}
	return false
}

// Emit appends env to the telemetry file. It fills SchemaVersion, Timestamp,
// and KeyID when unset, and truncates bounded slices to stay under MaxEventBytes.
func (e *Emitter) Emit(env Envelope) error {
	target := e.target()
	if target == "" {
		return nil
	}
	return e.emit(target, env)
}

func (e *Emitter) emit(target string, env Envelope) error {
	env.SchemaVersion = SchemaVersion
	if env.Timestamp == "" {
		env.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if env.KeyID == "" {
		env.KeyID = KeyID()
	}
	if err := Validate(env); err != nil {
		return fmt.Errorf("telemetry event rejected: %w", err)
	}
	var data []byte
	for {
		var err error
		data, err = json.Marshal(env)
		if err != nil {
			return fmt.Errorf("marshal telemetry event: %w", err)
		}
		if len(data)+1 <= MaxEventBytes {
			break
		}
		if !shrink(&env) {
			return fmt.Errorf("telemetry event exceeds %d bytes", MaxEventBytes)
		}
	}
	data = append(data, '\n')
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return fmt.Errorf("create telemetry directory: %w", err)
	}
	lf, err := os.OpenFile(target+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open telemetry lock: %w", err)
	}
	defer lf.Close()
	for {
		err = syscall.Flock(int(lf.Fd()), syscall.LOCK_EX)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		break
	}
	if err != nil {
		return fmt.Errorf("lock telemetry file: %w", err)
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	limit := e.maxFileBytes
	if limit <= 0 {
		limit = defaultMaxFileBytes
	}
	if fi, statErr := os.Stat(target); statErr == nil && fi.Size() > limit {
		if err := os.Rename(target, target+".1"); err != nil {
			return fmt.Errorf("rotate telemetry file: %w", err)
		}
	}
	f, err := os.OpenFile(target, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open telemetry file: %w", err)
	}
	_, werr := f.Write(data)
	cerr := f.Close()
	if werr != nil {
		return fmt.Errorf("write telemetry event: %w", werr)
	}
	if cerr != nil {
		return fmt.Errorf("close telemetry file: %w", cerr)
	}
	return nil
}

// Emit appends env using the default emitter.
func Emit(env Envelope) error {
	return defaultEmitter.Emit(env)
}

// EmitRequired appends env with the default emitter and requires a destination.
func EmitRequired(env Envelope) error {
	target := defaultEmitter.target()
	if target == "" {
		return errors.New("telemetry is disabled or has no default path")
	}
	return defaultEmitter.emit(target, env)
}

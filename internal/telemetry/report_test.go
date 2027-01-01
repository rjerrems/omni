package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
)

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestValidateDecisionEvaluated(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Envelope)
	}{
		{"valid", nil},
		{"missing payload", func(e *Envelope) { e.DecisionEvaluated = nil }},
		{"wrong type", func(e *Envelope) { e.Type = EventAttemptFinished }},
		{"with human outcome", func(e *Envelope) { e.HumanOutcome = &HumanOutcomePayload{Outcome: "shipped"} }},
		{"human outcome with decision", func(e *Envelope) {
			e.Type = EventHumanOutcome
			e.HumanOutcome = &HumanOutcomePayload{Outcome: "shipped"}
		}},
		{"with another payload", func(e *Envelope) { e.AttemptFinished = &AttemptFinishedPayload{} }},
		{"unknown outcome", func(e *Envelope) { e.DecisionEvaluated.Outcome = "unknown" }},
		{"free-form hook", func(e *Envelope) { e.DecisionEvaluated.Hook = "example prompt text" }},
		{"path as provider", func(e *Envelope) { e.DecisionEvaluated.Provider = "/private/path" }},
		{"path as model", func(e *Envelope) { e.DecisionEvaluated.Model = "/private/path" }},
		{"free-form action", func(e *Envelope) { e.DecisionEvaluated.Action = "example finding title" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := Envelope{Type: EventDecisionEvaluated, WorkflowID: "wf-test", DecisionEvaluated: &DecisionEvaluatedPayload{
				Hook: "classify_semantic", Provider: "vertex", Model: "test-model", Outcome: "ok", Action: "risk_high",
			}}
			if tc.mutate != nil {
				tc.mutate(&e)
			}
			if err := Validate(e); (err == nil) != (tc.mutate == nil) {
				t.Errorf("Validate() = %v", err)
			}
		})
	}
}

func TestGenerateReportDecisions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	emitter := &Emitter{Path: path}
	cost := 0.125
	now := time.Now()
	for _, p := range []DecisionEvaluatedPayload{
		{Hook: "merge_dual_findings", Provider: "codex", Outcome: "ok"},
		{Hook: "check_diff_policy", Provider: "vertex", Model: "model-b", Outcome: "ok", Action: "none"},
		{Hook: "check_diff_policy", Provider: "vertex", Model: "model-a", Outcome: "invalid", DurationMS: 75, Usage: &NormalizedUsage{TotalTokens: 5}},
		{Hook: "check_diff_policy", Provider: "claude", Model: "model-z", Outcome: "ok", Action: "none"},
		{Hook: "check_diff_policy", Provider: "vertex", Model: "model-a", Outcome: "ok", DurationMS: 25, Action: "policy_flagged", Count: 2, Usage: &NormalizedUsage{TotalTokens: 15, CostUSD: &cost}},
		{Hook: "check_diff_policy", Provider: "vertex", Model: "model-a", Outcome: "timeout", DurationMS: 100, Action: "none"},
		{Hook: "check_diff_policy", Provider: "vertex", Model: "model-a", Outcome: "error", DurationMS: 50},
	} {
		if err := emitter.Emit(Envelope{Type: EventDecisionEvaluated, Timestamp: now.Format(time.RFC3339Nano), DecisionEvaluated: &p}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := GenerateReport([]string{path}, time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []DecisionStats{
		{Hook: "check_diff_policy", Provider: "claude", Model: "model-z", Calls: 1, OK: 1},
		{Hook: "check_diff_policy", Provider: "vertex", Model: "model-a", Calls: 4, OK: 1, Timeouts: 1, Errors: 1, Invalid: 1,
			P50MS: 50, P90MS: 100, TotalTokens: 20, CostUSD: cost, Actions: map[string]int{"policy_flagged": 1}},
		{Hook: "check_diff_policy", Provider: "vertex", Model: "model-b", Calls: 1, OK: 1},
		{Hook: "merge_dual_findings", Provider: "codex", Calls: 1, OK: 1},
	}
	if !reflect.DeepEqual(rep.Decisions, want) {
		t.Errorf("decisions = %+v, want %+v", rep.Decisions, want)
	}
	txt := FormatReportText(rep)
	for _, line := range []string{
		"\nDecisions\n",
		"check_diff_policy vertex/model-a calls=4 ok=1 timeouts=1 errors=1 invalid=1 p50=50ms p90=100ms tokens=20 cost=$0.1250  actions: policy_flagged=1",
	} {
		if !strings.Contains(txt, line) {
			t.Errorf("report missing %q in:\n%s", line, txt)
		}
	}
	rep, err = GenerateReport([]string{path}, time.Hour, now.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Decisions) != 0 || strings.Contains(FormatReportText(rep), "\nDecisions\n") || strings.Contains(string(data), `"decisions"`) {
		t.Errorf("empty report includes decisions: %s", data)
	}
}

func TestGenerateReportDecisionValidation(t *testing.T) {
	now := time.Now().UTC()
	ts := now.Format(time.RFC3339Nano)
	historical := fmt.Sprintf(`{"type":"attempt_finished","timestamp":%q,"workflow_id":"wf-hist","attempt_finished":{"provider":"codex","model":"gpt-5","ok":true,"duration_ms":10}}`, ts)

	for _, tc := range []struct {
		name string
		line string
	}{
		{
			name: "path in provider",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"hook":"check_stall","provider":"/private/path","outcome":"ok"}}`, ts),
		},
		{
			name: "path in model",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"hook":"check_stall","provider":"vertex","model":"/tmp/model","outcome":"ok"}}`, ts),
		},
		{
			name: "free-form hook",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"hook":"free form prompt text","provider":"vertex","outcome":"ok"}}`, ts),
		},
		{
			name: "free-form action",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"hook":"check_stall","provider":"vertex","outcome":"ok","action":"some free form text"}}`, ts),
		},
		{
			name: "control characters",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"workflow_id":"wf\u0007bad","decision_evaluated":{"hook":"check_stall","provider":"vertex","outcome":"ok"}}`, ts),
		},
		{
			name: "missing hook",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"provider":"vertex","outcome":"ok"}}`, ts),
		},
		{
			name: "missing provider",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"hook":"check_stall","outcome":"ok"}}`, ts),
		},
		{
			name: "unknown outcome",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"hook":"check_stall","provider":"vertex","outcome":"unknown"}}`, ts),
		},
		{
			name: "negative duration",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"hook":"check_stall","provider":"vertex","outcome":"ok","duration_ms":-1}}`, ts),
		},
		{
			name: "negative count",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"hook":"check_stall","provider":"vertex","outcome":"ok","count":-1}}`, ts),
		},
		{
			name: "negative usage tokens",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"hook":"check_stall","provider":"vertex","outcome":"ok","usage":{"total_tokens":-5}}}`, ts),
		},
		{
			name: "negative usage cost",
			line: fmt.Sprintf(`{"type":"decision_evaluated","timestamp":%q,"decision_evaluated":{"hook":"check_stall","provider":"vertex","outcome":"ok","usage":{"cost_usd":-0.01}}}`, ts),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			content := historical + "\n" + tc.line + "\n"
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			rep, err := GenerateReport([]string{path}, time.Hour, now)
			if err != nil {
				t.Fatal(err)
			}
			if rep.DataQuality.MalformedLines != 1 {
				t.Errorf("MalformedLines = %d, want 1", rep.DataQuality.MalformedLines)
			}
			if rep.DataQuality.TotalEvents != 1 {
				t.Errorf("TotalEvents = %d, want 1", rep.DataQuality.TotalEvents)
			}
			if len(rep.Decisions) != 0 {
				t.Errorf("Decisions = %+v, want empty", rep.Decisions)
			}
		})
	}
}

func TestGenerateReportIgnoresMixedHumanOutcomePayloads(t *testing.T) {
	const events = `{"type":"workflow_started","timestamp":"2026-03-01T11:55:00Z","workflow_id":"wf-test","workflow_started":{"subcommand":"refine"}}
{"type":"human_outcome","timestamp":"2026-03-01T11:58:00Z","workflow_id":"wf-test","human_outcome":{"outcome":"shipped"}}
`
	for _, extra := range []string{
		"workflow_started", "workflow_finished", "route_decided", "attempt_started", "attempt_finished",
		"verify_finished", "review_observed", "quota_transitioned", "decision_evaluated",
	} {
		t.Run(extra, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			mixed := fmt.Sprintf(`{"type":"human_outcome","timestamp":"2026-03-01T11:59:00Z","workflow_id":"wf-test","human_outcome":{"outcome":"reverted"},%q:{}}`, extra)
			if err := os.WriteFile(path, []byte(events+mixed+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			rep, err := GenerateReport([]string{path}, 0, time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC))
			if err != nil {
				t.Fatal(err)
			}
			want := HumanOutcomeSummary{TaggedWorkflows: 1, Shipped: 1}
			if got := rep.HumanOutcomes; got == nil || *got != want {
				t.Errorf("human outcomes = %+v, want %+v", got, want)
			}
		})
	}
}

func TestClaude55ReferencePricing(t *testing.T) {
	cases := []struct {
		model string
		want  float64
	}{
		{"claude-haiku-5-5", 6.0},
		{"claude-sonnet-5-5", 12.0},
		{"claude-opus-5-5", 24.0},
	}
	for _, c := range cases {
		// 1M uncached input + 1M output; reasoning must not be double-billed.
		got, ok := EstimateCostUSD("claude", c.model, 1_000_000, 0, 1_000_000, 1_000_000)
		if !ok || !near(got, c.want, 1e-9) {
			t.Errorf("%s = %v ok=%v want %v", c.model, got, ok, c.want)
		}
	}
	got, _ := EstimateCostUSD("claude", "claude-opus-5-5", 0, 1_000_000, 0, 0)
	if !near(got, 0.20, 1e-9) {
		t.Errorf("opus cached = %v", got)
	}
	if reasoningForEstimate("claude", &NormalizedUsage{ReasoningTokens: 10}) != 0 {
		t.Error("claude reasoning must not be billed separately")
	}
	if reasoningForEstimate("agy", &NormalizedUsage{ReasoningTokens: 10}) != 10 {
		t.Error("agy reasoning must still be billed")
	}
	if PricingVersion != "2027-01-v1" {
		t.Errorf("PricingVersion = %q", PricingVersion)
	}
}

func TestClaude56ReferencePricing(t *testing.T) {
	for _, tc := range []struct {
		model      string
		wantInput  float64
		wantCached float64
		wantOutput float64
	}{
		{"claude-sonnet-5-6", 2.00, 0.10, 10.00},
		{"claude-opus-5-6", 4.00, 0.20, 20.00},
	} {
		t.Run(tc.model, func(t *testing.T) {
			got, ok := EstimateCostUSD("claude", tc.model, 1_000_000, 0, 0, 0)
			if !ok || !near(got, tc.wantInput, 1e-9) {
				t.Errorf("uncached input cost = %v, ok = %v, want %v", got, ok, tc.wantInput)
			}
			got, ok = EstimateCostUSD("claude", tc.model, 0, 1_000_000, 0, 0)
			if !ok || !near(got, tc.wantCached, 1e-9) {
				t.Errorf("cached input cost = %v, ok = %v, want %v", got, ok, tc.wantCached)
			}
			// Claude output already includes reasoning tokens.
			got, ok = EstimateCostUSD("claude", tc.model, 0, 0, 1_000_000, 1_000_000)
			if !ok || !near(got, tc.wantOutput, 1e-9) {
				t.Errorf("output+reasoning cost = %v, ok = %v, want %v", got, ok, tc.wantOutput)
			}
		})
	}
}

func TestStatsHelpers(t *testing.T) {
	if lo, hi := WilsonCI(0, 0); lo != 0 || hi != 0 {
		t.Errorf("wilson empty = %v %v", lo, hi)
	}
	lo, hi := WilsonCI(50, 100)
	if !near(lo, 0.4038, 0.001) || !near(hi, 0.5962, 0.001) {
		t.Errorf("wilson(50,100) = %v %v", lo, hi)
	}
	if lo, hi := WilsonCI(10, 10); hi > 1 || lo < 0 {
		t.Errorf("wilson clamp = %v %v", lo, hi)
	}
	d, l, h := DiffProportionsCI(50, 100, 50, 100)
	if d != 0 || l >= 0 || h <= 0 || !near(l, -h, 1e-9) {
		t.Errorf("diff equal = %v %v %v", d, l, h)
	}
	d, l, h = DiffProportionsCI(20, 100, 60, 100)
	if !near(d, 0.4, 1e-9) || l <= 0 || h <= d || l >= d {
		t.Errorf("diff = %v %v %v", d, l, h)
	}
	if d, l, h := DiffProportionsCI(1, 0, 1, 5); d != 0 || l != 0 || h != 0 {
		t.Error("diff n1=0")
	}
	if SRMPValue([]int{50, 50}) != 1 || SRMPValue(nil) != 1 || SRMPValue([]int{0, 0}) != 1 || SRMPValue([]int{5}) != 1 {
		t.Error("srm trivial cases")
	}
	if p := SRMPValue([]int{100, 50}); p >= 0.001 {
		t.Errorf("srm skew p = %v", p)
	}
	if p := SRMPValue([]int{40, 30, 30}); p <= 0.05 || p >= 1 {
		t.Errorf("srm 3 arms p = %v", p)
	}
	if m := MinDetectableEffect(0.5, 100); !near(m, 0.1981, 0.0005) {
		t.Errorf("mde = %v", m)
	}
	if MinDetectableEffect(0.5, 0) != 1.0 {
		t.Error("mde n=0")
	}
}

func TestGenerateReportWithExperiments(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "experiments")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	spec, ok := experiment.Lookup(experiment.IDPairRoutingAB)
	if !ok || len(spec.Arms) < 2 || spec.Arms[0] != "pair:default" || spec.Arms[1] != "pair:codex_builder" {
		t.Fatalf("unexpected spec %+v", spec)
	}
	cfg := fmt.Sprintf(`{"active":{"id":%q,"version":%d,"target_per_arm":5,"started_at":"2026-01-01T00:00:00Z"}}`, spec.ID, spec.Version)
	if err := os.WriteFile(filepath.Join(base, "experiments.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	st := experiment.Store{Dir: dir}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	n := 0
	add := func(arm, task string, mut func(*experiment.OutcomeRecord)) {
		n++
		rec := experiment.OutcomeRecord{
			Timestamp: now.Add(time.Duration(n-100) * time.Minute).Format(time.RFC3339Nano), WorkflowID: fmt.Sprintf("wf-%d", n),
			TaskKeyFP: task, ExperimentID: spec.ID, Version: spec.Version, Arm: arm, Subcommand: "refine",
			VerifyConfigured: true, Attempts: 2, Rounds: 1, DurationMS: int64(n * 100),
			TreatmentDelivered: true, EstimatedCostUSD: 0.5, EstimatedCostComplete: true, ConfigHash: "abc123",
		}
		mut(&rec)
		if err := st.AppendOutcome(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}
	// Control: t1 fails first then converges on retry (only first counts), t2 preflight, t3 converged.
	add("pair:default", "t1", func(r *experiment.OutcomeRecord) { r.StopReason = "max_rounds"; r.EstimatedCostUSD = 0.5 })
	add("pair:default", "t1", func(r *experiment.OutcomeRecord) { r.OK = true; r.StopReason = "converged"; r.EstimatedCostUSD = 9 })
	add("pair:default", "t2", func(r *experiment.OutcomeRecord) { r.Attempts = 0; r.ErrorCode = "preflight" })
	add("pair:default", "t3", func(r *experiment.OutcomeRecord) { r.OK = true; r.StopReason = "converged"; r.EstimatedCostUSD = 1.0 })
	add("pair:codex_builder", "u1", func(r *experiment.OutcomeRecord) {
		r.OK = true
		r.StopReason = "converged"
		r.RealizedBuilder = "codex"
	})
	add("pair:codex_builder", "u2", func(r *experiment.OutcomeRecord) { r.StopReason = "max_rounds"; r.RealizedBuilder = "codex" })

	logPath := filepath.Join(base, "events.jsonl")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Missing telemetry paths keep GenerateReport semantics.
	if _, err := GenerateReportWithExperiments([]string{filepath.Join(base, "nope")}, dir, 0, now); err == nil {
		t.Error("expected error for missing telemetry file")
	}
	rep, err := GenerateReportWithExperiments([]string{logPath}, dir, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.ExperimentSummaries) != 1 {
		t.Fatalf("summaries = %d", len(rep.ExperimentSummaries))
	}
	s := rep.ExperimentSummaries[0]
	if len(s.Arms) != 2 || s.Arms[0].Arm != "pair:default" || s.Arms[1].Arm != "pair:codex_builder" {
		t.Fatalf("arm order: %+v", s.Arms)
	}
	c, tr := s.Arms[0], s.Arms[1]
	if c.UniqueTasks != 3 || c.TotalEnrolled != 4 || c.PreflightFailed != 1 || c.Completed != 2 || c.VerifiedConverged != 1 {
		t.Errorf("control = %+v", c)
	}
	if tr.UniqueTasks != 2 || tr.VerifiedConverged != 1 || !near(tr.ConvergenceRate, 0.5, 1e-9) {
		t.Errorf("treatment = %+v", tr)
	}
	if !near(c.CohortCostPerVerifiedConvergedUSD, 2.0, 1e-9) {
		t.Errorf("cohort cost = %v", c.CohortCostPerVerifiedConvergedUSD)
	}
	if !near(c.EstimatedCostCoverage, 1, 1e-9) || !near(tr.EstimatedCostCoverage, 1, 1e-9) {
		t.Errorf("coverage = %v %v", c.EstimatedCostCoverage, tr.EstimatedCostCoverage)
	}
	if !near(s.ConvergenceDelta, 0.5-1.0/3, 1e-9) {
		t.Errorf("delta = %v", s.ConvergenceDelta)
	}
	if s.TargetPerArm != 5 || !s.BelowTarget {
		t.Errorf("target = %d below=%v", s.TargetPerArm, s.BelowTarget)
	}
	if !near(s.SRMPValue, SRMPValue([]int{3, 2}), 1e-12) || s.SRMWarning || s.SRMStop || s.ConfigHashDrift {
		t.Errorf("srm = %+v", s)
	}
	if len(tr.ProviderStrata) != 1 || tr.ProviderStrata[0].Key != "codex" {
		t.Errorf("strata = %+v", tr.ProviderStrata)
	}
	text := FormatReportText(rep)
	for _, want := range []string{"Experiment Summaries", "BELOW TARGET SAMPLE", "SRM p=", "pair:default", "pair:codex_builder", "cohort $/converged"} {
		if !strings.Contains(text, want) {
			t.Errorf("report text missing %q:\n%s", want, text)
		}
	}
	// since filter excludes everything older than 1 minute before the newest record.
	rep2, err := GenerateReportWithExperiments([]string{logPath}, dir, time.Second, now.Add(24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep2.ExperimentSummaries) != 0 {
		t.Errorf("since filter kept %d summaries", len(rep2.ExperimentSummaries))
	}
}

func TestGenerateReportWithExperimentsHumanOutcomes(t *testing.T) {
	base := t.TempDir()
	store := experiment.Store{Dir: filepath.Join(base, "experiments")}
	path := filepath.Join(base, "events.jsonl")
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	old, recent := now.Add(-48*time.Hour), now.Add(-2*time.Hour)
	spec, _ := experiment.Lookup(experiment.IDPairRoutingAB)
	for _, rec := range []struct {
		id, key string
		arm     int
		at      time.Time
	}{
		{"kept", "a", 0, recent},
		{"retry", "a", 0, recent.Add(time.Minute)},
		{"ledger-only", "b", 0, recent},
		{"old", "c", 1, old},
		{"invalid-only", "d", 1, recent},
	} {
		if err := store.AppendOutcome(context.Background(), experiment.OutcomeRecord{
			Timestamp: rec.at.Format(time.RFC3339Nano), WorkflowID: rec.id, TaskKeyFP: rec.key,
			ExperimentID: spec.ID, Version: spec.Version, Arm: spec.Arms[rec.arm], Subcommand: "refine", OK: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	finished := func(id string, at time.Time) string {
		return fmt.Sprintf(`{"type":"workflow_finished","timestamp":%q,"workflow_id":%q,"workflow_finished":{"ok":true}}`, at.Format(time.RFC3339Nano), id)
	}
	tag := func(id string, age time.Duration, outcome string) string {
		return fmt.Sprintf(`{"type":"human_outcome","timestamp":%q,"workflow_id":%q,"human_outcome":{"outcome":%q}}`, now.Add(-age).Format(time.RFC3339Nano), id, outcome)
	}
	for _, file := range []struct {
		name  string
		lines []string
	}{
		{path + ".1", []string{
			finished("old", old), finished("kept", recent),
			tag("kept", time.Hour, "shipped"),
			tag("kept", time.Hour, "checked_clean"),
			tag("kept", 20*time.Minute, "critic_ok"),
		}},
		{path, []string{
			tag("kept", time.Hour, "reverted"), // Equal timestamp, later stream position.
			tag("kept", 30*time.Minute, "silent_bug"),
			tag("kept", 25*time.Minute, "critic_noise"), // Older timestamp, later stream position.
			tag("kept", time.Minute, "invalid"),
			tag("ledger-only", time.Minute, "shipped"),
			tag("ledger-only", time.Minute, "critic_noise"),
			tag("retry", time.Minute, "checked_clean"),
			tag("old", time.Minute, "checked_clean"),
			tag("orphan", time.Minute, "silent_bug"),
			tag("invalid-only", time.Minute, "invalid"),
		}},
	} {
		if err := os.WriteFile(file.name, []byte(strings.Join(file.lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	control := HumanOutcomeSummary{TaggedTasks: 2, Shipped: 1, Reverted: 1, CheckedClean: 1, CriticOK: 1, CriticNoise: 1}
	for _, tc := range []struct {
		name      string
		since     time.Duration
		workflows int
		overall   *HumanOutcomeSummary
		arms      []*HumanOutcomeSummary
		text      []string
	}{
		{"all time", 0, 2,
			&HumanOutcomeSummary{TaggedWorkflows: 2, Reverted: 1, CheckedClean: 1, SilentBug: 1, CriticOK: 1},
			[]*HumanOutcomeSummary{&control, {TaggedTasks: 1, CheckedClean: 1}},
			[]string{"tagged_workflows=2", "tagged_tasks=2/2", "tagged_tasks=1/2"}},
		{"old workflow excluded", 24 * time.Hour, 1,
			&HumanOutcomeSummary{TaggedWorkflows: 1, Reverted: 1, SilentBug: 1, CriticOK: 1},
			[]*HumanOutcomeSummary{&control, nil},
			[]string{"tagged_workflows=1", "tagged_tasks=2/2", "tagged_tasks=0/1"}},
		{"only delayed tags in window", 10 * time.Minute, 0, nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep, err := GenerateReportWithExperiments([]string{path}, store.Dir, tc.since, now)
			if err != nil {
				t.Fatal(err)
			}
			var workflows int
			for _, sub := range rep.Subcommands {
				workflows += sub.Total
			}
			if rep.DataQuality.UnfinishedWorkflows != 0 || workflows != tc.workflows {
				t.Errorf("workflows = %d, unfinished = %d, want %d and 0", workflows, rep.DataQuality.UnfinishedWorkflows, tc.workflows)
			}
			wantJSONFields := 0
			assertSummary := func(label string, got, want *HumanOutcomeSummary) {
				t.Helper()
				if want != nil {
					wantJSONFields++
				}
				if (got == nil) != (want == nil) || (got != nil && *got != *want) {
					t.Errorf("%s outcomes = %+v, want %+v", label, got, want)
				}
			}
			assertSummary("report", rep.HumanOutcomes, tc.overall)
			if tc.arms == nil {
				if len(rep.ExperimentSummaries) != 0 {
					t.Fatalf("unexpected experiment summaries: %+v", rep.ExperimentSummaries)
				}
			} else {
				if len(rep.ExperimentSummaries) != 1 || len(rep.ExperimentSummaries[0].Arms) != len(tc.arms) {
					t.Fatalf("unexpected experiment summaries: %+v", rep.ExperimentSummaries)
				}
				for i, arm := range rep.ExperimentSummaries[0].Arms {
					assertSummary(arm.Arm, arm.HumanOutcomes, tc.arms[i])
				}
			}
			data, err := json.Marshal(rep)
			if err != nil {
				t.Fatal(err)
			}
			if fields := strings.Count(string(data), `"human_outcomes":`); fields != wantJSONFields {
				t.Errorf("JSON has %d human outcome fields, want %d: %s", fields, wantJSONFields, data)
			}
			formatted := FormatReportText(rep)
			if tc.text == nil && strings.Contains(strings.ToLower(formatted), "human outcomes") {
				t.Errorf("empty report has human outcomes text: %s", formatted)
			}
			for _, want := range tc.text {
				if !strings.Contains(formatted, want) {
					t.Errorf("report text missing %q:\n%s", want, formatted)
				}
			}
		})
	}
}

func TestGenerateReportWithExperimentsUsesWorkflowStart(t *testing.T) {
	base := t.TempDir()
	store := experiment.Store{Dir: filepath.Join(base, "experiments")}
	path := filepath.Join(base, "events.jsonl")
	var events strings.Builder
	encoder := json.NewEncoder(&events)
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	finished := now.Add(-2 * time.Minute).Format(time.RFC3339Nano)
	spec, _ := experiment.Lookup(experiment.IDPairRoutingAB)
	for _, wf := range []struct {
		id  string
		age time.Duration
	}{
		{"wf-old", 12 * time.Minute},
		{"wf-recent", 5 * time.Minute},
	} {
		for _, env := range []Envelope{
			{Type: EventWorkflowStarted, Timestamp: now.Add(-wf.age).Format(time.RFC3339Nano), WorkflowStarted: &WorkflowStartedPayload{Subcommand: "refine"}},
			{Type: EventWorkflowFinished, Timestamp: finished, WorkflowFinished: &WorkflowFinishedPayload{OK: true}},
			{Type: EventHumanOutcome, Timestamp: now.Format(time.RFC3339Nano), HumanOutcome: &HumanOutcomePayload{Outcome: "shipped"}},
		} {
			env.WorkflowID = wf.id
			if err := encoder.Encode(env); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.AppendOutcome(context.Background(), experiment.OutcomeRecord{
			Timestamp: finished, WorkflowID: wf.id, ExperimentID: spec.ID, Version: spec.Version,
			Arm: spec.Arms[0], Subcommand: "refine", OK: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path, []byte(events.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		since time.Duration
		want  int
	}{
		{"all time", 0, 2},
		{"last ten minutes", 10 * time.Minute, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rep, err := GenerateReportWithExperiments([]string{path}, store.Dir, tc.since, now)
			if err != nil {
				t.Fatal(err)
			}
			wantReport := HumanOutcomeSummary{TaggedWorkflows: tc.want, Shipped: tc.want}
			if got := rep.HumanOutcomes; got == nil || *got != wantReport {
				t.Errorf("report human outcomes = %+v, want %+v", got, wantReport)
			}
			if len(rep.ExperimentSummaries) != 1 || len(rep.ExperimentSummaries[0].Arms) == 0 {
				t.Fatalf("unexpected experiment summaries: %+v", rep.ExperimentSummaries)
			}
			wantArm := HumanOutcomeSummary{TaggedTasks: tc.want, Shipped: tc.want}
			arm := rep.ExperimentSummaries[0].Arms[0]
			if got := arm.HumanOutcomes; arm.Arm != spec.Arms[0] || arm.Completed != tc.want || got == nil || *got != wantArm {
				t.Errorf("arm %s completed = %d, human outcomes = %+v, want arm %s with %d completed and %+v", arm.Arm, arm.Completed, got, spec.Arms[0], tc.want, wantArm)
			}
		})
	}
}

func TestSummarizeExperimentRetryHumanOutcomes(t *testing.T) {
	base := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	spec, ok := experiment.Lookup("pair-routing-ab")
	if !ok {
		t.Fatal("missing pair-routing-ab spec")
	}
	records := []experiment.OutcomeRecord{
		{
			Timestamp: base.Format(time.RFC3339Nano), WorkflowID: "wf-init", TaskKeyFP: "task-1",
			ExperimentID: spec.ID, Version: spec.Version, Arm: spec.Arms[0], Subcommand: "refine", OK: false,
		},
		{
			Timestamp: base.Add(time.Minute).Format(time.RFC3339Nano), WorkflowID: "wf-retry", TaskKeyFP: "task-1",
			ExperimentID: spec.ID, Version: spec.Version, Arm: spec.Arms[0], Subcommand: "refine", OK: true,
		},
	}
	state := experiment.State{UniqueTasksByArm: map[string]int{spec.Arms[0]: 1}}
	lifetime := map[string]int{spec.Arms[0]: 1}

	for _, tc := range []struct {
		name string
		tags humanOutcomeIndex
		want HumanOutcomeSummary
	}{
		{
			name: "tag only on retry contributes to arm",
			tags: humanOutcomeIndex{
				"wf-retry": {"disposition": {outcome: "shipped", ts: base.Add(2 * time.Minute)}},
			},
			want: HumanOutcomeSummary{TaggedTasks: 1, Shipped: 1},
		},
		{
			name: "newer retry tag overwrites older initial tag in same dimension",
			tags: humanOutcomeIndex{
				"wf-init":  {"disposition": {outcome: "reverted", ts: base.Add(2 * time.Minute)}},
				"wf-retry": {"disposition": {outcome: "shipped", ts: base.Add(3 * time.Minute)}},
			},
			want: HumanOutcomeSummary{TaggedTasks: 1, Shipped: 1},
		},
		{
			name: "older retry tag does not overwrite newer initial tag",
			tags: humanOutcomeIndex{
				"wf-init":  {"disposition": {outcome: "shipped", ts: base.Add(5 * time.Minute)}},
				"wf-retry": {"disposition": {outcome: "reverted", ts: base.Add(3 * time.Minute)}},
			},
			want: HumanOutcomeSummary{TaggedTasks: 1, Shipped: 1},
		},
		{
			name: "equal timestamp breaks tie by stream order (retry wins)",
			tags: humanOutcomeIndex{
				"wf-init":  {"correctness": {outcome: "silent_bug", ts: base.Add(4 * time.Minute)}},
				"wf-retry": {"correctness": {outcome: "checked_clean", ts: base.Add(4 * time.Minute)}},
			},
			want: HumanOutcomeSummary{TaggedTasks: 1, CheckedClean: 1},
		},
		{
			name: "distinct dimensions across initial and retry merge without double counting",
			tags: humanOutcomeIndex{
				"wf-init":  {"critic_quality": {outcome: "critic_ok", ts: base.Add(2 * time.Minute)}},
				"wf-retry": {"disposition": {outcome: "shipped", ts: base.Add(3 * time.Minute)}},
			},
			want: HumanOutcomeSummary{TaggedTasks: 1, Shipped: 1, CriticOK: 1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sum := summarizeExperiment(spec.ID, spec.Version, 0, records, state, lifetime, tc.tags)
			if len(sum.Arms) == 0 || sum.Arms[0].HumanOutcomes == nil {
				t.Fatalf("missing arm human outcomes: %+v", sum.Arms)
			}
			if got := *sum.Arms[0].HumanOutcomes; got != tc.want {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestGenerateReportWithExperimentsRetryStreamOrder(t *testing.T) {
	base := t.TempDir()
	store := experiment.Store{Dir: filepath.Join(base, "experiments")}
	path := filepath.Join(base, "events.jsonl")
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	spec, ok := experiment.Lookup(experiment.IDPairRoutingAB)
	if !ok {
		t.Fatal("missing pair-routing-ab spec")
	}
	for _, rec := range []struct {
		id, key string
		at      time.Time
	}{
		{"wf-init", "task-1", now.Add(-2 * time.Hour)},
		{"wf-retry", "task-1", now.Add(-time.Hour)},
	} {
		if err := store.AppendOutcome(context.Background(), experiment.OutcomeRecord{
			Timestamp: rec.at.Format(time.RFC3339Nano), WorkflowID: rec.id, TaskKeyFP: rec.key,
			ExperimentID: spec.ID, Version: spec.Version, Arm: spec.Arms[0], Subcommand: "refine", OK: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	tag := func(id string, at time.Time, outcome string) string {
		return fmt.Sprintf(`{"type":"human_outcome","timestamp":%q,"workflow_id":%q,"human_outcome":{"outcome":%q}}`, at.Format(time.RFC3339Nano), id, outcome)
	}
	sameTS := now.Add(-30 * time.Minute)
	if err := os.WriteFile(path+".1", []byte(tag("wf-retry", sameTS, "reverted")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(tag("wf-init", sameTS, "shipped")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := GenerateReportWithExperiments([]string{path}, store.Dir, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.ExperimentSummaries) != 1 || len(rep.ExperimentSummaries[0].Arms) == 0 {
		t.Fatalf("unexpected experiment summaries: %+v", rep.ExperimentSummaries)
	}
	got := rep.ExperimentSummaries[0].Arms[0].HumanOutcomes
	want := HumanOutcomeSummary{TaggedTasks: 1, Shipped: 1}
	if got == nil || *got != want {
		t.Fatalf("arm human outcomes = %+v, want %+v", got, want)
	}
}

func TestSummarizeExperimentSRMAssignments(t *testing.T) {
	spec, _ := experiment.Lookup(experiment.IDPairRoutingAB)
	var records []experiment.OutcomeRecord
	lifetime := map[string]int{spec.Arms[0]: 50, spec.Arms[1]: 5}
	for _, arm := range spec.Arms {
		for i := 0; i < lifetime[arm]; i++ {
			records = append(records, experiment.OutcomeRecord{Arm: arm, WorkflowID: fmt.Sprintf("%s-%d", arm, i), OK: true})
		}
	}
	for _, tc := range []struct {
		name           string
		assigned       map[string]int
		wantCounts     []int
		wantUnfinished int
	}{
		{"balanced assignments with treatment attrition", map[string]int{spec.Arms[0]: 50, spec.Arms[1]: 50}, []int{50, 50}, 45},
		{"assignment imbalance", map[string]int{spec.Arms[0]: 50, spec.Arms[1]: 10}, []int{50, 10}, 5},
		{"one arm has no assignments", map[string]int{spec.Arms[0]: 50}, []int{50, 0}, 0},
		{"no assignment state", nil, []int{50, 5}, 0},
		{"zero recorded assignments", map[string]int{spec.Arms[0]: 0, spec.Arms[1]: 0}, []int{50, 5}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := experiment.State{UniqueTasksByArm: tc.assigned}
			summary := summarizeExperiment(spec.ID, spec.Version, 0, records, state, lifetime, nil)
			want := SRMPValue(tc.wantCounts)
			if !near(summary.SRMPValue, want, 1e-15) || summary.SRMWarning != (want < 0.01) || summary.SRMStop != (want < 0.001) {
				t.Errorf("SRM p=%g warning=%v stop=%v, want p=%g for counts %v", summary.SRMPValue, summary.SRMWarning, summary.SRMStop, want, tc.wantCounts)
			}
			if arm := summary.Arms[1]; arm.Completed != 5 || arm.Unfinished != tc.wantUnfinished {
				t.Errorf("treatment completed=%d unfinished=%d, want 5 and %d", arm.Completed, arm.Unfinished, tc.wantUnfinished)
			}
		})
	}
}

func TestGenerateReportWithExperimentsMalformedConfig(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "experiments")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "experiments.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(base, "events.jsonl")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := GenerateReportWithExperiments([]string{logPath}, dir, 0, time.Now()); err == nil {
		t.Error("expected malformed experiments.json to surface as an error")
	}
}

func TestGenerateReportWithExperimentsWindowNotUnfinished(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "experiments")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	spec, _ := experiment.Lookup(experiment.IDPairRoutingAB)
	st := experiment.Store{Dir: dir}
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	// Persist enrollment state: a, b, c complete; d is enrolled but never finishes.
	active := experiment.ActiveExperiment{ID: spec.ID, Version: spec.Version, StartedAt: now.Add(-48 * time.Hour)}
	for _, task := range []string{"a", "b", "c", "d"} {
		ok, arm, _, reason, _, err := st.TryEnroll(context.Background(), active, task, spec.Arms[0], now.Add(-12*time.Hour))
		if err != nil || !ok || arm != spec.Arms[0] {
			t.Fatalf("enroll %s: ok=%v arm=%q reason=%q err=%v", task, ok, arm, reason, err)
		}
	}
	state, err := st.ReadState(spec.ID, spec.Version)
	if err != nil {
		t.Fatal(err)
	}
	if got := state.UniqueTasksByArm[spec.Arms[0]]; got != 4 {
		t.Fatalf("persisted unique tasks = %d, want 4", got)
	}
	for i, task := range []string{"a", "b", "c"} {
		rec := experiment.OutcomeRecord{
			Timestamp: now.Add(time.Duration(i-10) * time.Hour).Format(time.RFC3339Nano), WorkflowID: "wf-" + task,
			TaskKeyFP: task, ExperimentID: spec.ID, Version: spec.Version, Arm: spec.Arms[0], Subcommand: "refine",
			OK: true, StopReason: "converged", VerifyConfigured: true, Attempts: 1,
		}
		if err := st.AppendOutcome(context.Background(), rec); err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(base, "events.jsonl")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// Window keeps only task "c"; earlier completions (a, b) must not count as
	// unfinished, while enrolled-but-never-finished task "d" must.
	rep, err := GenerateReportWithExperiments([]string{logPath}, dir, 90*time.Minute, now.Add(-7*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.ExperimentSummaries) != 1 {
		t.Fatalf("summaries = %d", len(rep.ExperimentSummaries))
	}
	arms := rep.ExperimentSummaries[0].Arms
	if len(arms) < 1 || arms[0].Arm != spec.Arms[0] {
		t.Fatalf("arms = %+v", arms)
	}
	if arms[0].UniqueTasks != 1 {
		t.Errorf("windowed unique tasks = %d, want 1", arms[0].UniqueTasks)
	}
	if arms[0].Unfinished != 1 {
		t.Errorf("control unfinished = %d, want 1 (only the never-finished task)", arms[0].Unfinished)
	}
	for _, a := range arms[1:] {
		if a.Unfinished != 0 {
			t.Errorf("arm %s unfinished = %d, want 0", a.Arm, a.Unfinished)
		}
	}
}

func TestEmitterRotatesBySize(t *testing.T) {
	t.Setenv("OMNI_TELEMETRY_KEY_PATH", filepath.Join(t.TempDir(), "k"))
	path := filepath.Join(t.TempDir(), "events.jsonl")
	e := &Emitter{Path: path, maxFileBytes: 600}
	for i := 0; i < 20; i++ {
		env := Envelope{Type: EventWorkflowStarted, WorkflowID: "wf-a", WorkflowStarted: &WorkflowStartedPayload{Subcommand: "run"}}
		if err := e.Emit(env); err != nil {
			t.Fatal(err)
		}
	}
	rot, err := os.Stat(path + ".1")
	if err != nil {
		t.Fatalf("rotated file missing: %v", err)
	}
	cur, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if cur.Mode().Perm() != 0o600 {
		t.Errorf("perm = %v", cur.Mode().Perm())
	}
	if cur.Size() == 0 || rot.Size() == 0 {
		t.Errorf("sizes cur=%d rot=%d", cur.Size(), rot.Size())
	}
	rep, err := GenerateReport([]string{path}, 0, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if rep.DataQuality.MalformedLines != 0 || rep.DataQuality.TotalEvents == 0 {
		t.Errorf("dq = %+v", rep.DataQuality)
	}
}

func TestGenerateReportRoleAcrossFileOrder(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-time.Hour).Format(time.RFC3339Nano)
	start := `{"type":"attempt_started","timestamp":"` + ts + `","workflow_id":"wf-1","attempt_id":"at-1","attempt_started":{"role":"builder","provider":"claude","model":"m1","attempt":1}}` + "\n"
	fin := `{"type":"attempt_finished","timestamp":"` + ts + `","workflow_id":"wf-1","attempt_id":"at-1","attempt_finished":{"provider":"claude","model":"m1","ok":true,"duration_ms":10}}` + "\n"
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.jsonl"), filepath.Join(dir, "b.jsonl")
	for _, order := range [][2]string{{start, fin}, {fin, start}} {
		if err := os.WriteFile(a, []byte(order[0]), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(b, []byte(order[1]), 0o600); err != nil {
			t.Fatal(err)
		}
		rep, err := GenerateReport([]string{a, b}, 0, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(rep.Providers) != 1 || rep.Providers[0].Role != "builder" {
			t.Errorf("providers = %+v", rep.Providers)
		}
	}
}

func TestGenerateReport(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	ts := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339Nano) }
	lines := []string{
		`{"type":"workflow_started","timestamp":"` + ts(time.Hour) + `","workflow_id":"wf-1","workflow_started":{"subcommand":"refine"}}`,
		`{"type":"route_decided","timestamp":"` + ts(time.Hour) + `","workflow_id":"wf-1","route_decided":{"role":"builder","purpose":"preflight","exclusions":[{"provider":"agy","model":"m","reason":"cooldown"}]}}`,
		`{"type":"attempt_started","timestamp":"` + ts(time.Hour) + `","workflow_id":"wf-1","attempt_id":"at-1","attempt_started":{"role":"builder","provider":"claude","model":"m1","attempt":1}}`,
		`{"type":"attempt_finished","timestamp":"` + ts(time.Hour) + `","workflow_id":"wf-1","attempt_id":"at-1","attempt_finished":{"provider":"claude","model":"m1","ok":true,"duration_ms":100,"usage":{"input_tokens":5,"cost_usd":0.5}}}`,
		`{"type":"verify_finished","timestamp":"` + ts(time.Hour) + `","workflow_id":"wf-1","verify_finished":{"passed":true}}`,
		`{"type":"review_observed","timestamp":"` + ts(time.Hour) + `","workflow_id":"wf-1","review_observed":{"verdict":"approve","scope":"critic"}}`,
		`{"type":"workflow_finished","timestamp":"` + ts(time.Hour) + `","workflow_id":"wf-1","workflow_finished":{"outcome":"ok","ok":true}}`,
		``,
		`not json`,
		`{"type":"workflow_started","timestamp":"` + ts(72*time.Hour) + `","workflow_id":"wf-old","workflow_started":{"subcommand":"run"}}`,
		`{"type":"workflow_started","timestamp":"` + ts(time.Minute) + `","workflow_id":"wf-2","workflow_started":{"subcommand":"run"}}`,
	}
	path := filepath.Join(t.TempDir(), "events.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := GenerateReport([]string{path}, 24*time.Hour, now)
	if err != nil {
		t.Fatal(err)
	}
	dq := rep.DataQuality
	if dq.MalformedLines != 1 || dq.TotalEvents != 8 || dq.UnfinishedWorkflows != 1 || dq.RoutePreflightCount != 1 {
		t.Errorf("dq = %+v", dq)
	}
	if rep.Refine.Total != 1 || rep.Refine.Converged != 1 || rep.Refine.VerifyPassed != 1 || rep.Refine.CriticObservations != 1 {
		t.Errorf("refine = %+v", rep.Refine)
	}
	if len(rep.Providers) != 1 || rep.Providers[0].Role != "builder" || rep.Providers[0].CostUSD != 0.5 || rep.Providers[0].P50MS != 100 {
		t.Errorf("providers = %+v", rep.Providers)
	}
	if len(rep.Exclusions) != 1 || rep.Exclusions[0].Count != 1 {
		t.Errorf("exclusions = %+v", rep.Exclusions)
	}
	for _, s := range rep.Subcommands {
		if s.Subcommand == "refine" && s.StopReasons["ok"] != 1 {
			t.Errorf("refine stop reasons = %+v", s.StopReasons)
		}
	}
	all, _ := GenerateReport([]string{path}, 0, now)
	if all.DataQuality.UnfinishedWorkflows != 2 {
		t.Errorf("unfiltered unfinished = %d", all.DataQuality.UnfinishedWorkflows)
	}
	if !strings.Contains(FormatReportText(rep), "refine") {
		t.Error("text report missing refine")
	}
	if _, err := GenerateReport([]string{path + ".missing"}, 0, now); err == nil {
		t.Error("want error for missing file")
	}
}

func TestEstimateCostUSDCodexModels(t *testing.T) {
	for _, tc := range []struct {
		model                 string
		uncached, cached, out float64
	}{
		{model: "gpt-6.2-astra", uncached: 8.00, cached: 0.40, out: 40.00},
		{model: "gpt-6.2-sol", uncached: 2.00, cached: 0.10, out: 10.00},
		{model: "gpt-6.1-terra", uncached: 1.00, cached: 0.05, out: 5.00},
		{model: "gpt-6-luna", uncached: 0.10, cached: 0.01, out: 0.50},
		{model: "gpt-6-astra", uncached: 1.25, cached: 0.125, out: 10.00},
		{model: "gpt-6.1-sol", uncached: 2.50, cached: 0.25, out: 15.00},
	} {
		t.Run(tc.model, func(t *testing.T) {
			got, ok := EstimateCostUSD("codex", tc.model, 1_000_000, 1_000_000, 1_000_000, 500_000)
			want := tc.uncached + tc.cached + tc.out
			if !ok || got < want-1e-9 || got > want+1e-9 {
				t.Errorf("EstimateCostUSD(codex, %s) = %v, %v; want %v, true", tc.model, got, ok, want)
			}
		})
	}
}

func TestEstimatedCostAndFormat(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-time.Hour).Format(time.RFC3339Nano)
	fin := func(id, prov, model, usage string) string {
		return `{"type":"attempt_finished","timestamp":"` + ts + `","workflow_id":"wf","attempt_id":"` + id + `","attempt_finished":{"provider":"` + prov + `","model":"` + model + `","ok":true,"usage":` + usage + `}}`
	}
	lines := []string{
		fin("a", "codex", "gpt-6-astra", `{"input_tokens":1000000,"cached_tokens":400000,"output_tokens":100000}`),
		fin("b", "agy", "gemini-4-hydrogen-low", `{"input_tokens":1000000,"cached_tokens":500000,"output_tokens":1000000}`),
		fin("c", "claude", "m1", `{"input_tokens":5,"cost_usd":0.5}`),
		fin("d", "codex", "unknown", `{"input_tokens":5}`),
	}
	path := filepath.Join(t.TempDir(), "e.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep, err := GenerateReport([]string{path}, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]ProviderStats{}
	for _, p := range rep.Providers {
		by[p.Model] = p
	}
	near := func(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }
	if c := by["gpt-6-astra"]; !near(c.EstimatedCostUSD, 0.6*1.25+0.4*0.125+0.1*10) || c.CostSource != "estimated" || c.CostUSD != 0 {
		t.Errorf("codex = %+v", c)
	}
	if a := by["gemini-4-hydrogen-low"]; !near(a.EstimatedCostUSD, 0.10+0.5*0.01+0.40) || a.CostSource != "estimated" {
		t.Errorf("agy = %+v", a)
	}
	if c := by["m1"]; c.CostSource != "reported" || c.EstimatedCostUSD != 0 {
		t.Errorf("claude = %+v", c)
	}
	if u := by["unknown"]; u.CostSource != "none" {
		t.Errorf("unknown = %+v", u)
	}
	if !near(rep.TotalReportedCostUSD, 0.5) || rep.TotalEstimatedCostUSD <= 0 {
		t.Errorf("totals = %v %v", rep.TotalReportedCostUSD, rep.TotalEstimatedCostUSD)
	}
	txt := FormatReportText(rep)
	if !strings.Contains(txt, "cost=$0.5000 est=$0.0000") || !strings.Contains(txt, "est=$1.") || !strings.Contains(txt, "total estimated equivalent") {
		t.Errorf("text = %s", txt)
	}
}

func TestEstimateCostUSD(t *testing.T) {
	if _, ok := EstimateCostUSD("codex", "nope", 1, 1, 1, 1); ok {
		t.Error("unknown model should not estimate")
	}
	// Codex: output includes reasoning, so reasoning adds no charge.
	c, ok := EstimateCostUSD("codex", "gpt-6-luna", 1000000, 0, 1000000, 500000)
	if !ok || c < 0.599 || c > 0.601 {
		t.Errorf("codex cost = %v ok=%v", c, ok)
	}
	// AGY: reasoning billed separately at the output rate.
	a, ok := EstimateCostUSD("agy", "gemini-4-hydrogen-low", 0, 0, 1000000, 1000000)
	if !ok || a < 0.799 || a > 0.801 {
		t.Errorf("agy cost = %v ok=%v", a, ok)
	}
	neonCost, ok := EstimateCostUSD("agy", "gemini-4-neon-high", 1000000, 0, 1000000, 0)
	if !ok || neonCost < 13.999 || neonCost > 14.001 {
		t.Errorf("agy neon cost = %v ok=%v", neonCost, ok)
	}
	carbonCost, ok := EstimateCostUSD("agy", "gemini-4-carbon-high", 1000000, 0, 1000000, 0)
	if !ok || carbonCost < 13.999 || carbonCost > 14.001 {
		t.Errorf("agy carbon cost = %v ok=%v", carbonCost, ok)
	}
}

func TestUncachedAndReasoningForEstimate(t *testing.T) {
	hist := &NormalizedUsage{InputTokens: 100, CachedTokens: 30, OutputTokens: 30, ReasoningTokens: 10}
	if got := uncachedForEstimate("codex", hist); got != 70 {
		t.Errorf("historical codex uncached = %d", got)
	}
	nu := &NormalizedUsage{InputTokens: 70, CachedTokens: 30, InputUncached: true}
	if got := uncachedForEstimate("codex", nu); got != 70 {
		t.Errorf("normalized codex uncached = %d", got)
	}
	if got := uncachedForEstimate("agy", hist); got != 100 {
		t.Errorf("agy uncached = %d", got)
	}
	if reasoningForEstimate("codex", hist) != 0 || reasoningForEstimate("agy", hist) != 10 {
		t.Error("reasoning rule")
	}
}

func TestNewAGYReferencePricingEntries(t *testing.T) {
	cases := []struct {
		model      string
		want       float64
		wantCached float64
	}{
		{model: "gemini-4-hydrogen-high", want: 2.80},
		{model: "gemini-4-hydrogen-xhigh", want: 2.80},
		{model: "gemini-helium-low", want: 9.00, wantCached: 0.075},
		{model: "gemini-helium-medium", want: 9.00, wantCached: 0.075},
		{model: "gemini-helium-high", want: 9.00, wantCached: 0.075},
		{model: "gemini-helium-xhigh", want: 9.00, wantCached: 0.075},
		{model: "gemini-4-neon-low", want: 14.00},
		{model: "gemini-4-neon-medium", want: 14.00},
		{model: "gemini-4-neon-xhigh", want: 14.00},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			got, ok := EstimateCostUSD("agy", tc.model, 1000000, 0, 1000000, 0)
			if !ok || got < tc.want-0.001 || got > tc.want+0.001 {
				t.Errorf("EstimateCostUSD(agy, %s) = %v, ok=%v; want ~%v", tc.model, got, ok, tc.want)
			}
			if tc.wantCached > 0 {
				cachedCost, cachedOK := EstimateCostUSD("agy", tc.model, 0, 1000000, 0, 0)
				if !cachedOK || cachedCost < tc.wantCached-0.0001 || cachedCost > tc.wantCached+0.0001 {
					t.Errorf("EstimateCostUSD(agy, %s, cached=1M) = %v, ok=%v; want ~%v", tc.model, cachedCost, cachedOK, tc.wantCached)
				}
			}
		})
	}
}

func TestGenerateReportExtendedBreakdowns(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	ts := now.Add(-time.Hour).Format(time.RFC3339Nano)
	// Put attempt_finished in rotated file (.1) and attempt_started in primary file
	// to verify out-of-order phase/effort joining and cost attribution across files.
	rotLines := []string{
		`{"type":"attempt_finished","timestamp":"` + ts + `","workflow_id":"wf-exp-1","attempt_id":"at-1","attempt_finished":{"provider":"agy","model":"unknown-model","ok":true,"duration_ms":120,"usage":{"input_tokens":100}}}`,
		`{"type":"attempt_finished","timestamp":"` + ts + `","workflow_id":"wf-exp-2","attempt_id":"at-2","attempt_finished":{"provider":"claude","model":"m1","ok":false,"duration_ms":200,"usage":{"input_tokens":10,"cost_usd":0.25}}}`,
		`{"type":"attempt_finished","timestamp":"` + ts + `","workflow_id":"wf-exp-3","attempt_id":"at-3","attempt_finished":{"provider":"agy","model":"gemini-4-hydrogen-high","ok":false,"duration_ms":300,"usage":{"input_tokens":1000000}}}`,
		`{"type":"attempt_finished","timestamp":"` + ts + `","workflow_id":"wf-exp-3","attempt_id":"at-4","attempt_finished":{"provider":"agy","model":"unknown-model","ok":false,"duration_ms":300}}`,
		`{"type":"attempt_finished","timestamp":"` + ts + `","workflow_id":"wf-exp-4","attempt_id":"at-5","attempt_finished":{"provider":"agy","model":"unknown-model","ok":true,"duration_ms":200}}`,
	}
	curLines := []string{
		`{"type":"workflow_started","timestamp":"` + ts + `","workflow_id":"wf-exp-1","workflow_started":{"subcommand":"refine","experiment_id":"exp-1","arm":"treatment"}}`,
		`{"type":"workflow_started","timestamp":"` + ts + `","workflow_id":"wf-exp-2","workflow_started":{"subcommand":"refine","experiment_id":"exp-1","arm":"control"}}`,
		`{"type":"workflow_started","timestamp":"` + ts + `","workflow_id":"wf-exp-3","workflow_started":{"subcommand":"refine","experiment_id":"exp-1","arm":"treatment"}}`,
		`{"type":"workflow_started","timestamp":"` + ts + `","workflow_id":"wf-exp-4","workflow_started":{"subcommand":"refine","experiment_id":"exp-1","arm":"treatment"}}`,
		`{"type":"route_decided","timestamp":"` + ts + `","workflow_id":"wf-exp-1","route_decided":{"role":"builder","purpose":"execution","exclusions":[{"provider":"codex","model":"m","reason":"quota"}]}}`,
		`{"type":"route_decided","timestamp":"` + ts + `","workflow_id":"wf-exp-1","route_decided":{"role":"builder","purpose":"preflight","exclusions":[{"provider":"agy","model":"m","reason":"cooldown"}]}}`,
		`{"type":"attempt_started","timestamp":"` + ts + `","workflow_id":"wf-exp-1","attempt_id":"at-1","attempt_started":{"role":"builder","provider":"agy","model":"unknown-model","phase":"build","effort":"high","tier":"standard","attempt":1}}`,
		`{"type":"attempt_started","timestamp":"` + ts + `","workflow_id":"wf-exp-2","attempt_id":"at-2","attempt_started":{"role":"critic","provider":"claude","model":"m1","phase":"review","effort":"low","attempt":1}}`,
		`{"type":"attempt_started","timestamp":"` + ts + `","workflow_id":"wf-exp-3","attempt_id":"at-3","attempt_started":{"role":"builder","provider":"agy","model":"gemini-4-hydrogen-high","phase":"build","effort":"high","tier":"standard","attempt":1}}`,
		`{"type":"attempt_started","timestamp":"` + ts + `","workflow_id":"wf-exp-3","attempt_id":"at-4","attempt_started":{"role":"builder","provider":"agy","model":"unknown-model","phase":"build","effort":"high","tier":"standard","attempt":2}}`,
		`{"type":"attempt_started","timestamp":"` + ts + `","workflow_id":"wf-exp-4","attempt_id":"at-5","attempt_started":{"role":"builder","provider":"agy","model":"unknown-model","phase":"build","effort":"high","tier":"standard","attempt":1}}`,
		`{"type":"workflow_finished","timestamp":"` + ts + `","workflow_id":"wf-exp-1","workflow_finished":{"outcome":"ok","ok":true,"rounds":2,"duration_ms":500}}`,
		`{"type":"workflow_finished","timestamp":"` + ts + `","workflow_id":"wf-exp-2","workflow_finished":{"outcome":"failed","ok":false,"rounds":3,"duration_ms":700}}`,
		`{"type":"workflow_finished","timestamp":"` + ts + `","workflow_id":"wf-exp-3","workflow_finished":{"outcome":"failed","ok":false,"rounds":4,"duration_ms":900}}`,
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	if err := os.WriteFile(path+".1", []byte(strings.Join(rotLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(curLines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	rep, err := GenerateReport([]string{path}, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if rep.DataQuality.UnpricedAttempts != 1 {
		t.Errorf("UnpricedAttempts = %d, want 1", rep.DataQuality.UnpricedAttempts)
	}
	if len(rep.ExecutionExclusions) != 1 || rep.ExecutionExclusions[0].Provider != "codex" {
		t.Errorf("ExecutionExclusions = %+v", rep.ExecutionExclusions)
	}
	if len(rep.PreflightExclusions) != 1 || rep.PreflightExclusions[0].Provider != "agy" {
		t.Errorf("PreflightExclusions = %+v", rep.PreflightExclusions)
	}
	if len(rep.Exclusions) != 2 {
		t.Errorf("Exclusions = %+v, want 2", rep.Exclusions)
	}
	if len(rep.Phases) != 3 {
		t.Fatalf("Phases = %+v, want 3", rep.Phases)
	}
	p0, p1, p2 := rep.Phases[0], rep.Phases[1], rep.Phases[2]
	if p0.Phase != "build" || p0.Effort != "high" || p0.Model != "gemini-4-hydrogen-high" || p0.Attempts != 1 || p0.OK != 0 || p0.SuccessRate != 0 || p0.P50MS != 300 || p0.P90MS != 300 {
		t.Errorf("Phases[0] = %+v", p0)
	}
	if p1.Phase != "build" || p1.Effort != "high" || p1.Model != "unknown-model" || p1.Attempts != 3 || p1.OK != 2 || p1.SuccessRate < 0.66 || p1.SuccessRate > 0.67 || p1.P50MS != 200 || p1.P90MS != 300 {
		t.Errorf("Phases[1] = %+v", p1)
	}
	if p2.Phase != "review" || p2.Effort != "low" || p2.Model != "m1" || p2.Attempts != 1 || p2.OK != 0 || p2.SuccessRate != 0 || p2.P50MS != 200 || p2.P90MS != 200 {
		t.Errorf("Phases[2] = %+v", p2)
	}
	if len(rep.Experiments) != 2 {
		t.Fatalf("Experiments = %+v, want 2", rep.Experiments)
	}
	ctrl := rep.Experiments[0]
	treat := rep.Experiments[1]
	if ctrl.Arm != "control" || ctrl.Total != 1 || ctrl.OK != 0 || ctrl.SuccessRate != 0 || ctrl.AvgRounds != 3 || ctrl.P50DurationMS != 700 || ctrl.TotalReportedCostUSD != 0.25 || ctrl.TotalEstimatedCostUSD != 0 {
		t.Errorf("control = %+v", ctrl)
	}
	if treat.Arm != "treatment" || treat.Total != 3 || treat.OK != 1 || treat.SuccessRate < 0.33 || treat.SuccessRate > 0.34 || treat.Converged != 1 || treat.AvgRounds != 3 || treat.P50DurationMS != 500 || treat.TotalReportedCostUSD != 0 || treat.TotalEstimatedCostUSD < 0.299 || treat.TotalEstimatedCostUSD > 0.301 {
		t.Errorf("treatment = %+v", treat)
	}

	txt := FormatReportText(rep)
	for _, want := range []string{
		"unpriced_attempts: 1",
		"Phases",
		"build effort=high agy/unknown-model",
		"Experiments",
		"exp-1 arm=control",
		"Execution exclusions",
		"Preflight exclusions",
	} {
		if !strings.Contains(txt, want) {
			t.Errorf("FormatReportText missing %q in:\n%s", want, txt)
		}
	}
}

func TestSummarizeExperimentUnregisteredAssignedOnlyArm(t *testing.T) {
	recs := []experiment.OutcomeRecord{
		{
			ExperimentID: "unregistered-exp",
			Arm:          "arm-a",
			TaskKeyFP:    "task-1",
			WorkflowID:   "wf-1",
			OK:           true,
		},
	}
	state := experiment.State{
		UniqueTasksByArm: map[string]int{
			"arm-a": 10,
			"arm-b": 20,
		},
	}
	lifetime := map[string]int{
		"arm-a": 1,
	}
	sum := summarizeExperiment("unregistered-exp", 1, 0, recs, state, lifetime, nil)
	if len(sum.Arms) != 2 {
		t.Fatalf("len(sum.Arms) = %d, want 2: %+v", len(sum.Arms), sum.Arms)
	}
	if sum.Arms[0].Arm != "arm-a" || sum.Arms[0].UniqueTasks != 1 || sum.Arms[0].Unfinished != 9 {
		t.Errorf("sum.Arms[0] = %+v, want arm-a with UniqueTasks=1 Unfinished=9", sum.Arms[0])
	}
	if sum.Arms[1].Arm != "arm-b" || sum.Arms[1].UniqueTasks != 0 || sum.Arms[1].Unfinished != 20 {
		t.Errorf("sum.Arms[1] = %+v, want arm-b with UniqueTasks=0 Unfinished=20", sum.Arms[1])
	}
	wantSRM := SRMPValue([]int{10, 20})
	if wantSRM == 1.0 {
		t.Fatalf("test setup invalid: SRMPValue([]int{10, 20}) == 1.0")
	}
	if sum.SRMPValue != wantSRM {
		t.Errorf("SRMPValue = %v, want %v", sum.SRMPValue, wantSRM)
	}
}

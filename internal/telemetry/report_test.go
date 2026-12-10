package telemetry

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
)

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

func TestClaude55ReferencePricing(t *testing.T) {
	cases := []struct {
		model string
		want  float64
	}{
		{"claude-haiku-5-5", 6.0},
		{"claude-sonnet-5-5", 18.0},
		{"claude-opus-5-5", 30.0},
	}
	for _, c := range cases {
		// 1M uncached input + 1M output; reasoning must not be double-billed.
		got, ok := EstimateCostUSD("claude", c.model, 1_000_000, 0, 1_000_000, 1_000_000)
		if !ok || !near(got, c.want, 1e-9) {
			t.Errorf("%s = %v ok=%v want %v", c.model, got, ok, c.want)
		}
	}
	got, _ := EstimateCostUSD("claude", "claude-opus-5-5", 0, 1_000_000, 0, 0)
	if !near(got, 0.5, 1e-9) {
		t.Errorf("opus cached = %v", got)
	}
	if reasoningForEstimate("claude", &NormalizedUsage{ReasoningTokens: 10}) != 0 {
		t.Error("claude reasoning must not be billed separately")
	}
	if reasoningForEstimate("agy", &NormalizedUsage{ReasoningTokens: 10}) != 10 {
		t.Error("agy reasoning must still be billed")
	}
	if PricingVersion != "2026-11-v1" {
		t.Errorf("PricingVersion = %q", PricingVersion)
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
		model string
		want  float64
	}{
		{"gemini-4-hydrogen-high", 2.80},
		{"gemini-4-hydrogen-xhigh", 2.80},
		{"gemini-4-neon-low", 14.00},
		{"gemini-4-neon-medium", 14.00},
		{"gemini-4-neon-xhigh", 14.00},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			got, ok := EstimateCostUSD("agy", tc.model, 1000000, 0, 1000000, 0)
			if !ok || got < tc.want-0.001 || got > tc.want+0.001 {
				t.Errorf("EstimateCostUSD(agy, %s) = %v, ok=%v; want ~%v", tc.model, got, ok, tc.want)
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

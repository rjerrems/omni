package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/telemetry"
)

func TestTelemetryCanaryPrivacyEndToEnd(t *testing.T) {
	dir := t.TempDir()
	tpath := filepath.Join(dir, "telemetry", "v1", "events.jsonl")
	lpath := filepath.Join(dir, "events.jsonl")
	t.Setenv("TOKEN_LEDGER_EVENTS_PATH", lpath)
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")

	// Deterministic "go" shim: fails once with CANARY_STDERR_ECHO, then succeeds.
	binDir := t.TempDir()
	marker := filepath.Join(dir, "verify_failed_once")
	goShim := filepath.Join(binDir, "go")
	shimScript := "#!/bin/sh\n" +
		"if [ ! -f \"" + marker + "\" ]; then\n" +
		"  touch \"" + marker + "\"\n" +
		"  echo \"CANARY_STDERR_ECHO /secret/path/canary_test.go\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 0\n"
	if err := os.WriteFile(goShim, []byte(shimScript), 0o755); err != nil {
		t.Fatalf("write go shim: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	var criticCalls atomic.Int32
	r := &Runner{
		Telemetry: &telemetry.Emitter{Path: tpath},
		Providers: map[string]Executor{
			"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				if req.Schema != nil {
					rep := map[string]any{
						"verdict": "revise",
						"summary": "CANARY_FINDING_PROSE summary /secret/path/canary_test.go",
						"findings": []map[string]any{{
							"id":          "f1",
							"severity":    "medium",
							"category":    "correctness",
							"file":        "secret/path/canary_test.go",
							"line":        10,
							"title":       "CANARY_FINDING_PROSE title",
							"trigger":     "CANARY_FINDING_PROSE trigger /secret/path/canary_test.go",
							"remediation": "CANARY_FINDING_PROSE fix",
						}},
						"inspected_scope":  []string{"secret/path/canary_test.go"},
						"unverified_areas": []string{},
					}
					b, _ := json.Marshal(rep)
					return provider.Result{Response: string(b), TokensUsed: 5}
				}
				return provider.Result{
					Response:   "ok CANARY_SECRET_PROMPT /secret/path/canary_test.go",
					TokensUsed: 5,
				}
			}),
			"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				if req.Schema != nil {
					n := criticCalls.Add(1)
					if n == 1 {
						// First critique (during Refine) returns an actionable finding to trigger remediation.
						rep := map[string]any{
							"verdict": "revise",
							"summary": "CANARY_FINDING_PROSE critic summary /secret/path/canary_test.go",
							"findings": []map[string]any{{
								"id":          "c1",
								"severity":    "high",
								"category":    "test_gap",
								"file":        "secret/path/canary_test.go",
								"line":        12,
								"title":       "CANARY_FINDING_PROSE critic title",
								"trigger":     "CANARY_FINDING_PROSE critic trigger",
								"remediation": "CANARY_FINDING_PROSE critic fix",
							}},
							"inspected_scope":  []string{"secret/path/canary_test.go"},
							"unverified_areas": []string{},
						}
						b, _ := json.Marshal(rep)
						return provider.Result{Response: string(b), TokensUsed: 4}
					}
					// Subsequent schema calls (Refine final critique + Review second reviewer) approve.
					rep := map[string]any{
						"verdict":          "approve",
						"summary":          "CANARY_FINDING_PROSE clean",
						"findings":         []any{},
						"inspected_scope":  []string{"secret/path/canary_test.go"},
						"unverified_areas": []string{},
					}
					b, _ := json.Marshal(rep)
					return provider.Result{Response: string(b), TokensUsed: 4}
				}
				return provider.Result{
					Response:   "codex ok CANARY_SECRET_PROMPT /secret/path/canary_test.go",
					TokensUsed: 4,
				}
			}),
			"agy": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
				return provider.Result{
					Response:   "synthesized CANARY_SECRET_PROMPT /secret/path/canary_test.go",
					TokensUsed: 6,
				}
			}),
		},
	}

	wsDir := t.TempDir()
	for _, args := range [][]string{
		{"init", wsDir},
		{"-C", wsDir, "config", "user.email", "test@example.com"},
		{"-C", wsDir, "config", "user.name", "test"},
		{"-C", wsDir, "commit", "--allow-empty", "-m", "init"},
	} {
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}

	// 1. Run
	runResp := r.Run(context.Background(), Request{
		Prompt:   "CANARY_SECRET_PROMPT /secret/path/canary_test.go",
		Provider: "claude",
		Dir:      wsDir,
	})
	if !runResp.OK {
		t.Fatalf("Run() = %+v", runResp)
	}

	// 2. Refine (verify failure -> self-repair -> critique -> remediation -> convergence)
	refineResp := r.Refine(context.Background(), RefineRequest{
		Request: Request{
			Prompt:   "CANARY_SECRET_PROMPT /secret/path/canary_test.go",
			Provider: "claude",
			Dir:      wsDir,
		},
		Verify: []string{"go test -run CanarySecret"},
	})
	if !refineResp.OK {
		t.Fatalf("Refine() = %+v, want OK=true after self-repair, critique, and remediation", refineResp)
	}
	if len(refineResp.Reports) != 2 {
		t.Fatalf("Refine() reports = %d, want 2 (revise + approve)", len(refineResp.Reports))
	}

	// 3. Review --dual
	revResp := r.Review(context.Background(), ReviewRequest{
		Request: Request{
			Prompt: "CANARY_SECRET_PROMPT /secret/path/canary_test.go",
			Dir:    wsDir,
		},
		Dual: true,
	})
	if len(revResp.Reports) != 2 || revResp.Degraded {
		t.Fatalf("Review() reports = %d degraded = %v, want 2 non-degraded reports (resp=%+v)", len(revResp.Reports), revResp.Degraded, revResp)
	}

	// 4. Dual --synthesize
	dualResp := r.Dual(context.Background(), DualRequest{
		Request: Request{
			Prompt: "CANARY_SECRET_PROMPT /secret/path/canary_test.go",
			Tier:   "deep",
			Dir:    wsDir,
		},
		Synthesize: true,
	})
	if !dualResp.OK || dualResp.Degraded || dualResp.Synthesis == nil {
		t.Fatalf("Dual() = %+v, want OK=true, Degraded=false, non-nil Synthesis", dualResp)
	}

	// Assert zero occurrences of any sentinel in both events.jsonl and telemetry/v1/events.jsonl.
	sentinels := []string{
		"CANARY_",
		"/secret/path/canary_test.go",
		"canary_test.go",
		"go test -run CanarySecret",
		"CanarySecret",
	}
	for _, path := range []string{lpath, tpath} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(data)
		for _, s := range sentinels {
			if strings.Contains(text, s) {
				t.Errorf("sentinel %q leaked in %s", s, path)
			}
		}
	}

	// Verify ledger phases include dual_branch and synthesis.
	ledgerBytes, err := os.ReadFile(lpath)
	if err != nil {
		t.Fatalf("read ledger %s: %v", lpath, err)
	}
	ledgerPhases := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(ledgerBytes)), "\n") {
		var ev struct {
			Phase string `json:"phase"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("bad ledger line %q: %v", line, err)
		}
		if ev.Phase != "" {
			ledgerPhases[ev.Phase] = true
		}
	}
	for _, wantPhase := range []string{"dual_branch", "synthesis"} {
		if !ledgerPhases[wantPhase] {
			t.Errorf("missing ledger phase %q (got %v)", wantPhase, ledgerPhases)
		}
	}

	// Group telemetry envelopes by WorkflowID and assert per-workflow stages.
	envs := readTelemetry(t, tpath)
	byWF := map[string][]telemetry.Envelope{}
	wfBySub := map[string]string{}
	for _, e := range envs {
		byWF[e.WorkflowID] = append(byWF[e.WorkflowID], e)
		if e.Type == telemetry.EventWorkflowStarted && e.WorkflowStarted != nil {
			wfBySub[e.WorkflowStarted.Subcommand] = e.WorkflowID
		}
	}
	for _, sub := range []string{"run", "refine", "review", "dual"} {
		wfID, ok := wfBySub[sub]
		if !ok {
			t.Fatalf("missing workflow_started for subcommand %q", sub)
		}
		wfEnvs := byWF[wfID]
		if wfEnvs[len(wfEnvs)-1].Type != telemetry.EventWorkflowFinished {
			t.Errorf("%s: last event = %q, want workflow_finished", sub, wfEnvs[len(wfEnvs)-1].Type)
		}
	}

	// Assert Refine reached self-repair, verification fail+pass, critique, and remediation.
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("verify failure marker %s not created: %v", marker, err)
	}
	refineEnvs := byWF[wfBySub["refine"]]
	var builderAttempts, criticAttempts int
	for _, e := range refineEnvs {
		if e.Type == telemetry.EventAttemptStarted && e.AttemptStarted != nil {
			switch e.AttemptStarted.Role {
			case "builder":
				builderAttempts++
			case "critic":
				criticAttempts++
			}
		}
	}
	if builderAttempts < 3 || criticAttempts < 2 {
		t.Errorf("refine telemetry incomplete: builderAttempts=%d criticAttempts=%d (want >=3 builder, >=2 critic)",
			builderAttempts, criticAttempts)
	}

	var verifyPassed, verifyFailed, criticObserved int
	var refineFinished *telemetry.WorkflowFinishedPayload
	for _, e := range refineEnvs {
		switch e.Type {
		case telemetry.EventVerifyFinished:
			v := e.VerifyFinished
			if v == nil || v.Program == "" || v.CommandFingerprint == "" {
				t.Errorf("verify_finished missing program/fingerprint: %+v", v)
				continue
			}
			if v.Passed {
				verifyPassed++
			} else {
				verifyFailed++
				if v.ErrorCode == "" {
					t.Errorf("failing verify_finished lacks error_code: %+v", v)
				}
			}
		case telemetry.EventReviewObserved:
			if e.ReviewObserved != nil && e.ReviewObserved.Scope == "critic" {
				criticObserved++
			}
		case telemetry.EventWorkflowFinished:
			refineFinished = e.WorkflowFinished
		}
	}
	if verifyPassed < 1 || verifyFailed < 1 {
		t.Errorf("verify_finished passed=%d failed=%d, want both >=1", verifyPassed, verifyFailed)
	}
	if criticObserved != 2 {
		t.Errorf("critic review_observed = %d, want 2", criticObserved)
	}
	if refineFinished == nil || refineFinished.Rounds < 1 {
		t.Errorf("refine workflow_finished.rounds = %+v, want >=1", refineFinished)
	}

	// Assert Review emitted two reviewer observations (idx 0, 1) and one merged observation.
	reviewEnvs := byWF[wfBySub["review"]]
	var gotRev0, gotRev1, gotMerged bool
	for _, e := range reviewEnvs {
		if e.Type != telemetry.EventReviewObserved || e.ReviewObserved == nil {
			continue
		}
		ro := e.ReviewObserved
		switch ro.Scope {
		case "reviewer":
			if ro.ReviewerIdx != nil && *ro.ReviewerIdx == 0 {
				gotRev0 = true
				if ro.BySeverity == nil || ro.BySeverity.Medium != 1 || ro.ByCategory == nil || ro.ByCategory.Correctness != 1 {
					t.Errorf("reviewer 0 counts = %+v / %+v", ro.BySeverity, ro.ByCategory)
				}
				if len(ro.Findings) != 1 || len(ro.Findings[0].Fingerprint) != 12 || len(ro.FindingFPs) != 0 {
					t.Errorf("reviewer 0 findings = %v finding_fps = %v", ro.Findings, ro.FindingFPs)
				}
			} else if ro.ReviewerIdx != nil && *ro.ReviewerIdx == 1 {
				gotRev1 = true
			}
		case "merged":
			if ro.ReviewerIdx == nil {
				gotMerged = true
				if ro.BySeverity == nil || ro.BySeverity.Medium != 1 || len(ro.Findings) != 1 {
					t.Errorf("merged review_observed = %+v", ro)
				}
			}
		}
	}
	if !gotRev0 || !gotRev1 || !gotMerged {
		t.Errorf("review_observed scopes missing: rev0=%v rev1=%v merged=%v", gotRev0, gotRev1, gotMerged)
	}

	// Assert Dual emitted dual + synthesis attempts and non-degraded workflow_finished.
	dualEnvs := byWF[wfBySub["dual"]]
	var dualAttempts, synthAttempts int
	var dualFinished *telemetry.WorkflowFinishedPayload
	for _, e := range dualEnvs {
		if e.Type == telemetry.EventAttemptStarted && e.AttemptStarted != nil {
			switch e.AttemptStarted.Role {
			case "dual":
				dualAttempts++
			case "synthesis":
				synthAttempts++
			}
		}
		if e.Type == telemetry.EventWorkflowFinished {
			dualFinished = e.WorkflowFinished
		}
	}
	if dualAttempts != 2 || synthAttempts != 1 || dualFinished == nil || !dualFinished.OK || dualFinished.Degraded {
		t.Errorf("dual telemetry: dualAttempts=%d synthAttempts=%d finished=%+v", dualAttempts, synthAttempts, dualFinished)
	}
}

func TestReviewObservedCountsAllFindingsAndTracksRepair(t *testing.T) {
	dir := t.TempDir()
	tpath := filepath.Join(dir, "telemetry.jsonl")
	t.Setenv("TOKEN_LEDGER_EVENTS_PATH", filepath.Join(dir, "events.jsonl"))
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")

	var findings []map[string]any
	for i := 0; i < 55; i++ {
		findings = append(findings, map[string]any{
			"id":          "f" + string(rune('a'+i%26)) + string(rune('0'+i/26)),
			"severity":    "high",
			"category":    "security",
			"file":        "pkg/a.go",
			"line":        i + 1,
			"title":       "issue",
			"trigger":     "trig",
			"remediation": "fix",
		})
	}
	validJSON, _ := json.Marshal(map[string]any{
		"verdict":          "revise",
		"summary":          "many findings",
		"findings":         findings,
		"inspected_scope":  []string{"pkg/a.go"},
		"unverified_areas": []string{},
	})

	var calls int
	r := &Runner{
		Telemetry: &telemetry.Emitter{Path: tpath},
		Providers: map[string]Executor{
			"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
				calls++
				if calls == 1 {
					return provider.Result{Response: "not json", TokensUsed: 1}
				}
				return provider.Result{Response: string(validJSON), TokensUsed: 2}
			}),
		},
	}

	got := r.Review(context.Background(), ReviewRequest{
		Request: Request{Prompt: "review", Provider: "claude", Dir: t.TempDir()},
	})
	if len(got.Findings) != 55 {
		t.Fatalf("len(Findings) = %d, want 55", len(got.Findings))
	}
	envs := readTelemetry(t, tpath)
	var observed *telemetry.ReviewObservedPayload
	for _, e := range envs {
		if e.Type == telemetry.EventReviewObserved {
			observed = e.ReviewObserved
		}
	}
	if observed == nil {
		t.Fatal("missing review_observed event")
	}
	if !observed.ReportRepaired {
		t.Errorf("ReportRepaired = false, want true")
	}
	if observed.BySeverity == nil || observed.BySeverity.High != 55 {
		t.Errorf("BySeverity = %+v, want High=55", observed.BySeverity)
	}
	if observed.ByCategory == nil || observed.ByCategory.Security != 55 {
		t.Errorf("ByCategory = %+v, want Security=55", observed.ByCategory)
	}
	if len(observed.Findings) != 50 {
		t.Errorf("len(Findings) = %d, want 50", len(observed.Findings))
	}
}

func TestDualAggregatesDegradedBranchToWorkflowFinished(t *testing.T) {
	dir := t.TempDir()
	tpath := filepath.Join(dir, "telemetry.jsonl")
	t.Setenv("TOKEN_LEDGER_EVENTS_PATH", filepath.Join(dir, "events.jsonl"))
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")

	r := &Runner{
		Telemetry: &telemetry.Emitter{Path: tpath},
		Providers: map[string]Executor{
			"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
				return provider.Result{Response: "", TokensUsed: 1}
			}),
			"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
				return provider.Result{Response: "substantive codex perspective", TokensUsed: 2}
			}),
		},
	}

	res := r.Dual(context.Background(), DualRequest{
		Request: Request{Prompt: "compare", Tier: "balanced"},
	})
	if !res.OK || !res.Degraded {
		t.Fatalf("Dual() = %+v, want OK=true and Degraded=true", res)
	}
	envs := readTelemetry(t, tpath)
	fin := envs[len(envs)-1].WorkflowFinished
	if fin == nil || !fin.Degraded {
		t.Fatalf("WorkflowFinished = %+v, want Degraded=true", fin)
	}
}

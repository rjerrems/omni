package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/telemetry"
)

func TestAllocateWorkflowIDsPreservesCallerID(t *testing.T) {
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")
	t.Setenv("OMNI_PARENT_WORKFLOW_ID", "")
	id := NewWorkflowID()
	if !regexp.MustCompile(`^wf-[0-9a-f]{16}$`).MatchString(id) {
		t.Fatalf("NewWorkflowID() = %q", id)
	}
	req := allocateWorkflowIDs(Request{WorkflowID: id})
	if req.WorkflowID != id || req.RootWorkflowID != id {
		t.Fatalf("workflow IDs = %q, %q, want %q for both", req.WorkflowID, req.RootWorkflowID, id)
	}
}

func readTelemetry(t *testing.T, path string) []telemetry.Envelope {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []telemetry.Envelope
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var env telemetry.Envelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatalf("bad telemetry line %q: %v", line, err)
		}
		out = append(out, env)
	}
	return out
}

func typesOf(envs []telemetry.Envelope) []string {
	var types []string
	for _, e := range envs {
		types = append(types, e.Type)
	}
	return types
}

func TestQuotaHookErrorCode(t *testing.T) {
	cases := []struct {
		name      string
		tr        quota.Transition
		wantCode  string
		wantFrom  string
		wantModel string
	}{
		{"opened", quota.Transition{Transition: "opened", CircuitKey: "claude/" + strings.Repeat("m", 40), NewClass: quota.QuotaExhausted}, "quota_exhausted", "none", strings.Repeat("m", 40)},
		{"cleared with prev", quota.Transition{Transition: "cleared", CircuitKey: "claude/*", PrevClass: quota.QuotaExhausted}, "", "quota_exhausted", ""},
		{"reset with prev", quota.Transition{Transition: "reset", CircuitKey: "claude/*", PrevClass: quota.RateLimited}, "", "rate_limited", ""},
		{"cleared no prev", quota.Transition{Transition: "cleared", CircuitKey: "claude/*"}, "", "none", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tpath := filepath.Join(t.TempDir(), "telemetry.jsonl")
			r := &Runner{Telemetry: &telemetry.Emitter{Path: tpath}}
			r.quotaHook(Request{}, nil)(c.tr)
			envs := readTelemetry(t, tpath)
			if len(envs) != 1 || envs[0].QuotaTransitioned == nil {
				t.Fatalf("envs = %+v", envs)
			}
			q := envs[0].QuotaTransitioned
			if q.ErrorCode != c.wantCode || q.From != c.wantFrom || q.Model != c.wantModel {
				t.Errorf("payload = %+v, want code %q from %q model %q", q, c.wantCode, c.wantFrom, c.wantModel)
			}
		})
	}
}

func TestFinishedPayloadStopReasonClassification(t *testing.T) {
	cases := []struct {
		stop, errMsg, want string
	}{
		{"max_rounds", "x", "max_rounds"},
		{"verify_failed", "x", "verify_failed"},
		{"unresolved_findings", "x", "unresolved_findings"},
		{"no_orthogonal_provider", "x", "no_orthogonal_provider"},
		{"max_tokens", "x", "max_tokens"},
		{"", "rollback failed after context cancelled", "rollback_failed"},
	}
	for _, c := range cases {
		p := finishedPayload(Response{OK: false, ReturnCode: 1, StopReason: c.stop, Error: c.errMsg}, false, 5)
		if p.ErrorCode != c.want {
			t.Errorf("stop %q err %q => %q, want %q", c.stop, c.errMsg, p.ErrorCode, c.want)
		}
	}
}

func TestRunEmitsTelemetryLifecycle(t *testing.T) {
	dir := t.TempDir()
	tpath := filepath.Join(dir, "telemetry.jsonl")
	lpath := filepath.Join(dir, "events.jsonl")
	t.Setenv("TOKEN_LEDGER_EVENTS_PATH", lpath)
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")
	r := &Runner{
		Telemetry: &telemetry.Emitter{Path: tpath},
		Providers: map[string]Executor{"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
			if req.Trace.RootWorkflowID == "" || req.Trace.ParentWorkflowID == "" {
				t.Errorf("Trace = %+v, want populated", req.Trace)
			}
			return provider.Result{Response: "ok", TokensUsed: 3}
		})},
	}
	got := r.Run(context.Background(), Request{Prompt: "hello", Provider: "claude", Dir: t.TempDir(), OuterHarness: "claude", OuterHarnessSource: "flag", ExperimentID: "exp1"})
	if !got.OK {
		t.Fatalf("Run() = %+v", got)
	}
	envs := readTelemetry(t, tpath)
	want := []string{telemetry.EventWorkflowStarted, telemetry.EventRouteDecided, telemetry.EventAttemptStarted, telemetry.EventAttemptFinished, telemetry.EventWorkflowFinished}
	if gotTypes := typesOf(envs); strings.Join(gotTypes, ",") != strings.Join(want, ",") {
		t.Fatalf("types = %v, want %v", gotTypes, want)
	}
	wf := envs[0].WorkflowID
	if !strings.HasPrefix(wf, "wf-") {
		t.Fatalf("workflow_id = %q", wf)
	}
	for _, e := range envs {
		if e.WorkflowID != wf {
			t.Errorf("%s workflow_id = %q, want %q", e.Type, e.WorkflowID, wf)
		}
	}
	if h := envs[0].WorkflowStarted.OuterHarness; h == nil || h.Name != "claude" || h.Source != "flag" {
		t.Errorf("outer harness = %+v", h)
	}
	if envs[0].WorkflowStarted.ExperimentID != "exp1" {
		t.Errorf("experiment = %q", envs[0].WorkflowStarted.ExperimentID)
	}
	if envs[2].AttemptID == "" || envs[2].AttemptID != envs[3].AttemptID || envs[2].PhaseID != envs[3].PhaseID {
		t.Errorf("attempt/phase ids differ: %+v %+v", envs[2], envs[3])
	}
	if rd := envs[1].RouteDecided; rd.Role != "runner" || rd.Purpose != "execution" {
		t.Errorf("route_decided role/purpose = %q/%q, want runner/execution", rd.Role, rd.Purpose)
	}
	if envs[1].PhaseID == "" || envs[1].PhaseID != envs[2].PhaseID || envs[1].PhaseID != envs[3].PhaseID {
		t.Errorf("phase ids: route=%q start=%q finish=%q", envs[1].PhaseID, envs[2].PhaseID, envs[3].PhaseID)
	}
	if fin := envs[4].WorkflowFinished; !fin.OK || fin.ExecutionState != "completed" || fin.Attempts != 1 {
		t.Errorf("finished = %+v", fin)
	}
	ledgerData, err := os.ReadFile(lpath)
	if err != nil {
		t.Fatal(err)
	}
	var ev map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(ledgerData))), &ev); err != nil {
		t.Fatalf("ledger must stay one line per attempt: %v", err)
	}
	if ev["attempt_id"] != envs[2].AttemptID || ev["phase_id"] != envs[2].PhaseID {
		t.Errorf("ledger ids = %v/%v, want %v/%v", ev["attempt_id"], ev["phase_id"], envs[2].AttemptID, envs[2].PhaseID)
	}
}

func TestAttemptFinishedReportsRollback(t *testing.T) {
	dir := workflowRepo(t)
	tpath := filepath.Join(t.TempDir(), "telemetry.jsonl")
	t.Setenv("TOKEN_LEDGER_EVENTS_PATH", filepath.Join(t.TempDir(), "events.jsonl"))
	r := &Runner{
		Telemetry: &telemetry.Emitter{Path: tpath},
		Providers: map[string]Executor{"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
			workflowWrite(t, dir, "main.go", "mutated")
			return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: quota.ContractError, Err: errors.New("boom")}}
		})},
	}
	got := r.Run(context.Background(), Request{Prompt: "x", Provider: "claude", NoFallback: true, Dir: dir, Sandbox: "workspace-write"})
	if got.OK {
		t.Fatalf("Run() = %+v, want failure", got)
	}
	var fin *telemetry.AttemptFinishedPayload
	for _, e := range readTelemetry(t, tpath) {
		if e.AttemptFinished != nil {
			fin = e.AttemptFinished
		}
	}
	if fin == nil || !fin.RolledBack || fin.WSChangedFiles == 0 {
		t.Errorf("attempt_finished = %+v, want rolled_back with changed files", fin)
	}
}

func TestRouteDecidedPurposes(t *testing.T) {
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")
	newRunner := func(t *testing.T) (*Runner, string) {
		dir := t.TempDir()
		t.Setenv("TOKEN_LEDGER_EVENTS_PATH", filepath.Join(dir, "events.jsonl"))
		tpath := filepath.Join(dir, "telemetry.jsonl")
		r := &Runner{Telemetry: &telemetry.Emitter{Path: tpath}, Providers: map[string]Executor{}}
		return r, tpath
	}
	t.Run("explicit Route is inspection", func(t *testing.T) {
		r, tpath := newRunner(t)
		if _, err := r.Route(context.Background(), Request{Prompt: "hello", Dir: t.TempDir()}); err != nil {
			t.Fatal(err)
		}
		for _, e := range readTelemetry(t, tpath) {
			if e.RouteDecided != nil {
				if e.RouteDecided.Purpose != "inspection" {
					t.Errorf("purpose = %q, want inspection", e.RouteDecided.Purpose)
				}
				return
			}
		}
		t.Error("no route_decided event")
	})
	t.Run("refine separates preflight from execution", func(t *testing.T) {
		r, tpath := newRunner(t)
		for _, family := range []string{"claude", "codex", "agy"} {
			r.Providers[family] = executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				if req.Schema == nil {
					return provider.Result{Response: "built", TokensUsed: 10}
				}
				return provider.Result{Response: approval, TokensUsed: 5}
			})
		}
		got := r.Refine(context.Background(), RefineRequest{Request: Request{Prompt: "implement code", Provider: "claude", Dir: workflowRepo(t)}, CriticModel: "gpt-6-astra"})
		if !got.OK {
			t.Fatalf("Refine() = %+v", got)
		}
		counts := map[string]int{}
		for _, e := range readTelemetry(t, tpath) {
			if e.RouteDecided != nil {
				counts[e.RouteDecided.Purpose]++
			}
		}
		if counts["preflight"] == 0 || counts["execution"] == 0 {
			t.Errorf("route_decided purposes = %v, want both preflight and execution", counts)
		}
	})
}

func TestAttemptStartedCarriesPhase(t *testing.T) {
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")
	dir := t.TempDir()
	t.Setenv("TOKEN_LEDGER_EVENTS_PATH", filepath.Join(dir, "events.jsonl"))
	tpath := filepath.Join(dir, "telemetry.jsonl")
	r := &Runner{Telemetry: &telemetry.Emitter{Path: tpath}, Providers: map[string]Executor{"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
		return provider.Result{Response: "ok"}
	})}}
	req := Request{Prompt: "hello", Provider: "claude", Dir: t.TempDir()}
	req.phaseName = "synthesis"
	if got := r.Run(context.Background(), req); !got.OK {
		t.Fatalf("Run() = %+v", got)
	}
	for _, e := range readTelemetry(t, tpath) {
		if e.AttemptStarted != nil {
			if e.AttemptStarted.Phase != "synthesis" {
				t.Errorf("phase = %q, want synthesis", e.AttemptStarted.Phase)
			}
			return
		}
	}
	t.Error("no attempt_started event")
}

func TestRunEarlyFailuresEmitWorkflowEvents(t *testing.T) {
	t.Setenv("TOKEN_LEDGER_EVENTS_PATH", filepath.Join(t.TempDir(), "events.jsonl"))
	cases := []struct {
		name string
		req  Request
		rc   int
	}{
		{"invalid", Request{Prompt: "  "}, 2},
		{"unavailable", Request{Prompt: "hello", Provider: "claude", Exclude: []string{"claude"}, NoFallback: true, Dir: t.TempDir()}, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tpath := filepath.Join(t.TempDir(), "telemetry.jsonl")
			r := &Runner{Telemetry: &telemetry.Emitter{Path: tpath}, Providers: map[string]Executor{}}
			got := r.Run(context.Background(), tc.req)
			if got.ReturnCode != tc.rc {
				t.Fatalf("rc = %d, want %d (%+v)", got.ReturnCode, tc.rc, got)
			}
			envs := readTelemetry(t, tpath)
			types := typesOf(envs)
			if types[0] != telemetry.EventWorkflowStarted || types[len(types)-1] != telemetry.EventWorkflowFinished {
				t.Fatalf("types = %v", types)
			}
			fin := envs[len(envs)-1].WorkflowFinished
			if fin.OK || fin.ReturnCode != tc.rc {
				t.Errorf("finished = %+v", fin)
			}
		})
	}
}

func TestDualEmitsSingleWorkflowLifecycle(t *testing.T) {
	dir := t.TempDir()
	tpath := filepath.Join(dir, "telemetry.jsonl")
	t.Setenv("TOKEN_LEDGER_EVENTS_PATH", filepath.Join(dir, "events.jsonl"))
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")
	r := &Runner{Telemetry: &telemetry.Emitter{Path: tpath}, Providers: map[string]Executor{}}
	for _, family := range []string{"claude", "codex"} {
		r.Providers[family] = executorFunc(func(context.Context, provider.Request) provider.Result {
			return provider.Result{Response: family + " perspective", TokensUsed: 10}
		})
	}
	got := r.Dual(context.Background(), DualRequest{Request: Request{Prompt: "research approaches", Tier: "balanced"}})
	if !got.OK {
		t.Fatalf("Dual() = %+v", got)
	}
	envs := readTelemetry(t, tpath)
	types := typesOf(envs)
	var started, finished int
	for i, typ := range types {
		switch typ {
		case telemetry.EventWorkflowStarted:
			started++
			if i != 0 {
				t.Errorf("workflow.started at %d, want first: %v", i, types)
			}
		case telemetry.EventWorkflowFinished:
			finished++
			if i != len(types)-1 {
				t.Errorf("workflow.finished at %d, want last: %v", i, types)
			}
		}
	}
	if started != 1 || finished != 1 {
		t.Fatalf("started=%d finished=%d, want 1/1: %v", started, finished, types)
	}
	if envs[0].WorkflowStarted.Subcommand != "dual" {
		t.Errorf("subcommand = %q", envs[0].WorkflowStarted.Subcommand)
	}
	if fin := envs[len(envs)-1].WorkflowFinished; !fin.OK {
		t.Errorf("finished = %+v", fin)
	}
}

func TestRunExplorationPropagatesTelemetryMetadata(t *testing.T) {
	cases := []struct {
		name       string
		roll       float64
		wantPrefix string
	}{
		{name: "explore", roll: 0.01, wantPrefix: "explore:"},
		{name: "exploit", roll: 0.50, wantPrefix: "exploit:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tpath := filepath.Join(dir, "telemetry.jsonl")
			t.Setenv("TOKEN_LEDGER_EVENTS_PATH", filepath.Join(dir, "events.jsonl"))
			t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")

			r := &Runner{
				Telemetry: &telemetry.Emitter{Path: tpath},
				Providers: map[string]Executor{},
			}
			for _, family := range []string{"claude", "codex", "agy"} {
				r.Providers[family] = executorFunc(func(context.Context, provider.Request) provider.Result {
					return provider.Result{Response: "ok", TokensUsed: 3}
				})
			}

			roll := tc.roll
			got := r.Run(context.Background(), Request{
				Prompt:       "implement a parser",
				Dir:          t.TempDir(),
				ExperimentID: "exp-telemetry-1",
				exploreRoll:  &roll,
			})
			if !got.OK {
				t.Fatalf("Run() = %+v", got)
			}

			envs := readTelemetry(t, tpath)
			var started *telemetry.WorkflowStartedPayload
			var decided *telemetry.RouteDecidedPayload
			for _, env := range envs {
				if env.WorkflowStarted != nil {
					started = env.WorkflowStarted
				}
				if env.RouteDecided != nil {
					decided = env.RouteDecided
				}
			}
			if started == nil {
				t.Fatal("missing workflow.started event")
			}
			if !strings.HasPrefix(started.Arm, tc.wantPrefix) {
				t.Errorf("workflow.started Arm = %q, want prefix %q", started.Arm, tc.wantPrefix)
			}
			if started.SelectionProbability <= 0 || started.SelectionProbability >= 1.0 {
				t.Errorf("workflow.started SelectionProbability = %v, want in (0, 1)", started.SelectionProbability)
			}
			if decided == nil || len(decided.Candidates) == 0 {
				t.Fatalf("missing route.decided candidates: %+v", decided)
			}
			top := decided.Candidates[0]
			if !strings.HasPrefix(top.Arm, tc.wantPrefix) {
				t.Errorf("route.decided Candidates[0].Arm = %q, want prefix %q", top.Arm, tc.wantPrefix)
			}
			if top.SelectionProbability <= 0 || top.SelectionProbability >= 1.0 {
				t.Errorf("route.decided Candidates[0].SelectionProbability = %v, want in (0, 1)", top.SelectionProbability)
			}
			if started.Arm != top.Arm || started.SelectionProbability != top.SelectionProbability {
				t.Errorf("workflow.started (%q, %v) != route.decided[0] (%q, %v)",
					started.Arm, started.SelectionProbability, top.Arm, top.SelectionProbability)
			}
		})
	}
}

func TestTelemetryWorkspaceFingerprintAttemptEffortTierAndCriticMutation(t *testing.T) {
	dir := workflowRepo(t)
	scriptPath := filepath.Join(t.TempDir(), "mutating-critic.sh")
	script := "#!/bin/sh\ncat >/dev/null\nprintf 'mutated\\n' > mutated.txt\nprintf '{\"result\":\"ok\"}'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	tpath := filepath.Join(t.TempDir(), "telemetry.jsonl")
	r := &Runner{
		Store:     &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")},
		Telemetry: &telemetry.Emitter{Path: tpath},
		Providers: map[string]Executor{
			"agy": provider.AGY{Command: provider.Command{Path: scriptPath}},
		},
	}

	resp := r.Run(context.Background(), Request{
		Prompt:         "review only",
		Provider:       "agy",
		Tier:           "balanced",
		Sandbox:        "read-only",
		GuardWorkspace: true,
		NoFallback:     true,
		Dir:            dir,
	})
	if resp.OK {
		t.Fatalf("expected Run() to fail on critic mutation, got %+v", resp)
	}

	var wfStarted *telemetry.WorkflowStartedPayload
	var attStarted *telemetry.AttemptStartedPayload
	var attFinished *telemetry.AttemptFinishedPayload
	for _, ev := range readTelemetry(t, tpath) {
		switch ev.Type {
		case telemetry.EventWorkflowStarted:
			wfStarted = ev.WorkflowStarted
		case telemetry.EventAttemptStarted:
			attStarted = ev.AttemptStarted
		case telemetry.EventAttemptFinished:
			attFinished = ev.AttemptFinished
		}
	}
	if wfStarted == nil || wfStarted.WorkspaceFingerprint == "" {
		t.Fatalf("workflow.started WorkspaceFingerprint missing: %+v", wfStarted)
	}
	if attStarted == nil || attStarted.Effort == "" || attStarted.Tier == "" {
		t.Fatalf("attempt.started Effort/Tier missing: %+v", attStarted)
	}
	if attFinished == nil || attFinished.WSChangedFiles <= 0 {
		t.Fatalf("attempt.finished WSChangedFiles = %+v, want > 0", attFinished)
	}
}

func TestRefineWorkflowFinishedTelemetry(t *testing.T) {
	finished := func(t *testing.T, path string) (*telemetry.WorkflowFinishedPayload, []*telemetry.VerifyFinishedPayload) {
		t.Helper()
		var wf *telemetry.WorkflowFinishedPayload
		var vf []*telemetry.VerifyFinishedPayload
		for _, env := range readTelemetry(t, path) {
			if env.WorkflowFinished != nil {
				wf = env.WorkflowFinished
			}
			if env.VerifyFinished != nil {
				vf = append(vf, env.VerifyFinished)
			}
		}
		if wf == nil {
			t.Fatal("expected workflow_finished event")
		}
		return wf, vf
	}
	newRunner := func(dir, path string) *Runner {
		return &Runner{
			Telemetry: &telemetry.Emitter{Path: path},
			Providers: map[string]Executor{
				"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						return provider.Result{Response: approval}
					}
					workflowWrite(t, dir, "main.go", "updated")
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						return provider.Result{Response: approval}
					}
					return provider.Result{Response: "built"}
				}),
			},
		}
	}

	t.Run("degraded without verify", func(t *testing.T) {
		dir := workflowRepo(t)
		path := filepath.Join(t.TempDir(), "telemetry.jsonl")
		got := newRunner(dir, path).Refine(context.Background(), RefineRequest{Request: Request{Prompt: "build", Provider: "claude", Dir: dir}})
		if !got.OK || !got.Degraded {
			t.Fatalf("Refine() = %+v, want OK and Degraded", got)
		}
		wf, _ := finished(t, path)
		if !wf.Degraded || wf.VerifyConfigured || wf.FirstPassVerifyPassed != nil {
			t.Errorf("workflow_finished = %+v, want degraded without verify", wf)
		}
	})

	t.Run("verify configured", func(t *testing.T) {
		dir := workflowRepo(t)
		path := filepath.Join(t.TempDir(), "telemetry.jsonl")
		got := newRunner(dir, path).Refine(context.Background(), RefineRequest{Request: Request{Prompt: "build", Provider: "claude", Dir: dir}, Verify: []string{"true"}})
		if !got.OK {
			t.Fatalf("Refine() = %+v", got)
		}
		wf, vf := finished(t, path)
		if !wf.VerifyConfigured || wf.FirstPassVerifyPassed == nil || !*wf.FirstPassVerifyPassed || wf.SelfRepairs != 0 ||
			wf.RealizedBuilder != "claude" || wf.RealizedCritic != "codex" || wf.ConfigHash != "" {
			t.Errorf("workflow_finished = %+v", wf)
		}
		if len(vf) == 0 || vf[0].Phase != "build" || vf[0].Round != 0 {
			t.Errorf("verify_finished = %+v, want phase build round 0", vf)
		}
	})
}

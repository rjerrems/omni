package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
	"github.com/rjerrems/omni/internal/telemetry"
)

// promptForArm finds a prompt variant whose task key is assigned wantArm.
func promptForArm(t *testing.T, dir, id, base, wantArm string) string {
	t.Helper()
	spec, ok := experiment.Lookup(id)
	if !ok {
		t.Fatalf("unknown experiment %q", id)
	}
	fp := canonicalWorkspaceFingerprint(dir)
	for i := 0; i < 1000; i++ {
		p := fmt.Sprintf("%s %d", base, i)
		if arm, _ := experiment.AssignArm(spec, "", experiment.TaskUnitKey(fp, p)); arm == wantArm {
			return p
		}
	}
	t.Fatalf("no prompt found for experiment %q arm %q", id, wantArm)
	return ""
}

func readTelemetryEnvelopes(t *testing.T, path string) []telemetry.Envelope {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read telemetry %s: %v", path, err)
	}
	var envs []telemetry.Envelope
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var env telemetry.Envelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatalf("unmarshal envelope: %v", err)
		}
		envs = append(envs, env)
	}
	return envs
}

// isolateWorkflowEnv keeps an outer harness's workflow IDs from making the
// test run look like a nested workflow.
func isolateWorkflowEnv(t *testing.T) {
	t.Helper()
	t.Setenv("OMNI_PARENT_WORKFLOW_ID", "")
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")
}

func allProviders(exec Executor) map[string]Executor {
	return map[string]Executor{"agy": exec, "claude": exec, "codex": exec}
}

// builderOrCritic approves schema (critic) calls without touching the
// workspace, and otherwise runs build.
func builderOrCritic(build func(req provider.Request)) Executor {
	return executorFunc(func(_ context.Context, req provider.Request) provider.Result {
		if req.Schema != nil {
			return provider.Result{Response: approval}
		}
		if build != nil {
			build(req)
		}
		return provider.Result{Response: "ok"}
	})
}

func startedEnvelope(t *testing.T, path string) *telemetry.WorkflowStartedPayload {
	t.Helper()
	for _, env := range readTelemetryEnvelopes(t, path) {
		if env.WorkflowStarted != nil {
			return env.WorkflowStarted
		}
	}
	t.Fatalf("expected workflow_started telemetry event")
	return nil
}

func TestPrepareRefineExperimentEligibility(t *testing.T) {
	isolateWorkflowEnv(t)
	dir := t.TempDir()
	full := func() *Runner {
		e := executorFunc(func(context.Context, provider.Request) provider.Result { return provider.Result{} })
		return &Runner{Providers: allProviders(e)}
	}
	tests := []struct {
		name         string
		runner       *Runner
		req          RefineRequest
		rawEffort    string
		rawModel     string
		criticTier   string
		wantReason   string
		wantBuilder  string
		wantCritic   string
		wantPairMode string
	}{
		{name: "builder active", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentBuilderEffortAB, Tier: "balanced"}}, criticTier: "balanced"},
		{name: "builder explicit BuilderEffort", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentBuilderEffortAB, Tier: "balanced"}, BuilderEffort: "high"}, wantReason: "explicit_effort"},
		{name: "builder explicit Effort", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentBuilderEffortAB, Tier: "balanced"}}, rawEffort: "high", wantReason: "explicit_effort"},
		{name: "builder explicit model suffix", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentBuilderEffortAB, Tier: "balanced"}}, rawModel: "gemini-4-neon-HIGH", wantReason: "explicit_model_suffix"},
		{name: "builder fast tier", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentBuilderEffortAB, Tier: "fast"}}, wantReason: "tier_ineligible"},
		{name: "builder deep tier", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentBuilderEffortAB, Tier: "deep"}}, wantReason: "tier_ineligible"},
		{name: "critic active", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentCriticEffortAB, Tier: "balanced"}}, criticTier: "balanced"},
		{name: "critic explicit CriticEffort", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentCriticEffortAB}, CriticEffort: "high"}, criticTier: "balanced", wantReason: "explicit_effort"},
		{name: "critic explicit Effort", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentCriticEffortAB}}, rawEffort: "high", criticTier: "balanced", wantReason: "explicit_effort"},
		{name: "critic explicit model", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentCriticEffortAB}, CriticModel: "claude-sonnet-5-5"}, criticTier: "balanced", wantReason: "explicit_critic_model"},
		{name: "critic fast tier", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentCriticEffortAB}}, criticTier: "fast", wantReason: "tier_ineligible"},
		{name: "critic deep tier", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentCriticEffortAB}}, criticTier: "deep", wantReason: "tier_ineligible"},
		{name: "pair active", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentPairRoutingAB, Tier: "balanced", Sandbox: "workspace-write", Prompt: "implement feature in package"}}, criticTier: "balanced"},
		{name: "pair explicit provider", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentPairRoutingAB, Provider: "agy"}}, criticTier: "balanced", wantReason: "explicit_routing"},
		{name: "pair explicit model", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentPairRoutingAB}}, rawModel: "gemini-helium-low", criticTier: "balanced", wantReason: "explicit_routing"},
		{name: "pair explicit critic model", runner: full(), req: RefineRequest{Request: Request{ExperimentID: ExperimentPairRoutingAB}, CriticModel: "claude-sonnet-5-5"}, criticTier: "balanced", wantReason: "explicit_routing"},
		{name: "pair codex unavailable", runner: &Runner{Providers: map[string]Executor{}}, req: RefineRequest{Request: Request{ExperimentID: ExperimentPairRoutingAB, Tier: "balanced", Sandbox: "workspace-write", Prompt: "implement feature in package"}}, criticTier: "balanced", wantReason: "codex_unavailable"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Dir = dir
			if tc.req.Prompt == "" {
				tc.req.Prompt = "implement feature in package"
			}
			s := refinement{runner: tc.runner, req: tc.req, rawEffort: tc.rawEffort, rawModel: tc.rawModel, criticTier: tc.criticTier}
			req := tc.req.Request
			prepareRefineExperiment(context.Background(), &s, &req)
			if req.ineligibleReason != tc.wantReason {
				t.Fatalf("ineligibleReason = %q, want %q", req.ineligibleReason, tc.wantReason)
			}
			if !s.disableRouterExplore || !req.disableExploration {
				t.Errorf("exploration must be disabled for a registered experiment")
			}
			if tc.wantReason != "" {
				if req.Arm != "" || req.ExperimentID != "" || s.req.Request.ExperimentID != "" || s.expEnrolled {
					t.Errorf("ineligible run kept experiment labels: arm=%q id=%q enrolled=%v", req.Arm, req.ExperimentID, s.expEnrolled)
				}
				return
			}
			wantVersion := 1
			if tc.req.ExperimentID == ExperimentCriticEffortAB {
				wantVersion = 2
			}
			if !s.expEnrolled || req.Arm == "" || req.selectionProbability != 0.5 || req.taskKeyFP == "" || req.configHash == "" || req.experimentVersion != wantVersion {
				t.Errorf("enrollment metadata incomplete: %+v", req)
			}
			if s.req.Request.Arm != req.Arm {
				t.Errorf("s.req.Request.Arm = %q, want %q", s.req.Request.Arm, req.Arm)
			}
		})
	}

	t.Run("unknown experiment left untouched", func(t *testing.T) {
		s := refinement{runner: full()}
		req := Request{ExperimentID: "unknown-exp", Dir: dir}
		prepareRefineExperiment(context.Background(), &s, &req)
		if req.ExperimentID != "unknown-exp" || req.Arm != "" || req.disableExploration || s.disableRouterExplore {
			t.Errorf("unknown experiment modified request: %+v", req)
		}
	})

	t.Run("nested workflow ineligible unless flag", func(t *testing.T) {
		store := &experiment.Store{Dir: t.TempDir()}
		r := full()
		r.ExperimentStore = store
		s := refinement{runner: r, criticTier: "balanced"}
		req := Request{ExperimentID: ExperimentBuilderEffortAB, Tier: "balanced", Dir: dir, Prompt: "implement feature", ParentWorkflowID: "wf-parent"}
		s.req.Request = req
		prepareRefineExperiment(context.Background(), &s, &req)
		if req.ineligibleReason != "nested_workflow" || req.Arm != "" || s.expEnrolled {
			t.Fatalf("nested request not rejected: %+v", req)
		}
		st, err := store.ReadState(ExperimentBuilderEffortAB, 1)
		if err != nil || st.IneligibleByReason["nested_workflow"] != 1 {
			t.Fatalf("state = %+v, err %v; want nested_workflow recorded", st, err)
		}

		flagged := Request{ExperimentID: ExperimentBuilderEffortAB, Tier: "balanced", Dir: dir, Prompt: "implement feature", ParentWorkflowID: "wf-parent", ExperimentSource: "flag"}
		s = refinement{runner: r, criticTier: "balanced"}
		s.req.Request = flagged
		prepareRefineExperiment(context.Background(), &s, &flagged)
		if flagged.ineligibleReason != "" || !s.expEnrolled {
			t.Fatalf("flag-sourced nested request should enroll: %+v", flagged)
		}
	})

	t.Run("stale active version skips enrollment without writing v1 ledger", func(t *testing.T) {
		store := &experiment.Store{Dir: t.TempDir()}
		r := full()
		r.ExperimentStore = store
		s := refinement{runner: r, criticTier: "balanced"}
		req := Request{
			Dir:    dir,
			Prompt: "implement feature in package",
			Tier:   "balanced",
			ActiveExperiment: &experiment.ActiveExperiment{
				ID:          ExperimentCriticEffortAB,
				Version:     1,
				Subcommands: []string{"refine"},
			},
		}
		s.req.Request = req
		prepareRefineExperiment(context.Background(), &s, &req)
		if s.expEnrolled || req.ExperimentID != "" || req.Arm != "" || s.req.Request.ExperimentID != "" || s.req.Request.Arm != "" {
			t.Fatalf("stale v1 active config must not enroll: enrolled=%v req=%+v", s.expEnrolled, req)
		}
		warnings := strings.Join(s.out.Warnings, "\n")
		if !strings.Contains(warnings, "v1") || !strings.Contains(warnings, "v2") || !strings.Contains(warnings, "restart") {
			t.Fatalf("expected restart warning mentioning v1/v2, got %v", s.out.Warnings)
		}
		recs, err := store.ReadOutcomes(ExperimentCriticEffortAB, 1)
		if err != nil {
			t.Fatalf("ReadOutcomes v1: %v", err)
		}
		if len(recs) != 0 {
			t.Fatalf("expected no v1 outcomes appended, got %+v", recs)
		}
		st, err := store.ReadState(ExperimentCriticEffortAB, 1)
		if err != nil {
			t.Fatalf("ReadState v1: %v", err)
		}
		if len(st.EnrolledByArm) != 0 || len(st.IneligibleByReason) != 0 {
			t.Fatalf("expected untouched v1 state, got %+v", st)
		}
	})
}

func TestRefineBuilderEffortAB(t *testing.T) {
	isolateWorkflowEnv(t)
	for _, tc := range []struct{ arm, effort string }{{"builder_effort:low", "low"}, {"builder_effort:medium", "medium"}} {
		t.Run(tc.arm, func(t *testing.T) {
			dir := workflowRepo(t)
			prompt := promptForArm(t, dir, ExperimentBuilderEffortAB, "implement feature in package", tc.arm)
			telPath := filepath.Join(t.TempDir(), "telemetry.jsonl")
			var gotEffort string
			agy := executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				if req.Schema != nil {
					return provider.Result{Response: approval}
				}
				gotEffort = req.Effort
				_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("built"), 0644)
				return provider.Result{Response: "ok"}
			})
			codex := executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				if req.Schema != nil {
					return provider.Result{Response: approval}
				}
				return provider.Result{Response: "ok"}
			})
			r := &Runner{
				Telemetry: &telemetry.Emitter{Path: telPath},
				Providers: map[string]Executor{"agy": agy, "codex": codex},
			}
			got := r.Refine(context.Background(), RefineRequest{
				Request: Request{Prompt: prompt, Dir: dir, ExperimentID: ExperimentBuilderEffortAB},
				Verify:  []string{"true"},
			})
			if !got.OK {
				t.Fatalf("Refine failed: %+v", got)
			}
			if gotEffort != tc.effort {
				t.Errorf("builder effort = %q, want %q", gotEffort, tc.effort)
			}
			started := startedEnvelope(t, telPath)
			if started.ExperimentID != ExperimentBuilderEffortAB || started.Arm != tc.arm || started.SelectionProbability != 0.5 || started.ExperimentVersion != 1 || started.TaskKeyFP == "" || started.ConfigHash == "" {
				t.Errorf("workflow_started = %+v", started)
			}
			for _, env := range readTelemetryEnvelopes(t, telPath) {
				if env.RouteDecided != nil && len(env.RouteDecided.Candidates) > 0 && strings.HasPrefix(env.RouteDecided.Candidates[0].Arm, "explore:") {
					t.Errorf("router exploration should be disabled, got arm %q", env.RouteDecided.Candidates[0].Arm)
				}
			}
		})
	}
}

func TestRefineCriticEffortAB(t *testing.T) {
	isolateWorkflowEnv(t)
	seenEfforts := map[string]string{}
	for _, tc := range []struct{ arm, effort string }{{"critic_effort:medium", "medium"}, {"critic_effort:high", "high"}} {
		t.Run(tc.arm, func(t *testing.T) {
			dir := workflowRepo(t)
			prompt := promptForArm(t, dir, ExperimentCriticEffortAB, "implement feature in package", tc.arm)
			telPath := filepath.Join(t.TempDir(), "telemetry.jsonl")
			var criticEfforts []string
			agy := executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				if req.Schema != nil {
					return provider.Result{Response: approval}
				}
				_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("built"), 0644)
				return provider.Result{Response: "ok"}
			})
			codex := executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				if req.Schema != nil {
					criticEfforts = append(criticEfforts, req.Effort)
					return provider.Result{Response: approval}
				}
				return provider.Result{Response: "ok"}
			})
			store := &experiment.Store{Dir: t.TempDir()}
			r := &Runner{
				Telemetry:       &telemetry.Emitter{Path: telPath},
				ExperimentStore: store,
				Providers:       map[string]Executor{"agy": agy, "codex": codex},
			}
			got := r.Refine(context.Background(), RefineRequest{
				Request: Request{Prompt: prompt, Dir: dir, ExperimentID: ExperimentCriticEffortAB},
				Verify:  []string{"true"},
			})
			if !got.OK {
				t.Fatalf("Refine failed: %+v", got)
			}
			if len(criticEfforts) == 0 {
				t.Fatalf("expected at least one critic invocation")
			}
			if criticEfforts[0] != tc.effort {
				t.Errorf("critic efforts = %v, want first %q", criticEfforts, tc.effort)
			}
			seenEfforts[tc.arm] = criticEfforts[0]
			started := startedEnvelope(t, telPath)
			if started.ExperimentID != ExperimentCriticEffortAB || started.Arm != tc.arm || started.SelectionProbability != 0.5 || started.ExperimentVersion != 2 {
				t.Errorf("workflow_started = %+v", started)
			}
			recs, err := store.ReadOutcomes(ExperimentCriticEffortAB, 2)
			if err != nil || len(recs) != 1 {
				t.Fatalf("ReadOutcomes v2 = %d, err %v; want 1", len(recs), err)
			}
			if recs[0].Arm != tc.arm || !recs[0].TreatmentDelivered || recs[0].DeviationReason != "" {
				t.Errorf("outcome = %+v; want delivered %s", recs[0], tc.arm)
			}
		})
	}
	if seenEfforts["critic_effort:medium"] == seenEfforts["critic_effort:high"] {
		t.Errorf("expected distinct effective critic efforts, got %v", seenEfforts)
	}
}

func TestRefinePairRoutingAB(t *testing.T) {
	isolateWorkflowEnv(t)
	const base = "implement feature in package"

	t.Run("codex builder and claude critic when healthy", func(t *testing.T) {
		dir := workflowRepo(t)
		prompt := promptForArm(t, dir, ExperimentPairRoutingAB, base, "pair:codex_builder")
		exec := builderOrCritic(func(provider.Request) { _ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("built"), 0644) })
		r := &Runner{Providers: allProviders(exec)}
		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{Prompt: prompt, Dir: dir, ExperimentID: ExperimentPairRoutingAB},
			Verify:  []string{"true"},
		})
		if !got.OK {
			t.Fatalf("Refine failed: %+v", got)
		}
		if got.Builder != "codex" || got.Critic != "claude" {
			t.Errorf("Builder/Critic = %q/%q, want codex/claude", got.Builder, got.Critic)
		}
	})

	t.Run("codex builder and agy deep critic when claude cooled down", func(t *testing.T) {
		dir := workflowRepo(t)
		const discordant = "research and synthesize architecture options"
		prompt := promptForArm(t, dir, ExperimentPairRoutingAB, discordant, "pair:codex_builder")
		store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		for _, m := range []string{"claude-sonnet-5-6", "claude-opus-5-6"} {
			if err := store.Record(context.Background(), "claude", m, quota.RateLimited, "", time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		var criticModel string
		probeRunner := &Runner{Store: store, Providers: allProviders(executorFunc(func(context.Context, provider.Request) provider.Result { return provider.Result{} }))}
		probe := refinement{runner: probeRunner, criticTier: "balanced", rawCriticTier: ""}
		probeReq := Request{ExperimentID: ExperimentPairRoutingAB, Dir: dir, Prompt: prompt, Tier: "fast", Sandbox: "workspace-write"}
		probe.req.Request = probeReq
		prepareRefineExperiment(context.Background(), &probe, &probeReq)
		if probeReq.ineligibleReason != "" || !probe.expEnrolled || probe.expClaudeAvailable || !probe.expAgyDeepCriticAvailable {
			t.Fatalf("probe: reason=%q enrolled=%v claude=%v agyDeep=%v default=%q", probeReq.ineligibleReason, probe.expEnrolled, probe.expClaudeAvailable, probe.expAgyDeepCriticAvailable, probe.expDefaultBuilder)
		}
		// Model-specific Sonnet/Opus cooldowns must leave fast-tier Claude
		// (claude-haiku-5-5) eligible as a builder candidate.
		snapshot, err := store.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		fastCands, err := router.Candidates(router.ClassifyText(prompt), router.Options{
			Config: probeRunner.modelConfig(), Role: "builder", Tier: "fast", Sandbox: "workspace-write",
		}, snapshot, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		haikuEligible := false
		for _, c := range fastCands {
			if c.Provider == "claude" && c.Model == "claude-haiku-5-5" {
				haikuEligible = true
			}
		}
		if !haikuEligible {
			t.Fatalf("fast builder candidates = %+v, want claude/claude-haiku-5-5 eligible", fastCands)
		}
		agy := executorFunc(func(_ context.Context, req provider.Request) provider.Result {
			if req.Schema != nil {
				criticModel = req.Model
				return provider.Result{Response: approval}
			}
			_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("built"), 0644)
			return provider.Result{Response: "ok"}
		})
		codex := builderOrCritic(func(provider.Request) { _ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("built"), 0644) })
		claude := builderOrCritic(nil)
		r := &Runner{Store: store, Providers: map[string]Executor{"agy": agy, "codex": codex, "claude": claude}}
		got := r.Refine(context.Background(), RefineRequest{
			// A fast-tier builder (haiku) stays on claude while the balanced
			// critic tier (sonnet) is cooled down, so the pair is discordant.
			Request: Request{Prompt: prompt, Dir: dir, Tier: "fast", ExperimentID: ExperimentPairRoutingAB},
			Verify:  []string{"true"},
		})
		if !got.OK {
			t.Fatalf("Refine failed: %+v", got)
		}
		if got.Builder != "codex" || got.Critic != "agy" {
			t.Errorf("Builder/Critic = %q/%q, want codex/agy", got.Builder, got.Critic)
		}
		if criticModel != "gemini-4-neon-high" {
			t.Errorf("criticModel = %q, want gemini-4-neon-high", criticModel)
		}
	})

	t.Run("claude cooled down with default codex builder skips as already_codex", func(t *testing.T) {
		dir := workflowRepo(t)
		store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		for _, m := range []string{"claude-sonnet-5-6", "claude-opus-5-6"} {
			if err := store.Record(context.Background(), "claude", m, quota.QuotaExhausted, "", time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		exec := executorFunc(func(context.Context, provider.Request) provider.Result { return provider.Result{} })
		r := &Runner{Store: store, Providers: allProviders(exec)}
		s := refinement{runner: r, criticTier: "balanced"}
		req := Request{ExperimentID: ExperimentPairRoutingAB, Dir: dir, Prompt: "implement feature", Tier: "balanced", Sandbox: "workspace-write"}
		s.req.Request = req
		prepareRefineExperiment(context.Background(), &s, &req)
		if req.ineligibleReason != "already_codex" {
			t.Fatalf("ineligibleReason = %q, want already_codex", req.ineligibleReason)
		}
	})

	t.Run("falls back to default agy builder when codex cooled down", func(t *testing.T) {
		dir := workflowRepo(t)
		prompt := promptForArm(t, dir, ExperimentPairRoutingAB, base, "pair:codex_builder")
		store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		if err := store.Record(context.Background(), "codex", "", quota.QuotaExhausted, "", time.Now()); err != nil {
			t.Fatal(err)
		}
		codexCalled := false
		codex := executorFunc(func(context.Context, provider.Request) provider.Result {
			codexCalled = true
			return provider.Result{Response: "ok"}
		})
		agy := builderOrCritic(func(provider.Request) { _ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("built"), 0644) })
		r := &Runner{Store: store, Providers: map[string]Executor{"agy": agy, "codex": codex, "claude": builderOrCritic(nil)}}
		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{Prompt: prompt, Dir: dir, ExperimentID: ExperimentPairRoutingAB},
			Verify:  []string{"true"},
		})
		if !got.OK {
			t.Fatalf("Refine failed: %+v", got)
		}
		if codexCalled {
			t.Errorf("codex executor should not be called while cooled down")
		}
		if got.Builder != "agy" {
			t.Errorf("Builder = %q, want agy", got.Builder)
		}
	})
}

func TestRefineExperimentTaskKeyStableAcrossWorkflowIDsAndLedger(t *testing.T) {
	isolateWorkflowEnv(t)
	dir := workflowRepo(t)
	store := &experiment.Store{Dir: t.TempDir()}
	telPath := filepath.Join(t.TempDir(), "telemetry.jsonl")
	agy := builderOrCritic(func(provider.Request) { _ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("built"), 0644) })
	codex := builderOrCritic(nil)
	r := &Runner{
		Telemetry:       &telemetry.Emitter{Path: telPath},
		ExperimentStore: store,
		Providers:       map[string]Executor{"agy": agy, "codex": codex},
	}
	run := func(wfID string) RefineResponse {
		return r.Refine(context.Background(), RefineRequest{
			Request: Request{Prompt: "implement feature in package", Dir: dir, WorkflowID: wfID, ExperimentID: ExperimentBuilderEffortAB},
			Verify:  []string{"true"},
		})
	}
	for _, id := range []string{"wf-retry-a", "wf-retry-b"} {
		if got := run(id); !got.OK {
			t.Fatalf("Refine(%s) failed: %+v", id, got)
		}
	}

	var arms, keys []string
	for _, env := range readTelemetryEnvelopes(t, telPath) {
		if env.WorkflowStarted != nil {
			arms = append(arms, env.WorkflowStarted.Arm)
			keys = append(keys, env.WorkflowStarted.TaskKeyFP)
		}
	}
	if len(arms) != 2 || arms[0] == "" || arms[0] != arms[1] || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("arms %v keys %v; want identical non-empty values across WorkflowIDs", arms, keys)
	}

	recs, err := store.ReadOutcomes(ExperimentBuilderEffortAB, 1)
	if err != nil || len(recs) != 2 {
		t.Fatalf("ReadOutcomes = %d records, err %v; want 2", len(recs), err)
	}
	if recs[0].WorkflowID != "wf-retry-a" || recs[1].WorkflowID != "wf-retry-b" || recs[0].IsRetry || !recs[1].IsRetry {
		t.Errorf("records = %+v", recs)
	}
	rec := recs[0]
	if rec.Arm != arms[0] || rec.TaskKeyFP != keys[0] || rec.Subcommand != "refine" || !rec.OK || !rec.VerifyConfigured || !rec.TreatmentDelivered ||
		rec.RealizedBuilder != "agy" || rec.RealizedCritic != "codex" || rec.Attempts < 2 || rec.PricingVersion != telemetry.PricingVersion ||
		rec.FirstPassVerifyPassed == nil || !*rec.FirstPassVerifyPassed {
		t.Errorf("outcome record = %+v", rec)
	}
	st, err := store.ReadState(ExperimentBuilderEffortAB, 1)
	if err != nil || st.UniqueTasksByArm[arms[0]] != 1 || st.EnrolledByArm[arms[0]] != 2 {
		t.Errorf("state = %+v, err %v; want one unique task enrolled twice", st, err)
	}
}

func TestRefineActiveExperimentPopulatesExperimentID(t *testing.T) {
	isolateWorkflowEnv(t)
	dir := workflowRepo(t)
	telPath := filepath.Join(t.TempDir(), "telemetry.jsonl")
	agy := builderOrCritic(func(provider.Request) { _ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("built"), 0644) })
	r := &Runner{
		Telemetry: &telemetry.Emitter{Path: telPath},
		Providers: map[string]Executor{"agy": agy, "codex": builderOrCritic(nil)},
	}
	spec, _ := experiment.Lookup(ExperimentBuilderEffortAB)
	got := r.Refine(context.Background(), RefineRequest{
		Request: Request{
			Prompt: "implement feature in package", Dir: dir,
			ExperimentID:     "some-conflicting-id",
			ActiveExperiment: &experiment.ActiveExperiment{ID: spec.ID, Version: spec.Version, Subcommands: spec.Subcommands},
		},
		Verify: []string{"true"},
	})
	if !got.OK {
		t.Fatalf("Refine failed: %+v", got)
	}
	started := startedEnvelope(t, telPath)
	if started.ExperimentID != ExperimentBuilderEffortAB || started.Arm == "" {
		t.Errorf("workflow_started = %+v; want experiment id %q", started, ExperimentBuilderEffortAB)
	}
}

func TestRecordRefineExperimentOutcomeAggregateOnlyUsageIncomplete(t *testing.T) {
	store := &experiment.Store{Dir: t.TempDir()}
	s := &refinement{runner: &Runner{ExperimentStore: store}}
	s.expEnrolled = true
	s.expActive = experiment.ActiveExperiment{ID: ExperimentBuilderEffortAB, Version: 1}
	s.expAssignedArm = "builder_effort:low"
	s.expInitialBuildEffort = "low"
	s.out.OK = true
	s.out.Attempts = []Attempt{{Provider: "claude", Model: "claude-sonnet-5-5", TokenUsage: &provider.TokenUsage{TotalTokens: 1000}}}
	recordRefineExperimentOutcome(context.Background(), s, 10)
	recs, err := store.ReadOutcomes(ExperimentBuilderEffortAB, 1)
	if err != nil || len(recs) != 1 {
		t.Fatalf("ReadOutcomes = %d, err %v", len(recs), err)
	}
	if recs[0].EstimatedCostComplete {
		t.Errorf("EstimatedCostComplete = true for aggregate-only usage; record %+v", recs[0])
	}
}

func TestRecordRefineExperimentOutcomeCriticEffortDelivery(t *testing.T) {
	for _, tc := range []struct {
		name          string
		arm           string
		initialEffort string
		wantDelivered bool
		wantDeviation string
	}{
		{name: "medium delivered", arm: "critic_effort:medium", initialEffort: "medium", wantDelivered: true},
		{name: "medium mismatch", arm: "critic_effort:medium", initialEffort: "high", wantDelivered: false, wantDeviation: "critic_effort_mismatch"},
		{name: "high delivered", arm: "critic_effort:high", initialEffort: "high", wantDelivered: true},
		{name: "high mismatch", arm: "critic_effort:high", initialEffort: "medium", wantDelivered: false, wantDeviation: "critic_effort_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &experiment.Store{Dir: t.TempDir()}
			s := &refinement{runner: &Runner{ExperimentStore: store}}
			s.expEnrolled = true
			s.expActive = experiment.ActiveExperiment{ID: ExperimentCriticEffortAB, Version: 2}
			s.expAssignedArm = tc.arm
			s.expInitialCriticEffort = tc.initialEffort
			s.out.OK = true
			recordRefineExperimentOutcome(context.Background(), s, 10)
			recs, err := store.ReadOutcomes(ExperimentCriticEffortAB, 2)
			if err != nil || len(recs) != 1 {
				t.Fatalf("ReadOutcomes v2 = %d, err %v; want 1", len(recs), err)
			}
			if recs[0].TreatmentDelivered != tc.wantDelivered || recs[0].DeviationReason != tc.wantDeviation {
				t.Errorf("delivered=%v deviation=%q, want %v %q", recs[0].TreatmentDelivered, recs[0].DeviationReason, tc.wantDelivered, tc.wantDeviation)
			}
		})
	}
}

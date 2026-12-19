package runner

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
)

func TestReviewNeonDeepAndExplicitParity(t *testing.T) {
	t.Run("deep tier dual review with claude author", func(t *testing.T) {
		var mu sync.Mutex
		seen := make(map[string]string)
		executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
			mu.Lock()
			seen[req.Model] = req.Effort
			mu.Unlock()
			return provider.Result{Response: approval}
		})

		r := &Runner{
			Providers: map[string]Executor{
				"claude": executor,
				"codex":  executor,
				"agy":    executor,
			},
		}

		got := r.Review(context.Background(), ReviewRequest{
			Request: Request{
				Prompt: "review deep changes",
				Dir:    workflowRepo(t),
				Tier:   "deep",
			},
			Author: "claude",
			Dual:   true,
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if got.Degraded {
			t.Fatalf("expected got.Degraded == false, got true (warnings: %v)", got.Warnings)
		}
		if len(got.Reports) != 2 {
			t.Fatalf("expected len(got.Reports) == 2, got %d", len(got.Reports))
		}

		reportsByProvider := make(map[string]ReviewReport)
		for _, rep := range got.Reports {
			reportsByProvider[rep.Provider] = rep
		}

		codexRep, hasCodex := reportsByProvider["codex"]
		if !hasCodex {
			t.Fatalf("expected codex report, got reports: %+v", got.Reports)
		}
		if codexRep.Model != "gpt-6.3-astra" {
			t.Errorf("expected codex model gpt-6.3-astra, got %s", codexRep.Model)
		}

		agyRep, hasAGY := reportsByProvider["agy"]
		if !hasAGY {
			t.Fatalf("expected agy report, got reports: %+v", got.Reports)
		}
		if agyRep.Model != "gemini-4-neon-high" {
			t.Errorf("expected agy model gemini-4-neon-high, got %s", agyRep.Model)
		}
	})

	t.Run("deep tier review with codex author and claude disabled", func(t *testing.T) {
		cfg := provider.DefaultModelConfig()
		cfg.DisabledProviders = append(cfg.DisabledProviders, "claude")

		executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
			return provider.Result{Response: approval}
		})

		r := &Runner{
			Config: &cfg,
			Providers: map[string]Executor{
				"claude": executor,
				"codex":  executor,
				"agy":    executor,
			},
		}

		got := r.Review(context.Background(), ReviewRequest{
			Request: Request{
				Prompt: "review deep changes",
				Dir:    workflowRepo(t),
				Tier:   "deep",
			},
			Author: "codex",
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if got.Provider != "agy" {
			t.Errorf("expected got.Provider == \"agy\", got %q", got.Provider)
		}
		if got.Model != "gemini-4-neon-high" {
			t.Errorf("expected got.Model == \"gemini-4-neon-high\", got %q", got.Model)
		}
	})

	t.Run("explicit neon model review with omitted tier", func(t *testing.T) {
		var agyReqEffort string
		executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
			agyReqEffort = req.Effort
			return provider.Result{Response: approval}
		})

		r := &Runner{
			Providers: map[string]Executor{
				"agy": executor,
			},
		}

		got := r.Review(context.Background(), ReviewRequest{
			Request: Request{
				Prompt: "review explicit neon",
				Dir:    workflowRepo(t),
				Model:  "neon",
			},
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if got.Provider != "agy" {
			t.Errorf("expected got.Provider == \"agy\", got %q", got.Provider)
		}
		if got.Model != "gemini-4-neon-high" {
			t.Errorf("expected got.Model == \"gemini-4-neon-high\", got %q", got.Model)
		}
		if got.Effort != "high" {
			t.Errorf("expected got.Effort == \"high\", got %q", got.Effort)
		}
		if agyReqEffort != "" {
			t.Errorf("expected agy provider.Request.Effort to be empty when omitted, got %q", agyReqEffort)
		}
	})

	t.Run("explicit neon model review with agy author preserves fallback to orthogonal reviewer", func(t *testing.T) {
		agyCalls := 0
		claudeCalls := 0
		codexCalls := 0

		r := &Runner{
			Providers: map[string]Executor{
				"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					claudeCalls++
					return provider.Result{Response: approval}
				}),
				"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					codexCalls++
					return provider.Result{Response: approval}
				}),
				"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					agyCalls++
					return provider.Result{Response: approval}
				}),
			},
		}

		got := r.Review(context.Background(), ReviewRequest{
			Request: Request{
				Prompt: "review with neon and excluded agy author",
				Dir:    workflowRepo(t),
				Model:  "neon",
			},
			Author: "agy",
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if got.ReturnCode != 0 {
			t.Errorf("expected got.ReturnCode == 0, got %d", got.ReturnCode)
		}
		if got.Provider == "agy" || got.Provider == "" {
			t.Errorf("expected got.Provider != \"agy\" and non-empty, got %q", got.Provider)
		}
		if agyCalls != 0 {
			t.Errorf("expected agyCalls == 0, got %d", agyCalls)
		}
		if claudeCalls+codexCalls == 0 {
			t.Errorf("expected at least one fallback reviewer call, got claude=%d codex=%d", claudeCalls, codexCalls)
		}
	})
}

func TestDualNeonDeepBranchesAndSynthesis(t *testing.T) {
	t.Run("deep tier dual with synthesis", func(t *testing.T) {
		executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
			return provider.Result{Response: "dual perspective content"}
		})

		r := &Runner{
			Providers: map[string]Executor{
				"claude": executor,
				"codex":  executor,
				"agy":    executor,
			},
		}

		got := r.Dual(context.Background(), DualRequest{
			Request: Request{
				Prompt: "dual deep evaluation",
				Tier:   "deep",
			},
			Synthesize: true,
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if got.Degraded {
			t.Fatalf("expected got.Degraded == false, got true (warnings: %v)", got.Warnings)
		}
		if len(got.Results) != 2 {
			t.Fatalf("expected len(got.Results) == 2, got %d", len(got.Results))
		}

		branchByProvider := make(map[string]Response)
		for _, res := range got.Results {
			branchByProvider[res.Provider] = res
		}

		claudeBranch, hasClaude := branchByProvider["claude"]
		if !hasClaude {
			t.Fatalf("expected claude branch, got results: %+v", got.Results)
		}
		if claudeBranch.Model != "claude-opus-5-5" {
			t.Errorf("expected claude model claude-opus-5-5, got %s", claudeBranch.Model)
		}

		codexBranch, hasCodex := branchByProvider["codex"]
		if !hasCodex {
			t.Fatalf("expected codex branch, got results: %+v", got.Results)
		}
		if codexBranch.Model != "gpt-6.3-astra" {
			t.Errorf("expected codex model gpt-6.3-astra, got %s", codexBranch.Model)
		}

		if got.Synthesis == nil {
			t.Fatal("expected got.Synthesis != nil, got nil")
		}
		if got.Synthesis.Provider != "agy" {
			t.Errorf("expected synthesis provider \"agy\", got %q", got.Synthesis.Provider)
		}
		if got.Synthesis.Model != "gemini-4-neon-high" {
			t.Errorf("expected synthesis model \"gemini-4-neon-high\", got %q", got.Synthesis.Model)
		}
	})

	t.Run("deep tier dual with claude disabled", func(t *testing.T) {
		cfg := provider.DefaultModelConfig()
		cfg.DisabledProviders = append(cfg.DisabledProviders, "claude")

		executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
			return provider.Result{Response: "branch content"}
		})

		r := &Runner{
			Config: &cfg,
			Providers: map[string]Executor{
				"claude": executor,
				"codex":  executor,
				"agy":    executor,
			},
		}

		got := r.Dual(context.Background(), DualRequest{
			Request: Request{
				Prompt: "dual deep evaluation",
				Tier:   "deep",
			},
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if len(got.Results) != 2 {
			t.Fatalf("expected len(got.Results) == 2, got %d", len(got.Results))
		}

		branchByProvider := make(map[string]Response)
		for _, res := range got.Results {
			branchByProvider[res.Provider] = res
		}

		codexBranch, hasCodex := branchByProvider["codex"]
		if !hasCodex {
			t.Fatalf("expected codex branch, got results: %+v", got.Results)
		}
		if codexBranch.Model != "gpt-6.3-astra" {
			t.Errorf("expected codex model gpt-6.3-astra, got %s", codexBranch.Model)
		}

		agyBranch, hasAGY := branchByProvider["agy"]
		if !hasAGY {
			t.Fatalf("expected agy branch, got results: %+v", got.Results)
		}
		if agyBranch.Model != "gemini-4-neon-high" {
			t.Errorf("expected agy model gemini-4-neon-high, got %s", agyBranch.Model)
		}
	})
}

func TestRefineNeonCriticEffortAndBuilderAutoTierCap(t *testing.T) {
	t.Run("explicit neon critic with omitted critic tier and effort", func(t *testing.T) {
		dir := workflowRepo(t)
		var criticReq provider.Request
		var mu sync.Mutex

		r := &Runner{
			Providers: map[string]Executor{
				"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						return provider.Result{Response: approval}
					}
					workflowWrite(t, dir, "main.go", "package main\nfunc main() {}\n")
					return provider.Result{Response: "built"}
				}),
				"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						mu.Lock()
						criticReq = req
						mu.Unlock()
						return provider.Result{Response: approval}
					}
					return provider.Result{Response: "built"}
				}),
			},
		}

		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{
				Prompt:   "implement something",
				Provider: "codex",
				Dir:      dir,
			},
			CriticModel: "neon",
			Verify:      []string{"true"},
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if got.Critic != "agy" {
			t.Fatalf("expected got.Critic == \"agy\", got %q", got.Critic)
		}
		mu.Lock()
		recReq := criticReq
		mu.Unlock()
		if recReq.Model != "gemini-4-neon-high" {
			t.Errorf("expected agy critic model \"gemini-4-neon-high\", got %q", recReq.Model)
		}
		if recReq.Effort != "high" {
			t.Errorf("expected agy critic effort \"high\", got %q", recReq.Effort)
		}
	})

	t.Run("explicit neon-medium critic", func(t *testing.T) {
		dir := workflowRepo(t)
		var criticReq provider.Request
		var mu sync.Mutex

		r := &Runner{
			Providers: map[string]Executor{
				"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						return provider.Result{Response: approval}
					}
					workflowWrite(t, dir, "main.go", "package main\nfunc main() {}\n")
					return provider.Result{Response: "built"}
				}),
				"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						mu.Lock()
						criticReq = req
						mu.Unlock()
						return provider.Result{Response: approval}
					}
					return provider.Result{Response: "built"}
				}),
			},
		}

		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{
				Prompt:   "implement something",
				Provider: "codex",
				Dir:      dir,
			},
			CriticModel: "neon-medium",
			Verify:      []string{"true"},
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if got.Critic != "agy" {
			t.Fatalf("expected got.Critic == \"agy\", got %q", got.Critic)
		}
		mu.Lock()
		recReq := criticReq
		mu.Unlock()
		if recReq.Model != "gemini-4-neon-medium" {
			t.Errorf("expected agy critic model \"gemini-4-neon-medium\", got %q", recReq.Model)
		}
		if recReq.Effort != "medium" {
			t.Errorf("expected agy critic effort \"medium\", got %q", recReq.Effort)
		}
	})

	t.Run("deep critic tier with claude disabled", func(t *testing.T) {
		cfg := provider.DefaultModelConfig()
		cfg.DisabledProviders = append(cfg.DisabledProviders, "claude")

		dir := workflowRepo(t)
		var builderReq, criticReq provider.Request
		var mu sync.Mutex

		r := &Runner{
			Config: &cfg,
			Providers: map[string]Executor{
				"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					return provider.Result{Response: approval}
				}),
				"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						return provider.Result{Response: approval}
					}
					mu.Lock()
					builderReq = req
					mu.Unlock()
					workflowWrite(t, dir, "main.go", "package main\nfunc main() {}\n")
					return provider.Result{Response: "built"}
				}),
				"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						mu.Lock()
						criticReq = req
						mu.Unlock()
						return provider.Result{Response: approval}
					}
					return provider.Result{Response: "built"}
				}),
			},
		}

		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{
				Prompt: "implement feature",
				Dir:    dir,
			},
			CriticTier: "deep",
			Verify:     []string{"true"},
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if got.Builder != "codex" {
			t.Errorf("expected got.Builder == \"codex\", got %q", got.Builder)
		}
		if got.Critic != "agy" {
			t.Errorf("expected got.Critic == \"agy\", got %q", got.Critic)
		}

		mu.Lock()
		recBuilder := builderReq
		recCritic := criticReq
		mu.Unlock()

		if recBuilder.Model != "gpt-6.2-sol" {
			t.Errorf("expected builder model \"gpt-6.2-sol\", got %q", recBuilder.Model)
		}
		if recCritic.Model != "gemini-4-neon-high" {
			t.Errorf("expected critic model \"gemini-4-neon-high\", got %q", recCritic.Model)
		}
		if recCritic.Effort != "high" {
			t.Errorf("expected critic effort \"high\", got %q", recCritic.Effort)
		}
	})

	t.Run("custom models json balanced tier agy mapping routes neon-high critic", func(t *testing.T) {
		cfg := provider.DefaultModelConfig()
		cfg.Tiers["balanced"]["agy"] = "gemini-4-neon-high"
		cfg.DisabledProviders = []string{"codex"}

		dir := workflowRepo(t)
		var criticReq provider.Request
		var mu sync.Mutex

		r := &Runner{
			Config: &cfg,
			Providers: map[string]Executor{
				"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						return provider.Result{Response: approval}
					}
					workflowWrite(t, dir, "main.go", "package main\nfunc main() {}\n")
					return provider.Result{Response: "built"}
				}),
				"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						mu.Lock()
						criticReq = req
						mu.Unlock()
						return provider.Result{Response: approval}
					}
					return provider.Result{Response: "built"}
				}),
			},
		}

		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{
				Prompt:   "implement feature with balanced agy neon critic",
				Provider: "claude",
				Dir:      dir,
			},
			Verify: []string{"true"},
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if got.Critic != "agy" {
			t.Fatalf("expected got.Critic == \"agy\", got %q", got.Critic)
		}
		mu.Lock()
		recReq := criticReq
		mu.Unlock()
		if recReq.Model != "gemini-4-neon-high" {
			t.Errorf("expected agy critic model \"gemini-4-neon-high\", got %q", recReq.Model)
		}
		if recReq.Effort != "high" {
			t.Errorf("expected agy critic effort \"high\", got %q", recReq.Effort)
		}
	})

	t.Run("custom agy alias reviewer routes neon-high critic", func(t *testing.T) {
		cfg := provider.DefaultModelConfig()
		agyPM := cfg.ProviderModels["agy"]
		if agyPM.Aliases == nil {
			agyPM.Aliases = make(map[string]string)
		}
		agyPM.Aliases["reviewer"] = "gemini-4-neon-high"
		cfg.ProviderModels["agy"] = agyPM

		dir := workflowRepo(t)
		var criticReq provider.Request
		var mu sync.Mutex

		r := &Runner{
			Config: &cfg,
			Providers: map[string]Executor{
				"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						return provider.Result{Response: approval}
					}
					workflowWrite(t, dir, "main.go", "package main\nfunc main() {}\n")
					return provider.Result{Response: "built"}
				}),
				"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						mu.Lock()
						criticReq = req
						mu.Unlock()
						return provider.Result{Response: approval}
					}
					return provider.Result{Response: "built"}
				}),
			},
		}

		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{
				Prompt:   "implement feature with custom reviewer alias",
				Provider: "codex",
				Dir:      dir,
			},
			CriticModel: "reviewer",
			Verify:      []string{"true"},
		})

		if !got.OK {
			t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
		}
		if got.Critic != "agy" {
			t.Fatalf("expected got.Critic == \"agy\", got %q", got.Critic)
		}
		mu.Lock()
		recReq := criticReq
		mu.Unlock()
		if recReq.Model != "gemini-4-neon-high" {
			t.Errorf("expected agy critic model \"gemini-4-neon-high\", got %q", recReq.Model)
		}
		if recReq.Effort != "high" {
			t.Errorf("expected agy critic effort \"high\", got %q", recReq.Effort)
		}
	})

	t.Run("builder auto tier cap on complex prompt", func(t *testing.T) {

		testCases := []struct {
			name      string
			tier      string
			wantModel string
		}{
			{
				name:      "omitted tier capped at balanced",
				tier:      "",
				wantModel: "claude-sonnet-5-5",
			},
			{
				name:      "auto tier capped at balanced",
				tier:      "auto",
				wantModel: "claude-sonnet-5-5",
			},
			{
				name:      "explicit deep tier uncapped",
				tier:      "deep",
				wantModel: "claude-opus-5-5",
			},
		}

		for _, tc := range testCases {
			t.Run(tc.name, func(t *testing.T) {
				dir := workflowRepo(t)
				var builderReq provider.Request
				var mu sync.Mutex

				r := &Runner{
					Providers: map[string]Executor{
						"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
							if req.Schema != nil {
								return provider.Result{Response: approval}
							}
							mu.Lock()
							builderReq = req
							mu.Unlock()
							workflowWrite(t, dir, "main.go", "package main\nfunc main() {}\n")
							return provider.Result{Response: "built"}
						}),
						"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
							return provider.Result{Response: approval}
						}),
						"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
							return provider.Result{Response: approval}
						}),
					},
				}

				got := r.Refine(context.Background(), RefineRequest{
					Request: Request{
						Prompt:   "implement distributed consensus algorithm",
						Provider: "claude",
						Tier:     tc.tier,
						Dir:      dir,
					},
					Verify: []string{"true"},
				})

				if !got.OK {
					t.Fatalf("expected got.OK == true, got false (error: %s)", got.Error)
				}
				mu.Lock()
				recBuilder := builderReq
				mu.Unlock()
				if recBuilder.Model != tc.wantModel {
					t.Errorf("expected builder model %q, got %q", tc.wantModel, recBuilder.Model)
				}
			})
		}
	})
}

func TestRefineInvalidExplicitCriticBeforeBuilderCooldown(t *testing.T) {

	store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	now := time.Now()
	if err := store.Record(context.Background(), "claude", "*", quota.QuotaExhausted, "rate limit", now); err != nil {
		t.Fatal(err)
	}
	if err := store.Record(context.Background(), "codex", "*", quota.QuotaExhausted, "rate limit", now); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
		calls.Add(1)
		return provider.Result{Response: approval}
	})

	r := &Runner{
		Store: store,
		Providers: map[string]Executor{
			"claude": executor,
			"codex":  executor,
			"agy":    executor,
		},
	}

	testCases := []struct {
		criticModel string
		wantErr     string
	}{
		{criticModel: "argon", wantErr: "unsupported agy model"},
		{criticModel: "gemini-4-argon-high", wantErr: "unsupported agy model"},
		{criticModel: "flash-high", wantErr: "unsupported agy model"},
		{criticModel: "helium-high", wantErr: "is not allowed for critic role: only gemini-4-neon-* models are allowed"},
		{criticModel: "gemini-helium-high", wantErr: "is not allowed for critic role: only gemini-4-neon-* models are allowed"},
		{criticModel: "hydrogen-high", wantErr: "unsupported agy model"},
		{criticModel: "gemini-4-hydrogen-high", wantErr: "unsupported agy model"},
	}

	for _, tc := range testCases {
		t.Run(tc.criticModel, func(t *testing.T) {
			calls.Store(0)
			got := r.Refine(context.Background(), RefineRequest{
				Request: Request{
					Prompt:   "implement something",
					Provider: "claude",
					Dir:      workflowRepo(t),
				},
				CriticModel: tc.criticModel,
				Verify:      []string{"true"},
			})

			if got.OK {
				t.Fatalf("expected got.OK == false, got true")
			}
			if got.ReturnCode != 2 {
				t.Errorf("expected got.ReturnCode == 2, got %d", got.ReturnCode)
			}
			if got.StopReason != "contract_error" {
				t.Errorf("expected got.StopReason == \"contract_error\", got %q", got.StopReason)
			}
			if !strings.Contains(got.Error, tc.wantErr) {
				t.Errorf("expected got.Error to contain %q, got %q", tc.wantErr, got.Error)
			}
			if gotCalls := calls.Load(); gotCalls != 0 {
				t.Errorf("expected 0 executor calls, got %d", gotCalls)
			}
		})
	}

	t.Run("omitted agy provider distinguishes unavailable critic from invalid critic", func(t *testing.T) {
		cfg := provider.DefaultModelConfig()
		cfg.Providers = []string{"claude", "codex"}
		r := &Runner{
			Config:    &cfg,
			Store:     store,
			Providers: r.Providers,
		}

		calls.Store(0)
		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{
				Prompt:   "implement something",
				Provider: "claude",
				Dir:      workflowRepo(t),
			},
			CriticModel: "neon",
			Verify:      []string{"true"},
		})

		if got.OK {
			t.Fatalf("expected got.OK == false, got true")
		}
		if got.ReturnCode != 5 {
			t.Errorf("expected got.ReturnCode == 5, got %d", got.ReturnCode)
		}
		if got.StopReason != "no_orthogonal_provider" {
			t.Errorf("expected got.StopReason == \"no_orthogonal_provider\", got %q", got.StopReason)
		}
		if gotCalls := calls.Load(); gotCalls != 0 {
			t.Errorf("expected 0 executor calls, got %d", gotCalls)
		}

		invalidCases := []struct {
			criticModel string
			wantErr     string
		}{
			{criticModel: "helium-high", wantErr: "is not allowed for critic role: only gemini-4-neon-* models are allowed"},
			{criticModel: "hydrogen-high", wantErr: "unsupported agy model"},
			{criticModel: "flash-high", wantErr: "unsupported agy model"},
			{criticModel: "argon", wantErr: "unsupported agy model"},
		}

		for _, tc := range invalidCases {
			t.Run(tc.criticModel, func(t *testing.T) {
				calls.Store(0)
				got := r.Refine(context.Background(), RefineRequest{
					Request: Request{
						Prompt:   "implement something",
						Provider: "claude",
						Dir:      workflowRepo(t),
					},
					CriticModel: tc.criticModel,
					Verify:      []string{"true"},
				})

				if got.OK {
					t.Fatalf("expected got.OK == false, got true")
				}
				if got.ReturnCode != 2 {
					t.Errorf("expected got.ReturnCode == 2, got %d", got.ReturnCode)
				}
				if got.StopReason != "contract_error" {
					t.Errorf("expected got.StopReason == \"contract_error\", got %q", got.StopReason)
				}
				if !strings.Contains(got.Error, tc.wantErr) {
					t.Errorf("expected got.Error to contain %q, got %q", tc.wantErr, got.Error)
				}
				if gotCalls := calls.Load(); gotCalls != 0 {
					t.Errorf("expected 0 executor calls, got %d", gotCalls)
				}
			})
		}
	})
}

func TestDualNeonFallbackOwnership(t *testing.T) {

	sandboxes := []string{"read-only", "workspace-write"}
	spareFailsOptions := []bool{false, true}

	for _, sb := range sandboxes {
		for _, sf := range spareFailsOptions {
			t.Run(fmt.Sprintf("%s_spareFails=%v", sb, sf), func(t *testing.T) {
				var agyCalls atomic.Int32
				var arrived atomic.Int32
				gate := make(chan struct{})

				executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					family, _ := router.ProviderFamily(req.Model)
					if family == "claude" || family == "codex" {
						if sb == "read-only" {
							if arrived.Add(1) == 2 {
								close(gate)
							} else {
								<-gate
							}
						}
						return provider.Result{
							ReturnCode: 1,
							TokensUsed: 5,
							Error:      &provider.Error{Class: quota.QuotaExhausted, Err: context.DeadlineExceeded},
						}
					}
					if family == "agy" {
						agyCalls.Add(1)
						if sf {
							return provider.Result{
								ReturnCode: 1,
								TokensUsed: 5,
								Error:      &provider.Error{Class: quota.QuotaExhausted, Err: context.DeadlineExceeded},
							}
						}
						return provider.Result{
							ReturnCode: 0,
							TokensUsed: 5,
							Response:   "agy neon success",
						}
					}
					return provider.Result{Response: "other"}
				})

				store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
				r := &Runner{
					Store: store,
					Providers: map[string]Executor{
						"claude": executor,
						"codex":  executor,
						"agy":    executor,
					},
				}

				dir := ""
				if sb == "workspace-write" {
					dir = workflowRepo(t)
				}
				got := r.Dual(context.Background(), DualRequest{
					Request: Request{
						Prompt:  "dual deep evaluation",
						Tier:    "deep",
						Sandbox: sb,
						Dir:     dir,
					},
				})

				if gotCalls := agyCalls.Load(); gotCalls != 1 {
					t.Fatalf("expected agyCalls == 1, got %d", gotCalls)
				}

				if len(got.Results) != 2 {
					t.Fatalf("expected len(got.Results) == 2, got %d", len(got.Results))
				}

				branch0HasAGY := false
				for _, att := range got.Results[0].Attempts {
					if att.Provider == "agy" {
						branch0HasAGY = true
						if att.Model != "gemini-4-neon-high" {
							t.Errorf("expected agy attempt model gemini-4-neon-high, got %s", att.Model)
						}
					}
				}

				branch1HasAGY := false
				for _, att := range got.Results[1].Attempts {
					if att.Provider == "agy" {
						branch1HasAGY = true
						if att.Model != "gemini-4-neon-high" {
							t.Errorf("expected agy attempt model gemini-4-neon-high, got %s", att.Model)
						}
					}
				}

				if branch0HasAGY == branch1HasAGY {
					t.Fatalf("expected agy in exactly one branch's attempts, got branch0=%v branch1=%v", branch0HasAGY, branch1HasAGY)
				}

				if !sf {
					if got.OK {
						t.Errorf("expected got.OK == false, got true")
					}
					if got.TotalTokens != 15 {
						t.Errorf("expected TotalTokens == 15, got %d", got.TotalTokens)
					}
					var winningBranch, failingBranch Response
					if branch0HasAGY {
						winningBranch, failingBranch = got.Results[0], got.Results[1]
					} else {
						winningBranch, failingBranch = got.Results[1], got.Results[0]
					}
					if !winningBranch.OK {
						t.Errorf("expected winning branch OK == true, got false")
					}
					if winningBranch.Provider != "agy" || winningBranch.Model != "gemini-4-neon-high" {
						t.Errorf("expected winning branch agy/gemini-4-neon-high, got %s/%s", winningBranch.Provider, winningBranch.Model)
					}
					if failingBranch.OK {
						t.Errorf("expected failing branch OK == false, got true")
					}
				} else {
					if got.OK {
						t.Errorf("expected got.OK == false, got true")
					}
					if got.TotalTokens != 15 {
						t.Errorf("expected TotalTokens == 15, got %d", got.TotalTokens)
					}
					if got.Results[0].OK || got.Results[1].OK {
						t.Errorf("expected both branches to fail, got r0=%v, r1=%v", got.Results[0].OK, got.Results[1].OK)
					}
				}
			})
		}
	}
}

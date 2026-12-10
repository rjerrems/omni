package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
)

func TestRefineRestoresSafeSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name          string
		cancelPhase   string
		cancelBuilder int
		verifyFails   bool
		wantState     string
		wantCode      int
	}{
		{"initial verification failure", "", 0, true, "original", 3},
		{"cancel after initial build", "build", 0, false, "original", 130},
		{"cancel during self repair", "", 2, true, "original", 130},
		{"cancel after remediation", "remediate", 0, false, "verified", 130},
		{"cancel during remediation", "", 2, false, "verified", 130},
		{"remediation verification failure", "", 0, false, "verified", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := workflowRepo(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			builds := 0
			r := &Runner{Providers: map[string]Executor{
				"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
					builds++
					state := "verified"
					if builds > 1 || tc.verifyFails {
						state = "unverified"
					}
					workflowWrite(t, dir, "main.go", state)
					workflowWrite(t, dir, "builder_test.go", "builder test changes")
					if builds == tc.cancelBuilder {
						cancel()
					}
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					return provider.Result{Response: revision}
				}),
			}}
			got := r.Refine(ctx, RefineRequest{
				Request: Request{
					Prompt: "build", Provider: "claude", Dir: dir,
					Progress: func(event Event) error {
						if event.Phase == tc.cancelPhase && event.State == "end" {
							cancel()
						}
						return nil
					},
				},
				Verify:    []string{`printf 'verification test changes' > verify_test.go; test "$(cat main.go)" = verified`},
				MaxRounds: 1,
			})
			if got.OK || got.ReturnCode != tc.wantCode {
				t.Fatalf("Refine() = %+v, want code %d", got, tc.wantCode)
			}
			data, err := os.ReadFile(filepath.Join(dir, "main.go"))
			if err != nil || string(data) != tc.wantState {
				t.Fatalf("main.go = %q, %v; want %q", data, err, tc.wantState)
			}
			if !slices.Contains(got.TestFilesModified, "builder_test.go") {
				t.Errorf("TestFilesModified = %v, want builder_test.go", got.TestFilesModified)
			}
			if tc.cancelPhase != "build" && !slices.Contains(got.TestFilesModified, "verify_test.go") {
				t.Errorf("TestFilesModified = %v, want verify_test.go", got.TestFilesModified)
			}
			if tc.wantState == "original" {
				for _, path := range []string{"builder_test.go", "verify_test.go"} {
					if _, err := os.Stat(filepath.Join(dir, path)); !os.IsNotExist(err) {
						t.Errorf("%s remains after baseline rollback: %v", path, err)
					}
				}
			}
		})
	}
}

func TestRefineVerificationTimeoutRestoresBaseline(t *testing.T) {
	dir := workflowRepo(t)
	r := &Runner{Providers: map[string]Executor{
		"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
			workflowWrite(t, dir, "main.go", "unverified")
			return provider.Result{Response: "built"}
		}),
		"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
			t.Error("critic ran after verification timeout")
			return provider.Result{Response: approval}
		}),
	}}
	got := r.Refine(context.Background(), RefineRequest{
		Request: Request{Prompt: "build", Provider: "claude", Dir: dir, PhaseTimeout: 500 * time.Millisecond},
		Verify:  []string{"printf changed > timeout_test.go; sleep 30"},
	})
	if got.ReturnCode != 124 || got.StopReason != "timeout" || !slices.Contains(got.TestFilesModified, "timeout_test.go") {
		t.Fatalf("Refine() = %+v, want timeout and changed test disclosure", got)
	}
	data, err := os.ReadFile(filepath.Join(dir, "main.go"))
	if err != nil || string(data) != "original" {
		t.Fatalf("main.go = %q, %v; want original", data, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "timeout_test.go")); !os.IsNotExist(err) {
		t.Fatalf("verification mutation remains after rollback: %v", err)
	}
}

func TestRefineRollbackFailure(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancelled=%v", cancelled), func(t *testing.T) {
			dir := workflowRepo(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			executor := executorFunc(func(context.Context, provider.Request) provider.Result {
				workflowWrite(t, dir, "main.go", "unverified")
				return provider.Result{Response: "built"}
			})
			r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor}}
			got := r.Refine(ctx, RefineRequest{Request: Request{
				Prompt: "build", Provider: "claude", Dir: dir,
				Progress: func(event Event) error {
					if event.Phase != "build" || event.State != "end" {
						return nil
					}
					// Make Git unavailable only after the baseline and attempt
					// snapshots exist, forcing final restoration to fail.
					if err := os.Rename(filepath.Join(dir, ".git"), filepath.Join(t.TempDir(), "saved-git")); err != nil {
						t.Fatal(err)
					}
					if cancelled {
						cancel()
					}
					return fmt.Errorf("stop after build")
				},
			}})
			if got.OK || got.ReturnCode != 2 || got.StopReason != StopReasonRollbackFailed || !got.RollbackFailed {
				t.Fatalf("Refine() = %+v, want rollback_failed with RollbackFailed=true", got)
			}
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("json.Marshal(got) = %v", err)
			}
			if !strings.Contains(string(encoded), `"rollback_failed":true`) {
				t.Fatalf("marshaled JSON = %s, want %q", encoded, `"rollback_failed":true`)
			}
		})
	}
}

func TestRefinePreflightDisabledCriticAndDegraded(t *testing.T) {
	t.Run("rejects disabled critic in r.Config", func(t *testing.T) {
		dir := workflowRepo(t)
		cfg := provider.ActiveModelConfig()
		cfg.DisabledProviders = []string{"codex"}
		r := &Runner{
			Config: &cfg,
			Providers: map[string]Executor{
				"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					return provider.Result{Response: approval}
				}),
			},
		}
		got := r.Refine(context.Background(), RefineRequest{
			Request:     Request{Prompt: "build", Provider: "claude", Dir: dir},
			CriticModel: "gpt-5.4",
			Verify:      []string{"true"},
		})
		if got.OK || got.ReturnCode != 2 {
			t.Fatalf("Refine() = %+v, want return code 2 for disabled critic", got)
		}
		if got.Degraded {
			t.Fatalf("expected Degraded=false on preflight rejection, got true")
		}
	})

	t.Run("rejects disabled valid critic model in r.Config", func(t *testing.T) {
		dir := workflowRepo(t)
		cfg := provider.ActiveModelConfig()
		cfg.DisabledProviders = []string{"codex"}
		r := &Runner{
			Config: &cfg,
			Providers: map[string]Executor{
				"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					return provider.Result{Response: approval}
				}),
			},
		}
		got := r.Refine(context.Background(), RefineRequest{
			Request:     Request{Prompt: "build", Provider: "claude", Dir: dir},
			CriticModel: "gpt-6-astra",
			Verify:      []string{"true"},
		})
		if got.OK || got.ReturnCode != int(ExitContractError) {
			t.Fatalf("Refine() = %+v, want return code %d for disabled critic", got, ExitContractError)
		}
		if got.Degraded {
			t.Fatalf("expected Degraded=false on preflight rejection, got true")
		}
	})

	t.Run("honors custom model alias in r.Config", func(t *testing.T) {
		dir := workflowRepo(t)
		cfg := provider.ActiveModelConfig()
		cfg.ProviderModels["codex"] = provider.ProviderModelConfig{
			DefaultModel:  "custom-codex-alias",
			AllowedModels: []string{"custom-codex-alias"},
		}
		cfg.Tiers["balanced"]["codex"] = "custom-codex-alias"
		r := &Runner{
			Config: &cfg,
			Providers: map[string]Executor{
				"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
					workflowWrite(t, dir, "main.go", "updated")
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					if req.Model != "custom-codex-alias" {
						t.Errorf("critic model = %q, want custom-codex-alias", req.Model)
					}
					return provider.Result{Response: approval}
				}),
			},
		}
		got := r.Refine(context.Background(), RefineRequest{
			Request:     Request{Prompt: "build", Provider: "claude", Dir: dir},
			CriticModel: "custom-codex-alias",
			Verify:      []string{"true"},
		})
		if !got.OK || got.CriticModel != "custom-codex-alias" {
			t.Fatalf("Refine() = %+v, want OK and CriticModel=custom-codex-alias", got)
		}
	})

	t.Run("sets post-preflight Degraded when Verify is empty", func(t *testing.T) {
		dir := workflowRepo(t)
		r := &Runner{
			Providers: map[string]Executor{
				"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
					workflowWrite(t, dir, "main.go", "updated")
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					return provider.Result{Response: approval}
				}),
			},
		}
		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{Prompt: "build", Provider: "claude", Dir: dir},
		})
		if !got.OK || !got.Degraded {
			t.Fatalf("Refine() = %+v, want OK=true and Degraded=true", got)
		}
	})
}

func TestRefinePreflightAutoBuilderExcludesExplicitCritic(t *testing.T) {
	dir := workflowRepo(t)
	r := &Runner{
		Providers: map[string]Executor{
			"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
				workflowWrite(t, dir, "main.go", "updated")
				return provider.Result{Response: "built"}
			}),
			"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
				return provider.Result{Response: approval}
			}),
		},
	}
	got := r.Refine(context.Background(), RefineRequest{
		Request:     Request{Prompt: "build", Dir: dir},
		CriticModel: "gpt-5.4",
		Verify:      []string{"true"},
	})
	if !got.OK || got.Builder != "claude" || got.Critic != "codex" {
		t.Fatalf("Refine() = %+v, want OK=true, Builder=claude, Critic=codex", got)
	}
}

func TestRefineBuilderRequestErrorPropagation(t *testing.T) {
	t.Run("propagates ResolveAGYModelWithConfig error", func(t *testing.T) {
		s := &refinement{
			runner:       &Runner{},
			req:          RefineRequest{Request: Request{Effort: "high"}},
			out:          RefineResponse{Builder: "agy"},
			builderModel: "invalid-agy-model",
		}
		_, err := s.builderRequest(context.Background(), "remediate", 1)
		if err == nil || !strings.Contains(err.Error(), "resolve agy builder model") {
			t.Fatalf("builderRequest() error = %v, want resolve agy builder model error", err)
		}
		if errors.Unwrap(err) == nil {
			t.Fatalf("builderRequest() error = %v, want wrapped underlying error", err)
		}
	})

	t.Run("propagates Store.Snapshot error", func(t *testing.T) {
		s := &refinement{
			runner: &Runner{Store: &quota.Store{Path: t.TempDir()}},
			req:    RefineRequest{Request: Request{Effort: "low"}},
			out:    RefineResponse{Builder: "agy"},
		}
		_, err := s.builderRequest(context.Background(), "remediate", 1)
		if err == nil || !strings.Contains(err.Error(), "snapshot quota state") {
			t.Fatalf("builderRequest() error = %v, want snapshot quota state error", err)
		}
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			t.Fatalf("builderRequest() error = %v, want wrapped *os.PathError", err)
		}
	})

	t.Run("self-repair aborts on Store.Snapshot error without invoking builder", func(t *testing.T) {
		dir := workflowRepo(t)
		storePath := filepath.Join(t.TempDir(), "quota.json")
		builderCalls := 0
		r := &Runner{
			Store: &quota.Store{Path: storePath},
			Providers: map[string]Executor{
				"agy": executorFunc(func(context.Context, provider.Request) provider.Result {
					builderCalls++
					workflowWrite(t, dir, "main.go", "updated")
					if err := os.WriteFile(storePath, []byte("{invalid"), 0600); err != nil {
						t.Fatalf("WriteFile(%s) = %v", storePath, err)
					}
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					return provider.Result{Response: approval}
				}),
			},
		}
		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{Prompt: "build", Provider: "agy", Dir: dir},
			Verify:  []string{"false"},
		})
		if got.OK || got.ReturnCode != int(ExitContractError) {
			t.Fatalf("Refine() = %+v, want return code %d", got, ExitContractError)
		}
		if !strings.Contains(got.Error, "snapshot quota state") || !strings.Contains(got.Error, "decode quota ledger") {
			t.Fatalf("Refine() error = %q, want wrapped snapshot quota state error", got.Error)
		}
		if builderCalls != 1 {
			t.Fatalf("builderCalls = %d, want 1 (no self-repair builder invocation)", builderCalls)
		}
	})

	t.Run("remediation aborts on Store.Snapshot error without invoking builder", func(t *testing.T) {
		dir := workflowRepo(t)
		storePath := filepath.Join(t.TempDir(), "quota.json")
		builderCalls := 0
		r := &Runner{
			Store: &quota.Store{Path: storePath},
			Providers: map[string]Executor{
				"agy": executorFunc(func(context.Context, provider.Request) provider.Result {
					builderCalls++
					workflowWrite(t, dir, "main.go", "updated")
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					if err := os.WriteFile(storePath, []byte("{invalid"), 0600); err != nil {
						t.Fatalf("WriteFile(%s) = %v", storePath, err)
					}
					return provider.Result{Response: revision}
				}),
			},
		}
		got := r.Refine(context.Background(), RefineRequest{
			Request:   Request{Prompt: "build", Provider: "agy", Dir: dir},
			Verify:    []string{"true"},
			MaxRounds: 1,
		})
		if got.OK || got.ReturnCode != int(ExitContractError) {
			t.Fatalf("Refine() = %+v, want return code %d", got, ExitContractError)
		}
		if !strings.Contains(got.Error, "snapshot quota state") || !strings.Contains(got.Error, "decode quota ledger") {
			t.Fatalf("Refine() error = %q, want wrapped snapshot quota state error", got.Error)
		}
		if builderCalls != 1 {
			t.Fatalf("builderCalls = %d, want 1 (no remediation builder invocation)", builderCalls)
		}
	})
}

func TestRefineResponsePopulatesModelsAndFindings(t *testing.T) {
	dir := workflowRepo(t)
	var builderModel, criticModel string
	r := &Runner{
		Providers: map[string]Executor{
			"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				builderModel = req.Model
				workflowWrite(t, dir, "main.go", "updated")
				return provider.Result{Response: "built"}
			}),
			"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				criticModel = req.Model
				return provider.Result{Response: revision}
			}),
		},
	}
	got := r.Refine(context.Background(), RefineRequest{
		Request:   Request{Prompt: "build", Provider: "claude", Dir: dir},
		Verify:    []string{"true"},
		MaxRounds: 0,
	})
	if got.OK || got.StopReason != StopReasonMaxRounds {
		t.Fatalf("Refine() = %+v, want StopReasonMaxRounds", got)
	}
	if got.Builder != "claude" {
		t.Fatalf("Builder = %q, want %q", got.Builder, "claude")
	}
	if got.BuilderModel == "" || got.BuilderModel != builderModel {
		t.Fatalf("BuilderModel = %q, want non-empty %q", got.BuilderModel, builderModel)
	}
	if got.Critic != "codex" {
		t.Fatalf("Critic = %q, want %q", got.Critic, "codex")
	}
	if got.CriticModel == "" || got.CriticModel != criticModel {
		t.Fatalf("CriticModel = %q, want non-empty %q", got.CriticModel, criticModel)
	}
	if len(got.Findings) != 1 || got.Findings[0].ID != "F1" || got.Findings[0].Title != "incorrect result" {
		t.Fatalf("expected Findings to contain F1 report item, got %+v", got.Findings)
	}
	if len(got.UnresolvedFindings) != 1 || got.UnresolvedFindings[0].ID != "F1" {
		t.Fatalf("expected UnresolvedFindings to contain F1, got %+v", got.UnresolvedFindings)
	}

	t.Run("builder fails after model selection", func(t *testing.T) {
		dir := workflowRepo(t)
		var wantModel string
		r := &Runner{
			Providers: map[string]Executor{
				"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					wantModel = req.Model
					return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: quota.TransientExecError, Err: errors.New("builder failed")}}
				}),
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					return provider.Result{Response: approval}
				}),
			},
		}
		res := r.Refine(context.Background(), RefineRequest{
			Request: Request{Prompt: "build", Provider: "claude", Dir: dir, NoFallback: true},
			Verify:  []string{"true"},
		})
		if res.OK || res.Builder != "claude" || res.BuilderModel == "" || res.BuilderModel != wantModel {
			t.Fatalf("Refine() = %+v, want Builder=claude BuilderModel=%q", res, wantModel)
		}
	})

	t.Run("critic end callback cancels after valid report", func(t *testing.T) {
		dir := workflowRepo(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var wantCriticModel string
		r := &Runner{
			Providers: map[string]Executor{
				"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
					workflowWrite(t, dir, "main.go", "updated")
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					wantCriticModel = req.Model
					return provider.Result{Response: revision}
				}),
			},
		}
		res := r.Refine(ctx, RefineRequest{
			Request: Request{
				Prompt: "build", Provider: "claude", Dir: dir,
				Progress: func(ev Event) error {
					if ev.Phase == "critic" && ev.State == "end" {
						cancel()
					}
					return nil
				},
			},
			Verify:    []string{"true"},
			MaxRounds: 1,
		})
		if res.OK || res.ReturnCode != int(ExitInterrupted) {
			t.Fatalf("Refine() = %+v, want ExitInterrupted", res)
		}
		if res.Critic != "codex" || res.CriticModel == "" || res.CriticModel != wantCriticModel {
			t.Fatalf("Critic=%q CriticModel=%q, want codex and %q", res.Critic, res.CriticModel, wantCriticModel)
		}
		if len(res.Findings) != 1 || res.Findings[0].ID != "F1" || len(res.UnresolvedFindings) != 1 {
			t.Fatalf("expected Findings and UnresolvedFindings retained on cancel, got findings=%+v unresolved=%+v", res.Findings, res.UnresolvedFindings)
		}
	})

	t.Run("critic fails after model selection", func(t *testing.T) {
		dir := workflowRepo(t)
		var wantCriticModel string
		r := &Runner{
			Providers: map[string]Executor{
				"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
					workflowWrite(t, dir, "main.go", "updated")
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					wantCriticModel = req.Model
					return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: quota.TransientExecError, Err: errors.New("critic failed")}}
				}),
			},
		}
		res := r.Refine(context.Background(), RefineRequest{
			Request:     Request{Prompt: "build", Provider: "claude", Dir: dir},
			CriticModel: "gpt-6-astra",
			Verify:      []string{"true"},
		})
		if res.OK || res.Critic != "codex" || res.CriticModel == "" || res.CriticModel != wantCriticModel {
			t.Fatalf("Refine() = %+v, want Critic=codex CriticModel=%q", res, wantCriticModel)
		}
	})

	t.Run("remediation updates BuilderModel on AGY effort change", func(t *testing.T) {
		dir := workflowRepo(t)
		var models []string
		criticCalls := 0
		r := &Runner{
			Providers: map[string]Executor{
				"agy": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					models = append(models, req.Model)
					workflowWrite(t, dir, "main.go", fmt.Sprintf("updated-%d", len(models)))
					return provider.Result{Response: "built"}
				}),
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					criticCalls++
					if criticCalls == 1 {
						return provider.Result{Response: revision}
					}
					return provider.Result{Response: approval}
				}),
			},
		}
		res := r.Refine(context.Background(), RefineRequest{
			Request:   Request{Prompt: "build", Provider: "agy", Dir: dir, Tier: "fast"},
			Verify:    []string{"true"},
			MaxRounds: 1,
		})
		if !res.OK {
			t.Fatalf("Refine() = %+v, want OK", res)
		}
		if len(models) != 2 || models[0] == models[1] {
			t.Fatalf("expected AGY remediation to change model, got %v", models)
		}
		if res.BuilderModel != models[1] {
			t.Fatalf("BuilderModel = %q, want updated remediation model %q", res.BuilderModel, models[1])
		}
	})
}

func TestRefinePreflightAndBudgets(t *testing.T) {
	for _, tc := range []struct {
		name            string
		strict, blocked bool
		budget          int
		code            int
		calls           int
	}{
		{"strict sandbox lacks orthogonal family", true, false, 0, 5, 0},
		{"cooldown lacks orthogonal family", false, true, 0, 5, 0},
		{"budget exhausted before critic", false, false, 10, 4, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			executor := executorFunc(func(context.Context, provider.Request) provider.Result {
				calls++
				return provider.Result{Response: "built", TokensUsed: 10}
			})
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if tc.blocked {
				for _, family := range []string{"claude", "agy"} {
					if err := store.Record(context.Background(), family, "*", quota.QuotaExhausted, "", time.Now()); err != nil {
						t.Fatal(err)
					}
				}
			}
			r := &Runner{Store: store, Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
			got := r.Refine(context.Background(), RefineRequest{Request: Request{Prompt: "implement", Dir: workflowRepo(t), Sandbox: "workspace-write", StrictSandbox: tc.strict, MaxTokens: tc.budget}})
			if got.ReturnCode != tc.code || calls != tc.calls {
				t.Fatalf("got %+v calls %d; want code %d calls %d", got, calls, tc.code, tc.calls)
			}
		})
	}
}

func TestRefinePreflightRejectsForcedSoleCritic(t *testing.T) {
	for _, tc := range []struct {
		name       string
		provider   string
		model      string
		noFallback bool
		wantCode   int
		wantCalls  int
	}{
		{name: "forced no-fallback sole critic", provider: "codex", noFallback: true, wantCode: 5, wantCalls: 0},
		{name: "pinned model sole critic", model: "gpt-6.1-sol", wantCode: 5, wantCalls: 0},
		{name: "preferred sole critic with fallback reserves critic and builds with agy", provider: "codex", noFallback: false, wantCode: 0, wantCalls: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := store.Record(context.Background(), "claude", "*", quota.QuotaExhausted, "", time.Now()); err != nil {
				t.Fatal(err)
			}
			dir := workflowRepo(t)
			calls := 0
			exec := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				calls++
				if req.Schema != nil {
					return provider.Result{Response: approval}
				}
				workflowWrite(t, dir, "main.go", "built")
				return provider.Result{Response: "built"}
			})
			r := &Runner{
				Store: store,
				Providers: map[string]Executor{
					"codex": exec,
					"agy":   exec,
				},
			}
			got := r.Refine(context.Background(), RefineRequest{
				Request: Request{
					Prompt:     "implement",
					Provider:   tc.provider,
					Model:      tc.model,
					NoFallback: tc.noFallback,
					Dir:        dir,
				},
				Verify: []string{"true"},
			})
			if got.ReturnCode != tc.wantCode {
				t.Errorf("got.ReturnCode = %d, want %d (result: %+v)", got.ReturnCode, tc.wantCode, got)
			}
			if calls != tc.wantCalls {
				t.Errorf("calls = %d, want %d", calls, tc.wantCalls)
			}
			if tc.wantCode == 0 {
				if got.Builder != "agy" {
					t.Errorf("got.Builder = %q, want agy", got.Builder)
				}
				if got.Critic != "codex" {
					t.Errorf("got.Critic = %q, want codex", got.Critic)
				}
			}
		})
	}
}

func TestRefineAGYCriticPreflightEffortCooldown(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	cfg.Roles.Critic = []string{"agy"}

	t.Run("automatic agy critic low effort blocked in preflight", func(t *testing.T) {
		store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		if err := store.Record(context.Background(), "agy", "gemini-4-neon-low", quota.RateLimited, "", time.Now()); err != nil {
			t.Fatal(err)
		}

		dir := workflowRepo(t)
		builderCalls := 0
		r := &Runner{
			Config: &cfg,
			Store:  store,
			Providers: map[string]Executor{
				"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					builderCalls++
					workflowWrite(t, dir, "main.go", "package main\nfunc main() {}\n")
					return provider.Result{Response: "built"}
				}),
				"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					return provider.Result{Response: approval}
				}),
			},
		}

		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{
				Prompt:   "implement",
				Provider: "claude",
				Model:    "sonnet",
				Dir:      dir,
			},
			CriticTier:   "deep",
			CriticEffort: "low",
			Verify:       []string{"true"},
		})
		if got.ReturnCode != 5 {
			t.Errorf("got.ReturnCode = %d, want 5 (response: %+v)", got.ReturnCode, got)
		}
		if builderCalls != 0 {
			t.Errorf("builderCalls = %d, want 0", builderCalls)
		}
	})

	t.Run("automatic agy critic low effort ignores high cooldown", func(t *testing.T) {
		store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		if err := store.Record(context.Background(), "agy", "gemini-4-neon-high", quota.RateLimited, "", time.Now()); err != nil {
			t.Fatal(err)
		}

		dir := workflowRepo(t)
		r := &Runner{
			Config: &cfg,
			Store:  store,
			Providers: map[string]Executor{
				"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					workflowWrite(t, dir, "main.go", "package main\nfunc main() {}\n")
					return provider.Result{Response: "built"}
				}),
				"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					return provider.Result{Response: approval}
				}),
			},
		}

		got := r.Refine(context.Background(), RefineRequest{
			Request: Request{
				Prompt:   "implement",
				Provider: "claude",
				Model:    "sonnet",
				Dir:      dir,
			},
			CriticTier:   "deep",
			CriticEffort: "low",
			Verify:       []string{"true"},
		})
		if !got.OK {
			t.Fatalf("Refine() failed: %+v", got)
		}
		if got.Critic != "agy" {
			t.Errorf("got.Critic = %q, want %q", got.Critic, "agy")
		}
		var criticAttempts []Attempt
		for _, att := range got.Attempts {
			if att.Role == "critic" {
				criticAttempts = append(criticAttempts, att)
			}
		}
		if len(criticAttempts) == 0 {
			t.Fatal("expected at least one critic attempt, got none")
		}
		for i, att := range criticAttempts {
			if att.Model != "gemini-4-neon-low" {
				t.Errorf("criticAttempts[%d].Model = %q, want %q", i, att.Model, "gemini-4-neon-low")
			}
		}
	})

	t.Run("explicit neon critic low effort checks neon-low in preflight", func(t *testing.T) {
		store1 := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		if err := store1.Record(context.Background(), "agy", "gemini-4-neon-low", quota.RateLimited, "", time.Now()); err != nil {
			t.Fatal(err)
		}

		dir1 := workflowRepo(t)
		builderCalls := 0
		r1 := &Runner{
			Config: &cfg,
			Store:  store1,
			Providers: map[string]Executor{
				"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					builderCalls++
					workflowWrite(t, dir1, "main.go", "package main\nfunc main() {}\n")
					return provider.Result{Response: "built"}
				}),
				"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					return provider.Result{Response: approval}
				}),
			},
		}

		got1 := r1.Refine(context.Background(), RefineRequest{
			Request: Request{
				Prompt:   "implement",
				Provider: "claude",
				Model:    "sonnet",
				Dir:      dir1,
			},
			CriticModel:  "neon",
			CriticEffort: "low",
			Verify:       []string{"true"},
		})
		if got1.ReturnCode != 5 {
			t.Errorf("got1.ReturnCode = %d, want 5 (response: %+v)", got1.ReturnCode, got1)
		}
		if builderCalls != 0 {
			t.Errorf("builderCalls = %d, want 0", builderCalls)
		}

		store2 := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		if err := store2.Record(context.Background(), "agy", "gemini-4-neon-high", quota.RateLimited, "", time.Now()); err != nil {
			t.Fatal(err)
		}

		dir2 := workflowRepo(t)
		r2 := &Runner{
			Config: &cfg,
			Store:  store2,
			Providers: map[string]Executor{
				"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					workflowWrite(t, dir2, "main.go", "package main\nfunc main() {}\n")
					return provider.Result{Response: "built"}
				}),
				"agy": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					return provider.Result{Response: approval}
				}),
			},
		}

		got2 := r2.Refine(context.Background(), RefineRequest{
			Request: Request{
				Prompt:   "implement",
				Provider: "claude",
				Model:    "sonnet",
				Dir:      dir2,
			},
			CriticModel:  "neon",
			CriticEffort: "low",
			Verify:       []string{"true"},
		})
		if !got2.OK {
			t.Fatalf("Refine() failed: %+v", got2)
		}
		var criticAttempts []Attempt
		for _, att := range got2.Attempts {
			if att.Role == "critic" {
				criticAttempts = append(criticAttempts, att)
			}
		}
		if len(criticAttempts) == 0 {
			t.Fatal("expected at least one critic attempt, got none")
		}
		for i, att := range criticAttempts {
			if att.Model != "gemini-4-neon-low" {
				t.Errorf("criticAttempts[%d].Model = %q, want %q", i, att.Model, "gemini-4-neon-low")
			}
		}
	})
}

func TestRefineFinishNormalizesRollbackFailed(t *testing.T) {
	for _, tc := range []struct {
		name           string
		ok             bool
		returnCode     int
		stopReason     string
		rollbackFailed bool
		initialErr     string
		wantErr        string
	}{
		{
			name:           "cancelled attempt rollback_failed with empty error",
			ok:             false,
			returnCode:     130,
			stopReason:     StopReasonRollbackFailed,
			rollbackFailed: true,
			initialErr:     "",
			wantErr:        "rollback failed",
		},
		{
			name:           "rollback_failed flag with cancellation stop_reason preserves error",
			ok:             true,
			returnCode:     124,
			stopReason:     "124",
			rollbackFailed: true,
			initialErr:     "attempt rollback failed: dirty index",
			wantErr:        "attempt rollback failed: dirty index",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()

			s := &refinement{}
			s.out.OK = tc.ok
			s.out.ReturnCode = tc.returnCode
			s.out.StopReason = tc.stopReason
			s.out.RollbackFailed = tc.rollbackFailed
			s.out.Error = tc.initialErr
			s.finish(ctx)

			if s.out.OK {
				t.Errorf("OK = true, want false")
			}
			if s.out.ReturnCode != int(ExitContractError) {
				t.Errorf("ReturnCode = %d, want %d", s.out.ReturnCode, ExitContractError)
			}
			if s.out.StopReason != StopReasonRollbackFailed {
				t.Errorf("StopReason = %q, want %q", s.out.StopReason, StopReasonRollbackFailed)
			}
			if !s.out.RollbackFailed {
				t.Errorf("RollbackFailed = false, want true")
			}
			if s.out.Error != tc.wantErr {
				t.Errorf("Error = %q, want %q", s.out.Error, tc.wantErr)
			}
		})
	}
}

func TestRefineAttemptRollbackFailureDuringCancellationWithSuccessfulFinalRestore(t *testing.T) {
	dir := workflowRepo(t)
	savedGit := filepath.Join(t.TempDir(), "saved-git")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var attemptReturnCode int
	var sawAttemptEnd bool
	executor := executorFunc(func(context.Context, provider.Request) provider.Result {
		workflowWrite(t, dir, "main.go", "unverified")
		if err := os.Rename(filepath.Join(dir, ".git"), savedGit); err != nil {
			t.Fatal(err)
		}
		cancel()
		return provider.Result{Response: "built", ReturnCode: 130}
	})
	r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor}}
	got := r.Refine(ctx, RefineRequest{Request: Request{
		Prompt:   "build",
		Provider: "claude",
		Dir:      dir,
		Progress: func(event Event) error {
			if event.Phase == "attempt" && event.State == "end" {
				sawAttemptEnd = true
				attemptReturnCode = event.ReturnCode
				if err := os.Rename(savedGit, filepath.Join(dir, ".git")); err != nil {
					return err
				}
			}
			return nil
		},
	}})

	if !sawAttemptEnd {
		t.Fatal("expected attempt end progress event")
	}
	if attemptReturnCode != 130 {
		t.Errorf("attemptReturnCode = %d, want 130", attemptReturnCode)
	}
	if len(got.Attempts) != 1 || got.Attempts[0].StopReason != StopReasonRollbackFailed {
		t.Fatalf("Attempts = %+v, want 1 attempt with StopReason=%q", got.Attempts, StopReasonRollbackFailed)
	}
	if got.OK {
		t.Errorf("OK = true, want false")
	}
	if got.ReturnCode != int(ExitContractError) {
		t.Errorf("ReturnCode = %d, want %d", got.ReturnCode, ExitContractError)
	}
	if got.StopReason != StopReasonRollbackFailed {
		t.Errorf("StopReason = %q, want %q", got.StopReason, StopReasonRollbackFailed)
	}
	if !got.RollbackFailed {
		t.Errorf("RollbackFailed = false, want true")
	}
	data, err := os.ReadFile(filepath.Join(dir, "main.go"))
	if err != nil || string(data) != "original" {
		t.Fatalf("main.go = %q, %v; want original after final restore", data, err)
	}
}

func TestRefineBuildEndProgressErrorPreservesProtectedPathViolation(t *testing.T) {
	dir := workflowRepo(t)
	r := &Runner{Providers: map[string]Executor{
		"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
			workflowWrite(t, dir, "AGENTS.md", "evil")
			workflowWrite(t, dir, "main.go", "modified")
			return provider.Result{Response: "ok"}
		}),
		"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
			return provider.Result{Response: `{"verdict":"pass","findings":[]}`}
		}),
	}}
	got := r.Refine(context.Background(), RefineRequest{
		Request: Request{
			Prompt:     "test",
			Provider:   "claude",
			NoFallback: true,
			Dir:        dir,
			Progress: func(event Event) error {
				if event.Phase == "build" && event.State == "end" {
					return errors.New("build end progress failed")
				}
				return nil
			},
		},
	})
	if got.OK || got.ReturnCode != int(ExitContractError) || got.StopReason != StopReasonProtectedPathViolation {
		t.Fatalf("got %+v, want ReturnCode=2 StopReason=%q", got, StopReasonProtectedPathViolation)
	}
	if !strings.Contains(got.Error, "build end progress failed") {
		t.Fatalf("Error = %q, want build end progress failed", got.Error)
	}
}

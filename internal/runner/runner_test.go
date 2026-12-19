package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/decision2"
	"github.com/rjerrems/omni/internal/ledger"
	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
	"github.com/rjerrems/omni/internal/workspace"
)

type executorFunc func(context.Context, provider.Request) provider.Result

func (f executorFunc) Execute(ctx context.Context, req provider.Request) provider.Result {
	return f(ctx, req)
}

func TestSpeedPropagation(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	dir := workflowRepo(t)
	executor := executorFunc(func(_ context.Context, req provider.Request) provider.Result {
		if req.Speed != "standard" {
			t.Errorf("provider speed = %q, want standard", req.Speed)
		}
		if req.Schema != nil {
			return provider.Result{Response: approval}
		}
		return provider.Result{Response: "ok"}
	})
	cfg := provider.DefaultModelConfig()
	r := &Runner{Config: &cfg, Providers: map[string]Executor{"claude": executor, "codex": executor}}
	req := Request{Prompt: "check the implementation", Dir: dir, Speed: " STANDARD "}
	ctx := context.Background()
	if got := r.Run(ctx, req); !got.OK {
		t.Fatalf("Run() = %+v", got)
	}
	if got := r.Review(ctx, ReviewRequest{Request: req, Dual: true}); !got.OK || len(got.Reports) != 2 {
		t.Fatalf("Review() = %+v", got)
	}
	if got := r.Refine(ctx, RefineRequest{Request: req}); !got.OK || len(got.Reports) != 1 {
		t.Fatalf("Refine() = %+v", got)
	}
	if got := r.Dual(ctx, DualRequest{Request: req}); !got.OK || len(got.Results) != 2 {
		t.Fatalf("Dual() = %+v", got)
	}
}

func TestCrossProviderQuotaFailover(t *testing.T) {
	for _, primary := range []string{"", "claude", "codex", "agy"} {
		t.Run("primary="+primary, func(t *testing.T) {
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			calls := 0
			executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				calls++
				if calls == 1 {
					return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: quota.QuotaExhausted, Err: fmt.Errorf("quota exhausted resets 3pm")}}
				}
				return provider.Result{Response: "answer", SessionID: "session", TokensUsed: 42}
			})
			r := &Runner{Store: store, Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
			result := r.Run(context.Background(), Request{Prompt: "hello", Provider: primary})
			if !result.OK || !result.FallbackUsed || len(result.Attempts) != 2 || result.Attempts[0].Provider == result.Attempts[1].Provider {
				t.Fatalf("result %+v", result)
			}
			state, err := store.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !state.Blocked(result.Attempts[0].Provider, result.Attempts[0].Model, time.Now()) {
				t.Fatal("quota not persisted")
			}
		})
	}
}

func TestNoFallbackAndContractErrors(t *testing.T) {
	for _, tc := range []struct {
		name       string
		noFallback bool
		class      quota.ErrorClass
	}{
		{"disabled", true, quota.QuotaExhausted}, {"contract", false, quota.ContractError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			executor := executorFunc(func(context.Context, provider.Request) provider.Result {
				calls++
				return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: tc.class, Err: fmt.Errorf("failure")}}
			})
			r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
			result := r.Run(context.Background(), Request{Prompt: "hello", Provider: "claude", NoFallback: tc.noFallback})
			if result.OK || calls != 1 || result.FallbackUsed {
				t.Fatalf("result %+v, calls %d", result, calls)
			}
		})
	}
}

func TestCancellationStopsFailover(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	calls := 0
	executor := executorFunc(func(context.Context, provider.Request) provider.Result {
		calls++
		cancel(proc.ErrTerminate)
		return provider.Result{ReturnCode: 143, Error: &provider.Error{Err: proc.ErrTerminate}}
	})
	r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
	result := r.Run(ctx, Request{Prompt: "hello"})
	if result.OK || result.ReturnCode != 143 || calls != 1 {
		t.Fatalf("result %+v calls %d", result, calls)
	}
}

func TestKnownQuotaSkipsPrimary(t *testing.T) {
	store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	if err := store.Record(context.Background(), "claude", "claude-sonnet-5-5", quota.QuotaExhausted, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Store: store, Providers: map[string]Executor{"codex": executorFunc(func(context.Context, provider.Request) provider.Result { return provider.Result{Response: "ok"} })}}
	result := r.Run(context.Background(), Request{Prompt: "hello", Provider: "claude"})
	if !result.OK || !result.FallbackUsed || result.Provider != "codex" || len(result.Attempts) != 1 {
		t.Fatalf("result %+v", result)
	}
}

func TestInvalidWorkingDirectoryDoesNotExecuteOrRecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		file bool
		dual bool
	}{
		{"missing directory single", false, false}, {"regular file single", true, false},
		{"missing directory dual", false, true}, {"regular file dual", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "invalid")
			if tc.file {
				if err := os.WriteFile(dir, []byte("file"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			calls := 0
			executor := executorFunc(func(context.Context, provider.Request) provider.Result { calls++; return provider.Result{} })
			r := &Runner{Store: store, Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
			req := Request{Prompt: "test", Dir: dir}
			if tc.dual {
				result := r.Dual(context.Background(), DualRequest{Request: req})
				if result.ReturnCode != 2 || result.OK || !strings.Contains(result.Error, "working directory") {
					t.Fatalf("result = %+v", result)
				}
			} else {
				result := r.Run(context.Background(), req)
				if result.ReturnCode != 2 || result.OK || len(result.Attempts) != 0 || !strings.Contains(result.Error, "working directory") {
					t.Fatalf("result = %+v", result)
				}
			}
			if calls != 0 {
				t.Fatalf("provider calls = %d, want 0", calls)
			}
			for _, path := range []string{store.Path, store.Path + ".lock"} {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("quota path %s touched: %v", path, err)
				}
			}
		})
	}
}

func TestRunnerAGYSubprocessEffort(t *testing.T) {
	for _, tc := range []struct {
		name          string
		req           Request
		wantModelArg  string
		wantEffortArg bool
		wantModel     string
	}{
		{
			name:          "model_hydrogen_effort_high",
			req:           Request{Prompt: "hi", Provider: "agy", Model: "hydrogen", Effort: "high", NoFallback: true},
			wantModelArg:  "gemini-4-hydrogen-high",
			wantEffortArg: false,
			wantModel:     "gemini-4-hydrogen-high",
		},
		{
			name:          "model_hydrogen_effort_xhigh",
			req:           Request{Prompt: "hi", Provider: "agy", Model: "hydrogen", Effort: "xhigh", NoFallback: true},
			wantModelArg:  "gemini-4-hydrogen-xhigh",
			wantEffortArg: false,
			wantModel:     "gemini-4-hydrogen-xhigh",
		},
		{
			name:          "default_model_effort_low",
			req:           Request{Prompt: "hi", Provider: "agy", Effort: "low", NoFallback: true},
			wantModelArg:  "gemini-4-hydrogen-low",
			wantEffortArg: false,
			wantModel:     "gemini-4-hydrogen-low",
		},
		{
			name:          "pinned_suffix_hydrogen_low_effort_high",
			req:           Request{Prompt: "hi", Provider: "agy", Model: "hydrogen-low", Effort: "high", NoFallback: true},
			wantModelArg:  "gemini-4-hydrogen-low",
			wantEffortArg: false,
			wantModel:     "gemini-4-hydrogen-low",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			argsFile := filepath.Join(dir, "args")
			scriptPath := filepath.Join(dir, "agy.sh")
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > '%s'\ncat >/dev/null\nprintf '%%s' '{\"result\":\"ok\"}'\n", argsFile)
			if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			r := &Runner{
				Providers: map[string]Executor{
					"agy": provider.AGY{Command: provider.Command{Path: scriptPath}},
				},
			}
			got := r.Run(context.Background(), tc.req)
			if !got.OK {
				t.Fatalf("Run() not OK: %+v", got)
			}
			if len(got.Attempts) != 1 {
				t.Fatalf("len(got.Attempts) = %d, want 1", len(got.Attempts))
			}
			if got.Attempts[0].Model != tc.wantModel {
				t.Errorf("got.Attempts[0].Model = %q, want %q", got.Attempts[0].Model, tc.wantModel)
			}
			argsBytes, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read args file: %v", err)
			}
			args := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
			var modelArg string
			hasEffortFlag := false
			for i := 0; i < len(args); i++ {
				if args[i] == "--model" && i+1 < len(args) {
					modelArg = args[i+1]
				}
				if args[i] == "--effort" {
					hasEffortFlag = true
				}
			}
			if modelArg != tc.wantModelArg {
				t.Errorf("subprocess --model = %q, want %q", modelArg, tc.wantModelArg)
			}
			if hasEffortFlag != tc.wantEffortArg {
				t.Errorf("subprocess hasEffortFlag = %v, want %v (args: %v)", hasEffortFlag, tc.wantEffortArg, args)
			}
		})
	}
}

func TestRunAGYOmittedEffortPreservesModelAndQuota(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tier      string
		model     string
		wantModel string
	}{
		{name: "balanced tier omitted effort", tier: "balanced", model: "", wantModel: "gemini-4-hydrogen-medium"},
		{name: "deep tier omitted effort", tier: "deep", model: "", wantModel: "gemini-4-neon-high"},
		{name: "neon-medium alias omitted effort", tier: "balanced", model: "neon-medium", wantModel: "gemini-4-neon-medium"},
		{name: "hydrogen alias omitted effort", tier: "balanced", model: "hydrogen", wantModel: "gemini-4-hydrogen-low"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := store.Record(context.Background(), "agy", "gemini-4-hydrogen-high", quota.RateLimited, "", time.Now()); err != nil {
				t.Fatalf("record quota cooldown: %v", err)
			}

			dir := workflowRepo(t)
			argsFile := filepath.Join(t.TempDir(), "args.txt")
			scriptPath := filepath.Join(t.TempDir(), "fake-agy.sh")
			script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\ncat >/dev/null\nprintf '{\"result\":\"ok\"}'\n", argsFile)
			if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}

			r := &Runner{
				Store: store,
				Providers: map[string]Executor{
					"agy": provider.AGY{Command: provider.Command{Path: scriptPath}},
				},
			}

			route, err := r.Route(context.Background(), Request{
				Prompt:     "implement",
				Provider:   "agy",
				Tier:       tc.tier,
				Model:      tc.model,
				NoFallback: true,
				Dir:        dir,
			})
			if err != nil {
				t.Fatalf("Route() failed: %v", err)
			}
			if len(route.Candidates) == 0 {
				t.Fatal("expected at least one candidate, got 0")
			}
			if route.Candidates[0].Model != tc.wantModel {
				t.Errorf("route.Candidates[0].Model = %q, want %q", route.Candidates[0].Model, tc.wantModel)
			}

			got := r.Run(context.Background(), Request{
				Prompt:     "implement",
				Provider:   "agy",
				Tier:       tc.tier,
				Model:      tc.model,
				NoFallback: true,
				Dir:        dir,
			})
			if !got.OK {
				t.Fatalf("Run() failed: %+v", got)
			}
			if got.Model != tc.wantModel {
				t.Errorf("got.Model = %q, want %q", got.Model, tc.wantModel)
			}

			argsBytes, err := os.ReadFile(argsFile)
			if err != nil {
				t.Fatalf("read args file: %v", err)
			}
			args := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
			var modelArg string
			hasEffortFlag := false
			for i := 0; i < len(args); i++ {
				if args[i] == "--model" && i+1 < len(args) {
					modelArg = args[i+1]
				}
				if args[i] == "--effort" {
					hasEffortFlag = true
				}
			}
			if modelArg != tc.wantModel {
				t.Errorf("subprocess --model = %q, want %q", modelArg, tc.wantModel)
			}
			if hasEffortFlag {
				t.Errorf("--effort flag found in args: %v", args)
			}

			if err := store.Record(context.Background(), "agy", tc.wantModel, quota.RateLimited, "", time.Now()); err != nil {
				t.Fatalf("record quota cooldown: %v", err)
			}

			gotBlocked := r.Run(context.Background(), Request{
				Prompt:     "implement",
				Provider:   "agy",
				Tier:       tc.tier,
				Model:      tc.model,
				NoFallback: true,
				Dir:        dir,
			})
			if gotBlocked.ReturnCode != 5 {
				t.Errorf("gotBlocked.ReturnCode = %d, want 5 (result: %+v)", gotBlocked.ReturnCode, gotBlocked)
			}
		})
	}
}

func TestChainedCodexAliasConsistentAcrossRouteQuotaAndExec(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	cfg.ProviderModels["codex"].Aliases["gpt-6.2-sol"] = "gpt-6-astra"

	argsFile := filepath.Join(t.TempDir(), "args.txt")
	scriptPath := filepath.Join(t.TempDir(), "fake-codex.sh")
	script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nprev=\"\"\nfor a in \"$@\"; do\n\tif [ \"$prev\" = \"-o\" ]; then\n\t\tprintf 'ok' > \"$a\"\n\tfi\n\tprev=\"$a\"\ndone\ncat >/dev/null\n", argsFile)
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}

	store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	r := &Runner{
		Config: &cfg,
		Store:  store,
		Providers: map[string]Executor{
			"codex": provider.Codex{Command: provider.Command{Path: scriptPath}},
		},
	}

	route, err := r.Route(context.Background(), Request{
		Prompt:     "implement",
		Provider:   "codex",
		Model:      "sol",
		NoFallback: true,
	})
	if err != nil {
		t.Fatalf("Route() failed: %v", err)
	}
	if len(route.Candidates) == 0 {
		t.Fatal("expected at least one candidate, got 0")
	}
	if route.Candidates[0].Model != "gpt-6-astra" {
		t.Errorf("route.Candidates[0].Model = %q, want %q", route.Candidates[0].Model, "gpt-6-astra")
	}

	got := r.Run(context.Background(), Request{
		Prompt:     "implement",
		Provider:   "codex",
		Model:      "sol",
		NoFallback: true,
	})
	if !got.OK {
		t.Fatalf("Run() failed: %+v", got)
	}
	if got.Model != "gpt-6-astra" {
		t.Errorf("got.Model = %q, want %q", got.Model, "gpt-6-astra")
	}

	argsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read argsFile: %v", err)
	}
	if !strings.Contains(string(argsBytes), "gpt-6-astra") {
		t.Errorf("argsFile does not contain gpt-6-astra: %s", string(argsBytes))
	}

	if err := store.Record(context.Background(), "codex", "gpt-6-astra", quota.RateLimited, "", time.Now()); err != nil {
		t.Fatalf("record quota cooldown: %v", err)
	}

	gotBlocked := r.Run(context.Background(), Request{
		Prompt:     "implement",
		Provider:   "codex",
		Model:      "sol",
		NoFallback: true,
	})
	if gotBlocked.ReturnCode != 5 {
		t.Errorf("gotBlocked.ReturnCode = %d, want 5 (result: %+v)", gotBlocked.ReturnCode, gotBlocked)
	}

	cfg.ProviderModels["codex"].Aliases["cycle-a"] = "cycle-b"
	cfg.ProviderModels["codex"].Aliases["cycle-b"] = "cycle-a"

	if _, err := r.Route(context.Background(), Request{
		Prompt:     "implement",
		Provider:   "codex",
		Model:      "cycle-a",
		NoFallback: true,
	}); err == nil {
		t.Error("expected non-nil error for cyclic codex alias, got nil")
	}
}

type slice4aFakeExecutor struct {
	fn func(ctx context.Context, req provider.Request) provider.Result
}

func (f slice4aFakeExecutor) Execute(ctx context.Context, req provider.Request) provider.Result {
	return f.fn(ctx, req)
}

func TestRunnerConfigAndLedgerInjection(t *testing.T) {
	t.Run("injected Config overrides constructor ActiveModelConfig for built-in adapters", func(t *testing.T) {
		scriptDir := t.TempDir()
		scriptPath := filepath.Join(scriptDir, "fake-claude.sh")
		script := "#!/bin/sh\nprintf '{\"type\":\"result\",\"result\":\"ok\",\"session_id\":\"s1\",\"total_cost_usd\":0.01,\"usage\":{\"input_tokens\":3,\"output_tokens\":4},\"modelUsage\":{\"claude-opus-5-5\":{\"inputTokens\":3,\"outputTokens\":4}}}'\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		r := New(store)
		origCfg := *r.Config
		r.Providers["claude"] = provider.Claude{
			Command: provider.Command{Path: scriptPath},
			Config:  &origCfg,
		}

		// Inject a custom config that only permits claude-opus-5-5 (not claude-sonnet-5-5).
		customCfg := provider.DefaultModelConfig()
		customCfg.ProviderModels["claude"] = provider.ProviderModelConfig{
			DefaultModel:  "claude-opus-5-5",
			AllowedModels: []string{"claude-opus-5-5"},
		}
		r.Config = &customCfg

		resp := r.Run(context.Background(), Request{
			Prompt:     "hello",
			Provider:   "claude",
			Model:      "claude-opus-5-5",
			NoFallback: true,
		})
		if !resp.OK || resp.ReturnCode != int(ExitOK) || resp.Model != "claude-opus-5-5" {
			t.Fatalf("expected injected config model to succeed, got ok=%v code=%d model=%q err=%q", resp.OK, resp.ReturnCode, resp.Model, resp.Error)
		}

		rejected := r.Run(context.Background(), Request{
			Prompt:     "hello",
			Provider:   "claude",
			Model:      "claude-sonnet-5-5",
			NoFallback: true,
		})
		if rejected.OK || rejected.ReturnCode != int(ExitInvalid) {
			t.Fatalf("expected claude-sonnet-5-5 to be rejected under injected config, got ok=%v code=%d err=%q", rejected.OK, rejected.ReturnCode, rejected.Error)
		}
	})

	t.Run("custom ledger emitter failure surfaces warning without failing run", func(t *testing.T) {
		emitter := &ledger.Emitter{
			Path: t.TempDir(),
		}
		cfg := provider.ActiveModelConfig()
		r := &Runner{
			Config: &cfg,
			Ledger: emitter,
			Providers: map[string]Executor{
				"claude": slice4aFakeExecutor{fn: func(_ context.Context, _ provider.Request) provider.Result {
					return provider.Result{Response: "ok", TokensUsed: 12}
				}},
			},
		}
		resp := r.Run(context.Background(), Request{
			Prompt:     "hello",
			Provider:   "claude",
			NoFallback: true,
		})
		if !resp.OK || resp.ReturnCode != int(ExitOK) {
			t.Fatalf("expected OK response, got ok=%v code=%d err=%q", resp.OK, resp.ReturnCode, resp.Error)
		}
		if len(resp.Warnings) == 0 || !strings.Contains(resp.Warnings[0], "ledger emission: ") {
			t.Fatalf("expected ledger emission warning, got %v", resp.Warnings)
		}
	})
}

func TestSlice4ATypedConstantsAndRouteErrorCode(t *testing.T) {
	var code ExitCode = ExitOK
	if reflect.TypeOf(code) == reflect.TypeOf(0) || reflect.TypeOf(code).Name() != "ExitCode" {
		t.Fatalf("expected ExitCode to be a distinct defined type, got %v", reflect.TypeOf(code))
	}
	if code != 0 || ExitInvalid != ExitContractError || ExitUnavailable != ExitNoOrthogonalProvider || ExitFailed != ExitProviderError {
		t.Fatalf("unexpected exit code constants")
	}
	gotUnavailable := RouteErrorCode(&router.UnavailableError{})
	if reflect.TypeOf(gotUnavailable) != reflect.TypeOf(ExitOK) || gotUnavailable != ExitUnavailable {
		t.Fatalf("RouteErrorCode(UnavailableError) = %v (%T), want %d (ExitCode)", gotUnavailable, gotUnavailable, ExitUnavailable)
	}
	gotInvalid := RouteErrorCode(errors.New("bad request"))
	if reflect.TypeOf(gotInvalid) != reflect.TypeOf(ExitOK) || gotInvalid != ExitInvalid {
		t.Fatalf("RouteErrorCode(other) = %v (%T), want %d (ExitCode)", gotInvalid, gotInvalid, ExitInvalid)
	}
	reasons := []string{
		StopReasonOK, StopReasonExhausted, StopReasonTimedOut, StopReasonInterrupted,
		StopReasonTerminated, StopReasonInvalidRequest, StopReasonUnavailable,
		StopReasonFailed, StopReasonConverged, StopReasonMaxRounds, StopReasonBlocked,
		StopReasonVerifyFailed, StopReasonRollbackFailed,
	}
	for _, r := range reasons {
		if r == "" {
			t.Fatalf("stop reason constant must not be empty")
		}
	}
}

func TestRunWebSearch(t *testing.T) {
	for _, mode := range []string{"live", "cached", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			r := &Runner{Providers: map[string]Executor{"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				calls++
				if req.WebSearch != mode {
					t.Errorf("WebSearch = %q; want %q", req.WebSearch, mode)
				}
				return provider.Result{Response: "search results"}
			})}}
			got := r.Run(context.Background(), Request{Prompt: "research alternatives", Provider: "codex", WebSearch: mode})
			if mode == "invalid" {
				if got.ReturnCode != 2 || got.StopReason != "contract_error" || calls != 0 {
					t.Errorf("Run() = %+v, calls = %d; want validation failure before execution", got, calls)
				}
			} else if !got.OK || got.Provider != "codex" || calls != 1 {
				t.Errorf("Run() = %+v, calls = %d; want Codex execution", got, calls)
			}
		})
	}
}

func TestRunRejectsArgon(t *testing.T) {
	for _, model := range []string{"argon", "argon-high", "gemini-4-argon-high"} {
		t.Run(model, func(t *testing.T) {
			executor := executorFunc(func(context.Context, provider.Request) provider.Result {
				t.Error("Argon execution must be rejected before spawning")
				return provider.Result{}
			})
			r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
			got := r.Run(context.Background(), Request{Prompt: "implement", Model: model})
			if got.OK || got.ReturnCode != 2 || got.StopReason != "contract_error" || len(got.Attempts) != 0 {
				t.Fatalf("Run() = %+v; want contract error", got)
			}
		})
	}
}

func TestMergeResponseIdentity(t *testing.T) {
	for _, tc := range []struct {
		name         string
		target, next Response
		want         [3]string
	}{
		{"first step adopts next", Response{}, Response{Provider: "claude", Model: "m1", SessionID: "s1"}, [3]string{"claude", "m1", "s1"}},
		{"same provider adopts next", Response{Provider: "codex", Model: "m1", SessionID: "s1"}, Response{Provider: "codex", Model: "m2", SessionID: "s2"}, [3]string{"codex", "m2", "s2"}},
		{"cross provider keeps target", Response{Provider: "claude", Model: "m1", SessionID: "s1"}, Response{Provider: "codex", Model: "m2", SessionID: "s2"}, [3]string{"claude", "m1", "s1"}},
		{"empty next provider adopts next", Response{Provider: "claude", Model: "m1", SessionID: "s1"}, Response{}, [3]string{"", "", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.target.TokensUsed, tc.next.TokensUsed, tc.next.ReturnCode = 3, 4, 1
			mergeResponse(&tc.target, tc.next)
			if got := [3]string{tc.target.Provider, tc.target.Model, tc.target.SessionID}; got != tc.want {
				t.Errorf("identity = %v, want %v", got, tc.want)
			}
			if tc.target.TokensUsed != 7 || tc.target.ReturnCode != 1 {
				t.Errorf("merged = %+v, want summed tokens and next's return code", tc.target)
			}
		})
	}
}

func TestExecuteEmitsLedgerEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("TOKEN_LEDGER_EVENTS_PATH", path)
	cost := 0.5
	r := &Runner{Providers: map[string]Executor{"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
		return provider.Result{Response: "ok", SessionID: "s1", TokensUsed: 5, CostUSD: &cost, TokenUsage: &provider.TokenUsage{TotalTokens: 5}}
	})}}
	got := r.Run(context.Background(), Request{Prompt: "hello", Provider: "claude", Dir: t.TempDir()})
	if !got.OK {
		t.Fatalf("Run() = %+v", got)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("ledger lines = %q, want one", lines)
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &event); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]any{"caller": "agent-runner", "subcommand": "run", "role": "runner", "provider": "claude", "session_id": "s1", "ok": true, "tokens_used": 5.0, "cost_usd": 0.5} {
		if event[key] != want {
			t.Errorf("event[%q] = %v, want %v", key, event[key], want)
		}
	}
	if id, _ := event["workflow_id"].(string); id == "" {
		t.Errorf("event is missing workflow_id: %s", lines[0])
	}
}

// TestRunPropagatesDerivedUsage drives the real adapters so usage that is only
// derived from provider output (Codex token_count events, Claude per-model
// costs) reaches runner totals and the ledger, not just the provider Result.

func TestRunPropagatesDerivedUsage(t *testing.T) {
	const codexScript = `#!/bin/sh
while [ "$#" -gt 0 ]; do
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  shift
done
cat > "$output"
echo '{"type":"token_count","info":{"total_token_usage":{"input_tokens":5,"output_tokens":3,"total_tokens":0}}}' >&2
`
	const claudeScript = `#!/bin/sh
cat >/dev/null
printf '%s' '{"result":"ok","modelUsage":{"claude-sonnet-5-5":{"inputTokens":10,"outputTokens":2,"costUSD":0.25},"claude-haiku-5-5":{"inputTokens":10,"outputTokens":5,"costUSD":0.5}}}'
`
	cost := 0.75
	for _, tc := range []struct {
		name, family, script string
		tokens               int
		cost                 *float64
	}{
		{"codex token_count without trailer", "codex", codexScript, 8, nil},
		{"claude model costs without aggregate", "claude", claudeScript, 27, &cost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.jsonl")
			t.Setenv("TOKEN_LEDGER_EVENTS_PATH", path)
			script := filepath.Join(t.TempDir(), "provider")
			if err := os.WriteFile(script, []byte(tc.script), 0o700); err != nil {
				t.Fatal(err)
			}
			command := provider.Command{Path: script, Env: []string{"PATH=/usr/bin:/bin", "CLAUDE_CODE_OAUTH_TOKEN=test-token"}}
			r := &Runner{Providers: map[string]Executor{"codex": provider.Codex{Command: command}, "claude": provider.Claude{Command: command}}}
			got := r.Run(context.Background(), Request{Prompt: "hello", Provider: tc.family, Dir: t.TempDir()})
			if !got.OK || got.TokensUsed != tc.tokens {
				t.Fatalf("Run() = %+v, want OK with %d tokens", got, tc.tokens)
			}
			if (got.CostUSD == nil) != (tc.cost == nil) || tc.cost != nil && *got.CostUSD != *tc.cost {
				t.Errorf("Response.CostUSD = %v, want %v", got.CostUSD, tc.cost)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var event struct {
				TokensUsed int      `json:"tokens_used"`
				CostUSD    *float64 `json:"cost_usd"`
			}
			if err := json.Unmarshal([]byte(strings.TrimSpace(string(data))), &event); err != nil {
				t.Fatalf("ledger = %q: %v", data, err)
			}
			if event.TokensUsed != tc.tokens || (event.CostUSD == nil) != (tc.cost == nil) || tc.cost != nil && *event.CostUSD != *tc.cost {
				t.Errorf("ledger event = %+v, want %d tokens and cost %v", event, tc.tokens, tc.cost)
			}
		})
	}
}

const approval = `{"verdict":"approve","summary":"looks correct","findings":[],"inspected_scope":["main.go"],"unverified_areas":[]}`

const revision = `{"verdict":"revise","summary":"needs repair","findings":[{"id":"F1","severity":"high","category":"correctness","file":"main.go","line":1,"title":"incorrect result","trigger":"calling the function returns zero","remediation":"return one"}],"inspected_scope":["main.go"],"unverified_areas":[]}`

func workflowRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command("git", "init", "-q", dir)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %s: %v", output, err)
	}
	workflowWrite(t, dir, "main.go", "original")
	return dir
}

func workflowWrite(t *testing.T, dir, path, data string) {
	t.Helper()
	target := filepath.Join(dir, path)
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestAttemptGuards(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mode   string
		mutate string
		fail   bool
		code   int
		reason string
	}{
		{"failed write restored before failover", "workspace-write", "main.go", true, 0, "ok"},
		{"protected write rejected", "workspace-write", "AGENTS.md", false, 2, "protected_path_violation"},
		{"ignored protected write rejected", "workspace-write", ".codex/policy", false, 2, "protected_path_violation"},
		{"critic mutation rejected", "read-only", "main.go", false, 2, "critic_mutation"},
		{"critic failed mutation rejected", "read-only", "main.go", true, 2, "critic_mutation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := workflowRepo(t)
			workflowWrite(t, dir, ".gitignore", ".codex/\n")
			calls := 0
			executor := executorFunc(func(context.Context, provider.Request) provider.Result {
				calls++
				if calls == 1 {
					workflowWrite(t, dir, tc.mutate, "changed")
					if tc.fail {
						return provider.Result{ReturnCode: 17, Error: &provider.Error{Class: quota.TransientExecError, Err: fmt.Errorf("failed")}}
					}
					return provider.Result{Response: "ok"}
				}
				data, err := os.ReadFile(filepath.Join(dir, "main.go"))
				if err != nil || string(data) != "original" {
					t.Fatalf("fallback saw %q %v; want original", data, err)
				}
				return provider.Result{Response: "ok"}
			})
			r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
			got := r.Run(context.Background(), Request{Prompt: "test", Dir: dir, Sandbox: tc.mode, GuardWorkspace: tc.mode == "read-only"})
			if got.ReturnCode != tc.code || got.StopReason != tc.reason {
				t.Fatalf("got %+v; want code %d reason %s", got, tc.code, tc.reason)
			}
			if tc.fail && got.Attempts[0].ProviderReturnCode != 17 {
				t.Fatalf("got raw code %d, want 17", got.Attempts[0].ProviderReturnCode)
			}
			data, err := os.ReadFile(filepath.Join(dir, "main.go"))
			if err != nil || string(data) != "original" {
				t.Fatalf("got %q %v; want original", data, err)
			}
		})
	}
}

func TestNormalizedCodes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   int
		class quota.ErrorClass
		want  int
	}{{"binary missing", 127, quota.AuthOrBinaryError, 1}, {"contract", 1, quota.ContractError, 2}, {"timeout", 124, quota.TransientExecError, 124}, {"signal", 143, quota.TransientExecError, 143}} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{Providers: map[string]Executor{"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
				return provider.Result{ReturnCode: tc.raw, Error: &provider.Error{Class: tc.class, Err: fmt.Errorf("failure")}}
			})}}
			got := r.Run(context.Background(), Request{Prompt: "test", Provider: "claude", NoFallback: true})
			if got.ReturnCode != tc.want || got.Attempts[0].ProviderReturnCode != tc.raw {
				t.Fatalf("got %+v, want code %d raw %d", got, tc.want, tc.raw)
			}
		})
	}
}

func TestPhaseTimeoutAndProgress(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failProgress bool
		code         int
	}{{"phase timeout", false, 124}, {"progress writer error", true, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := workflowRepo(t)
			events := []Event{}
			executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				workflowWrite(t, dir, "main.go", "partial")
				<-ctx.Done()
				return provider.Result{ReturnCode: 143, Error: &provider.Error{Err: ctx.Err()}}
			})
			r := &Runner{Providers: map[string]Executor{"claude": executor}}
			got := r.Run(context.Background(), Request{Prompt: "test", Provider: "claude", NoFallback: true, Dir: dir, Sandbox: "workspace-write", PhaseTimeout: 10 * time.Millisecond, Progress: func(event Event) error {
				events = append(events, event)
				if tc.failProgress {
					return fmt.Errorf("event writer failed")
				}
				return nil
			}})
			if got.ReturnCode != tc.code || len(events) == 0 {
				t.Fatalf("got %+v, events %v; want code %d", got, events, tc.code)
			}
			data, err := os.ReadFile(filepath.Join(dir, "main.go"))
			if err != nil || string(data) != "original" {
				t.Fatalf("got %q %v, want original", data, err)
			}
		})
	}
}

func TestObjectiveClassification(t *testing.T) {
	for _, tc := range []struct{ name string }{{"ignore large context for routing"}} {
		t.Run(tc.name, func(t *testing.T) {
			r := &Runner{}
			got, err := r.Route(context.Background(), Request{Prompt: strings.Repeat("research architecture ", 1000), ClassifyText: "quick implement code"})
			if err != nil || got.Task.Kind != "coding" || got.Task.Complexity != "simple" || got.Candidates[0].Provider != "codex" {
				t.Fatalf("got %+v err %v, want simple coding route", got, err)
			}
		})
	}
}

func TestRoutePrefixHashAndAffinity(t *testing.T) {
	dir := t.TempDir()
	ctxPath := filepath.Join(dir, "ctx.txt")
	if err := os.WriteFile(ctxPath, []byte(strings.Repeat("context_line\n", 400)), 0644); err != nil {
		t.Fatal(err)
	}
	store := &quota.Store{Path: filepath.Join(dir, "quota.json")}
	var delivered string
	r := &Runner{
		Store: store,
		Providers: map[string]Executor{
			"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				delivered = req.Prompt
				return provider.Result{Response: "ok"}
			}),
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				delivered = req.Prompt
				return provider.Result{Response: "ok"}
			}),
		},
	}

	res := r.Run(context.Background(), Request{
		Prompt:       "quick implement code",
		Dir:          dir,
		ContextFiles: []string{"ctx.txt"},
		Sandbox:      "read-only",
		WebSearch:    "cached",
	})
	if !res.OK {
		t.Fatalf("Run() failed: %+v", res)
	}
	if len(delivered) < 4096 {
		t.Fatalf("delivered prompt len = %d, want >= 4096", len(delivered))
	}
	expectedHash := router.ComputePrefixHash(delivered, "read-only", "cached")
	if expectedHash == "" {
		t.Fatal("expected non-empty PrefixHash")
	}

	for _, tc := range []struct {
		name         string
		sandbox      string
		webSearch    string
		wantHash     string
		wantAffinity bool
	}{
		{"matching execution settings", "read-only", "cached", expectedHash, true},
		{"different sandbox", "workspace-write", "cached", router.ComputePrefixHash(delivered, "workspace-write", "cached"), false},
		{"different web search", "read-only", "live", router.ComputePrefixHash(delivered, "read-only", "live"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route, err := r.Route(context.Background(), Request{
				Prompt:       delivered,
				ClassifyText: "quick implement code",
				Sandbox:      tc.sandbox,
				WebSearch:    tc.webSearch,
			})
			if err != nil {
				t.Fatalf("Route() error = %v", err)
			}
			if route.Task.Complexity != "simple" {
				t.Fatalf("Complexity = %q, want simple", route.Task.Complexity)
			}
			if route.Task.PrefixHash != tc.wantHash {
				t.Fatalf("PrefixHash = %q, want %q", route.Task.PrefixHash, tc.wantHash)
			}
			var gotAffinity bool
			for _, c := range route.Candidates {
				if c.Provider == res.Provider && c.Model == res.Model {
					gotAffinity = c.CacheAffinity
				}
			}
			if gotAffinity != tc.wantAffinity {
				t.Fatalf("CacheAffinity for %s/%s = %v, want %v", res.Provider, res.Model, gotAffinity, tc.wantAffinity)
			}
		})
	}

	t.Run("legacy unprefixed claude affinity in quota.json", func(t *testing.T) {
		legacyStore := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		legacyHash := router.ComputeLegacyPrefixHash(delivered)
		if legacyHash == "" || legacyHash == expectedHash {
			t.Fatalf("legacyHash = %q, want non-empty and distinct from %q", legacyHash, expectedHash)
		}
		legacyJSON := fmt.Sprintf(`{"entries":{},"prefixes":{%q:{"model":"claude-haiku-5-5","until":%q}}}`, legacyHash, time.Now().Add(5*time.Minute).UTC().Format(time.RFC3339Nano))
		if err := os.WriteFile(legacyStore.Path, []byte(legacyJSON), 0600); err != nil {
			t.Fatal(err)
		}
		legacyRunner := &Runner{Store: legacyStore, Providers: r.Providers}
		route, err := legacyRunner.Route(context.Background(), Request{
			Prompt:       delivered,
			ClassifyText: "quick implement code",
			Sandbox:      "read-only",
			WebSearch:    "cached",
		})
		if err != nil {
			t.Fatalf("Route() error = %v", err)
		}
		var claudeAffinity bool
		for _, c := range route.Candidates {
			if c.Provider == "claude" && c.Model == "claude-haiku-5-5" {
				claudeAffinity = c.CacheAffinity
			}
		}
		if !claudeAffinity {
			t.Fatalf("expected claude/claude-haiku-5-5 to have CacheAffinity=true for legacy entry; candidates=%+v", route.Candidates)
		}
	})
}

func TestRetainedSnapshotRollbackOnCompletionFailure(t *testing.T) {
	t.Run("cancels ctx in attempt/end progress", func(t *testing.T) {
		dir := workflowRepo(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &Runner{Providers: map[string]Executor{
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				workflowWrite(t, dir, "main.go", "modified")
				return provider.Result{Response: "ok"}
			}),
		}}
		got := r.Run(ctx, Request{
			Prompt:     "test",
			Provider:   "claude",
			NoFallback: true,
			Dir:        dir,
			Sandbox:    "workspace-write",
			Progress: func(event Event) error {
				if event.Phase == "attempt" && event.State == "end" {
					cancel()
				}
				return nil
			},
		})
		if got.OK || got.ReturnCode != 130 {
			t.Fatalf("got %+v, want OK=false ReturnCode=130", got)
		}
		data, err := os.ReadFile(filepath.Join(dir, "main.go"))
		if err != nil || string(data) != "original" {
			t.Fatalf("got %q %v, want original", data, err)
		}
	})

	t.Run("returns error in attempt/end progress", func(t *testing.T) {
		dir := workflowRepo(t)
		r := &Runner{Providers: map[string]Executor{
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				workflowWrite(t, dir, "main.go", "modified")
				return provider.Result{Response: "ok"}
			}),
		}}
		got := r.Run(context.Background(), Request{
			Prompt:     "test",
			Provider:   "claude",
			NoFallback: true,
			Dir:        dir,
			Sandbox:    "workspace-write",
			Progress: func(event Event) error {
				if event.Phase == "attempt" && event.State == "end" {
					return fmt.Errorf("progress write failed")
				}
				return nil
			},
		})
		if got.OK || got.ReturnCode == 0 {
			t.Fatalf("got %+v, want non-zero failure", got)
		}
		data, err := os.ReadFile(filepath.Join(dir, "main.go"))
		if err != nil || string(data) != "original" {
			t.Fatalf("got %q %v, want original", data, err)
		}
	})

	t.Run("fails restoration after cancellation", func(t *testing.T) {
		dir := workflowRepo(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r := &Runner{Providers: map[string]Executor{
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				workflowWrite(t, dir, "main.go", "modified")
				return provider.Result{Response: "ok"}
			}),
		}}
		got := r.Run(ctx, Request{
			Prompt:     "test",
			Provider:   "claude",
			NoFallback: true,
			Dir:        dir,
			Sandbox:    "workspace-write",
			Progress: func(event Event) error {
				if event.Phase == "attempt" && event.State == "end" {
					if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
						t.Fatalf("remove .git: %v", err)
					}
					cancel()
				}
				return nil
			},
		})
		if got.OK || !got.RollbackFailed || got.StopReason != StopReasonRollbackFailed || got.ReturnCode != 130 {
			t.Fatalf("got %+v, want RollbackFailed=true StopReason=%q ReturnCode=130", got, StopReasonRollbackFailed)
		}
	})
}

func TestAttemptEndProgressErrorPreservesRecordedFailure(t *testing.T) {
	t.Run("protected_path_violation preserves rc=2 and restores workspace", func(t *testing.T) {
		dir := workflowRepo(t)
		r := &Runner{Providers: map[string]Executor{
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				workflowWrite(t, dir, "AGENTS.md", "evil")
				workflowWrite(t, dir, "main.go", "modified")
				return provider.Result{Response: "ok"}
			}),
		}}
		got := r.Run(context.Background(), Request{
			Prompt:     "test",
			Provider:   "claude",
			NoFallback: true,
			Dir:        dir,
			Sandbox:    "workspace-write",
			Progress: func(event Event) error {
				if event.Phase == "attempt" && event.State == "end" {
					return errors.New("progress sink failed")
				}
				return nil
			},
		})
		if got.OK || got.ReturnCode != int(ExitContractError) || got.StopReason != StopReasonProtectedPathViolation {
			t.Fatalf("got %+v, want ReturnCode=2 StopReason=%q", got, StopReasonProtectedPathViolation)
		}
		if !strings.Contains(got.Error, "protected path modified: AGENTS.md") || !strings.Contains(got.Error, "progress sink failed") {
			t.Fatalf("Error = %q, want both protected-path and progress-callback diagnostics", got.Error)
		}
		if len(got.Warnings) == 0 || !strings.Contains(strings.Join(got.Warnings, "\n"), "progress callback: progress sink failed") {
			t.Fatalf("Warnings = %v, want progress callback warning", got.Warnings)
		}
		if _, err := os.Stat(filepath.Join(dir, "AGENTS.md")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("AGENTS.md stat err = %v, want ErrNotExist", err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "main.go"))
		if err != nil || string(data) != "original" {
			t.Fatalf("main.go = %q, %v; want original", data, err)
		}
	})

	t.Run("critic_mutation preserves rc=2 and restores workspace", func(t *testing.T) {
		dir := workflowRepo(t)
		r := &Runner{Providers: map[string]Executor{
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				workflowWrite(t, dir, "main.go", "mutated by critic")
				return provider.Result{Response: "ok"}
			}),
		}}
		got := r.Run(context.Background(), Request{
			Prompt:         "test",
			Provider:       "claude",
			NoFallback:     true,
			Dir:            dir,
			GuardWorkspace: true,
			Progress: func(event Event) error {
				if event.Phase == "attempt" && event.State == "end" {
					return errors.New("progress sink failed")
				}
				return nil
			},
		})
		if got.OK || got.ReturnCode != int(ExitContractError) || got.StopReason != StopReasonCriticMutation {
			t.Fatalf("got %+v, want ReturnCode=2 StopReason=%q", got, StopReasonCriticMutation)
		}
		if !strings.Contains(got.Error, "critic modified workspace") || !strings.Contains(got.Error, "progress sink failed") {
			t.Fatalf("Error = %q, want both critic-mutation and progress-callback diagnostics", got.Error)
		}
		if len(got.Warnings) == 0 || !strings.Contains(strings.Join(got.Warnings, "\n"), "progress callback: progress sink failed") {
			t.Fatalf("Warnings = %v, want progress callback warning", got.Warnings)
		}
		data, err := os.ReadFile(filepath.Join(dir, "main.go"))
		if err != nil || string(data) != "original" {
			t.Fatalf("main.go = %q, %v; want original", data, err)
		}
	})

	t.Run("PhaseTimeout preserves rc=124 with live outer context", func(t *testing.T) {
		r := &Runner{Providers: map[string]Executor{
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				return provider.Result{ReturnCode: int(ExitTimeout), Error: &provider.Error{Err: context.DeadlineExceeded}}
			}),
		}}
		got := r.Run(context.Background(), Request{
			Prompt:       "test",
			Provider:     "claude",
			NoFallback:   true,
			PhaseTimeout: 50 * time.Millisecond,
			Progress: func(event Event) error {
				if event.Phase == "attempt" && event.State == "end" {
					return errors.New("progress sink failed")
				}
				return nil
			},
		})
		if got.OK || got.ReturnCode != int(ExitTimeout) || got.StopReason != StopReasonTimeout {
			t.Fatalf("got %+v, want ReturnCode=124 StopReason=%q", got, StopReasonTimeout)
		}
		if !strings.Contains(got.Error, context.DeadlineExceeded.Error()) || !strings.Contains(got.Error, "progress sink failed") {
			t.Fatalf("Error = %q, want both timeout and progress-callback diagnostics", got.Error)
		}
		if len(got.Warnings) == 0 || !strings.Contains(strings.Join(got.Warnings, "\n"), "progress callback: progress sink failed") {
			t.Fatalf("Warnings = %v, want progress callback warning", got.Warnings)
		}
	})

	t.Run("Dual preserves 124 over ordinary provider_error branch", func(t *testing.T) {
		r := &Runner{Providers: map[string]Executor{
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				return provider.Result{ReturnCode: int(ExitTimeout), Error: &provider.Error{Err: context.DeadlineExceeded}}
			}),
			"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				return provider.Result{ReturnCode: 1, Error: &provider.Error{Err: errors.New("provider failed")}}
			}),
		}}
		got := r.Dual(context.Background(), DualRequest{
			Request: Request{
				Prompt: "test",
				Progress: func(event Event) error {
					if event.Phase == "attempt" && event.State == "end" {
						return errors.New("progress sink failed")
					}
					return nil
				},
			},
		})
		if got.OK || got.ReturnCode != int(ExitTimeout) || got.StopReason != StopReasonTimeout {
			t.Fatalf("got %+v, want ReturnCode=124 StopReason=%q", got, StopReasonTimeout)
		}
	})

	t.Run("successful workspace-write attempt sets rc=1 and restores snapshot", func(t *testing.T) {
		dir := workflowRepo(t)
		r := &Runner{Providers: map[string]Executor{
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				workflowWrite(t, dir, "main.go", "modified")
				return provider.Result{Response: "ok"}
			}),
		}}
		got := r.Run(context.Background(), Request{
			Prompt:     "test",
			Provider:   "claude",
			NoFallback: true,
			Dir:        dir,
			Sandbox:    "workspace-write",
			Progress: func(event Event) error {
				if event.Phase == "attempt" && event.State == "end" {
					return errors.New("progress sink failed")
				}
				return nil
			},
		})
		if got.OK || got.ReturnCode != int(ExitProviderError) || got.StopReason != StopReasonProviderError {
			t.Fatalf("got %+v, want ReturnCode=1 StopReason=%q", got, StopReasonProviderError)
		}
		data, err := os.ReadFile(filepath.Join(dir, "main.go"))
		if err != nil || string(data) != "original" {
			t.Fatalf("main.go = %q, %v; want original", data, err)
		}
	})
}

func TestFailoverBeforeAttemptAndStartErrorPreservesExecutedProvider(t *testing.T) {
	t.Run("candidate 1 fails in attempt/start", func(t *testing.T) {
		r := &Runner{Providers: map[string]Executor{
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				return provider.Result{
					ReturnCode: 1,
					SessionID:  "sess-claude-1",
					Error:      &provider.Error{Err: errors.New("claude failed")},
				}
			}),
			"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				t.Fatal("codex should not execute when attempt/start fails")
				return provider.Result{}
			}),
		}}
		got := r.Run(context.Background(), Request{
			Prompt:   "test",
			Provider: "claude",
			Progress: func(event Event) error {
				if event.Phase == "attempt" && event.State == "start" && event.Provider == "codex" {
					return errors.New("progress sink failed")
				}
				return nil
			},
		})
		if got.Provider != "claude" || got.FallbackUsed {
			t.Fatalf("got Provider=%q FallbackUsed=%v, want claude and false", got.Provider, got.FallbackUsed)
		}
		if len(got.Attempts) != 1 || got.SessionID != "sess-claude-1" {
			t.Fatalf("got Attempts=%d SessionID=%q, want 1 and sess-claude-1", len(got.Attempts), got.SessionID)
		}
		if !strings.Contains(got.Error, "codex") || !strings.Contains(got.Error, "progress sink failed") {
			t.Fatalf("got Error=%q, want codex and progress sink failed", got.Error)
		}
	})

	t.Run("candidate 1 fails in beforeAttempt", func(t *testing.T) {
		dir := workflowRepo(t)
		r := &Runner{Providers: map[string]Executor{
			"claude": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				return provider.Result{
					ReturnCode: 1,
					SessionID:  "sess-claude-1",
					Error:      &provider.Error{Err: errors.New("claude failed")},
				}
			}),
			"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				t.Fatal("codex should not execute when beforeAttempt fails")
				return provider.Result{}
			}),
		}}
		got := r.Run(context.Background(), Request{
			Prompt:   "test",
			Provider: "claude",
			Dir:      dir,
			Sandbox:  "workspace-write",
			Progress: func(event Event) error {
				if event.Phase == "attempt" && event.State == "end" && event.Provider == "claude" {
					return os.Rename(filepath.Join(dir, ".git"), filepath.Join(dir, ".git.bak"))
				}
				return nil
			},
		})
		if got.Provider != "claude" || got.FallbackUsed {
			t.Fatalf("got Provider=%q FallbackUsed=%v, want claude and false", got.Provider, got.FallbackUsed)
		}
		if len(got.Attempts) != 1 || got.SessionID != "sess-claude-1" {
			t.Fatalf("got Attempts=%d SessionID=%q, want 1 and sess-claude-1", len(got.Attempts), got.SessionID)
		}
		if !strings.Contains(got.Error, "codex") || !strings.Contains(got.Error, "prepare codex/") {
			t.Fatalf("got Error=%q, want prepare codex/... diagnostic", got.Error)
		}
	})
}

func TestRouteExperimentExploration(t *testing.T) {
	r := &Runner{}
	baseline, err := r.Route(context.Background(), Request{
		Prompt: "implement a parser",
		Dir:    t.TempDir(),
	})
	if err != nil {
		t.Fatalf("baseline Route() error = %v", err)
	}
	if len(baseline.Candidates) < 2 {
		t.Fatalf("need at least 2 candidates for exploration, got %+v", baseline.Candidates)
	}
	if baseline.Candidates[0].Arm != "" || baseline.Candidates[0].SelectionProbability != 0 {
		t.Fatalf("baseline should not have exploration metadata, got %+v", baseline.Candidates[0])
	}

	roll := 0.01
	expRoute, err := r.Route(context.Background(), Request{
		Prompt:       "implement a parser",
		Dir:          t.TempDir(),
		ExperimentID: "exp-route-1",
		exploreRoll:  &roll,
	})
	if err != nil {
		t.Fatalf("experimental Route() error = %v", err)
	}
	top := expRoute.Candidates[0]
	if !strings.HasPrefix(top.Arm, "explore:") {
		t.Fatalf("top.Arm = %q, want prefix explore:", top.Arm)
	}
	if top.SelectionProbability <= 0 || top.SelectionProbability >= 1.0 {
		t.Fatalf("top.SelectionProbability = %v, want in (0, 1)", top.SelectionProbability)
	}
	if top.Provider == baseline.Candidates[0].Provider && top.Model == baseline.Candidates[0].Model {
		t.Fatalf("exploration selected baseline top candidate %+v; want non-top candidate", top)
	}
}

func TestRunTierAwareOmittedEffort(t *testing.T) {
	for _, tc := range []struct {
		name       string
		tier       string
		model      string
		wantEffort string
	}{
		{name: "fast tier", tier: "fast", model: "", wantEffort: "low"},
		{name: "balanced tier", tier: "balanced", model: "", wantEffort: "medium"},
		{name: "deep tier", tier: "deep", model: "", wantEffort: "high"},
		{name: "explicit neon", tier: "balanced", model: "neon", wantEffort: "high"},
		{name: "explicit neon-medium", tier: "balanced", model: "neon-medium", wantEffort: "medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := workflowRepo(t)
			scriptPath := filepath.Join(t.TempDir(), "fake-agy.sh")
			if err := os.WriteFile(scriptPath, []byte("#!/bin/sh\ncat >/dev/null\nprintf '{\"result\":\"ok\"}'\n"), 0755); err != nil {
				t.Fatal(err)
			}
			r := &Runner{
				Store: &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")},
				Providers: map[string]Executor{
					"agy": provider.AGY{Command: provider.Command{Path: scriptPath}},
				},
			}
			resp := r.Run(context.Background(), Request{
				Prompt:   "review this",
				Provider: "agy",
				Model:    tc.model,
				Tier:     tc.tier,
				Sandbox:  "read-only",
				Dir:      dir,
			})
			if !resp.OK {
				t.Fatalf("Run() failed: %+v", resp)
			}
			if resp.Effort != tc.wantEffort {
				t.Fatalf("resp.Effort = %q, want %q", resp.Effort, tc.wantEffort)
			}
		})
	}
}

func TestCriticMutationIncludesChangedPaths(t *testing.T) {
	dir := workflowRepo(t)
	scriptPath := filepath.Join(t.TempDir(), "mutating-critic.sh")
	script := "#!/bin/sh\ncat >/dev/null\nprintf 'mutated\\n' > mutated.txt\nprintf '{\"result\":\"ok\"}'\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	r := &Runner{
		Store: &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")},
		Providers: map[string]Executor{
			"agy": provider.AGY{Command: provider.Command{Path: scriptPath}},
		},
	}
	resp := r.Run(context.Background(), Request{
		Prompt:         "review only",
		Provider:       "agy",
		Sandbox:        "read-only",
		GuardWorkspace: true,
		NoFallback:     true,
		Dir:            dir,
	})
	if resp.OK {
		t.Fatalf("expected Run() to fail on critic mutation, got %+v", resp)
	}
	if !strings.Contains(resp.Error, "critic modified workspace") || !strings.Contains(resp.Error, "mutated.txt") {
		t.Fatalf("resp.Error = %q, want 'critic modified workspace' and 'mutated.txt'", resp.Error)
	}
}

func TestConcurrentRunAndReviewSerializeViaWorkspaceLock(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	dir := workflowRepo(t)

	writerStarted := make(chan struct{})
	releaseWriter := make(chan struct{})
	reviewStarted := make(chan struct{})
	reviewSawWork := make(chan bool, 1)

	writerRunner := &Runner{
		Store: &quota.Store{Path: filepath.Join(t.TempDir(), "q1.json")},
		Providers: map[string]Executor{
			"agy": executorFunc(func(ctx context.Context, _ provider.Request) provider.Result {
				close(writerStarted)
				select {
				case <-releaseWriter:
				case <-ctx.Done():
					return provider.Result{ReturnCode: 1, Error: &provider.Error{Err: ctx.Err()}}
				}
				if err := os.WriteFile(filepath.Join(dir, "work.txt"), []byte("written\n"), 0o644); err != nil {
					return provider.Result{ReturnCode: 1, Error: &provider.Error{Err: err}}
				}
				return provider.Result{Response: "ok"}
			}),
		},
	}
	reviewRunner := &Runner{
		Store: &quota.Store{Path: filepath.Join(t.TempDir(), "q2.json")},
		Providers: map[string]Executor{
			"agy": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
				close(reviewStarted)
				data, err := os.ReadFile(filepath.Join(dir, "work.txt"))
				reviewSawWork <- err == nil && string(data) == "written\n"
				return provider.Result{
					Response: `{"verdict":"approve","inspected_scope":["repo"],"unverified_areas":[],"findings":[],"summary":"ok"}`,
				}
			}),
		},
	}

	writeDone := make(chan Response, 1)
	go func() {
		writeDone <- writerRunner.Run(context.Background(), Request{
			Prompt:     "write work.txt",
			Provider:   "agy",
			Sandbox:    "workspace-write",
			NoFallback: true,
			Dir:        dir,
		})
	}()

	select {
	case <-writerStarted:
	case <-time.After(2 * time.Second):
		close(releaseWriter)
		t.Fatal("timed out waiting for writer Run() to start")
	}

	reviewDone := make(chan ReviewResponse, 1)
	go func() {
		reviewDone <- reviewRunner.Review(context.Background(), ReviewRequest{
			Request: Request{
				Prompt:     "review repo",
				Provider:   "agy",
				Tier:       "deep",
				Sandbox:    "read-only",
				NoFallback: true,
				Dir:        dir,
			},
		})
	}()

	select {
	case <-reviewStarted:
		close(releaseWriter)
		t.Fatal("Review() started while write Run() held workspace lock")
	case <-time.After(150 * time.Millisecond):
	}
	close(releaseWriter)

	var writeResp Response
	select {
	case writeResp = <-writeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for writer Run() to finish")
	}
	var revOut ReviewResponse
	select {
	case revOut = <-reviewDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Review() to finish")
	}

	if !writeResp.OK {
		t.Fatalf("writer Run() failed: %+v", writeResp)
	}
	if !revOut.OK {
		t.Fatalf("concurrent Review() failed (possible false critic_mutation): %+v", revOut.Response)
	}
	if !<-reviewSawWork {
		t.Fatal("Review() did not observe completed write from serialized Run()")
	}
}

func TestRunnerPersistsRateLimitWindowsAndGatesSubsequentRoute(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	ctx := context.Background()
	resetsAt := time.Now().UTC().Add(24 * time.Hour)

	t.Run("persists on success and excludes subsequent unpinned builder", func(t *testing.T) {
		store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		cfg := provider.DefaultModelConfig()
		cfg.RoleMinRemainingQuota = map[string]map[string]map[string]float64{
			"builder": {"claude": {"seven_day": 0.20}},
		}

		var seen []string
		claudeExec := executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
			seen = append(seen, "claude")
			return provider.Result{
				Response: "ok",
				RateLimitWindows: map[string]quota.Window{
					"seven_day": {Utilization: 0.85, ResetsAt: resetsAt},
				},
			}
		})
		otherExec := func(name string) Executor {
			return executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
				seen = append(seen, name)
				return provider.Result{Response: "ok"}
			})
		}

		r := &Runner{
			Config:    &cfg,
			Store:     store,
			Providers: map[string]Executor{"claude": claudeExec, "codex": otherExec("codex"), "agy": otherExec("agy")},
		}

		first := r.Run(ctx, Request{Prompt: "implement feature", Role: "builder", Tier: "balanced", Provider: "claude"})
		if !first.OK {
			t.Fatalf("first Run() failed: %+v", first)
		}

		state, err := store.Snapshot(ctx)
		if err != nil {
			t.Fatalf("store.Snapshot() error = %v", err)
		}
		if gotUtil, ok := state.WindowUtilization("claude", "seven_day", time.Now().UTC()); !ok || gotUtil != 0.85 {
			t.Fatalf("WindowUtilization = (%v, %t), want (0.85, true)", gotUtil, ok)
		}

		seen = nil
		second := r.Run(ctx, Request{Prompt: "implement next feature", Role: "builder", Tier: "balanced"})
		if !second.OK {
			t.Fatalf("second Run() failed: %+v", second)
		}
		if second.Provider == "claude" {
			t.Fatalf("second Run() routed to claude despite reserve gate: %+v (seen=%v)", second, seen)
		}
	})

	t.Run("persists on failure", func(t *testing.T) {
		store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		cfg := provider.DefaultModelConfig()
		executor := executorFunc(func(_ context.Context, req provider.Request) provider.Result {
			return provider.Result{
				ReturnCode: 1,
				Error:      &provider.Error{Class: quota.TransientExecError, Err: errors.New("boom")},
				RateLimitWindows: map[string]quota.Window{
					"seven_day": {Utilization: 0.91, ResetsAt: resetsAt},
				},
			}
		})

		r := &Runner{
			Config:    &cfg,
			Store:     store,
			Providers: map[string]Executor{"claude": executor},
		}
		resp := r.Run(ctx, Request{Prompt: "fail", Role: "builder", Provider: "claude", NoFallback: true})
		if resp.OK {
			t.Fatalf("Run() = %+v, want failure", resp)
		}

		state, err := store.Snapshot(ctx)
		if err != nil {
			t.Fatalf("store.Snapshot() error = %v", err)
		}
		if gotUtil, ok := state.WindowUtilization("claude", "seven_day", time.Now().UTC()); !ok || gotUtil != 0.91 {
			t.Fatalf("WindowUtilization after failure = (%v, %t), want (0.91, true)", gotUtil, ok)
		}
	})
}

func TestRoleTierSuffixesHonoredAcrossRunReviewDual(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	agy := cfg.ProviderModels["agy"]
	agy.RoleTiers = map[string]map[string]string{
		"builder": {"deep": "gemini-4-neon-medium", "fast": "gemini-4-hydrogen-medium"},
		"review":  {"balanced": "gemini-4-neon-medium", "deep": "gemini-4-neon-xhigh", "fast": "gemini-4-neon-medium"},
		"dual":    {"deep": "gemini-4-neon-xhigh", "fast": "gemini-4-neon-medium"},
	}
	cfg.ProviderModels["agy"] = agy

	newRunner := func(t *testing.T, captured *[]provider.Request) *Runner {
		t.Helper()
		return &Runner{
			Config: &cfg,
			Store:  &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")},
			Providers: map[string]Executor{
				"agy": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					*captured = append(*captured, req)
					if req.Schema != nil {
						return provider.Result{Response: approval}
					}
					return provider.Result{Response: "ok"}
				}),
				"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					return provider.Result{Response: "ok"}
				}),
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					return provider.Result{Response: "ok"}
				}),
			},
		}
	}

	t.Run("Run honors role_tiers at deep and fast", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			tier       string
			model      string
			effort     string
			wantModel  string
			wantEffort string
		}{
			{"builder deep medium", "deep", "", "", "gemini-4-neon-medium", "medium"},
			{"builder fast medium", "fast", "", "", "gemini-4-hydrogen-medium", "medium"},
			{"explicit effort overrides", "deep", "", "high", "gemini-4-neon-high", "high"},
			{"explicit model falls back to tier default", "deep", "neon", "", "gemini-4-neon-high", "high"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := workflowRepo(t)
				var captured []provider.Request
				r := newRunner(t, &captured)
				resp := r.Run(context.Background(), Request{
					Prompt:     "review code",
					Role:       "builder",
					Provider:   "agy",
					Model:      tc.model,
					Tier:       tc.tier,
					Effort:     tc.effort,
					Sandbox:    "read-only",
					NoFallback: true,
					Dir:        dir,
				})
				if !resp.OK {
					t.Fatalf("Run() failed: %+v", resp)
				}
				if resp.Model != tc.wantModel || resp.Effort != tc.wantEffort {
					t.Fatalf("Run() model=%q effort=%q, want model=%q effort=%q", resp.Model, resp.Effort, tc.wantModel, tc.wantEffort)
				}
			})
		}
	})

	t.Run("Review honors role_tiers at deep and fast", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			tier       string
			wantModel  string
			wantEffort string
		}{
			{"review deep xhigh", "deep", "gemini-4-neon-xhigh", "xhigh"},
			{"review fast medium", "fast", "gemini-4-neon-medium", "medium"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := workflowRepo(t)
				var captured []provider.Request
				r := newRunner(t, &captured)
				resp := r.Review(context.Background(), ReviewRequest{
					Request: Request{
						Prompt:   "review diff",
						Provider: "agy",
						Tier:     tc.tier,
						Dir:      dir,
					},
				})
				if !resp.OK {
					t.Fatalf("Review() failed: %+v", resp)
				}
				if len(captured) == 0 || captured[0].Model != tc.wantModel {
					t.Fatalf("Review() captured=%+v, want model %q", captured, tc.wantModel)
				}
				if resp.Model != tc.wantModel || resp.Effort != tc.wantEffort {
					t.Fatalf("Review() model=%q effort=%q, want model=%q effort=%q", resp.Model, resp.Effort, tc.wantModel, tc.wantEffort)
				}
			})
		}
	})

	t.Run("Dual honors role_tiers at deep and fast", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			tier       string
			wantModel  string
			wantEffort string
		}{
			{"dual deep xhigh", "deep", "gemini-4-neon-xhigh", "xhigh"},
			{"dual fast medium", "fast", "gemini-4-neon-medium", "medium"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := workflowRepo(t)
				var captured []provider.Request
				r := newRunner(t, &captured)
				resp := r.Dual(context.Background(), DualRequest{
					Request: Request{
						Prompt:  "compare approaches",
						Tier:    tc.tier,
						Exclude: []string{"claude"},
						Dir:     dir,
					},
				})
				if !resp.OK {
					t.Fatalf("Dual() failed: %+v", resp)
				}
				if len(captured) == 0 {
					t.Fatal("expected agy branch to execute")
				}
				if captured[0].Model != tc.wantModel {
					t.Fatalf("Dual() agy model=%q, want %q", captured[0].Model, tc.wantModel)
				}
				var agyBranch *Response
				for i := range resp.Results {
					if resp.Results[i].Provider == "agy" {
						agyBranch = &resp.Results[i]
						break
					}
				}
				if agyBranch == nil || agyBranch.Effort != tc.wantEffort {
					t.Fatalf("Dual() agy branch=%+v, want effort %q", agyBranch, tc.wantEffort)
				}
			})
		}
	})
}

func TestAfterAttemptStatsFreshRestoreContextAfterDegradedCheck(t *testing.T) {
	dir := workflowRepo(t)
	w, err := workspace.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	before, err := w.Capture(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cfg := semanticTestConfig()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &Runner{
		Config:         &cfg,
		cleanupTimeout: 200 * time.Millisecond,
		DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
			time.Sleep(250 * time.Millisecond)
			cancel()
			return semanticResult(map[string]decision2.Answer{"substantive_attempt": semanticNoul(0.05)}), nil
		}),
	}
	res := provider.Result{Response: "ok"}
	var out Response
	reason, _, rolledBack, afterErr := r.afterAttemptStats(ctx, Request{Prompt: "fix", rejectDegraded: true}, w, before, &res, &out)
	if afterErr != nil || reason == StopReasonRollbackFailed || rolledBack {
		t.Fatalf("afterAttemptStats() = (reason=%q, rolledBack=%v, err=%v), want rolledBack=false for unchanged workspace", reason, rolledBack, afterErr)
	}
	if ctx.Err() == nil {
		t.Fatal("expected ctx to be canceled during checkDegradedOutput")
	}

	// When the workspace actually changed, a fresh cleanup window still restores it after ctx cancellation.
	workflowWrite(t, dir, "main.go", "modified")
	res2 := provider.Result{Response: "ok"}
	var out2 Response
	reason2, _, rolledBack2, afterErr2 := r.afterAttemptStats(ctx, Request{Prompt: "fix"}, w, before, &res2, &out2)
	if afterErr2 != nil || reason2 == StopReasonRollbackFailed || !rolledBack2 {
		t.Fatalf("afterAttemptStats() changed = (reason=%q, rolledBack=%v, err=%v), want rolledBack=true", reason2, rolledBack2, afterErr2)
	}
}

func TestRunCrossFamilyRawModelHonorsAGYSuffix(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	agyPM := cfg.ProviderModels["agy"]
	if agyPM.RoleTiers == nil {
		agyPM.RoleTiers = map[string]map[string]string{}
	}
	if agyPM.RoleTiers["builder"] == nil {
		agyPM.RoleTiers["builder"] = map[string]string{}
	}
	agyPM.RoleTiers["builder"]["balanced"] = "gemini-4-neon-xhigh"
	cfg.ProviderModels["agy"] = agyPM
	dir := workflowRepo(t)
	var captured provider.Request
	r := &Runner{
		Config: &cfg,
		Providers: map[string]Executor{
			"codex": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
				return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: quota.RateLimited, Err: errors.New("rate limited")}}
			}),
			"agy": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				captured = req
				return provider.Result{Response: "done"}
			}),
		},
	}
	got := r.Run(context.Background(), Request{
		Prompt:  "implement",
		Role:    "builder",
		Tier:    "balanced",
		Model:   "sol",
		Exclude: []string{"claude"},
		Dir:     dir,
	})
	if !got.OK || got.Provider != "agy" || got.Effort != "xhigh" {
		t.Fatalf("Run() = %+v, want agy failover with effort xhigh", got)
	}
	if captured.Model != "gemini-4-neon-xhigh" {
		t.Fatalf("captured.Model = %q, want gemini-4-neon-xhigh", captured.Model)
	}
}

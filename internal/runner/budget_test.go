package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
)

func TestCompletedAttemptTokenBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		limit     int
		failFirst bool
		failAll   bool
		wantCalls int
		wantCode  int
	}{
		{"single overrun", 5, false, false, 1, 4},
		{"exact limit", 10, false, false, 1, 0},
		{"unlimited", 0, false, false, 1, 0},
		{"cumulative overrun", 15, true, false, 2, 4},
		{"failed overrun", 15, true, true, 2, 4},
		{"exhausted before fallback", 10, true, false, 1, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			executor := executorFunc(func(context.Context, provider.Request) provider.Result {
				calls++
				if tc.failAll || tc.failFirst && calls == 1 {
					return provider.Result{TokensUsed: 10, ReturnCode: 1, Error: &provider.Error{Class: quota.QuotaExhausted, Err: fmt.Errorf("quota exhausted")}}
				}
				return provider.Result{Response: "answer", TokensUsed: 10}
			})
			r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
			got := r.Run(context.Background(), Request{Prompt: "test", MaxTokens: tc.limit})
			if got.ReturnCode != tc.wantCode || calls != tc.wantCalls || got.TokensUsed != 10*tc.wantCalls {
				t.Fatalf("Run() = %+v, calls = %d; want code %d, calls %d", got, calls, tc.wantCode, tc.wantCalls)
			}
			if tc.wantCode == 4 && (got.OK || got.StopReason != "max_tokens") {
				t.Errorf("Run() = %+v, want token budget failure", got)
			}
		})
	}
}

func TestDualTokenBudget(t *testing.T) {
	for _, sandbox := range []string{"read-only", "workspace-write"} {
		for _, tc := range []struct {
			name      string
			limit     int
			wantCalls int
			wantCode  int
		}{
			{"unlimited", 0, 2, 0},
			{"within limit", 25, 2, 0},
			{"exact limit", 20, 2, 0},
			{"combined overrun", 15, 2, 4},
			{"first exhausts limit", 10, 1, 4},
			{"first overruns limit", 5, 1, 4},
		} {
			t.Run(sandbox+"/"+tc.name, func(t *testing.T) {
				var mu sync.Mutex
				calls := 0
				executor := executorFunc(func(context.Context, provider.Request) provider.Result {
					mu.Lock()
					calls++
					mu.Unlock()
					return provider.Result{Response: "answer", TokensUsed: 10}
				})
				r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
				got := r.Dual(context.Background(), DualRequest{Request: Request{Prompt: "test", MaxTokens: tc.limit, Sandbox: sandbox, Dir: workflowRepo(t)}})
				if got.ReturnCode != tc.wantCode || calls != tc.wantCalls || got.TotalTokens != 10*tc.wantCalls {
					t.Fatalf("Dual() = %+v, calls = %d; want code %d, calls %d", got, calls, tc.wantCode, tc.wantCalls)
				}
				if tc.wantCode == 4 && (got.OK || got.StopReason != "max_tokens") {
					t.Errorf("Dual() = %+v, want token budget failure", got)
				}
			})
		}
	}
}

func TestDualFallbackFamilyOwnership(t *testing.T) {
	for _, sandbox := range []string{"read-only", "workspace-write"} {
		for _, spareFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/spareFails=%v", sandbox, spareFails), func(t *testing.T) {
				var mu sync.Mutex
				calls := make(map[string]int)
				r := &Runner{Providers: map[string]Executor{}}
				for _, family := range []string{"claude", "codex", "agy"} {
					r.Providers[family] = executorFunc(func(context.Context, provider.Request) provider.Result {
						mu.Lock()
						calls[family]++
						mu.Unlock()
						if family != "agy" || spareFails {
							return provider.Result{TokensUsed: 5, ReturnCode: 1, Error: &provider.Error{Class: quota.QuotaExhausted, Err: fmt.Errorf("quota exhausted")}}
						}
						return provider.Result{Response: "answer", TokensUsed: 5}
					})
				}
				got := r.Dual(context.Background(), DualRequest{Request: Request{Prompt: "test", Provider: "claude", Sandbox: sandbox, Dir: workflowRepo(t)}})
				if got.OK || len(got.Results) != 2 || got.Results[0].Provider == got.Results[1].Provider || got.TotalTokens != 10 {
					t.Fatalf("Dual() = %+v, want distinct families and 10 tokens", got)
				}
				if calls["agy"] != 0 || calls["claude"] != 1 || calls["codex"] != 1 {
					t.Errorf("calls = %v; want only claude and codex once each", calls)
				}
				for family, count := range calls {
					if count != 1 {
						t.Errorf("provider %s called %d times, want once", family, count)
					}
				}
				seen := make(map[string]bool)
				for _, branch := range got.Results {
					for _, attempt := range branch.Attempts {
						if seen[attempt.Provider] {
							t.Errorf("provider %q used by both branches", attempt.Provider)
						}
						seen[attempt.Provider] = true
					}
				}
			})
		}
	}
}

func TestCompletedAttemptTokenBudgetRestoresWorkspace(t *testing.T) {
	t.Run("restores workspace edits on MaxTokens overflow", func(t *testing.T) {
		dir := workflowRepo(t)
		for _, args := range [][]string{
			{"add", "main.go"},
			{"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-q", "-m", "init"},
		} {
			cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git %v: %s: %v", args, out, err)
			}
		}
		trackedPath := filepath.Join(dir, "main.go")
		mutatedPath := filepath.Join(dir, "overflow.txt")
		executor := executorFunc(func(context.Context, provider.Request) provider.Result {
			if err := os.WriteFile(trackedPath, []byte("mutated tracked content"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(mutatedPath, []byte("unwanted edit"), 0o644); err != nil {
				t.Fatal(err)
			}
			return provider.Result{Response: "answer", TokensUsed: 10}
		})
		r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
		got := r.Run(context.Background(), Request{Prompt: "test", MaxTokens: 5, Sandbox: "workspace-write", Dir: dir})
		if got.OK || got.ReturnCode != 4 || got.StopReason != StopReasonMaxTokens {
			t.Fatalf("Run() = %+v, want max_tokens failure", got)
		}
		if data, err := os.ReadFile(trackedPath); err != nil || string(data) != "original" {
			t.Fatalf("expected tracked %s restored to %q, got %q (err=%v)", trackedPath, "original", string(data), err)
		}
		if _, err := os.Stat(mutatedPath); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be restored/removed on MaxTokens overflow, stat err = %v", mutatedPath, err)
		}
	})

	t.Run("preserves rollback_failed if restore fails on MaxTokens overflow", func(t *testing.T) {
		requireReadOnlyDirEnforced(t)
		dir := workflowRepo(t)
		roDir := filepath.Join(dir, "locked")
		t.Cleanup(func() {
			if err := os.Chmod(roDir, 0o755); err != nil && !os.IsNotExist(err) {
				t.Errorf("cleanup chmod %s: %v", roDir, err)
			}
		})
		executor := executorFunc(func(context.Context, provider.Request) provider.Result {
			if err := os.MkdirAll(roDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(roDir, "mutated.txt"), []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(roDir, 0o555); err != nil {
				t.Fatal(err)
			}
			return provider.Result{Response: "answer", TokensUsed: 10}
		})
		r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
		got := r.Run(context.Background(), Request{Prompt: "test", MaxTokens: 5, Sandbox: "workspace-write", Dir: dir})
		if got.OK || !got.RollbackFailed || got.StopReason != StopReasonRollbackFailed || got.ReturnCode != int(ExitContractError) {
			t.Fatalf("Run() = %+v, want rollback_failed with ExitContractError", got)
		}
		if !strings.Contains(got.Error, "token budget exceeded") {
			t.Fatalf("expected error to include token budget exceeded, got %q", got.Error)
		}
	})
}

func TestCompletedAttemptTokenBudgetWithFailingAttemptEndCallback(t *testing.T) {
	dir := workflowRepo(t)
	trackedPath := filepath.Join(dir, "main.go")
	executor := executorFunc(func(context.Context, provider.Request) provider.Result {
		workflowWrite(t, dir, "main.go", "modified")
		return provider.Result{Response: "answer", TokensUsed: 10}
	})
	r := &Runner{Providers: map[string]Executor{"claude": executor}}
	got := r.Run(context.Background(), Request{
		Prompt:     "test",
		Provider:   "claude",
		NoFallback: true,
		MaxTokens:  5,
		Sandbox:    "workspace-write",
		Dir:        dir,
		Progress: func(event Event) error {
			if event.Phase == "attempt" && event.State == "end" {
				return errors.New("progress sink failed")
			}
			return nil
		},
	})
	if got.OK || got.ReturnCode != 4 || got.StopReason != StopReasonMaxTokens {
		t.Fatalf("Run() = %+v, want ReturnCode=4 StopReason=%q", got, StopReasonMaxTokens)
	}
	if !strings.Contains(got.Error, "token budget exceeded") || !strings.Contains(got.Error, "progress sink failed") {
		t.Fatalf("Error = %q, want both token budget exceeded and progress sink failed", got.Error)
	}
	hasProgressWarning := false
	for _, w := range got.Warnings {
		if strings.Contains(w, "progress callback: progress sink failed") {
			hasProgressWarning = true
			break
		}
	}
	if !hasProgressWarning {
		t.Fatalf("Warnings = %v, want progress callback warning", got.Warnings)
	}
	if data, err := os.ReadFile(trackedPath); err != nil || string(data) != "original" {
		t.Fatalf("expected tracked %s restored to %q, got %q (err=%v)", trackedPath, "original", string(data), err)
	}
}

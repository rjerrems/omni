package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/runner"
)

func TestWriteJSONPreservesRollbackFailed(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(context.Canceled)

	for _, tc := range []struct {
		name  string
		value any
	}{
		{
			name: "Response",
			value: runner.Response{
				OK:         false,
				ReturnCode: 4,
				StopReason: runner.StopReasonRollbackFailed,
				Error:      "restore failed",
			},
		},
		{
			name: "ReviewResponse",
			value: runner.ReviewResponse{
				Response: runner.Response{
					OK:         false,
					ReturnCode: 4,
					StopReason: runner.StopReasonRollbackFailed,
					Error:      "restore failed",
				},
			},
		},
		{
			name: "RefineResponse",
			value: runner.RefineResponse{
				Response: runner.Response{
					OK:         false,
					ReturnCode: 4,
					StopReason: runner.StopReasonRollbackFailed,
					Error:      "restore failed",
				},
			},
		},
		{
			name: "DualResponse",
			value: runner.DualResponse{
				OK:         false,
				ReturnCode: 4,
				StopReason: runner.StopReasonRollbackFailed,
				Error:      "restore failed",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := writeJSON(ctx, &stdout, &stderr, tc.value, 4)
			if code != 4 {
				t.Fatalf("writeJSON() = %d, want 4", code)
			}
			var decoded map[string]any
			if err := json.Unmarshal(stdout.Bytes(), &decoded); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if decoded["stop_reason"] != runner.StopReasonRollbackFailed {
				t.Fatalf("stop_reason = %v, want %q", decoded["stop_reason"], runner.StopReasonRollbackFailed)
			}
			if decoded["returncode"] != float64(4) {
				t.Fatalf("returncode = %v, want 4", decoded["returncode"])
			}
		})
	}
}

func TestParseFailurePreservesExistingOutputFile(t *testing.T) {
	const sentinel = `{"keep":"me"}`
	for _, tc := range []struct {
		name     string
		args     func(outFile string) []string
		wantJSON bool
	}{
		{
			name: "text command unknown flag",
			args: func(outFile string) []string {
				return []string{"run", "-o", outFile, "--unknown"}
			},
		},
		{
			name: "text command invalid flag value",
			args: func(outFile string) []string {
				return []string{"run", "-o", outFile, "--timeout=bad"}
			},
		},
		{
			name: "run with --json unknown flag",
			args: func(outFile string) []string {
				return []string{"run", "--json", "-o", outFile, "--unknown"}
			},
			wantJSON: true,
		},
		{
			name: "json command unknown flag",
			args: func(outFile string) []string {
				return []string{"route", "-o", outFile, "--unknown"}
			},
			wantJSON: true,
		},
		{
			name: "json command invalid flag value",
			args: func(outFile string) []string {
				return []string{"route", "-o", outFile, "--max-tokens=notanint"}
			},
			wantJSON: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			outFile := filepath.Join(dir, "existing.json")
			if err := os.WriteFile(outFile, []byte(sentinel), 0600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), tc.args(outFile), strings.NewReader(""), &stdout, &stderr)
			if code != 2 {
				t.Fatalf("runMain() = %d, want 2; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			got, err := os.ReadFile(outFile)
			if err != nil {
				t.Fatalf("existing.json was deleted or unreadable: %v", err)
			}
			if string(got) != sentinel {
				t.Fatalf("existing.json = %q, want %q", string(got), sentinel)
			}
			if tc.wantJSON {
				var resp runner.Response
				if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
					t.Fatalf("stdout not valid JSON: %v; stdout=%q", err, stdout.String())
				}
				if resp.ReturnCode != 2 {
					t.Fatalf("resp.ReturnCode = %d, want 2", resp.ReturnCode)
				}
			}
		})
	}
}

type fakeReviewExecutor struct {
	fn func(context.Context, provider.Request) provider.Result
}

func (f fakeReviewExecutor) Execute(ctx context.Context, req provider.Request) provider.Result {
	return f.fn(ctx, req)
}

type triggerableDeadlineContext struct {
	context.Context
	done <-chan struct{}
}

func (c triggerableDeadlineContext) Done() <-chan struct{} { return c.done }

func (c triggerableDeadlineContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestCancelledReviewRollbackFailurePreservedInCompactCLIOutput(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	for _, tc := range []struct {
		name     string
		cause    error
		wantCode int
	}{
		{"canceled", context.Canceled, 130},
		{"terminated", proc.ErrTerminate, 143},
		{"timeout", context.DeadlineExceeded, 124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			runGit := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v (%s)", args, err, out)
				}
			}
			runGit("init")
			runGit("config", "user.name", "Test")
			runGit("config", "user.email", "test@example.com")
			if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGit("add", "main.go")
			runGit("commit", "-m", "init")

			var ctx context.Context
			var trigger func()
			if tc.cause == context.DeadlineExceeded {
				done := make(chan struct{})
				ctx = triggerableDeadlineContext{Context: context.Background(), done: done}
				trigger = func() { close(done) }
			} else {
				var cancel context.CancelCauseFunc
				ctx, cancel = context.WithCancelCause(context.Background())
				defer cancel(nil)
				trigger = func() { cancel(tc.cause) }
			}

			executorInvoked := false
			r := &runner.Runner{
				Providers: map[string]runner.Executor{
					"claude": fakeReviewExecutor{fn: func(context.Context, provider.Request) provider.Result {
						executorInvoked = true
						if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
							t.Fatal(err)
						}
						trigger()
						return provider.Result{Response: "partial"}
					}},
				},
			}

			resp := r.Review(ctx, runner.ReviewRequest{
				Request: runner.Request{
					Prompt:   "review",
					Provider: "claude",
					Dir:      dir,
				},
			})
			if !executorInvoked {
				t.Fatalf("Review() returned before invoking the executor: %+v", resp)
			}
			if code := proc.CancellationCode(ctx); code != tc.wantCode {
				t.Fatalf("CancellationCode() = %d, want %d", code, tc.wantCode)
			}
			if !resp.RollbackFailed || resp.StopReason != runner.StopReasonRollbackFailed || resp.ReturnCode != int(runner.ExitContractError) {
				t.Fatalf("Review() = %+v, want RollbackFailed=true, StopReason=%q, ReturnCode=%d", resp, runner.StopReasonRollbackFailed, runner.ExitContractError)
			}

			var stdout, stderr bytes.Buffer
			code := writeJSON(ctx, &stdout, &stderr, resp, resp.ReturnCode)
			if code != int(runner.ExitContractError) {
				t.Fatalf("writeJSON code = %d, want %d (stderr=%q)", code, runner.ExitContractError, stderr.String())
			}
			var written runner.ReviewResponse
			if err := json.Unmarshal(stdout.Bytes(), &written); err != nil {
				t.Fatalf("unmarshal writeJSON output: %v (raw=%s)", err, stdout.String())
			}
			if !written.RollbackFailed || written.StopReason != runner.StopReasonRollbackFailed || written.ReturnCode != int(runner.ExitContractError) {
				t.Fatalf("writeJSON payload = %+v, want RollbackFailed=true, StopReason=%q, ReturnCode=%d", written, runner.StopReasonRollbackFailed, runner.ExitContractError)
			}

			compact, err := compactJSONSummary(stdout.Bytes(), filepath.Join(dir, "out.json"))
			if err != nil {
				t.Fatalf("compactJSONSummary: %v", err)
			}
			var got map[string]any
			if err := json.Unmarshal(compact, &got); err != nil {
				t.Fatalf("unmarshal compact summary: %v", err)
			}
			if got["rollback_failed"] != true {
				t.Fatalf("compact rollback_failed = %v, want true (raw=%s)", got["rollback_failed"], compact)
			}
			if got["stop_reason"] != runner.StopReasonRollbackFailed {
				t.Fatalf("compact stop_reason = %v, want %q (raw=%s)", got["stop_reason"], runner.StopReasonRollbackFailed, compact)
			}
			if got["returncode"] != float64(runner.ExitContractError) {
				t.Fatalf("compact returncode = %v, want %d (raw=%s)", got["returncode"], runner.ExitContractError, compact)
			}
		})
	}
}

func TestCompactJSONSummaryDualFailureConsistentError(t *testing.T) {
	resp := runner.DualResponse{
		OK:         false,
		ReturnCode: int(runner.ExitContractError),
		StopReason: runner.StopReasonProtectedPathViolation,
		Error:      "branch 1 protected path violation",
		Results: []runner.Response{
			{
				OK:         false,
				ReturnCode: int(runner.ExitProviderError),
				StopReason: runner.StopReasonProviderError,
				Error:      "branch 0 provider failed",
			},
			{
				OK:         false,
				ReturnCode: int(runner.ExitContractError),
				StopReason: runner.StopReasonProtectedPathViolation,
				Error:      "branch 1 protected path violation",
			},
		},
	}

	var stdout, stderr bytes.Buffer
	code := writeJSON(context.Background(), &stdout, &stderr, resp, resp.ReturnCode)
	if code != resp.ReturnCode {
		t.Fatalf("writeJSON code = %d, want %d (stderr=%q)", code, resp.ReturnCode, stderr.String())
	}

	compact, err := compactJSONSummary(stdout.Bytes(), filepath.Join(t.TempDir(), "out.json"))
	if err != nil {
		t.Fatalf("compactJSONSummary: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(compact, &got); err != nil {
		t.Fatalf("unmarshal compact summary: %v", err)
	}
	if got["ok"] != false {
		t.Fatalf("compact ok = %v, want false (raw=%s)", got["ok"], compact)
	}
	if got["stop_reason"] != runner.StopReasonProtectedPathViolation {
		t.Fatalf("compact stop_reason = %v, want %q (raw=%s)", got["stop_reason"], runner.StopReasonProtectedPathViolation, compact)
	}
	if got["error"] != "branch 1 protected path violation" {
		t.Fatalf("compact error = %v, want %q (raw=%s)", got["error"], "branch 1 protected path violation", compact)
	}
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestOutputPublicationErrorPreservedBeforeTimeoutCancel(t *testing.T) {
	t.Run("route with missing output directory", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("OMNI_HOME", tmpDir)
		quotaPath := filepath.Join(tmpDir, "quota.json")
		missingOut := filepath.Join(tmpDir, "nonexistent", "dir", "out.json")
		var stdout, stderr bytes.Buffer
		code := execute(context.Background(), []string{"route", "--quota-file", quotaPath, "-o", missingOut, "-p", "quick implement code"}, strings.NewReader(""), &stdout, &stderr)
		if code != 1 {
			t.Fatalf("run exit code = %d, want 1 (stderr=%q)", code, stderr.String())
		}
		if strings.Contains(stderr.String(), "context canceled") {
			t.Fatalf("stderr unexpectedly contains context canceled: %q", stderr.String())
		}
		if !strings.Contains(stderr.String(), filepath.Dir(missingOut)) {
			t.Fatalf("stderr = %q, want missing output dir %q", stderr.String(), filepath.Dir(missingOut))
		}
	})

	t.Run("failing compact-summary stdout write with -json -o", func(t *testing.T) {
		tmpDir := t.TempDir()
		t.Setenv("OMNI_HOME", tmpDir)
		quotaPath := filepath.Join(tmpDir, "quota.json")
		outFile := filepath.Join(tmpDir, "out.json")
		var stderr bytes.Buffer
		writeErr := fmt.Errorf("stdout write broken")
		code := execute(context.Background(), []string{"route", "--quota-file", quotaPath, "-json", "-o", outFile, "-p", "quick implement code"}, strings.NewReader(""), failingWriter{err: writeErr}, &stderr)
		if code != 1 {
			t.Fatalf("run exit code = %d, want 1 (stderr=%q)", code, stderr.String())
		}
		if !strings.Contains(stderr.String(), writeErr.Error()) {
			t.Fatalf("stderr = %q, want %q", stderr.String(), writeErr.Error())
		}
		if strings.Contains(stderr.String(), "context canceled") {
			t.Fatalf("stderr unexpectedly contains context canceled: %q", stderr.String())
		}
	})
}

func TestReportPublicationError(t *testing.T) {
	cases := []struct {
		name           string
		ctxFn          func() (context.Context, context.CancelFunc)
		priorExit      int
		rollbackFailed bool
		pubErr         error
		wantCode       int
		wantStderr     string
	}{
		{
			name: "canceled context with missing output dir",
			ctxFn: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			priorExit:      0,
			rollbackFailed: false,
			pubErr:         fmt.Errorf("open /nonexistent/dir/out.json: no such file or directory"),
			wantCode:       130,
			wantStderr:     "open /nonexistent/dir/out.json: no such file or directory",
		},
		{
			name: "deadline exceeded context with missing output dir",
			ctxFn: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				return ctx, cancel
			},
			priorExit:      0,
			rollbackFailed: false,
			pubErr:         fmt.Errorf("open /nonexistent/dir/out.json: no such file or directory"),
			wantCode:       124,
			wantStderr:     "open /nonexistent/dir/out.json: no such file or directory",
		},
		{
			name: "canceled context with failing compact-summary writer",
			ctxFn: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			priorExit:      0,
			rollbackFailed: false,
			pubErr:         fmt.Errorf("stdout write broken"),
			wantCode:       130,
			wantStderr:     "stdout write broken",
		},
		{
			name: "deadline exceeded context with failing compact-summary writer",
			ctxFn: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				return ctx, cancel
			},
			priorExit:      0,
			rollbackFailed: false,
			pubErr:         fmt.Errorf("stdout write broken"),
			wantCode:       124,
			wantStderr:     "stdout write broken",
		},
		{
			name: "canceled rollback_failed payload with missing output dir",
			ctxFn: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			priorExit:      2,
			rollbackFailed: true,
			pubErr:         fmt.Errorf("open /nonexistent/dir/out.json: no such file or directory"),
			wantCode:       2,
			wantStderr:     "open /nonexistent/dir/out.json: no such file or directory",
		},
		{
			name: "canceled rollback_failed payload with failing summary writer",
			ctxFn: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			priorExit:      2,
			rollbackFailed: true,
			pubErr:         fmt.Errorf("stdout write broken"),
			wantCode:       2,
			wantStderr:     "stdout write broken",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.ctxFn()
			defer cancel()
			var stderr bytes.Buffer
			got := reportPublicationError(ctx, &stderr, tc.priorExit, tc.rollbackFailed, tc.pubErr)
			if got != tc.wantCode {
				t.Fatalf("code = %d, want %d (stderr=%q)", got, tc.wantCode, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Fatalf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
			}
		})
	}
}

type funcExecutor func(context.Context, provider.Request) provider.Result

func (f funcExecutor) Execute(ctx context.Context, req provider.Request) provider.Result {
	return f(ctx, req)
}

func TestExecutePublicationErrorPrecedence(t *testing.T) {
	setupReviewGitRepo := func(t *testing.T) (string, string, string) {
		t.Helper()
		dir := t.TempDir()
		if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init: %s: %v", out, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0644); err != nil {
			t.Fatal(err)
		}
		cfgDir := t.TempDir()
		quotaPath := filepath.Join(cfgDir, "quota.json")
		modelsPath := filepath.Join(cfgDir, "models.json")
		if err := os.WriteFile(modelsPath, []byte(`{}`), 0644); err != nil {
			t.Fatal(err)
		}
		return dir, quotaPath, modelsPath
	}

	cases := []struct {
		name       string
		run        func(t *testing.T) (int, string)
		wantCode   int
		wantStderr string
	}{
		{
			name: "canceled context with missing output dir",
			run: func(t *testing.T) (int, string) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				missingOut := filepath.Join(t.TempDir(), "nonexistent", "dir", "out.json")
				var stdout, stderr bytes.Buffer
				code := execute(ctx, []string{"route", "-o", missingOut, "-p", "quick implement code"}, strings.NewReader(""), &stdout, &stderr)
				return code, stderr.String()
			},
			wantCode:   130,
			wantStderr: "nonexistent",
		},
		{
			name: "deadline exceeded context with missing output dir",
			run: func(t *testing.T) (int, string) {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer cancel()
				missingOut := filepath.Join(t.TempDir(), "nonexistent", "dir", "out.json")
				var stdout, stderr bytes.Buffer
				code := execute(ctx, []string{"route", "-o", missingOut, "-p", "quick implement code"}, strings.NewReader(""), &stdout, &stderr)
				return code, stderr.String()
			},
			wantCode:   124,
			wantStderr: "nonexistent",
		},
		{
			name: "canceled context with failing compact-summary writer",
			run: func(t *testing.T) (int, string) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				outFile := filepath.Join(t.TempDir(), "out.json")
				var stderr bytes.Buffer
				code := execute(ctx, []string{"route", "-json", "-o", outFile, "-p", "quick implement code"}, strings.NewReader(""), failingWriter{err: fmt.Errorf("stdout write broken")}, &stderr)
				return code, stderr.String()
			},
			wantCode:   130,
			wantStderr: "stdout write broken",
		},
		{
			name: "deadline exceeded context with failing compact-summary writer",
			run: func(t *testing.T) (int, string) {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer cancel()
				outFile := filepath.Join(t.TempDir(), "out.json")
				var stderr bytes.Buffer
				code := execute(ctx, []string{"route", "-json", "-o", outFile, "-p", "quick implement code"}, strings.NewReader(""), failingWriter{err: fmt.Errorf("stdout write broken")}, &stderr)
				return code, stderr.String()
			},
			wantCode:   124,
			wantStderr: "stdout write broken",
		},
		{
			name: "canceled review rollback_failed with missing output dir",
			run: func(t *testing.T) (int, string) {
				dir, quotaPath, modelsPath := setupReviewGitRepo(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				origNewRunner := newRunner
				newRunner = func(store *quota.Store) *runner.Runner {
					execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
						_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("mutated\n"), 0644)
						_ = os.RemoveAll(filepath.Join(dir, ".git"))
						cancel()
						return provider.Result{Response: `{"verdict":"approve","summary":"ok","findings":[],"inspected_scope":["main.go"],"unverified_areas":[]}`}
					})
					return &runner.Runner{
						Store:     store,
						Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
					}
				}
				defer func() { newRunner = origNewRunner }()
				missingOut := filepath.Join(t.TempDir(), "nonexistent", "dir", "out.json")
				var stdout, stderr bytes.Buffer
				code := execute(ctx, []string{"review", "--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "--author", "codex", "-o", missingOut, "-p", "review"}, strings.NewReader(""), &stdout, &stderr)
				return code, stderr.String()
			},
			wantCode:   2,
			wantStderr: "nonexistent",
		},
		{
			name: "canceled review rollback_failed with --json=false and missing output dir",
			run: func(t *testing.T) (int, string) {
				dir, quotaPath, modelsPath := setupReviewGitRepo(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				origNewRunner := newRunner
				newRunner = func(store *quota.Store) *runner.Runner {
					execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
						_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("mutated\n"), 0644)
						_ = os.RemoveAll(filepath.Join(dir, ".git"))
						cancel()
						return provider.Result{Response: `{"verdict":"approve","summary":"ok","findings":[],"inspected_scope":["main.go"],"unverified_areas":[]}`}
					})
					return &runner.Runner{
						Store:     store,
						Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
					}
				}
				defer func() { newRunner = origNewRunner }()
				missingOut := filepath.Join(t.TempDir(), "nonexistent", "dir", "out.json")
				var stdout, stderr bytes.Buffer
				code := execute(ctx, []string{"review", "--json=false", "--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "--author", "codex", "-o", missingOut, "-p", "review"}, strings.NewReader(""), &stdout, &stderr)
				return code, stderr.String()
			},
			wantCode:   2,
			wantStderr: "nonexistent",
		},
		{
			name: "canceled review rollback_failed with failing summary writer",
			run: func(t *testing.T) (int, string) {
				dir, quotaPath, modelsPath := setupReviewGitRepo(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				origNewRunner := newRunner
				newRunner = func(store *quota.Store) *runner.Runner {
					execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
						_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("mutated\n"), 0644)
						_ = os.RemoveAll(filepath.Join(dir, ".git"))
						cancel()
						return provider.Result{Response: `{"verdict":"approve","summary":"ok","findings":[],"inspected_scope":["main.go"],"unverified_areas":[]}`}
					})
					return &runner.Runner{
						Store:     store,
						Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
					}
				}
				defer func() { newRunner = origNewRunner }()
				outFile := filepath.Join(t.TempDir(), "out.json")
				var stderr bytes.Buffer
				code := execute(ctx, []string{"review", "--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "--author", "codex", "-o", outFile, "-p", "review"}, strings.NewReader(""), failingWriter{err: fmt.Errorf("stdout write broken")}, &stderr)
				return code, stderr.String()
			},
			wantCode:   2,
			wantStderr: "stdout write broken",
		},
		{
			name: "canceled refine rollback_failed with missing output dir",
			run: func(t *testing.T) (int, string) {
				dir, quotaPath, modelsPath := setupReviewGitRepo(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				origNewRunner := newRunner
				newRunner = func(store *quota.Store) *runner.Runner {
					execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
						_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("mutated\n"), 0644)
						_ = os.RemoveAll(filepath.Join(dir, ".git"))
						cancel()
						return provider.Result{Response: "partial"}
					})
					return &runner.Runner{
						Store:     store,
						Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
					}
				}
				defer func() { newRunner = origNewRunner }()
				missingOut := filepath.Join(t.TempDir(), "nonexistent", "dir", "out.json")
				var stdout, stderr bytes.Buffer
				code := execute(ctx, []string{"refine", "--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "-o", missingOut, "-p", "refine"}, strings.NewReader(""), &stdout, &stderr)
				return code, stderr.String()
			},
			wantCode:   2,
			wantStderr: "nonexistent",
		},
		{
			name: "canceled refine rollback_failed with --json=false and missing output dir",
			run: func(t *testing.T) (int, string) {
				dir, quotaPath, modelsPath := setupReviewGitRepo(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				origNewRunner := newRunner
				newRunner = func(store *quota.Store) *runner.Runner {
					execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
						_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("mutated\n"), 0644)
						_ = os.RemoveAll(filepath.Join(dir, ".git"))
						cancel()
						return provider.Result{Response: "partial"}
					})
					return &runner.Runner{
						Store:     store,
						Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
					}
				}
				defer func() { newRunner = origNewRunner }()
				missingOut := filepath.Join(t.TempDir(), "nonexistent", "dir", "out.json")
				var stdout, stderr bytes.Buffer
				code := execute(ctx, []string{"refine", "--json=false", "--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "-o", missingOut, "-p", "refine"}, strings.NewReader(""), &stdout, &stderr)
				return code, stderr.String()
			},
			wantCode:   2,
			wantStderr: "nonexistent",
		},
		{
			name: "direct writeJSON rollback_failed with failing stdout",
			run: func(t *testing.T) (int, string) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				defer cancel()
				var stderr bytes.Buffer
				code := writeJSON(ctx, failingWriter{err: fmt.Errorf("stdout write broken")}, &stderr, runner.Response{
					ReturnCode:     int(runner.ExitContractError),
					StopReason:     runner.StopReasonRollbackFailed,
					RollbackFailed: true,
				}, int(runner.ExitContractError))
				return code, stderr.String()
			},
			wantCode:   2,
			wantStderr: "stdout write broken",
		},
		{
			name: "direct writeJSON canceled with failing stdout",
			run: func(t *testing.T) (int, string) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				defer cancel()
				var stderr bytes.Buffer
				code := writeJSON(ctx, failingWriter{err: fmt.Errorf("stdout write broken")}, &stderr, runner.Response{ReturnCode: 0}, 0)
				return code, stderr.String()
			},
			wantCode:   130,
			wantStderr: "stdout write broken",
		},
		{
			name: "direct writeJSON deadline exceeded with failing stdout",
			run: func(t *testing.T) (int, string) {
				ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer cancel()
				var stderr bytes.Buffer
				code := writeJSON(ctx, failingWriter{err: fmt.Errorf("stdout write broken")}, &stderr, runner.Response{ReturnCode: 0}, 0)
				return code, stderr.String()
			},
			wantCode:   124,
			wantStderr: "stdout write broken",
		},
		{
			name: "plain-text run canceled with failing stdout",
			run: func(t *testing.T) (int, string) {
				dir, quotaPath, modelsPath := setupReviewGitRepo(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				origNewRunner := newRunner
				newRunner = func(store *quota.Store) *runner.Runner {
					execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
						cancel()
						return provider.Result{Response: "partial"}
					})
					return &runner.Runner{
						Store:     store,
						Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
					}
				}
				defer func() { newRunner = origNewRunner }()
				var stderr bytes.Buffer
				code := execute(ctx, []string{"run", "--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "-p", "run"}, strings.NewReader(""), failingWriter{err: fmt.Errorf("stdout write broken")}, &stderr)
				return code, stderr.String()
			},
			wantCode:   130,
			wantStderr: "stdout write broken",
		},
		{
			name: "plain-text run rollback_failed with failing stdout",
			run: func(t *testing.T) (int, string) {
				dir, quotaPath, modelsPath := setupReviewGitRepo(t)
				origNewRunner := newRunner
				newRunner = func(store *quota.Store) *runner.Runner {
					execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
						_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("mutated\n"), 0644)
						_ = os.RemoveAll(filepath.Join(dir, ".git"))
						return provider.Result{Response: "partial"}
					})
					return &runner.Runner{
						Store:     store,
						Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
					}
				}
				defer func() { newRunner = origNewRunner }()
				var stderr bytes.Buffer
				code := execute(context.Background(), []string{"run", "--sandbox", "workspace-write", "--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "-p", "run"}, strings.NewReader(""), failingWriter{err: fmt.Errorf("stdout write broken")}, &stderr)
				return code, stderr.String()
			},
			wantCode:   2,
			wantStderr: "stdout write broken",
		},
		{
			name: "plain-text dual rollback_failed with failing stdout",
			run: func(t *testing.T) (int, string) {
				dir, quotaPath, modelsPath := setupReviewGitRepo(t)
				origNewRunner := newRunner
				newRunner = func(store *quota.Store) *runner.Runner {
					execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
						_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("mutated\n"), 0644)
						_ = os.RemoveAll(filepath.Join(dir, ".git"))
						return provider.Result{Response: "partial"}
					})
					return &runner.Runner{
						Store:     store,
						Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
					}
				}
				defer func() { newRunner = origNewRunner }()
				var stderr bytes.Buffer
				code := execute(context.Background(), []string{"dual", "--sandbox", "workspace-write", "--json=false", "--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "-p", "dual"}, strings.NewReader(""), failingWriter{err: fmt.Errorf("stdout write broken")}, &stderr)
				return code, stderr.String()
			},
			wantCode:   2,
			wantStderr: "stdout write broken",
		},
		{
			name: "plain-text dual canceled with failing stdout",
			run: func(t *testing.T) (int, string) {
				dir, quotaPath, modelsPath := setupReviewGitRepo(t)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				origNewRunner := newRunner
				newRunner = func(store *quota.Store) *runner.Runner {
					execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
						cancel()
						return provider.Result{Response: "partial"}
					})
					return &runner.Runner{
						Store:     store,
						Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
					}
				}
				defer func() { newRunner = origNewRunner }()
				var stderr bytes.Buffer
				code := execute(ctx, []string{"dual", "--json=false", "--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "-p", "dual"}, strings.NewReader(""), failingWriter{err: fmt.Errorf("stdout write broken")}, &stderr)
				return code, stderr.String()
			},
			wantCode:   130,
			wantStderr: "stdout write broken",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stderr := tc.run(t)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d (stderr=%q)", code, tc.wantCode, stderr)
			}
			if !strings.Contains(stderr, tc.wantStderr) {
				t.Fatalf("stderr = %q, want substring %q", stderr, tc.wantStderr)
			}
		})
	}
}

func TestSIGPIPEHelper(t *testing.T) {
	mode := os.Getenv("AGENT_RUNNER_SIGPIPE_HELPER")
	if mode == "" {
		return
	}
	dir := os.Getenv("AGENT_RUNNER_TEST_DIR")
	quotaPath := os.Getenv("AGENT_RUNNER_QUOTA_FILE")
	modelsPath := os.Getenv("AGENT_RUNNER_TEST_MODELS_FILE")

	switch mode {
	case "stdout_rollback_failed":
		newRunner = func(store *quota.Store) *runner.Runner {
			execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
				_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("mutated\n"), 0644)
				_ = os.RemoveAll(filepath.Join(dir, ".git"))
				return provider.Result{Response: "partial"}
			})
			return &runner.Runner{
				Store:     store,
				Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
			}
		}
		os.Exit(runMain(context.Background(), []string{
			"dual", "--sandbox", "workspace-write", "--json=false",
			"--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "-p", "dual",
		}, os.Stdin, os.Stdout, os.Stderr))
	case "stderr_progress_restore":
		markerPath := os.Getenv("AGENT_RUNNER_MUTATED_MARKER")
		syncFile := os.NewFile(3, "sync")
		newRunner = func(store *quota.Store) *runner.Runner {
			execFn := funcExecutor(func(execCtx context.Context, req provider.Request) provider.Result {
				target := filepath.Join(dir, "main.go")
				if err := os.WriteFile(target, []byte("mutated\n"), 0644); err != nil {
					return provider.Result{Error: &provider.Error{Err: err}, ReturnCode: 1}
				}
				if got, err := os.ReadFile(target); err != nil || string(got) != "mutated\n" {
					return provider.Result{Error: &provider.Error{Err: fmt.Errorf("failed to verify mutated file")}, ReturnCode: 1}
				}
				if err := os.WriteFile(markerPath, []byte("mutated\n"), 0644); err != nil {
					return provider.Result{Error: &provider.Error{Err: err}, ReturnCode: 1}
				}
				if syncFile != nil {
					_, _ = io.ReadAll(syncFile)
					_ = syncFile.Close()
				}
				return provider.Result{Response: "ok"}
			})
			return &runner.Runner{
				Store:     store,
				Providers: map[string]runner.Executor{"claude": execFn, "codex": execFn, "agy": execFn},
			}
		}
		os.Exit(runMain(context.Background(), []string{
			"run", "--sandbox", "workspace-write", "--progress", "ndjson",
			"--quota-file", quotaPath, "--models-file", modelsPath, "--cwd", dir, "-p", "hello",
		}, os.Stdin, os.Stdout, os.Stderr))
	default:
		t.Fatalf("unknown helper mode %q", mode)
	}
}

func setupClosedPipeGitRepo(t *testing.T) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init"},
		{"config", "user.email", "test@example.com"},
		{"config", "user.name", "Test User"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}
	for _, args := range [][]string{
		{"add", "main.go"},
		{"commit", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	quotaPath := filepath.Join(dir, "quota.json")
	if err := os.WriteFile(quotaPath, []byte("{}"), 0644); err != nil {
		t.Fatalf("write quota.json: %v", err)
	}
	modelsPath := filepath.Join(dir, "models.json")
	if err := os.WriteFile(modelsPath, []byte("{}"), 0644); err != nil {
		t.Fatalf("write models.json: %v", err)
	}
	return dir, quotaPath, modelsPath
}

func TestRunMainClosedPipeSubprocess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	t.Run("closed stdout pipe preserves rollback_failed exit 2", func(t *testing.T) {
		dir, quotaPath, modelsPath := setupClosedPipeGitRepo(t)
		rOut, wOut, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		_ = rOut.Close()
		defer wOut.Close()

		var stderr bytes.Buffer
		cmd := exec.Command(exe, "-test.run=^TestSIGPIPEHelper$")
		cmd.Env = append(os.Environ(),
			"AGENT_RUNNER_SIGPIPE_HELPER=stdout_rollback_failed",
			"AGENT_RUNNER_TEST_DIR="+dir,
			"AGENT_RUNNER_QUOTA_FILE="+quotaPath,
			"AGENT_RUNNER_TEST_MODELS_FILE="+modelsPath,
		)
		cmd.Stdout = wOut
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatalf("cmd.Start: %v", err)
		}
		_ = wOut.Close()

		err = cmd.Wait()
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			t.Fatalf("expected normal exit (not killed by signal), err=%v, state=%v", err, cmd.ProcessState)
		}
		if code := cmd.ProcessState.ExitCode(); code != 2 {
			t.Fatalf("exit code = %d, want 2 (stderr=%q)", code, stderr.String())
		}
	})

	t.Run("closed stderr pipe restores modified workspace", func(t *testing.T) {
		dir, quotaPath, modelsPath := setupClosedPipeGitRepo(t)
		markerPath := filepath.Join(t.TempDir(), "mutated.marker")
		baseline, err := os.ReadFile(filepath.Join(dir, "main.go"))
		if err != nil {
			t.Fatalf("read baseline: %v", err)
		}

		rErr, wErr, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe stderr: %v", err)
		}
		defer rErr.Close()
		defer wErr.Close()

		rSync, wSync, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe sync: %v", err)
		}
		defer rSync.Close()
		defer wSync.Close()

		var stdout bytes.Buffer
		cmd := exec.Command(exe, "-test.run=^TestSIGPIPEHelper$")
		cmd.Env = append(os.Environ(),
			"AGENT_RUNNER_SIGPIPE_HELPER=stderr_progress_restore",
			"AGENT_RUNNER_TEST_DIR="+dir,
			"AGENT_RUNNER_QUOTA_FILE="+quotaPath,
			"AGENT_RUNNER_TEST_MODELS_FILE="+modelsPath,
			"AGENT_RUNNER_MUTATED_MARKER="+markerPath,
		)
		cmd.Stdout = &stdout
		cmd.Stderr = wErr
		cmd.ExtraFiles = []*os.File{rSync}
		if err := cmd.Start(); err != nil {
			t.Fatalf("cmd.Start: %v", err)
		}
		_ = wErr.Close()
		_ = rSync.Close()

		sawStart := false
		scanner := bufio.NewScanner(rErr)
		for scanner.Scan() {
			var ev runner.Event
			if err := json.Unmarshal(scanner.Bytes(), &ev); err == nil && ev.Phase == "attempt" && ev.State == "start" {
				sawStart = true
				break
			}
		}
		if err := scanner.Err(); err != nil {
			t.Fatalf("read stderr progress: %v", err)
		}
		if !sawStart {
			_ = wSync.Close()
			_ = cmd.Wait()
			t.Fatalf("did not observe attempt/start on stderr (stdout=%q)", stdout.String())
		}
		// Close stderr read end after attempt/start so attempt/end hits EPIPE, then release provider.
		_ = rErr.Close()
		_ = wSync.Close()

		err = cmd.Wait()
		if cmd.ProcessState == nil || !cmd.ProcessState.Exited() {
			t.Fatalf("expected normal exit (not killed by signal), err=%v, state=%v", err, cmd.ProcessState)
		}
		if code := cmd.ProcessState.ExitCode(); code == 0 || code == 141 {
			t.Fatalf("exit code = %d, want non-zero and not 141 (stdout=%q)", code, stdout.String())
		}

		markerBytes, err := os.ReadFile(markerPath)
		if err != nil {
			t.Fatalf("read mutation marker (provider did not mutate file): %v", err)
		}
		if string(markerBytes) != "mutated\n" {
			t.Fatalf("mutation marker = %q, want %q", string(markerBytes), "mutated\n")
		}

		got, err := os.ReadFile(filepath.Join(dir, "main.go"))
		if err != nil {
			t.Fatalf("read restored file: %v", err)
		}
		if string(got) != string(baseline) {
			t.Fatalf("main.go = %q, want restored baseline %q", string(got), string(baseline))
		}
	})
}

func TestExecutePlainTextRollbackFailedPayloadDoesNotPromoteExitCode(t *testing.T) {
	cfgDir := t.TempDir()
	quotaPath := filepath.Join(cfgDir, "quota.json")
	modelsPath := filepath.Join(cfgDir, "models.json")
	if err := os.WriteFile(modelsPath, []byte(`{}`), 0644); err != nil {
		t.Fatal(err)
	}

	var executed bool
	origNewRunner := newRunner
	newRunner = func(store *quota.Store) *runner.Runner {
		execFn := funcExecutor(func(context.Context, provider.Request) provider.Result {
			executed = true
			return provider.Result{Response: `{"rollback_failed":true,"stop_reason":"rollback_failed"}`}
		})
		return &runner.Runner{
			Providers: map[string]runner.Executor{
				"claude": execFn,
				"codex":  execFn,
				"agy":    execFn,
			},
		}
	}
	defer func() { newRunner = origNewRunner }()

	var stdout, stderr bytes.Buffer
	badOut := filepath.Join(t.TempDir(), "missing", "out.txt")
	code := execute(context.Background(), []string{
		"run", "--provider", "claude", "--quota-file", quotaPath, "--models-file", modelsPath, "-p", "hello", "-o", badOut,
	}, strings.NewReader(""), &stdout, &stderr)
	if !executed {
		t.Fatal("expected mocked provider executor to run")
	}
	if code != 1 {
		t.Fatalf("execute() = %d, want 1 (stderr=%q)", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "no such file or directory") && !strings.Contains(stderr.String(), "create output") && !strings.Contains(stderr.String(), "open ") {
		t.Fatalf("expected output creation/open error in stderr, got %q", stderr.String())
	}
}

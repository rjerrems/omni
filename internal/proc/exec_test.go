package proc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"
)

func TestStdinLiteral(t *testing.T) {
	prompt := strings.Repeat("$(touch /should-never-exist) `exit` ' \"\n", 10000)
	result, err := Run(context.Background(), Spec{Path: "/bin/cat", Stdin: prompt})
	if err != nil || result.ReturnCode != 0 || result.Stdout != prompt {
		t.Fatalf("stdin roundtrip failed: %v, code %d", err, result.ReturnCode)
	}
}

func TestCancellationCleansProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	done := make(chan Result, 1)
	go func() {
		result, runErr := Run(ctx, Spec{Path: "/bin/sh", Args: []string{"-c", `trap '' TERM; sh -c 'trap "" TERM; while :; do sleep 1; done' & echo $! > "$1"; wait`, "sh", pidFile}, Grace: 30 * time.Millisecond})
		if !errors.Is(runErr, ErrInterrupt) {
			t.Errorf("Run error = %v, want interrupt", runErr)
		}
		done <- result
	}()
	pid := awaitPID(t, pidFile)
	cancel(ErrInterrupt)
	select {
	case result := <-done:
		if result.ReturnCode != 130 {
			t.Fatalf("code = %d", result.ReturnCode)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation hung")
	}
	assertDead(t, pid)
}

func TestNormalExitCleansPipeHoldingDescendants(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{{"successful parent", 0}, {"failed parent", 7}} {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf(`sh -c 'trap "" TERM; sleep 60' & echo $!; exit %d`, tc.code)
			result, err := Run(context.Background(), Spec{Path: "/bin/sh", Args: []string{"-c", script}, Grace: 30 * time.Millisecond})
			if (err != nil) != (tc.code != 0) || result.ReturnCode != tc.code {
				t.Fatalf("result = %+v, error = %v", result, err)
			}
			pid, parseErr := strconv.Atoi(strings.TrimSpace(result.Stdout))
			if parseErr != nil {
				t.Fatal(parseErr)
			}
			assertDead(t, pid)
		})
	}
}

func TestCleanupWith(t *testing.T) {
	for _, tc := range []struct {
		name      string
		goos      string
		termErr   error
		killErr   error
		wantCalls int
		wantErr   error
	}{
		{"linux TERM ESRCH", "linux", syscall.ESRCH, nil, 1, nil},
		{"darwin TERM ESRCH", "darwin", syscall.ESRCH, nil, 1, nil},
		{"linux TERM EPERM", "linux", syscall.EPERM, nil, 2, syscall.EPERM},
		{"darwin TERM EPERM", "darwin", syscall.EPERM, nil, 1, nil},
		{"linux KILL ESRCH", "linux", nil, syscall.ESRCH, 2, nil},
		{"darwin KILL ESRCH", "darwin", nil, syscall.ESRCH, 2, nil},
		{"linux KILL EPERM", "linux", nil, syscall.EPERM, 2, syscall.EPERM},
		{"darwin KILL EPERM", "darwin", nil, syscall.EPERM, 2, nil},
		{"linux TERM EINVAL", "linux", syscall.EINVAL, nil, 2, syscall.EINVAL},
		{"darwin TERM EINVAL", "darwin", syscall.EINVAL, nil, 2, syscall.EINVAL},
		{"linux KILL EINVAL", "linux", nil, syscall.EINVAL, 2, syscall.EINVAL},
		{"darwin KILL EINVAL", "darwin", nil, syscall.EINVAL, 2, syscall.EINVAL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const pid = 123
			signals := []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}
			killErrors := []error{tc.termErr, tc.killErr}
			calls := 0
			kill := func(group int, sig syscall.Signal) error {
				if calls >= tc.wantCalls {
					t.Fatalf("unexpected kill(%d, %v)", group, sig)
				}
				if group != -pid || sig != signals[calls] {
					t.Fatalf("kill(%d, %v), want kill(%d, %v)", group, sig, -pid, signals[calls])
				}
				err := killErrors[calls]
				calls++
				return err
			}
			err := cleanupWith(tc.goos, kill, pid, 0)
			if calls != tc.wantCalls {
				t.Errorf("kill called %d times, want %d", calls, tc.wantCalls)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("cleanupWith() error = %v, want %v", err, tc.wantErr)
			}
			if err != nil && !strings.HasPrefix(err.Error(), "clean up process group: ") {
				t.Errorf("cleanupWith() error = %q, want cleanup context", err)
			}
		})
	}
}

func TestCancellationCodes(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
		want  int
	}{{"interrupt", ErrInterrupt, 130}, {"terminate", ErrTerminate, 143}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			cancel(tc.cause)
			result, err := Run(ctx, Spec{Path: "/bin/true"})
			if !errors.Is(err, tc.cause) || result.ReturnCode != tc.want {
				t.Fatalf("got %+v, %v", result, err)
			}
		})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	result, err := Run(ctx, Spec{Path: "/bin/sleep", Args: []string{"60"}, Grace: 20 * time.Millisecond})
	if !errors.Is(err, context.DeadlineExceeded) || result.ReturnCode != 124 {
		t.Fatalf("timeout: %+v, %v", result, err)
	}
}

func TestMissingBinary(t *testing.T) {
	result, err := Run(context.Background(), Spec{Path: "/nonexistent/agent-runner-test"})
	if err == nil || result.ReturnCode != 127 {
		t.Fatalf("got %+v, %v", result, err)
	}
}

func TestStartWithRetry(t *testing.T) {
	const path = "/test/command"
	busy := &os.PathError{Op: "fork/exec", Path: path, Err: syscall.ETXTBSY}
	for _, tc := range []struct {
		name           string
		startErr       error
		successAttempt int
		cancelBefore   bool
		cancelOnWait   int
		wantAttempts   int
		wantDelaysMS   []int
		wantCode       int
		wantErr        error
	}{
		{
			name:           "transient busy executable",
			startErr:       busy,
			successAttempt: 4,
			wantAttempts:   4,
			wantDelaysMS:   []int{1, 2, 4},
		},
		{
			name:         "busy executable exhausts capped backoff",
			startErr:     busy,
			wantAttempts: 10,
			wantDelaysMS: []int{1, 2, 4, 8, 16, 32, 50, 50, 50},
			wantCode:     127,
			wantErr:      syscall.ETXTBSY,
		},
		{
			name:         "non-retryable error",
			startErr:     syscall.ENOENT,
			wantAttempts: 1,
			wantCode:     127,
			wantErr:      syscall.ENOENT,
		},
		{
			name:         "canceled before start",
			cancelBefore: true,
			wantCode:     143,
			wantErr:      ErrTerminate,
		},
		{
			name:         "canceled during backoff",
			startErr:     busy,
			cancelOnWait: 2,
			wantAttempts: 2,
			wantDelaysMS: []int{1, 2},
			wantCode:     143,
			wantErr:      ErrTerminate,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			if tc.cancelBefore {
				cancel(ErrTerminate)
			}
			var attempts, stops int
			var delays []time.Duration
			code, err := startWithRetry(ctx, path, func() error {
				attempts++
				if attempts == tc.successAttempt {
					return nil
				}
				return tc.startErr
			}, func(delay time.Duration) (<-chan time.Time, func()) {
				delays = append(delays, delay)
				ready := make(chan time.Time)
				if len(delays) == tc.cancelOnWait {
					// Leave the timer unready so cancellation releases the wait.
					cancel(ErrTerminate)
				} else {
					close(ready)
				}
				return ready, func() { stops++ }
			})
			if code != tc.wantCode || !errors.Is(err, tc.wantErr) {
				t.Fatalf("startWithRetry() = (%d, %v), want (%d, %v)", code, err, tc.wantCode, tc.wantErr)
			}
			if code == 127 && err.Error() != "start "+path+": "+tc.startErr.Error() {
				t.Errorf("startWithRetry() error = %q, want start path and original error", err)
			}
			if attempts != tc.wantAttempts {
				t.Errorf("start attempts = %d, want %d", attempts, tc.wantAttempts)
			}
			var wantDelays []time.Duration
			for _, ms := range tc.wantDelaysMS {
				wantDelays = append(wantDelays, time.Duration(ms)*time.Millisecond)
			}
			if !slices.Equal(delays, wantDelays) {
				t.Errorf("backoff delays = %v, want %v", delays, wantDelays)
			}
			if stops != len(wantDelays) {
				t.Errorf("timers stopped = %d, want %d", stops, len(wantDelays))
			}
		})
	}
}

func awaitPID(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		data, readErr := os.ReadFile(path)
		if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
			t.Fatal(readErr)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err == nil {
			return pid
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("child did not start")
	return 0
}

func assertDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return
		}
		if runtime.GOOS == "linux" {
			data, readErr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if errors.Is(readErr, os.ErrNotExist) || errors.Is(readErr, syscall.ESRCH) {
				return
			}
			if readErr != nil {
				t.Fatal(readErr)
			}
			// Container PID 1 may leave an already-killed orphan as a zombie.
			if strings.Contains(string(data), ") Z ") {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("descendant %d is still running", pid)
}

func TestHeadTailBuffer(t *testing.T) {
	for _, tc := range []struct {
		name      string
		limit     int
		chunks    []string
		wantExact string
		wantHead  string
		wantTail  string
		wantMark  bool
	}{
		{
			name:      "unbounded",
			limit:     0,
			chunks:    []string{"hello ", "world"},
			wantExact: "hello world",
		},
		{
			name:      "within limit",
			limit:     20,
			chunks:    []string{"hello ", "world"},
			wantExact: "hello world",
		},
		{
			name:     "head and tail with marker",
			limit:    200,
			chunks:   []string{"HEAD:", strings.Repeat("a", 150), strings.Repeat("b", 150), ":TAIL"},
			wantHead: "HEAD:",
			wantTail: ":TAIL",
			wantMark: true,
		},
		{
			name:     "single oversized write preserves head and tail",
			limit:    200,
			chunks:   []string{"HEAD:" + strings.Repeat("a", 150) + strings.Repeat("b", 150) + ":TAIL"},
			wantHead: "HEAD:",
			wantTail: ":TAIL",
			wantMark: true,
		},
		{
			name:     "small limit where marker does not fit",
			limit:    10,
			chunks:   []string{"0123456789abcdef"},
			wantMark: false,
		},
		{
			name:     "small limit two-byte utf8 runes",
			limit:    9,
			chunks:   []string{strings.Repeat("é", 10)},
			wantMark: false,
		},
		{
			name:     "small limit three-byte utf8 runes",
			limit:    7,
			chunks:   []string{strings.Repeat("€", 10)},
			wantMark: false,
		},
		{
			name:     "small limit four-byte utf8 runes",
			limit:    9,
			chunks:   []string{strings.Repeat("🚀", 10)},
			wantMark: false,
		},
		{
			name:     "tiny limit one byte with multibyte rune",
			limit:    1,
			chunks:   []string{"é"},
			wantMark: false,
		},
		{
			name:     "utf8 boundary preserved",
			limit:    100,
			chunks:   []string{strings.Repeat("é", 40), strings.Repeat("x", 100), strings.Repeat("é", 40)},
			wantHead: "é",
			wantTail: "é",
			wantMark: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf headTailBuffer
			buf.limit = tc.limit
			for _, c := range tc.chunks {
				n, err := buf.Write([]byte(c))
				if err != nil || n != len(c) {
					t.Fatalf("Write(%q) = (%d, %v)", c, n, err)
				}
			}
			got := buf.String()
			if tc.wantExact != "" {
				if got != tc.wantExact {
					t.Fatalf("got %q, want %q", got, tc.wantExact)
				}
				return
			}
			if tc.limit > 0 && len(got) > tc.limit {
				t.Fatalf("len(got) = %d > limit %d", len(got), tc.limit)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("output is not valid UTF-8: %q", got)
			}
			if tc.wantMark && !strings.Contains(got, "...[truncated ") {
				t.Fatalf("expected truncation marker in %q", got)
			}
			if !tc.wantMark && strings.Contains(got, "...[truncated ") {
				t.Fatalf("unexpected truncation marker in %q", got)
			}
			if tc.wantHead != "" && !strings.HasPrefix(got, tc.wantHead) {
				t.Fatalf("got %q, want prefix %q", got, tc.wantHead)
			}
			if tc.wantTail != "" && !strings.HasSuffix(got, tc.wantTail) {
				t.Fatalf("got %q, want suffix %q", got, tc.wantTail)
			}
		})
	}
}

func TestHeadTailBufferChunkingEquivalence(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limit  int
		input  string
		splits []int
	}{
		{
			name:   "ascii limit 200",
			limit:  200,
			input:  "HEAD:" + strings.Repeat("a", 150) + strings.Repeat("b", 150) + ":TAIL",
			splits: []int{5, 50, 100, 199},
		},
		{
			name:   "two-byte utf8 limit 9",
			limit:  9,
			input:  strings.Repeat("é", 10),
			splits: []int{1, 2, 3, 5, 9},
		},
		{
			name:   "three-byte utf8 limit 11",
			limit:  11,
			input:  strings.Repeat("€", 10),
			splits: []int{1, 2, 4, 8},
		},
		{
			name:   "four-byte utf8 limit 13",
			limit:  13,
			input:  strings.Repeat("🚀", 10),
			splits: []int{1, 3, 4, 7},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runWithChunks := func(chunks []string) string {
				buf := headTailBuffer{limit: tc.limit}
				for _, c := range chunks {
					if _, err := buf.Write([]byte(c)); err != nil {
						t.Fatal(err)
					}
				}
				got := buf.String()
				if len(got) > tc.limit {
					t.Fatalf("len(got) = %d > limit %d", len(got), tc.limit)
				}
				if !utf8.ValidString(got) {
					t.Fatalf("invalid UTF-8: %q", got)
				}
				return got
			}
			baseline := runWithChunks([]string{tc.input})
			for _, split := range tc.splits {
				got := runWithChunks([]string{tc.input[:split], tc.input[split:]})
				if got != baseline {
					t.Fatalf("split %d: got %q, want %q", split, got, baseline)
				}
			}
			var byteChunks []string
			for i := 0; i < len(tc.input); i++ {
				byteChunks = append(byteChunks, tc.input[i:i+1])
			}
			if got := runWithChunks(byteChunks); got != baseline {
				t.Fatalf("1-byte chunks: got %q, want %q", got, baseline)
			}
		})
	}
}

func TestParallelWriteAndRunNoETXTBSY(t *testing.T) {
	dir := t.TempDir()
	const workers = 12
	const iters = 15
	var wg sync.WaitGroup
	errs := make(chan error, workers*iters)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				script := filepath.Join(dir, fmt.Sprintf("script-%d-%d.sh", worker, i))
				if err := os.WriteFile(script, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
					errs <- fmt.Errorf("worker %d iter %d write: %w", worker, i, err)
					return
				}
				res, err := Run(context.Background(), Spec{Path: script})
				if err != nil {
					errs <- fmt.Errorf("worker %d iter %d run: %w", worker, i, err)
					return
				}
				if res.ReturnCode != 0 || strings.TrimSpace(res.Stdout) != "ok" {
					errs <- fmt.Errorf("worker %d iter %d unexpected result: %+v", worker, i, res)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

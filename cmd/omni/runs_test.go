package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/runner"
	"github.com/rjerrems/omni/internal/runs"
)

func TestRunsCLIListAndShow(t *testing.T) {
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	store := &runs.Store{Dir: runs.ResolveDir(quotaPath)}

	payload, err := json.Marshal(map[string]any{
		"ok":           true,
		"returncode":   0,
		"stop_reason":  "ok",
		"duration_s":   3.5,
		"total_tokens": 120,
		"results": []map[string]any{
			{"ok": true, "provider": "claude", "model": "claude-opus-5-5", "response": "branch A"},
			{"ok": true, "provider": "codex", "model": "gpt-6-astra", "response": "branch B"},
		},
		"synthesis": map[string]any{
			"provider": "agy",
			"model":    "gemini-4-carbon-high",
			"response": "final synthesized design",
		},
	})
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	rec, _, err := store.Save(context.Background(), "dual", dir, payload)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}

	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"runs", "list", "--quota-file", quotaPath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runs list = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), rec.RunID) {
		t.Fatalf("runs list output %q missing %q", stdout.String(), rec.RunID)
	}

	stdout.Reset()
	stderr.Reset()
	code = runMain(context.Background(), []string{"runs", "show", "last", "--quota-file", quotaPath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runs show last = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "final synthesized design") {
		t.Fatalf("runs show output missing synthesis:\n%s", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runMain(context.Background(), []string{"runs", "show", rec.RunID, "--section", "results", "--quota-file", quotaPath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runs show --section results = %d, want 0; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "branch A") || !strings.Contains(stdout.String(), "branch B") {
		t.Fatalf("runs show --section results missing branches:\n%s", stdout.String())
	}
}

type stubExecutor func(ctx context.Context, req provider.Request) provider.Result

func (f stubExecutor) Execute(ctx context.Context, req provider.Request) provider.Result {
	return f(ctx, req)
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("stdout closed") }

// execEnv isolates telemetry, HOME and the runs directory, and installs a stub runner.
func execEnv(t *testing.T, exec stubExecutor) (quotaPath, runsDir string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("OMNI_TELEMETRY_PATH", filepath.Join(dir, "telemetry.jsonl"))
	t.Setenv("TOKEN_LEDGER_DISABLE", "1")
	runsDir = filepath.Join(dir, "saved-runs")
	t.Setenv("OMNI_RUNS_DIR", "")
	t.Setenv("AGENT_RUNNER_RUNS_DIR", runsDir)
	old := newRunner
	newRunner = func(store *quota.Store) *runner.Runner {
		return &runner.Runner{Store: store, Providers: map[string]runner.Executor{"claude": exec, "codex": exec, "agy": exec}}
	}
	t.Cleanup(func() { newRunner = old })
	return filepath.Join(dir, "quota.json"), runsDir
}

func okExecutor() stubExecutor {
	return func(context.Context, provider.Request) provider.Result {
		return provider.Result{Response: "stub answer", TokensUsed: 7}
	}
}

func execute2(t *testing.T, ctx context.Context, stdout io.Writer, args ...string) (int, string) {
	t.Helper()
	var stderr bytes.Buffer
	code := execute(ctx, args, strings.NewReader(""), stdout, &stderr)
	return code, stderr.String()
}

func loadLast(t *testing.T, runsDir string) map[string]any {
	t.Helper()
	rec, _, err := (&runs.Store{Dir: runsDir}).Load(context.Background(), "last")
	if err != nil {
		t.Fatalf("load last run: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Payload, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestExecuteFormatMatrix(t *testing.T) {
	tests := []struct {
		name   string
		args   []string
		withO  bool
		check  func(t *testing.T, stdout string, file string)
		hasOut bool
	}{
		{name: "report", args: []string{"--format", "report"}, check: func(t *testing.T, out, _ string) {
			if out == "" || strings.HasPrefix(out, "{") || !strings.Contains(out, "stub answer") {
				t.Fatalf("report stdout = %q", out)
			}
		}},
		{name: "report-o", args: []string{"--format", "report"}, withO: true, check: func(t *testing.T, out, file string) {
			if out == "" || strings.HasPrefix(out, "{") || !strings.Contains(file, "stub answer") || !strings.HasPrefix(file, "{") {
				t.Fatalf("stdout=%q file=%q", out, file)
			}
		}},
		{name: "summary", args: []string{"--format", "summary"}, check: func(t *testing.T, out, _ string) {
			var m map[string]any
			if err := json.Unmarshal([]byte(out), &m); err != nil {
				t.Fatalf("summary %q: %v", out, err)
			}
			if _, ok := m["output_file"]; ok {
				t.Fatalf("summary without -o has output_file: %q", out)
			}
			if m["ok"] != true || m["run_id"] == "" {
				t.Fatalf("summary = %v", m)
			}
		}},
		{name: "summary-o", args: []string{"--format", "summary"}, withO: true, check: func(t *testing.T, out, file string) {
			var m map[string]any
			if err := json.Unmarshal([]byte(out), &m); err != nil || m["output_file"] == "" || m["output_file"] == nil {
				t.Fatalf("summary %q: %v", out, err)
			}
			if !strings.Contains(file, "stub answer") {
				t.Fatalf("file=%q", file)
			}
		}},
		{name: "json", args: []string{"--format", "json"}, check: func(t *testing.T, out, _ string) {
			if !strings.Contains(out, "stub answer") || !strings.HasPrefix(out, "{") {
				t.Fatalf("json stdout = %q", out)
			}
		}},
		{name: "json-o", args: []string{"--format=json"}, withO: true, check: func(t *testing.T, out, file string) {
			var m map[string]any
			if err := json.Unmarshal([]byte(out), &m); err != nil || m["output_file"] == nil {
				t.Fatalf("json -o stdout %q: %v", out, err)
			}
			if strings.Contains(out, "stub answer") || !strings.Contains(file, "stub answer") {
				t.Fatalf("stdout=%q file=%q", out, file)
			}
		}},
		{name: "auto", args: nil, check: func(t *testing.T, out, _ string) {
			if out != "stub answer\n" {
				t.Fatalf("auto stdout = %q", out)
			}
		}},
		{name: "auto-o", args: nil, withO: true, check: func(t *testing.T, out, file string) {
			if out != "" || file != "stub answer\n" {
				t.Fatalf("stdout=%q file=%q", out, file)
			}
		}},
		{name: "auto-json", args: []string{"--json"}, check: func(t *testing.T, out, _ string) {
			if !strings.Contains(out, "stub answer") {
				t.Fatalf("stdout=%q", out)
			}
		}},
		{name: "auto-json-o", args: []string{"--json"}, withO: true, check: func(t *testing.T, out, file string) {
			var m map[string]any
			if err := json.Unmarshal([]byte(out), &m); err != nil || m["output_file"] == nil || m["run_id"] == nil {
				t.Fatalf("stdout %q: %v", out, err)
			}
			if !strings.Contains(file, "stub answer") {
				t.Fatalf("file=%q", file)
			}
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			quotaPath, runsDir := execEnv(t, okExecutor())
			outFile := filepath.Join(t.TempDir(), "out.txt")
			args := append([]string{"run", "--quota-file", quotaPath, "-p", "hi"}, tc.args...)
			if tc.withO {
				args = append(args, "-o", outFile)
			}
			var stdout bytes.Buffer
			code, stderr := execute2(t, context.Background(), &stdout, args...)
			if code != 0 {
				t.Fatalf("exit %d; stderr=%s", code, stderr)
			}
			var file string
			if tc.withO {
				data, err := os.ReadFile(outFile)
				if err != nil {
					t.Fatal(err)
				}
				file = string(data)
			}
			tc.check(t, stdout.String(), file)
			if saved := loadLast(t, runsDir); saved["ok"] != true {
				t.Fatalf("saved = %v", saved)
			}
		})
	}
}

func TestExecuteUnwritableOutputEmitsNoSuccessOnStdout(t *testing.T) {
	for _, format := range []string{"report", "summary", "json", "auto"} {
		t.Run(format, func(t *testing.T) {
			quotaPath, _ := execEnv(t, okExecutor())
			bad := filepath.Join(t.TempDir(), "missing", "out.json")
			var stdout bytes.Buffer
			code, stderr := execute2(t, context.Background(), &stdout, "run", "--quota-file", quotaPath, "-p", "hi", "--format", format, "--json", "-o", bad)
			if code == 0 {
				t.Fatalf("exit 0, want failure; stderr=%s", stderr)
			}
			if stdout.Len() != 0 {
				t.Fatalf("stdout leaked before output commit: %q", stdout.String())
			}
		})
	}
}

func TestExecuteFailingStdout(t *testing.T) {
	for _, format := range []string{"report", "summary", "json", "auto"} {
		t.Run(format, func(t *testing.T) {
			quotaPath, _ := execEnv(t, okExecutor())
			code, _ := execute2(t, context.Background(), failWriter{}, "run", "--quota-file", quotaPath, "-p", "hi", "--format", format)
			if code == 0 {
				t.Fatal("exit 0 despite failing stdout")
			}
		})
	}
}

func TestExecuteCancelledReconciliation(t *testing.T) {
	for _, extra := range [][]string{{"--format", "json"}, {}} {
		t.Run(strings.Join(extra, "_"), func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			quotaPath, runsDir := execEnv(t, func(context.Context, provider.Request) provider.Result {
				cancel(proc.ErrTerminate)
				return provider.Result{Response: "stub answer"}
			})
			outFile := filepath.Join(t.TempDir(), "out.json")
			args := append([]string{"run", "--quota-file", quotaPath, "-p", "hi", "-o", outFile}, extra...)
			var stdout bytes.Buffer
			code, stderr := execute2(t, ctx, &stdout, args...)
			want := proc.CancellationCode(ctx)
			if code != want || code == 0 {
				t.Fatalf("exit %d, want %d; stderr=%s", code, want, stderr)
			}
			saved := loadLast(t, runsDir)
			if saved["ok"] == true || int(saved["returncode"].(float64)) != want {
				t.Fatalf("saved record not cancelled: %v", saved)
			}
			if len(extra) > 0 {
				data, _ := os.ReadFile(outFile)
				var m map[string]any
				if err := json.Unmarshal(data, &m); err != nil || int(m["returncode"].(float64)) != want || m["ok"] == true {
					t.Fatalf("output file %q: %v", data, err)
				}
			}
		})
	}
}

func TestExecuteRunStorePersistence(t *testing.T) {
	t.Run("isolates inherited runs directory", func(t *testing.T) {
		sentinelDir := t.TempDir()
		t.Setenv("OMNI_RUNS_DIR", sentinelDir)
		quotaPath, runsDir := execEnv(t, okExecutor())
		if code, stderr := execute2(t, context.Background(), io.Discard, "run", "--quota-file", quotaPath, "-p", "hi"); code != 0 {
			t.Fatalf("code=%d stderr=%s", code, stderr)
		}
		entries, err := os.ReadDir(sentinelDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("inherited runs directory was written to: %v", entries)
		}
		if _, _, err := (&runs.Store{Dir: runsDir}).Load(context.Background(), "last"); err != nil {
			t.Fatalf("load record from temporary run store: %v", err)
		}
	})
	t.Run("unwritable", func(t *testing.T) {
		quotaPath, _ := execEnv(t, okExecutor())
		blocker := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(blocker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AGENT_RUNNER_RUNS_DIR", filepath.Join(blocker, "runs"))
		var stdout bytes.Buffer
		code, stderr := execute2(t, context.Background(), &stdout, "run", "--quota-file", quotaPath, "-p", "hi")
		if code != 0 || stdout.String() != "stub answer\n" || !strings.Contains(stderr, "warning: save run record") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout.String(), stderr)
		}
	})
	t.Run("unwritable-ndjson", func(t *testing.T) {
		quotaPath, _ := execEnv(t, okExecutor())
		blocker := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(blocker, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("AGENT_RUNNER_RUNS_DIR", filepath.Join(blocker, "runs"))
		var stdout bytes.Buffer
		code, stderr := execute2(t, context.Background(), &stdout, "run", "--quota-file", quotaPath, "-p", "hi", "--progress", "ndjson")
		if code != 0 {
			t.Fatalf("code=%d stderr=%s", code, stderr)
		}
		warned := false
		for _, line := range strings.Split(strings.TrimSpace(stderr), "\n") {
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatalf("non-JSON stderr line %q", line)
			}
			if m["type"] == "warning" {
				warned = true
			}
		}
		if !warned {
			t.Fatalf("no warning event in %q", stderr)
		}
	})
	for _, tc := range []struct {
		name      string
		omniEnv   string
		legacyEnv string
		wantSaved bool
	}{
		{name: "legacy-off", legacyEnv: "off"},
		{name: "legacy-none", legacyEnv: "none"},
		{name: "omni-off", omniEnv: "off"},
		{name: "omni-none", omniEnv: "none"},
		{name: "omni-off-overrides-legacy-dir", omniEnv: "off", legacyEnv: "should-not-create"},
		{name: "omni-dir-overrides-legacy-off", omniEnv: "kept", legacyEnv: "off", wantSaved: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			quotaPath, _ := execEnv(t, okExecutor())
			cwd := t.TempDir()
			prev, _ := os.Getwd()
			if err := os.Chdir(cwd); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = os.Chdir(prev) }()
			omniVal := tc.omniEnv
			if tc.wantSaved {
				omniVal = filepath.Join(cwd, tc.omniEnv)
			}
			t.Setenv("OMNI_RUNS_DIR", omniVal)
			t.Setenv("AGENT_RUNNER_RUNS_DIR", tc.legacyEnv)
			var stdout bytes.Buffer
			code, stderr := execute2(t, context.Background(), &stdout, "run", "--quota-file", quotaPath, "-p", "hi", "--format", "summary")
			if code != 0 || stderr != "" {
				t.Fatalf("code=%d stderr=%q", code, stderr)
			}
			for _, unwanted := range []string{"off", "none", "should-not-create"} {
				if _, err := os.Stat(filepath.Join(cwd, unwanted)); err == nil {
					t.Fatalf("runs directory %q created despite opt-out", unwanted)
				}
			}
			if tc.wantSaved {
				if _, _, err := (&runs.Store{Dir: omniVal}).Load(context.Background(), "last"); err != nil {
					t.Fatalf("expected run record in %q when OMNI_RUNS_DIR overrides AGENT_RUNNER_RUNS_DIR=off: %v", omniVal, err)
				}
			}
		})
	}
	t.Run("cwd-recorded", func(t *testing.T) {
		quotaPath, runsDir := execEnv(t, okExecutor())
		var stdout bytes.Buffer
		if code, stderr := execute2(t, context.Background(), &stdout, "run", "--quota-file", quotaPath, "-p", "hi"); code != 0 {
			t.Fatalf("code=%d stderr=%s", code, stderr)
		}
		rec, _, err := (&runs.Store{Dir: runsDir}).Load(context.Background(), "last")
		if err != nil || rec.Cwd == "" {
			t.Fatalf("cwd = %q err=%v", rec.Cwd, err)
		}
	})
}

func TestWantsJSONFormat(t *testing.T) {
	for args, want := range map[string]bool{
		"run --format json":      true,
		"run --format=json":      true,
		"run --format report":    false,
		"run -- --format json":   false,
		"run -p x --format=JSON": true,

		"run --format=json --json=false": true,
		"run --json=false --format=json": true,
	} {
		if got := wantsJSON(strings.Fields(args)); got != want {
			t.Errorf("wantsJSON(%q) = %v, want %v", args, got, want)
		}
	}
}

// A response frozen before persistence must be published verbatim even if the
// context is cancelled afterwards, so stdout, file and exit code match the record.
func TestPublishUsesFrozenResponseAfterLateCancel(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(proc.ErrTerminate)
	for _, format := range []string{"auto", "json"} {
		var stdout bytes.Buffer
		resp := runner.Response{OK: true, StopReason: "completed", Response: "stub answer", Attempts: []runner.Attempt{}}
		code := publishFormattedOrJSON(ctx, &stdout, &stdout, io.Discard, "", format, runs.Record{}, "", resp, 0)
		if code != 0 || !strings.Contains(stdout.String(), `"ok":true`) {
			t.Fatalf("%s: code=%d stdout=%q", format, code, stdout.String())
		}
	}
}

func TestRunsListWriteFailure(t *testing.T) {
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	t.Setenv("AGENT_RUNNER_RUNS_DIR", "")
	var stderr bytes.Buffer
	if code := runRuns(context.Background(), []string{"list", "--quota-file", quotaPath}, failWriter{}, &stderr); code == 0 {
		t.Fatal("empty list: exit 0 despite write failure")
	}
	store := &runs.Store{Dir: runs.ResolveDir(quotaPath)}
	if _, _, err := store.Save(context.Background(), "run", dir, []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	if code := runRuns(context.Background(), []string{"list", "--quota-file", quotaPath}, failWriter{}, &stderr); code == 0 {
		t.Fatal("populated list: exit 0 despite write failure")
	}
}

func TestRunsShowJSONPreservesLargeIntegers(t *testing.T) {
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	t.Setenv("AGENT_RUNNER_RUNS_DIR", "")
	store := &runs.Store{Dir: runs.ResolveDir(quotaPath)}
	if _, _, err := store.Save(context.Background(), "run", dir, []byte(`{"ok":true,"big":9007199254740993}`)); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"show", "last", "--json"}, {"show", "last", "--format", "json"}} {
		var stdout, stderr bytes.Buffer
		if code := runRuns(context.Background(), append(args, "--quota-file", quotaPath), &stdout, &stderr); code != 0 {
			t.Fatalf("%v: code=%d stderr=%s", args, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), "9007199254740993") {
			t.Fatalf("%v: integer not preserved: %s", args, stdout.String())
		}
	}
}

func TestExplicitFormatJSONWinsOverJSONFalse(t *testing.T) {
	cases := map[string][]string{
		"run-format-first":  {"run", "-p", "hi", "--timeout=-1s", "--format=json", "--json=false"},
		"run-json-first":    {"run", "-p", "hi", "--timeout=-1s", "--json=false", "--format=json"},
		"show-format-first": {"runs", "show", "missing", "--format=json", "--json=false"},
		"show-json-first":   {"runs", "show", "missing", "--json=false", "--format=json"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			quotaPath, _ := execEnv(t, okExecutor())
			full := append(append([]string{}, args...), "--quota-file", quotaPath)
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), full, strings.NewReader(""), &stdout, &stderr)
			if code == 0 {
				t.Fatalf("exit 0, want failure")
			}
			var m map[string]any
			found := false
			for _, l := range strings.Split(stdout.String()+"\n"+stderr.String(), "\n") {
				if strings.HasPrefix(strings.TrimSpace(l), "{") && json.Unmarshal([]byte(l), &m) == nil {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected JSON error, got stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
		})
	}
}

func TestInvalidFormatFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"run", "--format", "bogus", "-p", "hi"}, strings.NewReader(""), &stdout, &stderr)
	if code != 2 {
		t.Fatalf("run --format bogus = %d, want 2; stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "invalid format") {
		t.Fatalf("stderr = %q, want invalid format error", stderr.String())
	}
}

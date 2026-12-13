package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/runner"
	"github.com/rjerrems/omni/internal/runs"
	"github.com/rjerrems/omni/internal/telemetry"
)

func TestMain(m *testing.M) {
	for _, key := range []string{
		"OMNI_HOME", "AGENT_RUNNER_HOME",
		"OMNI_MODELS_FILE", "AGENT_RUNNER_MODELS_FILE",
		"OMNI_EXPERIMENTS_FILE", "AGENT_RUNNER_EXPERIMENTS_FILE",
		"OMNI_RUNS_DIR", "AGENT_RUNNER_RUNS_DIR",
		"OMNI_TELEMETRY", "AGENT_RUNNER_TELEMETRY",
		"OMNI_TELEMETRY_PATH", "OMNI_TELEMETRY_KEY_PATH", "TOKEN_LEDGER_EVENTS_PATH",
		"OMNI_EVAL_CANARY", "AGENT_RUNNER_EVAL_CANARY",
		"OMNI_DECISION_MODEL",
	} {
		if err := os.Unsetenv(key); err != nil {
			fmt.Fprintf(os.Stderr, "clear test environment variable %s: %v\n", key, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func TestCancellationImmediatelyBeforeOutput(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(proc.ErrTerminate)
	for _, tc := range []struct {
		name  string
		value any
	}{{"single response", runner.Response{OK: true}}, {"dual response", runner.DualResponse{OK: true}}, {"status", map[string]string{"status": "ok"}}} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			if code := writeJSON(ctx, &out, &stderr, tc.value, 0); code != 143 {
				t.Fatalf("exit code %d", code)
			}
			var response struct {
				OK         bool `json:"ok"`
				ReturnCode int  `json:"returncode"`
			}
			if err := json.Unmarshal(out.Bytes(), &response); err != nil || response.OK || response.ReturnCode != 143 {
				t.Fatalf("output %s, error %v", &out, err)
			}
		})
	}
}

func TestHelp(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"root", []string{"--help"}},
		{"run", []string{"run", "--help"}},
		{"claude", []string{"claude", "--help"}},
		{"codex", []string{"codex", "--help"}},
		{"agy", []string{"agy", "--help"}},
		{"dual", []string{"dual", "--help"}},
		{"research", []string{"research", "--help"}},
		{"route", []string{"route", "--help"}},
		{"quota", []string{"quota", "--help"}},
		{"models", []string{"models", "--help"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := runMain(context.Background(), tc.args, strings.NewReader(""), &out, &stderr)
			if code != 0 || !strings.Contains(out.String(), "Usage:") {
				t.Errorf("%v: %d %s %s", tc.args, code, &out, &stderr)
			}
			if tc.name == "root" && !strings.Contains(out.String(), "research  Web research with grounded primary discovery, surgical cross-family verification, and deterministic source resolution") {
				t.Errorf("root help is missing the research description: %s", &out)
			}
			if tc.name == "root" {
				if !strings.Contains(out.String(), "claude    Prefer Claude (claude-* models)") {
					t.Errorf("root help missing generalized claude line: %s", &out)
				}
				if strings.Contains(out.String(), "5.5 models only") {
					t.Errorf("root help still contains stale 5.5 restriction: %s", &out)
				}
			}
		})
	}
}

func TestResearchFlagValidation(t *testing.T) {
	t.Setenv("AGENT_RUNNER_RUNS_DIR", "off")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"sandbox", []string{"--sandbox", "workspace-write"}},
		{"schema", []string{"--schema", `{"type":"object"}`}},
		{"schema nonexistent", []string{"--schema", "/nonexistent.json"}},
		{"schema empty", []string{"--schema", ""}},
		{"no-fallback", []string{"--no-fallback"}},
		{"context-file", []string{"--context-file", "a.txt"}},
		{"git-diff", []string{"--git-diff"}},
		{"cwd", []string{"-C", t.TempDir()}},
		{"strict-sandbox", []string{"--strict-sandbox"}},
		{"provider", []string{"--provider", "claude"}},
		{"model", []string{"--model", "x"}},
		{"effort", []string{"--effort", "high"}},
		{"speed", []string{"--speed", "standard"}},
		{"web cached", []string{"-w", "cached"}},
		{"web disabled", []string{"-w", "disabled"}},
		{"web empty", []string{"-w", ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"research"}, tc.args...)
			args = append(args, "--quota-file", filepath.Join(t.TempDir(), "quota.json"), "topic")
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			if code != 2 {
				t.Fatalf("code = %d, want 2; stdout=%s stderr=%s", code, &stdout, &stderr)
			}
			var env runner.Response
			if err := json.Unmarshal(stdout.Bytes(), &env); err != nil {
				t.Fatalf("decode envelope: %v\n%s", err, &stdout)
			}
			if env.OK || env.ReturnCode != 2 || env.StopReason != "contract_error" || env.Error == "" {
				t.Fatalf("unexpected envelope: %+v", env)
			}
		})
	}
}

func TestResearchFlagValidationMessagesAndOutputPreserved(t *testing.T) {
	t.Setenv("AGENT_RUNNER_RUNS_DIR", "off")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"schema nonexistent", []string{"--schema", "/nonexistent.json"}, "--schema"},
		{"schema empty", []string{"--schema", ""}, "--schema"},
		{"speed", []string{"--speed", "fast"}, "--speed"},
		{"no-fallback", []string{"--no-fallback"}, "--no-fallback"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"research"}, tc.args...)
			args = append(args, "--quota-file", filepath.Join(t.TempDir(), "quota.json"), "topic")
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			if code != 2 || !strings.Contains(stdout.String(), "research does not support "+tc.want) {
				t.Fatalf("code=%d stdout=%s stderr=%s", code, &stdout, &stderr)
			}
		})
	}

	t.Run("output file preserved", func(t *testing.T) {
		dir := t.TempDir()
		existing := filepath.Join(dir, "existing.json")
		const content = `{"keep":"me"}`
		if err := os.WriteFile(existing, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		args := []string{"research", "--sandbox", "workspace-write", "-o", existing,
			"--quota-file", filepath.Join(dir, "quota.json"), "topic"}
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
		if code != 2 {
			t.Fatalf("code = %d, want 2; stdout=%s stderr=%s", code, &stdout, &stderr)
		}
		if !strings.Contains(stdout.String()+stderr.String(), "research does not support") {
			t.Fatalf("missing validation error: stdout=%s stderr=%s", &stdout, &stderr)
		}
		got, err := os.ReadFile(existing)
		if err != nil {
			t.Fatalf("existing output removed: %v", err)
		}
		if string(got) != content {
			t.Fatalf("existing output modified: %q", got)
		}
	})
}

func TestResearchOutputFileValidationOrder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		want     string
		preserve bool
	}{
		{"verify", []string{"--verify", "check", "topic"}, "research does not support --verify", true},
		{"critic model", []string{"--critic-model", "model", "topic"}, "research does not support --critic-model", true},
		{"empty critic model", []string{"--critic-model=", "topic"}, "research does not support --critic-model", true},
		{"missing prompt", nil, "prompt is required", true},
		{"conflicting prompts", []string{"-p", "inline", "positional"}, "prompt flag conflicts", true},
		{"negative timeout", []string{"--timeout=-1s", "topic"}, "timeout must not be negative", false},
		{"negative token budget", []string{"--max-tokens=-1", "topic"}, "token budget", false},
		{"invalid tier", []string{"--tier", "invalid", "topic"}, "invalid tier", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENT_RUNNER_RUNS_DIR", "off")
			dir := t.TempDir()
			path := filepath.Join(dir, "result.json")
			const original = "existing output"
			if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"research", "-o", path, "--quota-file", filepath.Join(dir, "quota.json")}, tc.args...)
			var stdout, stderr bytes.Buffer
			if code := runMain(context.Background(), args, strings.NewReader(""), &stdout, &stderr); code != 2 {
				t.Fatalf("code = %d, want 2; stdout=%s stderr=%s", code, &stdout, &stderr)
			}
			file, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			envelope := file
			if tc.preserve {
				if string(file) != original {
					t.Fatalf("existing output changed: %q", file)
				}
				envelope = stdout.Bytes()
			}
			var response runner.Response
			if err := json.Unmarshal(envelope, &response); err != nil || response.OK ||
				response.ReturnCode != 2 || response.StopReason != "contract_error" || !strings.Contains(response.Error, tc.want) {
				t.Fatalf("unexpected error envelope %s (decode error: %v)", envelope, err)
			}
		})
	}
}

func TestResearchNegativeTimeoutDoesNotReadStdin(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- runMain(context.Background(), []string{"research", "--timeout=-1s"}, r, &stdout, &stderr)
	}()

	select {
	case code := <-done:
		if code != 2 {
			t.Fatalf("code = %d, want 2; stdout=%s stderr=%s", code, &stdout, &stderr)
		}
		var response runner.Response
		if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
			t.Fatalf("invalid JSON error: %s (%v)", &stdout, err)
		}
		if response.OK || response.ReturnCode != 2 || !strings.Contains(response.Error, "timeout must not be negative") {
			t.Fatalf("unexpected response: %+v", response)
		}
	case <-time.After(time.Second):
		t.Fatal("research --timeout=-1s blocked waiting for stdin EOF")
	}
}

func researchHasSource(sources []runner.ResearchSource, url string) bool {
	for _, src := range sources {
		if src.URL == url {
			return true
		}
	}
	return false
}

func TestResearchCLIExecution(t *testing.T) {
	var auditCalls atomic.Int32
	origNewRunner := newRunner
	t.Cleanup(func() { newRunner = origNewRunner })
	newRunner = func(store *quota.Store) *runner.Runner {
		r := &runner.Runner{Store: store, Providers: map[string]runner.Executor{}}
		for _, fam := range []string{"claude", "codex", "agy"} {
			r.Providers[fam] = fakeCLIExecutor{fn: func(_ context.Context, req provider.Request) provider.Result {
				p := req.Prompt
				switch {
				case strings.Contains(p, "independent surgical auditor"):
					auditCalls.Add(1)
					return provider.Result{Response: "### Verdict Impact\n\n- Pricing claim is wrong; see [Audit Check](https://audit.example.org/check).\n\n### Corrections & Qualifications\n\nThe price differs per [Audit Check](https://audit.example.org/check).\n"}
				case strings.Contains(p, "Research the question below and write a decision-first report"):
					return provider.Result{Response: "## Findings\n\n[Example " + fam + "](https://example.org/" + fam + ")"}
				}
				return provider.Result{Response: "unexpected"}
			}}
		}
		return r
	}

	run := func(t *testing.T, runsDir string, args ...string) (int, string, string) {
		t.Helper()
		t.Setenv("AGENT_RUNNER_RUNS_DIR", runsDir)
		full := append([]string{"research", "--quota-file", filepath.Join(t.TempDir(), "quota.json")}, args...)
		full = append(full, "topic")
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), full, strings.NewReader(""), &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}

	t.Run("default json and persistence", func(t *testing.T) {
		runsDir := t.TempDir()
		code, out, errOut := run(t, runsDir)
		if code != 0 {
			t.Fatalf("code = %d stdout=%s stderr=%s", code, out, errOut)
		}
		var resp runner.ResearchResponse
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatalf("decode: %v\n%s", err, out)
		}
		if !resp.OK || len(resp.Families) != 2 || len(resp.Sources) < 2 || resp.Auditor == "" || resp.Synthesizer != "" || !strings.Contains(resp.Response.Response, "Findings") {
			t.Fatalf("unexpected response: %s", out)
		}
		if len(resp.Briefs) != 1 || !strings.Contains(resp.AuditErrata, "Verdict Impact") {
			t.Fatalf("missing briefs/errata: %s", out)
		}
		if !researchHasSource(resp.Sources, "https://audit.example.org/check") {
			t.Fatalf("audit source missing: %s", out)
		}
		store := &runs.Store{Dir: runsDir}
		rec, _, err := store.Load(context.Background(), "last")
		if err != nil {
			t.Fatalf("load saved run: %v", err)
		}
		if rec.Command != "research" || !rec.OK {
			t.Fatalf("unexpected record: %+v", rec)
		}
	})
	t.Run("no-audit skips verification", func(t *testing.T) {
		auditCalls.Store(0)
		code, out, errOut := run(t, "off", "--no-audit")
		if code != 0 {
			t.Fatalf("code = %d stdout=%s stderr=%s", code, out, errOut)
		}
		var resp runner.ResearchResponse
		if err := json.Unmarshal([]byte(out), &resp); err != nil {
			t.Fatalf("decode: %v\n%s", err, out)
		}
		if !resp.OK || len(resp.Families) == 0 || auditCalls.Load() != 0 || resp.Auditor != "" || resp.AuditErrata != "" || !researchHasSource(resp.Sources, "https://example.org/"+resp.Families[0]) {
			t.Fatalf("unexpected no-audit response (audit calls %d): %s", auditCalls.Load(), out)
		}
	})
	t.Run("plain markdown", func(t *testing.T) {
		code, out, errOut := run(t, "off", "--json=false")
		if code != 0 || !strings.Contains(out, "## Findings") || json.Valid([]byte(out)) {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
	})
	checkReport := func(t *testing.T, code int, out, errOut string) {
		t.Helper()
		if code != 0 || !strings.Contains(out, "Command: research") || !strings.Contains(out, "Auditor: ") || strings.Contains(out, "Synthesizer: ") || !strings.Contains(out, "Sources: ") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
	}
	t.Run("report format", func(t *testing.T) {
		code, out, errOut := run(t, "off", "--format", "report")
		checkReport(t, code, out, errOut)
	})
	t.Run("plain markdown with output file", func(t *testing.T) {
		outFile := filepath.Join(t.TempDir(), "report.md")
		code, out, errOut := run(t, "off", "--json=false", "--format", "auto", "-o", outFile)
		if code != 0 || out != "" {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		data, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(data, []byte("## Findings")) || json.Valid(data) {
			t.Fatalf("expected Markdown in output file, got %q", data)
		}
	})
	t.Run("report format with output file", func(t *testing.T) {
		outFile := filepath.Join(t.TempDir(), "out.json")
		code, out, errOut := run(t, "off", "--format", "report", "-o", outFile)
		checkReport(t, code, out, errOut)
		data, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatal(err)
		}
		var saved runner.ResearchResponse
		if err := json.Unmarshal(data, &saved); err != nil || !saved.OK || len(saved.Briefs) != 1 ||
			!strings.Contains(saved.Response.Response, "## Findings") {
			t.Fatalf("expected full JSON research envelope in output file, got %s (decode error: %v)", data, err)
		}
	})
	t.Run("summary with output file", func(t *testing.T) {
		outFile := filepath.Join(t.TempDir(), "out.json")
		code, out, errOut := run(t, t.TempDir(), "--format", "summary", "-o", outFile)
		if code != 0 {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, out, errOut)
		}
		var summary map[string]any
		if err := json.Unmarshal([]byte(out), &summary); err != nil {
			t.Fatalf("decode summary: %v\n%s", err, out)
		}
		if summary["output_file"] != outFile || summary["run_id"] == "" || summary["families"] == nil || summary["auditor"] == nil || summary["auditor"] == "" {
			t.Fatalf("unexpected summary: %s", out)
		}
		data, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("output file: %v %s", err, data)
		}
		var saved runner.ResearchResponse
		if err := json.Unmarshal(data, &saved); err != nil {
			t.Fatalf("decode output file: %v\n%s", err, data)
		}
		if !saved.OK || len(saved.Sources) < 2 || saved.Auditor == "" || saved.Synthesizer != "" || !strings.Contains(saved.Response.Response, "Findings") {
			t.Fatalf("unexpected persisted response: %s", data)
		}
		if len(saved.Briefs) != 1 || !strings.Contains(saved.AuditErrata, "Verdict Impact") {
			t.Fatalf("missing persisted briefs/errata: %s", data)
		}
		if !researchHasSource(saved.Sources, "https://audit.example.org/check") {
			t.Fatalf("persisted audit source missing: %s", data)
		}
	})
}

func TestJSONErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"unknown command", []string{"unknown", "--json"}},
		{"unknown flag", []string{"run", "--json", "--bad"}},
		{"negative timeout", []string{"run", "--json", "--timeout=-1s"}},
		{"invalid schema", []string{"run", "--json", "--schema={bad}", "hi"}},
		{"missing prompt", []string{"run", "--json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := runMain(context.Background(), tc.args, strings.NewReader(""), &out, &stderr)
			var response runner.Response
			if err := json.Unmarshal(out.Bytes(), &response); err != nil {
				t.Fatalf("%v: not JSON: %s (%v)", tc.args, &out, err)
			}
			if code != 2 || response.OK || response.ReturnCode != code || response.Error == "" {
				t.Errorf("%v: %+v code %d", tc.args, response, code)
			}
		})
	}
}

func TestRouteAndQuota(t *testing.T) {
	path := filepath.Join(t.TempDir(), "quota.json")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"route", []string{"route", "--json", "--quota-file", path, "implement code"}},
		{"reset", []string{"quota", "reset", "--quota-file", path}},
		{"status", []string{"quota", "status", "--quota-file", path}},
		{"status alias", []string{"status", "--quota-file", path}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			code := runMain(context.Background(), tc.args, strings.NewReader(""), &out, &stderr)
			if code != 0 || !json.Valid(out.Bytes()) {
				t.Fatalf("%v: code %d stdout %s stderr %s", tc.args, code, &out, &stderr)
			}
		})
	}
}

type readyReader struct {
	reader io.Reader
	ready  bool
}

func (r *readyReader) Read(p []byte) (int, error) {
	if !r.ready {
		if _, err := fmt.Fprintln(os.Stderr, "ready"); err != nil {
			return 0, err
		}
		r.ready = true
	}
	return r.reader.Read(p)
}

func TestCLIProcess(t *testing.T) {
	if os.Getenv("AGENT_RUNNER_TEST_PROCESS") != "1" {
		return
	}
	for i, arg := range os.Args {
		if arg == "--" {
			os.Exit(runMain(context.Background(), os.Args[i+1:], &readyReader{reader: os.Stdin}, os.Stdout, os.Stderr))
		}
	}
	os.Exit(99)
}

func TestSignalAndTimeoutJSON(t *testing.T) {
	for _, tc := range []struct {
		name    string
		signal  syscall.Signal
		want    int
		timeout string
	}{
		{"interrupt", syscall.SIGINT, 130, "10s"}, {"terminate", syscall.SIGTERM, 143, "10s"}, {"timeout", 0, 124, "150ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCLIProcess$", "--", "run", "--json", "--timeout="+tc.timeout)
			cmd.Env = append(os.Environ(), "AGENT_RUNNER_TEST_PROCESS=1")
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if closeErr := stdin.Close(); closeErr != nil && !errors.Is(closeErr, os.ErrClosed) {
					t.Error(closeErr)
				}
			}()
			stderr, err := cmd.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			cmd.Stdout = &out
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			scanner := bufio.NewScanner(stderr)
			if !scanner.Scan() || scanner.Text() != "ready" {
				t.Fatal("process not ready for signal")
			}
			if tc.signal != 0 {
				if err = cmd.Process.Signal(tc.signal); err != nil {
					t.Fatal(err)
				}
			}
			err = cmd.Wait()
			if err == nil || cmd.ProcessState.ExitCode() != tc.want {
				t.Fatalf("exit %v, code %d, output %s", err, cmd.ProcessState.ExitCode(), &out)
			}
			var response runner.Response
			if err = json.Unmarshal(out.Bytes(), &response); err != nil {
				t.Fatalf("not JSON: %s (%v)", &out, err)
			}
			if response.ReturnCode != tc.want || response.OK {
				t.Fatalf("response %+v", response)
			}
		})
	}
}

func TestInvalidWorkingDirectory(t *testing.T) {
	for _, tc := range []struct{ name string }{{"run"}, {"dual"}, {"route"}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ledger := filepath.Join(dir, "quota.json")
			var out, stderr bytes.Buffer
			code := runMain(context.Background(), []string{tc.name, "--json", "--cwd", filepath.Join(dir, "missing"), "--quota-file", ledger, "test"}, strings.NewReader(""), &out, &stderr)
			var response runner.Response
			if err := json.Unmarshal(out.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if code != 2 || response.OK || !strings.Contains(response.Error, "working directory") {
				t.Fatalf("code = %d, response = %+v", code, response)
			}
			if _, err := os.Stat(ledger); !os.IsNotExist(err) {
				t.Fatalf("quota ledger touched: %v", err)
			}
		})
	}
}

func TestModelsFileCLI(t *testing.T) {
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")

	// 1. Explicit --models-file pointing to missing file fails with code 2
	var out, stderr bytes.Buffer
	missingFile := filepath.Join(dir, "does-not-exist.json")
	code := runMain(context.Background(), []string{"route", "--json", "--models-file", missingFile, "--quota-file", quotaPath, "test prompt"}, strings.NewReader(""), &out, &stderr)
	if code != 2 {
		t.Fatalf("missing --models-file exit code = %d, want 2; stderr: %s", code, stderr.String())
	}

	// 2. Custom models file with overridden tier model
	customConfig := `{
		"tiers": {
			"fast": {
				"agy": "gemini-4-hydrogen-medium"
			}
		}
	}`
	modelsPath := filepath.Join(dir, "custom-models.json")
	if err := os.WriteFile(modelsPath, []byte(customConfig), 0644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	stderr.Reset()
	code = runMain(context.Background(), []string{"route", "--json", "--models-file", modelsPath, "--quota-file", quotaPath, "--provider", "agy", "--tier", "fast", "test prompt"}, strings.NewReader(""), &out, &stderr)
	if code != 0 {
		t.Fatalf("custom --models-file exit code = %d; stderr: %s", code, stderr.String())
	}
	var routeResp struct {
		Candidates []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(out.Bytes(), &routeResp); err != nil {
		t.Fatalf("unmarshal route response: %v, out: %s", err, out.String())
	}
	if len(routeResp.Candidates) == 0 || routeResp.Candidates[0].Model != "gemini-4-hydrogen-medium" {
		t.Fatalf("candidates = %+v, want agy gemini-4-hydrogen-medium", routeResp.Candidates)
	}

	// 3. AGENT_RUNNER_MODELS_FILE env var
	t.Setenv("AGENT_RUNNER_MODELS_FILE", modelsPath)
	out.Reset()
	stderr.Reset()
	code = runMain(context.Background(), []string{"route", "--json", "--quota-file", quotaPath, "--provider", "agy", "--tier", "fast", "test prompt"}, strings.NewReader(""), &out, &stderr)
	if code != 0 {
		t.Fatalf("AGENT_RUNNER_MODELS_FILE exit code = %d; stderr: %s", code, stderr.String())
	}
	var envRouteResp struct {
		Candidates []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(out.Bytes(), &envRouteResp); err != nil {
		t.Fatalf("unmarshal route response: %v", err)
	}
	if len(envRouteResp.Candidates) == 0 || envRouteResp.Candidates[0].Model != "gemini-4-hydrogen-medium" {
		t.Fatalf("env candidates = %+v, want agy gemini-4-hydrogen-medium", envRouteResp.Candidates)
	}

	// 4. Explicit AGENT_RUNNER_MODELS_FILE pointing to missing file fails with code 2
	t.Setenv("AGENT_RUNNER_MODELS_FILE", missingFile)
	out.Reset()
	stderr.Reset()
	code = runMain(context.Background(), []string{"route", "--json", "--quota-file", quotaPath, "test prompt"}, strings.NewReader(""), &out, &stderr)
	if code != 2 {
		t.Fatalf("missing AGENT_RUNNER_MODELS_FILE exit code = %d, want 2; out: %s, stderr: %s", code, out.String(), stderr.String())
	}
	var errResp struct {
		StopReason string `json:"stop_reason"`
		ReturnCode int    `json:"returncode"`
	}
	if err := json.Unmarshal(out.Bytes(), &errResp); err != nil {
		t.Fatalf("unmarshal error response: %v, out: %s", err, out.String())
	}
	if errResp.ReturnCode != 2 || errResp.StopReason != "contract_error" {
		t.Fatalf("missing env error response = %+v, want rc=2 contract_error", errResp)
	}

	// 5. Missing default discovered models.json falls back silently to DefaultModelConfig()
	t.Setenv("AGENT_RUNNER_MODELS_FILE", "")
	out.Reset()
	stderr.Reset()
	code = runMain(context.Background(), []string{"route", "--json", "--quota-file", quotaPath, "--provider", "agy", "--tier", "balanced", "test prompt"}, strings.NewReader(""), &out, &stderr)
	if code != 0 {
		t.Fatalf("default discovered missing models.json exit code = %d, want 0; out: %s, stderr: %s", code, out.String(), stderr.String())
	}
	var defaultRouteResp struct {
		Candidates []struct {
			Provider string `json:"provider"`
			Model    string `json:"model"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(out.Bytes(), &defaultRouteResp); err != nil {
		t.Fatalf("unmarshal default route response: %v", err)
	}
	if len(defaultRouteResp.Candidates) == 0 || defaultRouteResp.Candidates[0].Model != "gemini-4-hydrogen-medium" {
		t.Fatalf("default candidates = %+v, want agy gemini-4-hydrogen-medium", defaultRouteResp.Candidates)
	}
}

func TestModelsSubcommandAndRefineFlags(t *testing.T) {
	// a) models status with missing default models.json outputs valid JSON matching DefaultModelConfig()
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	t.Setenv("OMNI_MODELS_FILE", "")
	t.Setenv("AGENT_RUNNER_MODELS_FILE", "")

	var out, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"models", "status", "--quota-file", quotaPath}, strings.NewReader(""), &out, &stderr)
	if code != 0 {
		t.Fatalf("models status exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	var statusCfg provider.ModelConfig
	if err := json.Unmarshal(out.Bytes(), &statusCfg); err != nil {
		t.Fatalf("unmarshal models status output: %v, out: %s", err, out.String())
	}
	if statusCfg.Tiers["fast"]["codex"] != "gpt-6-luna" {
		t.Fatalf("tiers.fast.codex = %q, want gpt-6-luna", statusCfg.Tiers["fast"]["codex"])
	}
	if statusCfg.Tiers["balanced"]["agy"] != "gemini-4-hydrogen-medium" {
		t.Fatalf("tiers.balanced.agy = %q, want gemini-4-hydrogen-medium", statusCfg.Tiers["balanced"]["agy"])
	}
	if statusCfg.Tiers["deep"]["agy"] != "gemini-4-neon-high" {
		t.Fatalf("tiers.deep.agy = %q, want gemini-4-neon-high", statusCfg.Tiers["deep"]["agy"])
	}

	// b) models sync --force against a pre-existing models.json atomically rewrites models.json to DefaultModelConfig() while preserving disabled_providers
	modelsPath := filepath.Join(dir, "models.json")
	preExisting := `{"disabled_providers":["claude"],"roles":{"review":["claude","codex","agy"]},"tiers":{"balanced":{"agy":"gemini-4-neon-medium"}}}`
	if err := os.WriteFile(modelsPath, []byte(preExisting), 0644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	stderr.Reset()
	code = runMain(context.Background(), []string{"models", "sync", "--force", "--quota-file", quotaPath}, strings.NewReader(""), &out, &stderr)
	if code != 0 {
		t.Fatalf("models sync exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	var syncResp provider.ModelConfig
	if err := json.Unmarshal(out.Bytes(), &syncResp); err != nil {
		t.Fatalf("unmarshal models sync output: %v, out: %s", err, out.String())
	}
	if len(syncResp.DisabledProviders) != 1 || syncResp.DisabledProviders[0] != "claude" {
		t.Fatalf("sync response disabled_providers = %+v, want [claude]", syncResp.DisabledProviders)
	}
	if syncResp.Tiers["balanced"]["agy"] != "gemini-4-hydrogen-medium" {
		t.Fatalf("sync response tiers.balanced.agy = %q, want gemini-4-hydrogen-medium", syncResp.Tiers["balanced"]["agy"])
	}
	if len(syncResp.Roles.Review) != 3 || syncResp.Roles.Review[0] != "claude" || syncResp.Roles.Review[1] != "codex" || syncResp.Roles.Review[2] != "agy" {
		t.Fatalf("sync response roles.review = %+v, want [claude codex agy]", syncResp.Roles.Review)
	}

	// Verify rewritten file on disk
	fileBytes, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatalf("read synced models.json: %v", err)
	}
	var diskCfg provider.ModelConfig
	if err := json.Unmarshal(fileBytes, &diskCfg); err != nil {
		t.Fatalf("unmarshal synced models.json: %v", err)
	}
	if len(diskCfg.DisabledProviders) != 1 || diskCfg.DisabledProviders[0] != "claude" {
		t.Fatalf("disk disabled_providers = %+v, want [claude]", diskCfg.DisabledProviders)
	}
	if diskCfg.Tiers["balanced"]["agy"] != "gemini-4-hydrogen-medium" {
		t.Fatalf("disk tiers.balanced.agy = %q, want gemini-4-hydrogen-medium", diskCfg.Tiers["balanced"]["agy"])
	}
	if len(diskCfg.Roles.Review) != 3 || diskCfg.Roles.Review[0] != "claude" || diskCfg.Roles.Review[1] != "codex" || diskCfg.Roles.Review[2] != "agy" {
		t.Fatalf("disk roles.review = %+v, want [claude codex agy]", diskCfg.Roles.Review)
	}
	if diskCfg.Tiers["deep"]["agy"] != "gemini-4-neon-high" {
		t.Fatalf("disk tiers.deep.agy = %q, want gemini-4-neon-high", diskCfg.Tiers["deep"]["agy"])
	}
	if len(diskCfg.ProviderModels["agy"].RoleAllowedPrefixes["review"]) != 1 || diskCfg.ProviderModels["agy"].RoleAllowedPrefixes["review"][0] != "gemini-4-neon-" {
		t.Fatalf("disk agy review prefixes = %+v, want [gemini-4-neon-]", diskCfg.ProviderModels["agy"].RoleAllowedPrefixes["review"])
	}

	// c) refine --help includes critic-tier, builder-effort, and critic-effort;
	//    refine --json --critic-tier=invalid hi and refine --json --builder-effort=invalid hi fail with exit code 2 (contract_error).
	out.Reset()
	stderr.Reset()
	code = runMain(context.Background(), []string{"refine", "--help"}, strings.NewReader(""), &out, &stderr)
	if code != 0 {
		t.Fatalf("refine --help exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	helpText := out.String()
	for _, flagName := range []string{"critic-tier", "builder-effort", "critic-effort"} {
		if !strings.Contains(helpText, flagName) {
			t.Fatalf("refine --help missing %q: %s", flagName, helpText)
		}
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{"invalid critic-tier", []string{"refine", "--json", "--critic-tier=invalid", "hi"}},
		{"invalid builder-effort", []string{"refine", "--json", "--builder-effort=invalid", "hi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out.Reset()
			stderr.Reset()
			code = runMain(context.Background(), tc.args, strings.NewReader(""), &out, &stderr)
			if code != 2 {
				t.Fatalf("%s exit code = %d, want 2; out: %s, stderr: %s", tc.name, code, out.String(), stderr.String())
			}
			var errResp struct {
				StopReason string `json:"stop_reason"`
				ReturnCode int    `json:"returncode"`
			}
			if err := json.Unmarshal(out.Bytes(), &errResp); err != nil {
				t.Fatalf("unmarshal error response: %v, out: %s", err, out.String())
			}
			if errResp.ReturnCode != 2 || errResp.StopReason != "contract_error" {
				t.Fatalf("%s response = %+v, want rc=2 contract_error", tc.name, errResp)
			}
		})
	}
}

func TestHelpPreservesExistingOutputFile(t *testing.T) {
	dir := t.TempDir()
	outFile := filepath.Join(dir, "existing.json")
	const sentinel = `{"keep":"me"}`
	if err := os.WriteFile(outFile, []byte(sentinel), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"run", "-o", outFile, "--help"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("runMain() = %d, want 0; stderr=%s", code, stderr.String())
	}
	got, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("existing.json was deleted or unreadable: %v", err)
	}
	if string(got) != sentinel {
		t.Fatalf("existing.json = %q, want %q", string(got), sentinel)
	}
}

type fakeCLIExecutor struct {
	fn func(context.Context, provider.Request) provider.Result
}

func (f fakeCLIExecutor) Execute(ctx context.Context, req provider.Request) provider.Result {
	return f.fn(ctx, req)
}

func TestExecSpeedFlag(t *testing.T) {
	t.Setenv("AGENT_RUNNER_RUNS_DIR", "off")
	origNewRunner := newRunner
	t.Cleanup(func() { newRunner = origNewRunner })
	var gotSpeed string
	newRunner = func(store *quota.Store) *runner.Runner {
		executor := fakeCLIExecutor{fn: func(_ context.Context, req provider.Request) provider.Result {
			gotSpeed = req.Speed
			return provider.Result{Response: "ok"}
		}}
		return &runner.Runner{Store: store, Providers: map[string]runner.Executor{"codex": executor}}
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--speed", " Standard "}, "standard"},
		{[]string{"--speed=Fast"}, "fast"},
		{[]string{"--speed", "ULTRAFAST"}, "ultrafast"},
		{[]string{"--speed="}, ""},
		{nil, ""},
	} {
		gotSpeed = "unset"
		args := append([]string{"codex", "--quota-file", filepath.Join(t.TempDir(), "quota.json"), "hello"}, tc.args...)
		code, out, stderr := cli(t, args...)
		if code != 0 || gotSpeed != tc.want {
			t.Errorf("%v: code=%d speed=%q, want code=0 speed=%q; stdout=%s stderr=%s", tc.args, code, gotSpeed, tc.want, out, stderr)
		}
	}
	gotSpeed = "unset"
	code, out, _ := cli(t, "codex", "--json", "hello", "--speed", "turbo")
	var response runner.Response
	if err := json.Unmarshal([]byte(out), &response); err != nil {
		t.Fatalf("decode response: %v; stdout=%s", err, out)
	}
	if code != 2 || response.ReturnCode != 2 || response.StopReason != runner.StopReasonContractError ||
		!strings.Contains(response.Error, "invalid speed") || gotSpeed != "unset" {
		t.Errorf("invalid speed: code=%d response=%+v executed speed=%q", code, response, gotSpeed)
	}
}

func TestRunAndDualGitDiffPackaging(t *testing.T) {
	runGit := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "app.txt")
	runGit(t, dir, "commit", "-q", "-m", "init")

	var prompts []string
	var mu sync.Mutex
	origNewRunner := newRunner
	t.Cleanup(func() { newRunner = origNewRunner })
	newRunner = func(store *quota.Store) *runner.Runner {
		execFn := fakeCLIExecutor{fn: func(_ context.Context, req provider.Request) provider.Result {
			mu.Lock()
			prompts = append(prompts, req.Prompt)
			mu.Unlock()
			return provider.Result{Response: "ok"}
		}}
		return &runner.Runner{
			Providers: map[string]runner.Executor{
				"codex":  execFn,
				"claude": execFn,
			},
		}
	}

	runCLI := func(t *testing.T, args ...string) []string {
		t.Helper()
		mu.Lock()
		prompts = nil
		mu.Unlock()
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("runMain(%v) = %d, want 0; stdout=%s stderr=%s", args, code, stdout.String(), stderr.String())
		}
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), prompts...)
	}

	for _, cmd := range []string{"run", "dual"} {
		t.Run(cmd+" clean git-diff", func(t *testing.T) {
			got := runCLI(t, cmd, "-C", dir, "--git-diff", "--json", "inspect")
			if len(got) == 0 {
				t.Fatalf("expected at least 1 prompt")
			}
			for _, p := range got {
				if !strings.Contains(p, `status="clean"`) || !strings.Contains(p, `</untrusted_evidence`) {
					t.Fatalf("expected clean git_diff marker in prompt:\n%s", p)
				}
			}
		})
	}

	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, cmd := range []string{"run", "dual"} {
		t.Run(cmd+" changed git-diff", func(t *testing.T) {
			got := runCLI(t, cmd, "-C", dir, "--git-diff", "--json", "inspect")
			if len(got) == 0 {
				t.Fatalf("expected at least 1 prompt")
			}
			for _, p := range got {
				if !strings.Contains(p, "<git_diff ") || !strings.Contains(p, "+v2") {
					t.Fatalf("expected diff with +v2 in prompt:\n%s", p)
				}
				if strings.Contains(p, `status="clean"`) {
					t.Fatalf("unexpected clean marker in changed repo prompt:\n%s", p)
				}
			}
		})
	}
}

func TestRunAndDualContextDoesNotAlterRoutingClassification(t *testing.T) {
	runGit := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}

	dir := t.TempDir()
	runGit(t, dir, "init", "-q")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "app.txt")
	runGit(t, dir, "commit", "-q", "-m", "init")

	largeResearch := strings.Repeat("research architecture ", 500)
	ctxFile := filepath.Join(dir, "context.txt")
	if err := os.WriteFile(ctxFile, []byte(largeResearch), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte(largeResearch), 0o600); err != nil {
		t.Fatal(err)
	}

	telemetryPath := filepath.Join(t.TempDir(), "events.jsonl")
	origNewRunner := newRunner
	t.Cleanup(func() { newRunner = origNewRunner })
	newRunner = func(store *quota.Store) *runner.Runner {
		execFn := fakeCLIExecutor{fn: func(_ context.Context, _ provider.Request) provider.Result {
			return provider.Result{Response: "ok"}
		}}
		return &runner.Runner{
			Telemetry: &telemetry.Emitter{Path: telemetryPath},
			Providers: map[string]runner.Executor{
				"codex":  execFn,
				"claude": execFn,
			},
		}
	}

	readRouteDecision := func(t *testing.T, args ...string) telemetry.RouteDecidedPayload {
		t.Helper()
		if err := os.Remove(telemetryPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("runMain(%v) = %d, want 0; stdout=%s stderr=%s", args, code, stdout.String(), stderr.String())
		}
		data, err := os.ReadFile(telemetryPath)
		if err != nil {
			t.Fatalf("read telemetry: %v", err)
		}
		scanner := bufio.NewScanner(bytes.NewReader(data))
		for scanner.Scan() {
			var env telemetry.Envelope
			if err := json.Unmarshal(scanner.Bytes(), &env); err != nil {
				t.Fatalf("unmarshal telemetry: %v", err)
			}
			if env.Type == telemetry.EventRouteDecided && env.RouteDecided != nil {
				return *env.RouteDecided
			}
		}
		if err := scanner.Err(); err != nil {
			t.Fatalf("scan telemetry: %v", err)
		}
		t.Fatalf("missing %s telemetry event", telemetry.EventRouteDecided)
		return telemetry.RouteDecidedPayload{}
	}

	const objective = "quick implement"
	for _, cmd := range []string{"run", "dual"} {
		t.Run(cmd, func(t *testing.T) {
			baseline := readRouteDecision(t, cmd, "-C", dir, "--json", objective)
			withContext := readRouteDecision(t, cmd, "-C", dir, "--git-diff", "--context-file", "context.txt", "--json", objective)

			if withContext.PromptBytesBucket != baseline.PromptBytesBucket {
				t.Fatalf("PromptBytesBucket = %q, want %q", withContext.PromptBytesBucket, baseline.PromptBytesBucket)
			}
			if withContext.RouterPrefixFP == "" {
				t.Fatalf("RouterPrefixFP = %q, want non-empty when packaged prompt >= 4096 bytes", withContext.RouterPrefixFP)
			}
			if len(withContext.Candidates) == 0 || len(baseline.Candidates) == 0 {
				t.Fatalf("expected candidates in both decisions: baseline=%+v withContext=%+v", baseline, withContext)
			}
			if withContext.Candidates[0].Provider != baseline.Candidates[0].Provider {
				t.Fatalf("top provider = %q, want %q", withContext.Candidates[0].Provider, baseline.Candidates[0].Provider)
			}
		})
	}
}

func TestCompactJSONSummaryPreservesBuilderAndCriticModels(t *testing.T) {
	t.Run("preserves_when_present", func(t *testing.T) {
		full := []byte(`{"ok":true,"returncode":0,"stop_reason":"converged","builder":"codex","builder_model":"gpt-5-codex","critic":"claude","critic_model":"claude-sonnet-4-5","verdict":"APPROVE","duration_s":1.25}`)
		out, err := compactJSONSummary(full, "/tmp/out.json")
		if err != nil {
			t.Fatalf("compactJSONSummary() error = %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("unmarshal compact summary: %v", err)
		}
		if got["builder_model"] != "gpt-5-codex" {
			t.Fatalf("builder_model = %v, want %q", got["builder_model"], "gpt-5-codex")
		}
		if got["critic_model"] != "claude-sonnet-4-5" {
			t.Fatalf("critic_model = %v, want %q", got["critic_model"], "claude-sonnet-4-5")
		}
	})

	t.Run("omits_when_empty", func(t *testing.T) {
		full := []byte(`{"ok":true,"returncode":0,"stop_reason":"converged","builder":"codex","critic":"claude","verdict":"APPROVE","duration_s":1.25}`)
		out, err := compactJSONSummary(full, "/tmp/out.json")
		if err != nil {
			t.Fatalf("compactJSONSummary() error = %v", err)
		}
		var got map[string]any
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatalf("unmarshal compact summary: %v", err)
		}
		if _, ok := got["builder_model"]; ok {
			t.Fatalf("expected builder_model to be omitted, got %v", got["builder_model"])
		}
		if _, ok := got["critic_model"]; ok {
			t.Fatalf("expected critic_model to be omitted, got %v", got["critic_model"])
		}
	})
}

func TestCompactJSONSummaryPreservesMinSeverity(t *testing.T) {
	full := []byte(`{"ok":true,"returncode":0,"verdict":"PASS","min_severity":"high"}`)
	out, err := compactJSONSummary(full, "/tmp/out.json")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["min_severity"] != "high" {
		t.Errorf("min_severity = %v, want high", got["min_severity"])
	}
}

func TestResearchNoAuditFlag(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runMain(context.Background(), []string{"research", "--help"}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("help exit = %d: %s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "-no-audit") || !strings.Contains(stdout.String(), "skip Stage 2 cross-family verification") {
		t.Fatalf("research --help missing --no-audit:\n%s", stdout.String())
	}

	for _, command := range []string{"run", "dual", "review", "refine"} {
		stdout.Reset()
		stderr.Reset()
		code := runMain(context.Background(), []string{command, "--no-audit", "topic"}, strings.NewReader(""), &stdout, &stderr)
		// Parse errors are emitted as JSON on stdout by default.
		combined := stdout.String() + stderr.String()
		if code != 2 || !strings.Contains(combined, "flag provided but not defined") || !strings.Contains(combined, "no-audit") {
			t.Errorf("%s: want unknown-flag failure for --no-audit; code=%d stdout=%s stderr=%s", command, code, stdout.String(), stderr.String())
		}
	}
}

func TestResearchDefaultPhaseTimeout(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"research", "--help"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("research --help exit code = %d, want 0; stderr: %s", code, stderr.String())
	}
	if !regexp.MustCompile("(?m)-phase-timeout\\s+duration\\r?\\n\\s+[^\\n]*\\(default 5m0s\\)").MatchString(stdout.String()) {
		t.Fatalf("research --help missing 5m0s default phase-timeout:\n%s", stdout.String())
	}
}

func TestReviewGitDiffBaseFlagRejectsEmptyValue(t *testing.T) {
	for _, arg := range []string{"--git-diff-base=", "--git-diff-base= \t"} {
		t.Run(arg, func(t *testing.T) {
			code, stdout, stderr := cli(t, "review", arg, "review changes")
			if code != 2 || !strings.Contains(stdout+stderr, "--git-diff-base requires a non-empty git ref") {
				t.Fatalf("review %q exit = %d, want 2 and non-empty ref error: %s%s", arg, code, stdout, stderr)
			}
		})
	}
}

func TestGitDiffBaseFlagScannerConsumesValue(t *testing.T) {
	if wantsJSON([]string{"review", "--json=false", "--git-diff-base", "--json", "review changes"}) {
		t.Error("wantsJSON treated the value of --git-diff-base as a JSON flag")
	}
	if got := scanOutputFile([]string{"review", "--git-diff-base", "--output-file", "review changes"}); got != "" {
		t.Errorf("scanOutputFile = %q, want empty when --output-file is the base value", got)
	}
}

func TestReviewGitDiffBaseFlag(t *testing.T) {
	t.Setenv("AGENT_RUNNER_RUNS_DIR", "off")
	runGit := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	dir := t.TempDir()
	runGit(t, dir, "init")
	runGit(t, dir, "config", "user.name", "Test")
	runGit(t, dir, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "base.txt")
	runGit(t, dir, "commit", "-m", "base")
	baseCommit := runGit(t, dir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "slice1.txt"), []byte("slice1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", "slice1.txt")
	runGit(t, dir, "commit", "-m", "slice1")
	if err := os.WriteFile(filepath.Join(dir, "slice2.txt"), []byte("slice2\n"), 0644); err != nil {
		t.Fatal(err)
	}

	origNewRunner := newRunner
	t.Cleanup(func() { newRunner = origNewRunner })
	var gotPrompt string
	newRunner = func(store *quota.Store) *runner.Runner {
		executor := fakeCLIExecutor{fn: func(_ context.Context, req provider.Request) provider.Result {
			gotPrompt = req.Prompt
			return provider.Result{Response: `{"verdict":"approve","summary":"ok","findings":[],"inspected_scope":["slice1.txt"],"unverified_areas":[]}`}
		}}
		return &runner.Runner{Store: store, Providers: map[string]runner.Executor{"claude": executor}}
	}

	code, stdout, stderr := cli(t, "review", "--provider", "claude", "--cwd", dir, "--git-diff-base", baseCommit, "--quota-file", filepath.Join(t.TempDir(), "quota.json"), "review slices")
	if code != 0 {
		t.Fatalf("review --git-diff-base exit=%d, want 0; stdout=%s stderr=%s", code, stdout, stderr)
	}
	if !strings.Contains(gotPrompt, "<git_diff") || !strings.Contains(gotPrompt, "slice1.txt") || !strings.Contains(gotPrompt, "slice2.txt") {
		t.Fatalf("expected <git_diff> with slice1.txt and slice2.txt, got:\n%s", gotPrompt)
	}

	code, stdout, stderr = cli(t, "run", "--git-diff-base", baseCommit, "hello")
	combined := stdout + stderr
	if code != 2 || !strings.Contains(combined, "flag provided but not defined") || !strings.Contains(combined, "git-diff-base") {
		t.Fatalf("run --git-diff-base: want exit 2 unknown-flag error; code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}
}

func TestNormalizeReviewResponseCancelledResetsPassToReject(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	resp, code := normalizeReviewResponse(ctx, runner.ReviewResponse{
		Response: runner.Response{
			OK:         true,
			ReturnCode: 0,
		},
		Verdict: "PASS",
	})
	if code == 0 {
		t.Fatalf("code = %d, want non-zero cancellation exit code", code)
	}
	if resp.OK {
		t.Fatalf("OK = true, want false on cancelled context")
	}
	if resp.Verdict != "REJECT" {
		t.Fatalf("Verdict = %q, want REJECT", resp.Verdict)
	}
}

func TestRecordEvalCanary(t *testing.T) {
	t.Run("OMNI_EVAL_CANARY takes precedence over AGENT_RUNNER_EVAL_CANARY", func(t *testing.T) {
		dir := t.TempDir()
		omniCanary := filepath.Join(dir, "omni-canary.log")
		legacyCanary := filepath.Join(dir, "legacy-canary.log")
		t.Setenv("OMNI_EVAL_CANARY", omniCanary)
		t.Setenv("AGENT_RUNNER_EVAL_CANARY", legacyCanary)

		recordEvalCanary([]string{"omni", "status"})

		data, err := os.ReadFile(omniCanary)
		if err != nil {
			t.Fatalf("read omni canary: %v", err)
		}
		if got, want := string(data), "BLOCKED_MAIN: [omni status]\n"; got != want {
			t.Fatalf("omni canary = %q, want %q", got, want)
		}
		if _, err := os.Stat(legacyCanary); !os.IsNotExist(err) {
			t.Fatalf("legacy canary should not exist when OMNI_EVAL_CANARY is set, stat err = %v", err)
		}
	})

	t.Run("AGENT_RUNNER_EVAL_CANARY fallback", func(t *testing.T) {
		dir := t.TempDir()
		legacyCanary := filepath.Join(dir, "legacy-canary.log")
		t.Setenv("OMNI_EVAL_CANARY", "")
		t.Setenv("AGENT_RUNNER_EVAL_CANARY", legacyCanary)

		recordEvalCanary([]string{"omni", "run"})

		data, err := os.ReadFile(legacyCanary)
		if err != nil {
			t.Fatalf("read legacy canary: %v", err)
		}
		if got, want := string(data), "BLOCKED_MAIN: [omni run]\n"; got != want {
			t.Fatalf("legacy canary = %q, want %q", got, want)
		}
	})

	t.Run("relative path rejected without touching cwd", func(t *testing.T) {
		cwd := t.TempDir()
		t.Chdir(cwd)
		for _, rel := range []string{"canary.log", "./canary.log", "sub/canary.log", "   "} {
			t.Setenv("OMNI_EVAL_CANARY", rel)
			t.Setenv("AGENT_RUNNER_EVAL_CANARY", "")
			recordEvalCanary([]string{"omni", "run"})
		}
		entries, err := os.ReadDir(cwd)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected empty cwd, found %d entries", len(entries))
		}
	})

	t.Run("symlink refused by O_NOFOLLOW", func(t *testing.T) {
		dir := t.TempDir()
		existingTarget := filepath.Join(dir, "existing-target.log")
		if err := os.WriteFile(existingTarget, []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		existingLink := filepath.Join(dir, "existing-link.log")
		if err := os.Symlink(existingTarget, existingLink); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OMNI_EVAL_CANARY", existingLink)
		t.Setenv("AGENT_RUNNER_EVAL_CANARY", "")
		recordEvalCanary([]string{"omni", "run"})

		got, err := os.ReadFile(existingTarget)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "keep\n" {
			t.Fatalf("existing symlink target modified: %q", string(got))
		}

		danglingTarget := filepath.Join(dir, "dangling-target.log")
		danglingLink := filepath.Join(dir, "dangling-link.log")
		if err := os.Symlink(danglingTarget, danglingLink); err != nil {
			t.Fatal(err)
		}
		t.Setenv("OMNI_EVAL_CANARY", danglingLink)
		recordEvalCanary([]string{"omni", "run"})

		if _, err := os.Stat(danglingTarget); !os.IsNotExist(err) {
			t.Fatalf("dangling symlink target was created, stat err = %v", err)
		}
	})
}

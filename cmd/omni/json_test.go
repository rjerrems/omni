package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rjerrems/omni/internal/runner"
)

func TestSubcommandErrorOutput(t *testing.T) {
	for _, command := range []string{"review", "refine", "dual", "route", "quota"} {
		for _, tc := range []struct {
			name string
			args []string
			json bool
		}{
			{"default", []string{"--invalid"}, true},
			{"invalid value", []string{"--json=invalid"}, true},
			{"explicit false", []string{"--json=false", "--invalid"}, false},
			{"false after error", []string{"--invalid", "--json=false"}, false},
			{"true after error", []string{"--invalid", "--json=true"}, true},
			{"positional flag", []string{"--invalid", "--", "--json=false"}, true},
		} {
			t.Run(command+"/"+tc.name, func(t *testing.T) {
				var stdout, stderr bytes.Buffer
				args := append([]string{command}, tc.args...)
				code := execute(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
				if code != 2 {
					t.Fatalf("execute() = %d, want 2", code)
				}
				if !tc.json {
					if stdout.Len() != 0 || stderr.Len() == 0 {
						t.Fatalf("stdout = %q, stderr = %q; want only a stderr error", &stdout, &stderr)
					}
					return
				}
				var response runner.Response
				if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
					t.Fatalf("decode stdout: %v; stdout = %q", err, &stdout)
				}
				if response.OK || response.ReturnCode != 2 || response.Error == "" || stderr.Len() != 0 {
					t.Fatalf("response = %+v, stderr = %q; want a JSON error envelope", response, &stderr)
				}
			})
		}
	}
}

func TestCancellationPreservesRollbackFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	response := runner.RefineResponse{Response: runner.Response{ReturnCode: 2, StopReason: "rollback_failed", Error: "restore failed"}}
	var stdout, stderr bytes.Buffer
	if code := writeJSON(ctx, &stdout, &stderr, response, response.ReturnCode); code != 2 {
		t.Fatalf("writeJSON() = %d, want 2", code)
	}
	var got runner.RefineResponse
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.StopReason != "rollback_failed" || got.Error != response.Error {
		t.Fatalf("response = %+v, want rollback failure preserved", got)
	}
}

func TestOutputFileOverlapRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		args func(path string) []string
	}{
		{"prompt file", func(p string) []string { return []string{"run", "-f", p, "-o", p} }},
		{"context file", func(p string) []string { return []string{"run", "hi", "--context-file", p, "-o", p} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "task.txt")
			const content = "do the task"
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := execute(context.Background(), tc.args(path), strings.NewReader(""), &stdout, &stderr)
			if code != 2 {
				t.Fatalf("execute() = %d, want 2; stdout=%s stderr=%s", code, &stdout, &stderr)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != content {
				t.Fatalf("input file = %q, err = %v; want intact %q", got, err, content)
			}
		})
	}
}

func TestOutputFileOverlapImplicitConfigRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  string
	}{
		{"omni models env", "OMNI_MODELS_FILE"},
		{"models env", "AGENT_RUNNER_MODELS_FILE"},
		{"omni experiments env", "OMNI_EXPERIMENTS_FILE"},
		{"experiments env", "AGENT_RUNNER_EXPERIMENTS_FILE"},
	} {
		for _, args := range [][]string{{"-p", "hi"}, {"--timeout", "-1s"}} {
			t.Run(tc.name+" "+args[0], func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "cfg.json")
				const content = "{}"
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv(tc.env, path)
				var stdout, stderr bytes.Buffer
				full := append([]string{"refine", "-o", path}, args...)
				code := execute(context.Background(), full, strings.NewReader(""), &stdout, &stderr)
				if code != 2 {
					t.Fatalf("execute() = %d, want 2; stdout=%s stderr=%s", code, &stdout, &stderr)
				}
				got, err := os.ReadFile(path)
				if err != nil || string(got) != content {
					t.Fatalf("config file = %q, err = %v; want intact %q", got, err, content)
				}
			})
		}
	}
}

func TestOutputFileStaleProofAndCompactSummary(t *testing.T) {
	t.Run("stale file overwritten on early validation error in JSON mode", func(t *testing.T) {
		dir := t.TempDir()
		outFile := filepath.Join(dir, "result.json")
		if err := os.WriteFile(outFile, []byte(`{"ok":true,"stale":true}`), 0600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := execute(context.Background(), []string{"refine", "--timeout", "-1s", "-o", outFile}, strings.NewReader(""), &stdout, &stderr)
		if code != 2 {
			t.Fatalf("execute() = %d, want 2", code)
		}
		fileBytes, err := os.ReadFile(outFile)
		if err != nil {
			t.Fatalf("ReadFile(%q): %v", outFile, err)
		}
		if strings.Contains(string(fileBytes), `"stale"`) {
			t.Fatalf("stale file was not overwritten: %s", fileBytes)
		}
		var fileEnv runner.Response
		if err := json.Unmarshal(fileBytes, &fileEnv); err != nil || fileEnv.OK || fileEnv.ReturnCode != 2 {
			t.Fatalf("file envelope = %+v, err = %v", fileEnv, err)
		}
		var summary map[string]any
		if err := json.Unmarshal(stdout.Bytes(), &summary); err != nil {
			t.Fatalf("stdout summary = %s, err = %v", &stdout, err)
		}
		if summary["ok"] != false || summary["output_file"] != outFile || summary["stop_reason"] != "contract_error" {
			t.Fatalf("unexpected stdout summary: %v", summary)
		}
	})

	t.Run("stale file removed on early error in non-JSON mode", func(t *testing.T) {
		dir := t.TempDir()
		outFile := filepath.Join(dir, "result.txt")
		if err := os.WriteFile(outFile, []byte("stale text"), 0600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := execute(context.Background(), []string{"run", "--timeout", "-1s", "-o", outFile}, strings.NewReader(""), &stdout, &stderr)
		if code != 2 {
			t.Fatalf("execute() = %d, want 2", code)
		}
		if _, err := os.Stat(outFile); !os.IsNotExist(err) {
			t.Fatalf("stale file still exists after non-JSON error: %v", err)
		}
	})

	t.Run("compact summary excludes bulky fields", func(t *testing.T) {
		full := runner.RefineResponse{
			Response: runner.Response{
				OK:              true,
				ReturnCode:      0,
				StopReason:      "converged",
				Provider:        "claude",
				Model:           "claude-sonnet-5-5",
				DurationSeconds: 12.5,
				TokensUsed:      1234,
				Response:        strings.Repeat("bulky implementation details ", 100),
				Warnings:        []string{"no --verify commands were configured; convergence was not deterministically verified"},
			},
			Builder:         "claude",
			Critic:          "codex",
			Rounds:          1,
			RoundsCompleted: 1,
			ActionableCount: 0,
			Degraded:        true,
			Reports: []runner.ReviewReport{
				{Provider: "codex", Model: "gpt-6-astra", Verdict: "approve", Summary: strings.Repeat("bulky summary ", 50)},
			},
		}
		fullBytes, err := json.Marshal(full)
		if err != nil {
			t.Fatal(err)
		}
		summaryBytes, err := compactJSONSummary(fullBytes, "/tmp/out.json")
		if err != nil {
			t.Fatal(err)
		}
		if len(summaryBytes) > 1024 {
			t.Fatalf("summary length %d exceeds 1 KB: %s", len(summaryBytes), summaryBytes)
		}
		if strings.Contains(string(summaryBytes), "bulky") {
			t.Fatalf("summary leaked bulky text: %s", summaryBytes)
		}
		var summary map[string]any
		if err := json.Unmarshal(summaryBytes, &summary); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"ok", "returncode", "stop_reason", "output_file", "builder", "critic", "rounds", "rounds_completed", "actionable_count", "tokens_used", "degraded", "warnings", "reports"} {
			if _, ok := summary[key]; !ok {
				t.Errorf("summary missing key %q: %s", key, summaryBytes)
			}
		}
	})
}

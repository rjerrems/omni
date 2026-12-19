package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/rjerrems/omni/internal/eval"
)

func TestCLIArguments(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		code int
		want string
	}{
		{"help", []string{"--help"}, 0, "Usage of omni-eval"},
		{"help marks skip flag deprecated", []string{"--help"}, 0, "deprecated: skip live citation checks"},
		{"help documents semantic judge", []string{"-help"}, 0, "\n  -semantic-judge\n"},
		{"conflicting citation flags", []string{"--check-urls=true", "--skip-url-check=true"}, 2, "--check-urls and --skip-url-check are mutually exclusive"},
		{"unknown flag", []string{"--unknown"}, 2, "flag provided but not defined"},
		{"invalid mode", []string{"--mode", "unknown"}, 2, "invalid mode"},
		{"invalid repeats", []string{"--repeats", "0"}, 2, "repeats must be at least 1"},
		{"invalid track", []string{"--track", "T1,T4"}, 2, "invalid track"},
		{"empty task filter member", []string{"--task", "fix,"}, 2, "empty filter value"},
		{"unexpected argument", []string{"unexpected"}, 2, "unexpected positional argument"},
		{"blank name", []string{"--arm-a-name="}, 2, "cannot be blank"},
		{"duplicate names", []string{"--arm-b-name", "omni"}, 2, "must be distinct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if code := runMain(t.Context(), tc.args, &stdout, &stderr); code != tc.code || !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("code=%d, want %d, stdout=%q, stderr=%q", code, tc.code, &stdout, &stderr)
			}
		})
	}
}

func TestCLISemanticJudgePrecedence(t *testing.T) {
	for _, tc := range []struct {
		env, flag string
		want      bool
	}{
		{env: ""},
		{env: "0"},
		{env: "false"},
		{env: "no"},
		{env: "off"},
		{env: "unexpected"},
		{env: "1", want: true},
		{env: "true", want: true},
		{env: "YES", want: true},
		{env: "on", want: true},
		{env: "  TrUe  ", want: true},
		{env: "1", flag: "-semantic-judge=false"},
		{env: "", flag: "-semantic-judge=true", want: true},
		{env: "0", flag: "-semantic-judge=true", want: true},
	} {
		t.Run(tc.env+"/"+tc.flag, func(t *testing.T) {
			t.Setenv("OMNI_EVAL_SEMANTIC_JUDGE", tc.env)
			args := []string{"-manifest", "manifest.json", "-out", t.TempDir()}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			called := false
			runSuite := func(_ context.Context, cfg eval.SuiteConfig) (eval.SuiteResult, error) {
				called = true
				if got := cfg.SemanticJudge != nil; got != tc.want {
					t.Errorf("semantic judge enabled = %v, want %v", got, tc.want)
				}
				return eval.SuiteResult{}, nil
			}
			var stdout, stderr bytes.Buffer
			if code := runMainWithSuite(t.Context(), args, &stdout, &stderr, runSuite); code != 0 || !called {
				t.Fatalf("code = %d, suite called = %v, stderr = %q", code, called, &stderr)
			}
		})
	}
}

func TestCLIValidate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v, %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	git("init", "-q")
	git("config", "user.name", "omni-eval test")
	git("config", "user.email", "test@example.invalid")
	writeFile(t, filepath.Join(dir, "value"), "base\n", 0o644)
	git("add", "value")
	git("commit", "-qm", "base")
	base := git("rev-parse", "HEAD")
	writeFile(t, filepath.Join(dir, "value"), "fixed\n", 0o644)
	git("commit", "-qam", "reference")
	reference := git("rev-parse", "HEAD")

	for _, tc := range []struct {
		name, check, want, excludedTrack string
		filters                          []string
		code                             int
	}{
		{name: "valid reference", check: "grep -qx fixed value", want: "fix (T1): valid"},
		{name: "non-discriminating holdout", check: "test -f value", want: "holdout verification passed on base revision", code: 1},
		{name: "track filter", check: "grep -qx fixed value", want: "fix (T1): valid", excludedTrack: "T2", filters: []string{"--track", "T1"}},
		{name: "task filter", check: "grep -qx fixed value", want: "fix (T1): valid", excludedTrack: "T1", filters: []string{"--task", "fix"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manifest := eval.Manifest{Version: 1, Tasks: []eval.Task{{
				ID: "fix", Track: "T1", Prompt: "fix value", Repo: ".", BaseSHA: base, ReferenceSHA: reference,
				HoldoutVerify: []string{tc.check},
			}}}
			path := filepath.Join(t.TempDir(), "manifest.json")
			manifest.Tasks[0].Repo = dir
			if tc.excludedTrack != "" {
				excluded := manifest.Tasks[0]
				excluded.ID, excluded.Track = "excluded", tc.excludedTrack
				excluded.HoldoutVerify = []string{"test -f value"}
				manifest.Tasks = append(manifest.Tasks, excluded)
			}
			writeManifest(t, path, manifest)
			var stdout, stderr bytes.Buffer
			args := []string{
				"--manifest", path, "--validate", "--arm-a-bin", "/missing/omni", "--arm-b-bin", "/missing/agy",
			}
			code := runMain(t.Context(), append(args, tc.filters...), &stdout, &stderr)
			if code != tc.code || !strings.Contains(stdout.String()+stderr.String(), tc.want) {
				t.Errorf("code=%d, want %d, stdout=%q, stderr=%q", code, tc.code, &stdout, &stderr)
			}
		})
	}
}

func TestCLIScorecard(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OMNI_EVAL_SEMANTIC_JUDGE", "0")
	writeFile(t, filepath.Join(dir, "omni"), "#!/bin/sh\nprintf '%s\\n' '{\"ok\":true,\"response\":\"evidence https://example.invalid/citation\",\"provider\":\"codex\",\"model\":\"omni-model\"}'\n", 0o755)
	writeFile(t, filepath.Join(dir, "agy"), "#!/bin/sh\nomni --version || :\nprintf '%s\\n' '{\"result\":\"evidence\"}'\n", 0o755)
	client := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = client })
	probes := 0
	http.DefaultClient = &http.Client{Transport: citationTransport(func(req *http.Request) (*http.Response, error) {
		probes++
		if req.Method != http.MethodHead || req.URL.String() != "https://example.invalid/citation" {
			t.Errorf("unexpected citation probe %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})}
	manifest := filepath.Join(dir, "manifest.json")
	writeManifest(t, manifest, eval.Manifest{Version: 1, Tasks: []eval.Task{{
		ID: "research", Track: "T5", Prompt: "find evidence",
		Checklist: []eval.ChecklistItem{{ID: "evidence", MustMatch: []string{"evidence"}}},
	}}})
	for _, tc := range []struct {
		name, mode, arms, gate string
		urlFlags               []string
		code, wantProbes       int
	}{
		{name: "ab mode", mode: "ab", arms: "omni-a, omni-b", gate: "**PASS**"},
		{name: "ab with citation checks", mode: "ab", arms: "omni-a, omni-b", gate: "**PASS**", urlFlags: []string{"--check-urls"}, wantProbes: 2},
		{name: "ab with deprecated skip flag", mode: "ab", arms: "omni-a, omni-b", gate: "**PASS**", urlFlags: []string{"--skip-url-check"}},
		{name: "native delegation leak", mode: "vs-native", arms: "omni, native-neon-high", gate: "**FAIL**", code: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			var stdout, stderr bytes.Buffer
			args := []string{"--manifest", manifest, "--mode", tc.mode, "--out", out, "--track", "T5", "--task", "research"}
			probes = 0
			code := runMain(t.Context(), append(args, tc.urlFlags...), &stdout, &stderr)
			if code != tc.code || stderr.Len() > 0 {
				t.Fatalf("code=%d, want %d, stdout=%q, stderr=%q", code, tc.code, &stdout, &stderr)
			}
			if probes != tc.wantProbes {
				t.Errorf("citation probes = %d, want %d", probes, tc.wantProbes)
			}
			report, err := os.ReadFile(filepath.Join(out, "report.md"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(report, stdout.Bytes()) || !strings.Contains(stdout.String(), tc.arms) || !strings.Contains(stdout.String(), tc.gate) {
				t.Errorf("unexpected stdout scorecard:\n%s", &stdout)
			}
			if _, err := os.Stat(filepath.Join(out, "results.jsonl")); err != nil {
				t.Error(err)
			}
		})
	}
}

type citationTransport func(*http.Request) (*http.Response, error)

func (f citationTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func writeManifest(t *testing.T, path string, manifest eval.Manifest) {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, path, string(data), 0o644)
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

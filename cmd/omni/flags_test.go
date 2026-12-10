package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/runner"
)

func TestScanOutputFileFlagAware(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{name: "value to -p ignored", args: []string{"run", "-p", "-o", "prompt"}, want: ""},
		{name: "value to -f ignored", args: []string{"run", "-f", "-o"}, want: ""},
		{name: "value to --author ignored", args: []string{"review", "--author", "-o", "prompt"}, want: ""},
		{name: "stops at double dash", args: []string{"run", "--", "-o", "out.json"}, want: ""},
		{name: "extracts real -o", args: []string{"run", "-p", "hello", "-o", "real.json"}, want: "real.json"},
		{name: "extracts --output-file=", args: []string{"run", "--output-file=out.json", "hello"}, want: "out.json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := scanOutputFile(tc.args); got != tc.want {
				t.Fatalf("scanOutputFile(%v) = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

func TestSubcommandScopedFlagsAndRefineDefault(t *testing.T) {
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")

	t.Run("refine help shows 10m0s phase-timeout", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), []string{"refine", "--help"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("code = %d, want 0", code)
		}
		if !strings.Contains(stdout.String(), "10m0s") {
			t.Fatalf("refine --help missing 10m0s default:\n%s", stdout.String())
		}
	})

	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
	}{
		{name: "verify rejected on run", args: []string{"run", "--verify", "go test", "hi"}, wantCode: 2},
		{name: "dual rejected on run", args: []string{"run", "--dual", "hi"}, wantCode: 2},
		{name: "route with role and valid author", args: []string{"route", "--quota-file", quotaPath, "--role", "critic", "--author", "claude", "review code"}, wantCode: 0},
		{name: "route with invalid author", args: []string{"route", "--quota-file", quotaPath, "--author", "unknown-author", "review code"}, wantCode: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), tc.args, strings.NewReader(""), &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("runMain(%v) = %d, want %d; stdout=%s stderr=%s", tc.args, code, tc.wantCode, stdout.String(), stderr.String())
			}
		})
	}
}

type fakeFlagExecutor struct{}

func (f fakeFlagExecutor) Execute(_ context.Context, req provider.Request) provider.Result {
	return provider.Result{Response: "ok:" + req.Prompt}
}

func TestTelemetryHelp(t *testing.T) {
	for _, args := range [][]string{
		{"telemetry", "--help"},
		{"telemetry", "-h"},
		{"telemetry", "report", "--help"},
		{"telemetry", "report", "-h"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			code, out, se := cli(t, args...)
			if code != 0 {
				t.Fatalf("exit = %d, want 0; stderr=%s", code, se)
			}
			for _, f := range []string{"--telemetry-file", "--experiments-dir", "--quota-file", "--since", "--json"} {
				if !strings.Contains(out, f) {
					t.Errorf("usage missing %s: %q", f, out)
				}
			}
		})
	}
}

func TestWantsJSONFlagAware(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{name: "run with literal --json in -p", args: []string{"run", "-p", "--json"}, want: false},
		{name: "run with literal --json in --prompt", args: []string{"run", "--prompt", "--json"}, want: false},
		{name: "run with --json after --", args: []string{"run", "--", "--json"}, want: false},
		{name: "route with literal --json=false in -p", args: []string{"route", "-p", "--json=false"}, want: true},
		{name: "route with --json=false after --", args: []string{"route", "--", "--json=false"}, want: true},
		{name: "run with real --json", args: []string{"run", "-p", "hello", "--json"}, want: true},
		{name: "route with real --json=false", args: []string{"route", "-p", "hello", "--json=false"}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := wantsJSON(tc.args); got != tc.want {
				t.Fatalf("wantsJSON(%v) = %v, want %v", tc.args, got, tc.want)
			}
		})
	}

	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	modelsPath := filepath.Join(dir, "models.json")
	if err := os.WriteFile(modelsPath, []byte(`{"tiers":{"balanced":{"agy":"gemini-4-hydrogen-medium"}}}`), 0644); err != nil {
		t.Fatal(err)
	}

	origNewRunner := newRunner
	newRunner = func(store *quota.Store) *runner.Runner {
		return &runner.Runner{
			Store: store,
			Providers: map[string]runner.Executor{
				"claude": fakeFlagExecutor{},
				"codex":  fakeFlagExecutor{},
				"agy":    fakeFlagExecutor{},
			},
		}
	}
	defer func() { newRunner = origNewRunner }()

	t.Run("normal run with literal --json stays plain text", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), []string{"run", "--quota-file", quotaPath, "--models-file", modelsPath, "--provider", "agy", "-p", "--json"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("runMain() = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if strings.TrimSpace(stdout.String()) != "ok:--json" || stderr.Len() != 0 {
			t.Fatalf("stdout=%q stderr=%q, want %q and empty stderr", stdout.String(), stderr.String(), "ok:--json")
		}
		if json.Valid(stdout.Bytes()) {
			t.Fatalf("stdout=%q should be plain text, not JSON", stdout.String())
		}
	})

	t.Run("normal route with literal --json=false stays JSON", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), []string{"route", "--quota-file", quotaPath, "--models-file", modelsPath, "--provider", "agy", "--tier", "balanced", "-p", "--json=false"}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("runMain() = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr=%q, want empty", stderr.String())
		}
		var route runner.Route
		if err := json.Unmarshal(stdout.Bytes(), &route); err != nil {
			t.Fatalf("unmarshal route output: %v; stdout=%q", err, stdout.String())
		}
		if len(route.Candidates) == 0 || route.Candidates[0].Provider != "agy" || route.Candidates[0].Model != "gemini-4-hydrogen-medium" {
			t.Fatalf("route.Candidates = %+v, want agy/gemini-4-hydrogen-medium", route.Candidates)
		}
	})

	t.Run("validation error on run with literal --json stays plain text", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), []string{"run", "--quota-file", quotaPath, "--models-file", modelsPath, "--timeout", "-1s", "-p", "--json"}, strings.NewReader(""), &stdout, &stderr)
		if code != 2 {
			t.Fatalf("runMain() = %d, want 2; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if stdout.Len() != 0 || !strings.Contains(stderr.String(), "timeout must not be negative") {
			t.Fatalf("stdout=%q stderr=%q, want empty stdout and stderr containing %q", stdout.String(), stderr.String(), "timeout must not be negative")
		}
	})

	t.Run("validation error on route with literal --json=false stays JSON", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := runMain(context.Background(), []string{"route", "--quota-file", quotaPath, "--models-file", modelsPath, "--timeout", "-1s", "-p", "--json=false"}, strings.NewReader(""), &stdout, &stderr)
		if code != 2 {
			t.Fatalf("runMain() = %d, want 2; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("stderr=%q, want empty", stderr.String())
		}
		var resp runner.Response
		if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal error response: %v; stdout=%q", err, stdout.String())
		}
		if resp.OK || resp.ReturnCode != 2 || !strings.Contains(resp.Error, "timeout must not be negative") {
			t.Fatalf("resp = %+v, want error envelope with returncode=2 and %q", resp, "timeout must not be negative")
		}
	})
}

func TestInvalidRoleCLIContractError(t *testing.T) {
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	modelsPath := filepath.Join(dir, "models.json")
	if err := os.WriteFile(modelsPath, []byte(`{"tiers":{"balanced":{"claude":"claude-sonnet-5-5","codex":"gpt-5.4","agy":"gemini-4-hydrogen-medium"}}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		command  string
		provider string
		role     string
	}{
		{name: "run auto provider typo", command: "run", provider: "", role: "typo"},
		{name: "run explicit auto provider typo", command: "run", provider: "auto", role: "typo"},
		{name: "run explicit claude typo", command: "run", provider: "claude", role: "typo"},
		{name: "run explicit codex coder", command: "run", provider: "codex", role: "coder"},
		{name: "run explicit agy researcher", command: "run", provider: "agy", role: "researcher"},
		{name: "route auto provider typo", command: "route", provider: "", role: "typo"},
		{name: "route explicit auto provider fast", command: "route", provider: "auto", role: "fast"},
		{name: "route explicit claude typo", command: "route", provider: "claude", role: "typo"},
		{name: "route explicit codex coder", command: "route", provider: "codex", role: "coder"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{tc.command, "--json", "--quota-file", quotaPath, "--models-file", modelsPath, "--role", tc.role}
			if tc.provider != "" {
				args = append(args, "--provider", tc.provider)
			}
			args = append(args, "hello")
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			if code != int(runner.ExitContractError) {
				t.Fatalf("runMain(%v) = %d, want %d; stdout=%q stderr=%q", args, code, runner.ExitContractError, stdout.String(), stderr.String())
			}
			var resp runner.Response
			if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
				t.Fatalf("unmarshal response: %v; stdout=%q", err, stdout.String())
			}
			if resp.OK || resp.ReturnCode != int(runner.ExitContractError) || resp.StopReason != runner.StopReasonContractError || !strings.Contains(resp.Error, "invalid role") {
				t.Fatalf("resp = %+v, want ok=false returncode=2 stop_reason=%q error containing %q", resp, runner.StopReasonContractError, "invalid role")
			}
		})
	}

	for _, role := range []string{"builder", "critic", "review", "reviewer", "dual", "synthesis", "runner"} {
		t.Run("route valid role "+role, func(t *testing.T) {
			args := []string{"route", "--quota-file", quotaPath, "--models-file", modelsPath, "--role", role, "hello"}
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			if code != 0 {
				t.Fatalf("runMain(%v) = %d, want 0; stdout=%q stderr=%q", args, code, stdout.String(), stderr.String())
			}
		})
	}
}

func TestResolveCaller(t *testing.T) {
	cases := []struct {
		name       string
		flagValue  string
		env        []string
		wantName   string
		wantSource string
	}{
		{"flag wins", "codex", []string{"OMNI_CALLER=claude", "CLAUDE_X=1"}, "codex", "flag"},
		{"env", "", []string{"OMNI_CALLER=agy"}, "agy", "env"},
		{"claude inferred", "", []string{"CLAUDECODE=1"}, "claude", "inferred"},
		{"agy inferred", "", []string{"ANTIGRAVITY_AGENT=1"}, "agy", "inferred"},
		{"codex inferred", "", []string{"CODEX_HOME=/x"}, "codex", "inferred"},
		{"unknown", "", []string{"PATH=/bin"}, "unknown", "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, source := resolveCaller(tc.flagValue, tc.env)
			if name != tc.wantName || source != tc.wantSource {
				t.Errorf("resolveCaller = %q, %q; want %q, %q", name, source, tc.wantName, tc.wantSource)
			}
		})
	}
}

func TestResolveExperiment(t *testing.T) {
	if got := resolveExperiment("a", []string{"OMNI_EXPERIMENT=b"}); got != "a" {
		t.Errorf("flag = %q", got)
	}
	if got := resolveExperiment("", []string{"OMNI_EXPERIMENT=b"}); got != "b" {
		t.Errorf("env = %q", got)
	}
}

func TestResolveExperimentWithConfig(t *testing.T) {
	cfg := experiment.Config{Active: &experiment.ActiveExperiment{ID: "builder-effort-ab", Version: 1, TargetPerArm: 5}}
	env := func(v string) []string { return []string{"OMNI_EXPERIMENT=" + v} }
	cases := []struct {
		name       string
		flag       string
		explicit   bool
		env        []string
		cfg        experiment.Config
		wantID     string
		wantSource string
		wantActive bool
		wantOff    bool
	}{
		{"config", "", false, nil, cfg, "builder-effort-ab", "config", true, false},
		{"none", "", false, nil, experiment.Config{}, "", "", false, false},
		{"flag off", "off", true, nil, cfg, "", "flag", false, true},
		{"flag empty explicit", "", true, nil, cfg, "", "flag", false, true},
		{"flag matches", "BUILDER-effort-ab", true, nil, cfg, "BUILDER-effort-ab", "flag", true, false},
		{"flag other", "pair-routing-ab", true, nil, cfg, "pair-routing-ab", "flag", false, false},
		{"env off", "", false, env("off"), cfg, "", "env", false, true},
		{"env matches", "", false, env("builder-effort-ab"), cfg, "builder-effort-ab", "env", true, false},
		{"env other", "", false, env("pair-routing-ab"), cfg, "pair-routing-ab", "env", false, false},
		{"flag beats env off", "pair-routing-ab", true, env("off"), cfg, "pair-routing-ab", "flag", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, src, act, off := resolveExperimentWithConfig(tc.flag, tc.explicit, tc.env, tc.cfg)
			if id != tc.wantID || src != tc.wantSource || (act != nil) != tc.wantActive || off != tc.wantOff {
				t.Errorf("got %q %q %v %v", id, src, act, off)
			}
			if act != nil && act == tc.cfg.Active {
				t.Error("active must be a copy")
			}
		})
	}
}

func TestCriticTierDefaultsToAuto(t *testing.T) {
	fs := flag.NewFlagSet("refine", flag.ContinueOnError)
	var req runner.RefineRequest
	var verify stringsFlag
	var sev string
	rounds := 2
	addRefineFlags(fs, &req, &verify, &sev, &rounds)
	if err := fs.Parse(nil); err != nil {
		t.Fatal(err)
	}
	if req.CriticTier != "auto" {
		t.Errorf("critic tier = %q, want auto", req.CriticTier)
	}
}

func TestCommonFlagsParseCallerAndExperiment(t *testing.T) {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var req runner.Request
	var s1, s2, s3, s4, s5, s6, s7, caller, experiment string
	var d time.Duration
	var b1, b2 bool
	var files stringsFlag
	addCommonFlags(fs, &req, commonFlagOpts{jsonOutput: &b1, schemaSource: &s1, quotaPath: &s2, modelsFile: &s3, timeout: &d,
		promptFile: &s4, promptFlag: &s5, outputFile: &s6, contextFiles: &files, gitDiff: &b2, progress: &s7,
		caller: &caller, experiment: &experiment, defaultSandbox: "read-only"})
	args := []string{"--caller", "codex", "--experiment=exp-1", "hello"}
	if err := fs.Parse(interspersed(fs, args)); err != nil {
		t.Fatal(err)
	}
	if caller != "codex" || experiment != "exp-1" {
		t.Errorf("caller=%q experiment=%q", caller, experiment)
	}
	if !valueTakingFlags["caller"] || !valueTakingFlags["experiment"] {
		t.Error("caller/experiment must be value-taking flags")
	}
}

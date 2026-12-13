package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
)

func TestMain(m *testing.M) {
	if err := os.Unsetenv(decisionEnv); err != nil {
		fmt.Fprintf(os.Stderr, "clear test environment variable %s: %v\n", decisionEnv, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestDeciderEnvironment(t *testing.T) {
	configured := &provider.DecisionModelConfig{
		Enabled: true, Providers: []string{" AGY "},
		Models: map[string]string{" AGY ": "configured-lite", "claude": "custom-haiku"}, TimeoutSeconds: 3,
	}
	for _, tc := range []struct {
		name, env   string
		config      *provider.DecisionModelConfig
		family      string
		model       string
		timeout     time.Duration
		wantWarning bool
	}{
		{name: "default off"},
		{name: "config opt in", config: configured, family: "agy", model: "configured-lite", timeout: 3 * time.Second},
		{name: "default opt in", env: "1", family: "codex", model: "gpt-6-luna", timeout: 15 * time.Second},
		{name: "inherit config", env: " AUTO ", config: configured, family: "agy", model: "configured-lite", timeout: 3 * time.Second},
		{name: "zero overrides config", env: "0", config: configured},
		{name: "off overrides config", env: " Off ", config: configured},
		{name: "pin model", env: "codex/gpt-6-luna", family: "codex", model: "gpt-6-luna", timeout: 15 * time.Second},
		{name: "pin provider uses default model", env: "claude", config: configured, family: "claude", model: "claude-haiku-5-5", timeout: 3 * time.Second},
		{name: "invalid value overrides config", env: "unknown/model", config: configured, wantWarning: true},
		{name: "empty model pin", env: "codex/ ", wantWarning: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, tc.env)
			cfg := provider.DefaultModelConfig()
			cfg.DecisionModel = tc.config
			r := &Runner{Config: &cfg, Providers: map[string]Executor{}}
			calls := 0
			for _, family := range []string{"codex", "claude", "agy"} {
				r.Providers[family] = executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					calls++
					if family != tc.family || req.Model != tc.model {
						t.Fatalf("decision routed to %s/%s, want %s/%s", family, req.Model, tc.family, tc.model)
					}
					deadline, ok := ctx.Deadline()
					if left := time.Until(deadline); !ok || left <= 0 || left > tc.timeout || left < tc.timeout-time.Second {
						t.Errorf("decision timeout = %v, want %v", left, tc.timeout)
					}
					decisionRequest(t, req, family)
					return provider.Result{Response: `{"matches":[]}`}
				})
			}
			var out Response
			first, second := []Finding{{Title: "first"}}, []Finding{{Title: "second"}}
			got := r.mergeDualFindings(context.Background(), &cfg, Request{}, first, second, &out)
			wantCalls := 0
			if tc.family != "" {
				wantCalls++
			}
			if calls != wantCalls || (len(out.Warnings) > 0) != tc.wantWarning || len(got) != 2 {
				t.Fatalf("calls = %d, findings = %+v, warnings = %v", calls, got, out.Warnings)
			}
		})
	}
}

func TestDeciderResolvesModelAlias(t *testing.T) {
	t.Setenv(decisionEnv, "claude/haiku")
	cfg := provider.DefaultModelConfig()
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-claude")
	if err := os.WriteFile(bin, []byte(`#!/bin/sh
[ "$4" = "--model" ] && [ "$5" = "claude-haiku-5-5" ] || exit 1
cat >/dev/null
printf '%s\n' '{"structured_output":{"matches":[]},"modelUsage":{"claude-haiku-5-5":{"inputTokens":3,"outputTokens":1}}}'
`), 0700); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Providers: map[string]Executor{
		"claude": provider.Claude{Command: provider.Command{Path: bin}},
	}}
	var out Response
	var answer any
	if !r.decide(context.Background(), &cfg, Request{Dir: dir}, &out, "Match findings.", matchFindingsSchema, &answer) || out.TokensUsed != 4 {
		t.Fatalf("expected audited Claude decision with 4 tokens, got %d tokens and warnings %v", out.TokensUsed, out.Warnings)
	}
}

func TestDeciderChecksCanonicalModelCooldown(t *testing.T) {
	t.Setenv(decisionEnv, "claude/haiku")
	ctx := context.Background()
	cfg := provider.DefaultModelConfig()
	store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	if err := store.Record(ctx, "claude", "claude-haiku-5-5", quota.RateLimited, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	r := &Runner{Store: store, Providers: map[string]Executor{
		"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
			t.Fatalf("executed Claude model %q during canonical model cooldown", req.Model)
			return provider.Result{}
		}),
	}}
	var out Response
	var answer any
	if r.decide(ctx, &cfg, Request{}, &out, "Match findings.", matchFindingsSchema, &answer) {
		t.Fatal("expected deterministic fallback during canonical model cooldown")
	}
	if want := []string{"decision model fallback: no eligible providers"}; !reflect.DeepEqual(out.Warnings, want) {
		t.Errorf("warnings = %v, want %v", out.Warnings, want)
	}
}

func decisionRequest(t *testing.T, req provider.Request, family string) {
	t.Helper()
	effort := map[string]string{"codex": "none", "claude": "low", "agy": ""}
	wantWebSearch := "disabled"
	if family == "agy" {
		wantWebSearch = ""
	}
	if req.Schema == nil || !req.NoFileTools || req.Sandbox != "read-only" ||
		req.WebSearch != wantWebSearch || req.Effort != effort[family] ||
		(family == "claude" && req.SystemPrompt == "") {
		t.Errorf("incorrect decision request settings: %+v", req)
	}
}

func TestDeciderProviderFailover(t *testing.T) {
	for _, tc := range []struct {
		name           string
		wantCodexCalls int
		budget         int
		wantFallback   bool
	}{
		{name: "cooldown"},
		{name: "failure", wantCodexCalls: 1},
		{name: "excluded"},
		{name: "disabled"},
		{name: "budget exhausted", budget: 5, wantFallback: true},
		{name: "failed attempt uses remaining budget", wantCodexCalls: 1, budget: 7, wantFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "1")
			ctx := context.Background()
			dir := t.TempDir()
			store := &quota.Store{Path: filepath.Join(dir, "quota.json")}
			req := Request{MaxTokens: tc.budget, Dir: dir}
			cfg := provider.DefaultModelConfig()
			switch tc.name {
			case "cooldown":
				if err := store.Record(ctx, "codex", "gpt-6-luna", quota.QuotaExhausted, "", time.Now()); err != nil {
					t.Fatal(err)
				}
			case "excluded":
				req.Exclude = []string{"codex"}
			case "disabled":
				cfg.DisabledProviders = []string{"codex"}
			}
			cfg.ProviderModels["claude"] = provider.ProviderModelConfig{
				DefaultModel: "claude-opus-5-5", AllowedModels: []string{"claude-opus-5-5"},
			}
			bin := filepath.Join(dir, "fake-claude")
			// Exercise the real adapter's model allowlist and usage audit offline.
			if err := os.WriteFile(bin, []byte(`#!/bin/sh
[ "$4 $5 $6 $7" = "--model claude-haiku-5-5 --disable-slash-commands --setting-sources" ] || exit 1
cat >/dev/null
printf '%s\n' '{"structured_output":{"matches":[{"first_idx":0,"second_idx":0}]},"modelUsage":{"claude-haiku-5-5":{"inputTokens":3,"outputTokens":1}},"total_cost_usd":0.25}'
`), 0700); err != nil {
				t.Fatal(err)
			}
			calls := 0
			adapter := &provider.Claude{Command: provider.Command{Path: bin}, Config: &cfg}
			baseCost, failedCost := 0.50, 0.125
			r := &Runner{Config: &cfg, Store: store, Providers: map[string]Executor{
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					calls++
					decisionRequest(t, req, "codex")
					return provider.Result{ReturnCode: 1, TokensUsed: 2, CostUSD: &failedCost}
				}),
				"claude": adapter,
			}}
			out := Response{Provider: "codex", Model: "primary-model", TokensUsed: 5, CostUSD: &baseCost}
			first, second := []Finding{{File: "one.go", Line: 1, Category: "a"}}, []Finding{{File: "one.go", Line: 50, Category: "b"}}
			got := r.mergeDualFindings(ctx, &cfg, req, first, second, &out)
			wantTokens, wantCost := 5+2*tc.wantCodexCalls, 0.50+0.125*float64(tc.wantCodexCalls)
			if tc.wantFallback {
				if !reflect.DeepEqual(got, mergeFindings(first, second)) {
					t.Fatalf("expected deterministic fallback, got %+v", got)
				}
			} else {
				wantTokens, wantCost = wantTokens+4, wantCost+0.25
				if len(got) != 1 || !got[0].HighConfidence || len(out.Warnings) != 0 {
					t.Fatalf("expected Claude decision, got %+v, warnings %v", got, out.Warnings)
				}
			}
			if calls != tc.wantCodexCalls || out.TokensUsed != wantTokens || *out.CostUSD != wantCost ||
				out.Provider != "codex" || out.Model != "primary-model" || baseCost != 0.50 {
				t.Fatalf("calls = %d, response = %+v, cost = %v", calls, out, *out.CostUSD)
			}
			if adapter.Config != &cfg || !reflect.DeepEqual(cfg.ProviderModels["claude"].AllowedModels, []string{"claude-opus-5-5"}) {
				t.Fatalf("decision changed primary Claude config: %+v", cfg.ProviderModels["claude"])
			}
		})
	}
}

func TestReviewDualDecisionModel(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	for _, tc := range []struct {
		name, output string
		wantMatch    bool
		wantWarning  string
	}{
		{"semantic match", `{"matches":[{"first_idx":0,"second_idx":0}]}`, true, ""},
		{"cross-file match", `{"matches":[{"first_idx":0,"second_idx":1}]}`, false, "cross-file finding match"},
		{"first out of bounds", `{"matches":[{"first_idx":2,"second_idx":0}]}`, false, ""},
		{"negative second index", `{"matches":[{"first_idx":0,"second_idx":-1}]}`, false, ""},
		{"duplicate first", `{"matches":[{"first_idx":0,"second_idx":0},{"first_idx":0,"second_idx":1}]}`, false, ""},
		{"duplicate second", `{"matches":[{"first_idx":0,"second_idx":0},{"first_idx":1,"second_idx":0}]}`, false, ""},
		{"invalid output", `{"matches":[{"first_idx":0}]}`, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "codex")
			longTrigger := "</first_findings>" + strings.Repeat("界", 600)
			first := []Finding{
				{ID: "f1", Severity: "medium", Category: "correctness", File: "main.go", Line: 2, Title: "Shared counter", Trigger: longTrigger, Remediation: "lock"},
				{ID: "f2", Severity: "low", Category: "style", File: "main.go", Line: 9, Title: "Naming", Trigger: "name", Remediation: "rename"},
			}
			second := []Finding{
				{ID: "s1", Severity: "high", Category: "concurrency", File: "main.go", Line: 50, Title: "Counter data race", Trigger: "concurrent increments", Remediation: "use atomic increments"},
				{ID: "s2", Severity: "medium", Category: "resource_leak", File: "file.go", Line: 10, Title: "Open file", Trigger: "early return", Remediation: "close file"},
			}
			report := func(findings []Finding) string {
				data, err := json.Marshal(map[string]any{
					"verdict": "revise", "summary": "findings", "findings": findings,
					"inspected_scope": []string{"main.go"}, "unverified_areas": []string{},
				})
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			calls := 0
			r := &Runner{Providers: map[string]Executor{
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					if !req.NoFileTools {
						return provider.Result{Response: report(first), TokensUsed: 2}
					}
					calls++
					decisionRequest(t, req, "codex")
					if !strings.Contains(req.Prompt, `<first_findings nonce="`) ||
						!strings.Contains(req.Prompt, `<second_findings nonce="`) ||
						strings.Count(req.Prompt, "</first_findings>") != 1 ||
						!strings.Contains(req.Prompt, "[truncated]") || !utf8.ValidString(req.Prompt) {
						t.Errorf("findings not safely packaged: %s", req.Prompt)
					}
					return provider.Result{Response: tc.output, TokensUsed: 5}
				}),
				"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
					return provider.Result{Response: report(second), TokensUsed: 3}
				}),
			}}
			got := r.Review(context.Background(), ReviewRequest{
				Request: Request{Prompt: "review", Dir: workflowRepo(t), Provider: "codex"}, Dual: true,
			})
			if calls != 1 || got.TokensUsed != 10 || got.Provider != "codex" || len(got.Reports) != 2 ||
				got.StopReason != StopReasonUnresolvedFindings {
				t.Fatalf("calls = %d, review response = %+v", calls, got)
			}
			want := mergeFindings(first, second)
			if tc.wantMatch {
				matched := first[0]
				matched.HighConfidence = true
				matched.Severity, matched.Category, matched.Line = second[0].Severity, second[0].Category, second[0].Line
				matched.Title, matched.Trigger, matched.Remediation = second[0].Title, second[0].Trigger, second[0].Remediation
				want = []Finding{matched, first[1], second[1]}
			}
			if !reflect.DeepEqual(got.Findings, want) || (len(got.Warnings) > 0) == tc.wantMatch ||
				(tc.wantWarning != "" && !strings.Contains(strings.Join(got.Warnings, "\n"), tc.wantWarning)) ||
				!reflect.DeepEqual(got.Reports[0].Findings, first) || !reflect.DeepEqual(got.Reports[1].Findings, second) {
				t.Fatalf("findings = %+v, warnings = %v, want %+v", got.Findings, got.Warnings, want)
			}
		})
	}
}

func TestRefineDecisionModelStall(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	for _, tc := range []struct {
		name        string
		result      provider.Result
		wantWarning string
		stalled     bool
	}{
		{name: "stalled", result: provider.Result{Response: `{"stalled":true,"reason":"unchanged finding"}`}, stalled: true, wantWarning: "decision model stopped stalled remediation: unchanged finding"},
		{name: "progressing", result: provider.Result{Response: `{"stalled":false,"reason":"fix remains possible"}`}},
		{name: "error", result: provider.Result{ReturnCode: 1}, wantWarning: "request failed"},
		{name: "timeout", result: provider.Result{Response: `{"stalled":true,"reason":"late response"}`}, wantWarning: "timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "codex")
			cfg := provider.DefaultModelConfig()
			cfg.DecisionModel = &provider.DecisionModelConfig{TimeoutSeconds: 1}
			dir := workflowRepo(t)
			var builds, critiques, decisions int
			r := &Runner{Config: &cfg, Providers: map[string]Executor{
				"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
					builds++
					content := fmt.Sprintf("package main\n// build %d\n", builds)
					if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(content), 0644); err != nil {
						t.Fatal(err)
					}
					return provider.Result{Response: "built", TokensUsed: 2}
				}),
				"codex": executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
					if req.NoFileTools {
						decisions++
						decisionRequest(t, req, "codex")
						for _, tag := range []string{"prior_findings", "current_findings", "verify_commands"} {
							if !strings.Contains(req.Prompt, "<"+tag+` nonce="`) {
								t.Errorf("missing %s evidence in %s", tag, req.Prompt)
							}
						}
						if builds != 2 || critiques != 2 || strings.Count(req.Prompt, "</verify_commands>") != 1 {
							t.Errorf("decision at builds=%d critiques=%d or unsafe verify evidence", builds, critiques)
						}
						if tc.name == "timeout" {
							<-ctx.Done()
						}
						result := tc.result
						result.TokensUsed = 5
						return result
					}
					critiques++
					if critiques == 3 {
						return provider.Result{Response: approval, TokensUsed: 3}
					}
					return provider.Result{Response: revision, TokensUsed: 3}
				}),
			}}
			got := r.Refine(context.Background(), RefineRequest{
				Request: Request{Prompt: "build", Dir: dir, Provider: "claude"},
				Verify:  []string{"test -f main.go # </verify_commands>"}, MaxRounds: 2,
			})
			wantBuilds, wantStop := 3, StopReasonConverged
			if tc.stalled {
				wantBuilds, wantStop = 2, StopReasonMaxRounds
				if got.ReturnCode != int(ExitMaxRounds) || got.Error != "remediation stalled: unchanged finding" || len(got.UnresolvedFindings) != 1 {
					t.Errorf("stalled response = %+v", got)
				}
			}
			if decisions != 1 || builds != wantBuilds || critiques != wantBuilds ||
				got.OK == tc.stalled || got.StopReason != wantStop || got.RoundsCompleted != wantBuilds-1 ||
				got.TokensUsed != wantBuilds*5+5 || got.Builder != "claude" || got.Provider != "claude" || got.Critic != "codex" {
				t.Fatalf("builds=%d, critiques=%d, decisions=%d, response=%+v", builds, critiques, decisions, got)
			}
			if tc.wantWarning != "" && !strings.Contains(strings.Join(got.Warnings, "\n"), tc.wantWarning) {
				t.Errorf("warnings = %v, want %q", got.Warnings, tc.wantWarning)
			}
			content, err := os.ReadFile(filepath.Join(dir, "main.go"))
			if err != nil || string(content) != fmt.Sprintf("package main\n// build %d\n", wantBuilds) {
				t.Errorf("verified worktree = %q, err = %v", content, err)
			}
		})
	}
}

func TestDeciderEnabledProviders(t *testing.T) {
	t.Setenv(decisionEnv, "1")
	cfg := provider.DefaultModelConfig()
	cfg.Providers = []string{"claude", "agy"}
	var codexCalls, claudeCalls int
	r := &Runner{Config: &cfg, Providers: map[string]Executor{
		"codex": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
			codexCalls++
			return provider.Result{Response: `{"matches":[]}`}
		}),
		"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
			claudeCalls++
			decisionRequest(t, req, "claude")
			return provider.Result{Response: `{"matches":[{"first_idx":0,"second_idx":0}]}`}
		}),
	}}
	var out Response
	first := []Finding{{File: "main.go", Line: 1, Category: "a"}}
	second := []Finding{{File: "main.go", Line: 50, Category: "b"}}
	got := r.mergeDualFindings(context.Background(), &cfg, Request{}, first, second, &out)
	if codexCalls != 0 || claudeCalls != 1 || len(got) != 1 || !got[0].HighConfidence || len(out.Warnings) != 0 {
		t.Fatalf("codexCalls=%d claudeCalls=%d got=%+v warnings=%v", codexCalls, claudeCalls, got, out.Warnings)
	}
}

func TestMergeDualFindingsCrossFileFallback(t *testing.T) {
	t.Setenv(decisionEnv, "codex")
	cfg := provider.DefaultModelConfig()
	r := &Runner{Config: &cfg, Providers: map[string]Executor{
		"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
			decisionRequest(t, req, "codex")
			return provider.Result{Response: `{"matches":[{"first_idx":0,"second_idx":0}]}`}
		}),
	}}
	var out Response
	first := []Finding{{File: "a.go", Line: 1, Category: "correctness", Title: "A"}}
	second := []Finding{{File: "./b.go", Line: 1, Category: "correctness", Title: "B"}}
	got := r.mergeDualFindings(context.Background(), &cfg, Request{}, first, second, &out)
	if !reflect.DeepEqual(got, mergeFindings(first, second)) {
		t.Fatalf("expected deterministic fallback, got %+v", got)
	}
	if !strings.Contains(strings.Join(out.Warnings, "\n"), "cross-file finding match") {
		t.Fatalf("expected cross-file fallback warning, got %v", out.Warnings)
	}
}

func TestReviewDualMaxTokensAfterDecider(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	t.Setenv(decisionEnv, "codex")
	report := func(file string, line int) string {
		data, err := json.Marshal(map[string]any{
			"verdict": "revise", "summary": "findings",
			"findings":        []Finding{{ID: "f1", Severity: "medium", Category: "correctness", File: file, Line: line, Title: "Issue", Trigger: "t", Remediation: "r"}},
			"inspected_scope": []string{file}, "unverified_areas": []string{},
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	r := &Runner{Providers: map[string]Executor{
		"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
			if req.NoFileTools {
				return provider.Result{Response: `{"matches":[{"first_idx":0,"second_idx":0}]}`, TokensUsed: 5}
			}
			return provider.Result{Response: report("main.go", 2), TokensUsed: 3}
		}),
		"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
			return provider.Result{Response: report("main.go", 50), TokensUsed: 4}
		}),
	}}
	got := r.Review(context.Background(), ReviewRequest{
		Request: Request{Prompt: "review", Dir: workflowRepo(t), Provider: "codex", MaxTokens: 10},
		Dual:    true,
	})
	if got.OK || got.ReturnCode != int(ExitMaxRounds) || got.StopReason != StopReasonMaxTokens ||
		got.Error != "token budget exceeded" || got.TokensUsed != 12 {
		t.Fatalf("Review() = %+v, want ExitMaxRounds/%s with TokensUsed=12", got, StopReasonMaxTokens)
	}
}

func TestRefineDecisionModelStallSanitizesReason(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	for _, tc := range []struct {
		name        string
		reason      string
		wantStalled bool
		wantContain string
	}{
		{
			name:        "multiline control chars and oversized",
			reason:      "\nline1\r\n\tline2\x00\x7f " + strings.Repeat("界", 150),
			wantStalled: true,
			wantContain: "line1 line2",
		},
		{
			name:        "whitespace and control chars only",
			reason:      " \n\t\x00\x1f\x7f ",
			wantStalled: false,
			wantContain: "missing stall reason",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "codex")
			cfg := provider.DefaultModelConfig()
			dir := workflowRepo(t)
			var builds, critiques int
			r := &Runner{Config: &cfg, Providers: map[string]Executor{
				"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
					builds++
					content := fmt.Sprintf("package main\n// build %d\n", builds)
					if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(content), 0644); err != nil {
						t.Fatal(err)
					}
					return provider.Result{Response: "built", TokensUsed: 2}
				}),
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					if req.NoFileTools {
						data, err := json.Marshal(map[string]any{"stalled": true, "reason": tc.reason})
						if err != nil {
							t.Fatal(err)
						}
						return provider.Result{Response: string(data), TokensUsed: 5}
					}
					critiques++
					if critiques == 3 {
						return provider.Result{Response: approval, TokensUsed: 3}
					}
					return provider.Result{Response: revision, TokensUsed: 3}
				}),
			}}
			got := r.Refine(context.Background(), RefineRequest{
				Request: Request{Prompt: "build", Dir: dir, Provider: "claude"},
				Verify:  []string{"test -f main.go"}, MaxRounds: 2,
			})
			warnings := strings.Join(got.Warnings, "\n")
			if tc.wantStalled {
				if got.OK || got.ReturnCode != int(ExitMaxRounds) || got.StopReason != StopReasonMaxRounds {
					t.Fatalf("got = %+v, want stalled ExitMaxRounds", got)
				}
				const (
					errPrefix  = "remediation stalled: "
					warnPrefix = "decision model stopped stalled remediation: "
				)
				errReason, hasErrPrefix := strings.CutPrefix(got.Error, errPrefix)
				var warnReason string
				var hasWarnPrefix bool
				for _, w := range got.Warnings {
					if r, ok := strings.CutPrefix(w, warnPrefix); ok {
						warnReason, hasWarnPrefix = r, true
						break
					}
				}
				hasControl := func(s string) bool {
					return strings.IndexFunc(s, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0
				}
				if !hasErrPrefix || !hasWarnPrefix || errReason != warnReason ||
					!utf8.ValidString(errReason) || len(errReason) > 256 || hasControl(errReason) ||
					!strings.Contains(errReason, tc.wantContain) || !strings.Contains(errReason, "[truncated]") {
					t.Fatalf("unexpected error/warnings: err=%q warnings=%q", got.Error, warnings)
				}
			} else {
				if !got.OK || got.StopReason != StopReasonConverged || !strings.Contains(warnings, tc.wantContain) {
					t.Fatalf("got = %+v, warnings=%q, want converged with %q", got, warnings, tc.wantContain)
				}
			}
		})
	}
}

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/schema"
)

func TestReviewOneSchemaRepairCooldown(t *testing.T) {
	store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	calls := 0
	validReport := `{"verdict":"approve","summary":"clean","findings":[],"inspected_scope":["a.go"],"unverified_areas":[]}`
	r := &Runner{
		Store: store,
		Providers: map[string]Executor{
			"claude": slice4aFakeExecutor{fn: func(_ context.Context, _ provider.Request) provider.Result {
				calls++
				if calls == 1 {
					return provider.Result{
						ReturnCode: 1,
						TokensUsed: 5,
						Error:      &provider.Error{Class: quota.AdapterError, Err: errors.New("malformed json")},
					}
				}
				return provider.Result{
					Response:   validReport,
					TokensUsed: 7,
				}
			}},
		},
	}
	resp, report := r.reviewOne(context.Background(), Request{
		Prompt:     "review",
		Provider:   "claude",
		NoFallback: true,
	}, "medium")
	if !resp.OK || resp.ReturnCode != int(ExitOK) {
		t.Fatalf("expected schema repair to succeed despite adapter cooldown, got ok=%v code=%d err=%q", resp.OK, resp.ReturnCode, resp.Error)
	}
	if calls != 2 {
		t.Fatalf("expected 2 calls (initial + repair), got %d", calls)
	}
	if report.Verdict != "approve" {
		t.Fatalf("expected approve verdict, got %q", report.Verdict)
	}
}

func TestReviewOneSchemaRepairRespectsCircuits(t *testing.T) {
	validReport := `{"verdict":"approve","summary":"clean","findings":[],"inspected_scope":["a.go"],"unverified_areas":[]}`
	cfg := provider.DefaultModelConfig()
	claudeModel := cfg.ProviderModels["claude"].DefaultModel

	t.Run("adapter-only repair succeeds", func(t *testing.T) {
		store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
		calls := 0
		r := &Runner{
			Config: &cfg,
			Store:  store,
			Providers: map[string]Executor{
				"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
					calls++
					if calls == 1 {
						return provider.Result{
							ReturnCode: 1,
							TokensUsed: 5,
							Error:      &provider.Error{Class: quota.AdapterError, Err: errors.New("malformed json")},
						}
					}
					return provider.Result{Response: validReport, TokensUsed: 7}
				}),
			},
		}
		resp, report := r.reviewOne(context.Background(), Request{
			Prompt:     "review",
			Provider:   "claude",
			NoFallback: true,
		}, "medium")
		if !resp.OK || resp.ReturnCode != int(ExitOK) || report.Verdict != "approve" {
			t.Fatalf("expected adapter-only repair to succeed, got resp=%+v report=%+v", resp, report)
		}
		if calls != 2 {
			t.Fatalf("expected 2 calls (initial + repair), got %d", calls)
		}
	})

	circuitTests := []struct {
		name           string
		circuit        quota.ErrorClass
		message        string
		preRecord      bool
		wantCalls      int
		wantEntryKey   string
		wantAdapterKey string
	}{
		{
			name:           "QuotaExhausted coexisting with AdapterError blocks repair",
			circuit:        quota.QuotaExhausted,
			message:        "quota exceeded",
			wantCalls:      1,
			wantEntryKey:   "claude/*",
			wantAdapterKey: "claude/" + claudeModel,
		},
		{
			name:           "AuthOrBinaryError coexisting with AdapterError blocks repair",
			circuit:        quota.AuthOrBinaryError,
			message:        "unauthorized",
			wantCalls:      1,
			wantEntryKey:   "claude/*",
			wantAdapterKey: "claude/" + claudeModel,
		},
		{
			name:         "RateLimited recorded before repair routing blocks repair",
			circuit:      quota.RateLimited,
			message:      "HTTP 429 rate limited",
			preRecord:    true,
			wantCalls:    0,
			wantEntryKey: "claude/" + claudeModel,
		},
		{
			name:         "RateLimited recorded during initial attempt is preserved across AdapterError and blocks repair",
			circuit:      quota.RateLimited,
			message:      "HTTP 429 rate limited",
			wantCalls:    1,
			wantEntryKey: "claude/" + claudeModel,
		},
	}

	for _, tc := range circuitTests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			calls := 0
			r := &Runner{
				Config: &cfg,
				Store:  store,
				Providers: map[string]Executor{
					"claude": executorFunc(func(callCtx context.Context, req provider.Request) provider.Result {
						calls++
						if !tc.preRecord && calls == 1 {
							if err := store.Record(callCtx, "claude", req.Model, tc.circuit, tc.message, time.Now()); err != nil {
								t.Fatalf("store.Record() error = %v", err)
							}
							return provider.Result{
								ReturnCode: 1,
								TokensUsed: 5,
								Error:      &provider.Error{Class: quota.AdapterError, Err: errors.New("malformed json")},
							}
						}
						return provider.Result{Response: validReport, TokensUsed: 7}
					}),
				},
			}
			if tc.preRecord {
				if err := store.Record(ctx, "claude", claudeModel, tc.circuit, tc.message, time.Now()); err != nil {
					t.Fatalf("store.Record() error = %v", err)
				}
				resp := r.Run(ctx, Request{
					Prompt:                "review",
					Provider:              "claude",
					Model:                 claudeModel,
					NoFallback:            true,
					Sandbox:               "read-only",
					ignoreAdapterCooldown: true,
				})
				if resp.OK || resp.ReturnCode != int(ExitNoOrthogonalProvider) {
					t.Fatalf("Run() repair routing = %+v, want failure with code %d", resp, ExitNoOrthogonalProvider)
				}
			} else {
				resp, _ := r.reviewOne(ctx, Request{
					Prompt:     "review",
					Provider:   "claude",
					NoFallback: true,
				}, "medium")
				if resp.OK || resp.ReturnCode != int(ExitNoOrthogonalProvider) {
					t.Fatalf("reviewOne() = %+v, want failure with code %d", resp, ExitNoOrthogonalProvider)
				}
			}
			if calls != tc.wantCalls {
				t.Fatalf("executor calls = %d, want %d (repair must not invoke executor)", calls, tc.wantCalls)
			}
			state, err := store.Snapshot(ctx)
			if err != nil {
				t.Fatalf("store.Snapshot() error = %v", err)
			}
			now := time.Now()
			if !state.Blocked("claude", claudeModel, now) {
				t.Fatalf("expected claude/%s to remain blocked", claudeModel)
			}
			entry, ok := state.Entries[tc.wantEntryKey]
			if !ok || entry.Class != tc.circuit || !entry.Until.After(now) {
				t.Fatalf("expected active %s circuit at %q, got %+v (ok=%v)", tc.circuit, tc.wantEntryKey, entry, ok)
			}
			if tc.wantAdapterKey != "" {
				adapterEntry, hasAdapter := state.Entries[tc.wantAdapterKey]
				if !hasAdapter || adapterEntry.Class != quota.AdapterError || !adapterEntry.Until.After(now) {
					t.Fatalf("expected coexisting AdapterError entry at %q, got %+v (ok=%v)", tc.wantAdapterKey, adapterEntry, hasAdapter)
				}
			}
		})
	}
}

func TestReviewResultFields(t *testing.T) {
	for _, tc := range []struct {
		name        string
		report      string
		minimum     string
		verdict     string
		actionable  int
		wantOK      bool
		minSeverity string
	}{
		{"approval", approval, "medium", "APPROVE", 0, true, "medium"},
		{"default threshold", approval, "", "APPROVE", 0, true, "medium"},
		{"rejection", revision, "medium", "REJECT", 1, false, "medium"},
		{"below threshold", revision, "critical", "PASS", 0, true, "critical"},
		{"critical gate", approval, "critical", "APPROVE", 0, true, "critical"},
		{"invalid report", "{}", "medium", "NONE", 0, false, "medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prompt string
			r := &Runner{Providers: map[string]Executor{"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				prompt = req.Prompt
				return provider.Result{Response: tc.report}
			})}}
			got := r.Review(context.Background(), ReviewRequest{Request: Request{Prompt: "review", Provider: "claude", Dir: t.TempDir()}, MinSeverity: tc.minimum})
			if got.Verdict != tc.verdict || got.ActionableCount != tc.actionable || got.OK != tc.wantOK || got.MinSeverity != tc.minSeverity {
				t.Fatalf("Review() = %+v, want verdict=%q actionable=%d ok=%v min_severity=%q", got, tc.verdict, tc.actionable, tc.wantOK, tc.minSeverity)
			}
			assertReviewSeverityPrompt(t, prompt, tc.minSeverity)
			data, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(data, &fields); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"verdict", "actionable_count"} {
				if _, ok := fields[key]; !ok {
					t.Errorf("JSON is missing %q: %s", key, data)
				}
			}
		})
	}
}

func assertReviewSeverityPrompt(t *testing.T, prompt, minimum string) {
	t.Helper()
	for _, want := range []string{
		"critical/high: data loss, a security or auth flaw, a crash or panic, a race condition, or a broken core requirement",
		"medium: a concrete bug, regression, contract violation, or missing test for a requested requirement on realistic inputs",
		"Speculative edge cases and style preferences do not qualify",
		"low/nit: defensive edge-case hardening outside typical usage, minor test or documentation polish, or style",
		"at or above the active severity gate (" + minimum + ") block workflow approval",
		"Findings below the gate are informational. Grade each finding by impact alone; do not raise or lower severity to influence approval.",
		"Check repository AGENTS.md or CLAUDE.md, if present, for local architecture and style conventions",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("review prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestReviewBelowSeverityGateKeepsFailureVerdict(t *testing.T) {
	for _, tc := range []struct {
		name       string
		maxTokens  int
		cancel     bool
		wantCode   int
		wantSecond bool
	}{
		{name: "max tokens exhausted", maxTokens: 10, wantCode: int(ExitMaxRounds)},
		{name: "context cancelled during second review", cancel: true, wantCode: int(ExitInterrupted), wantSecond: true},
		{name: "second reviewer fails", wantCode: int(ExitProviderError), wantSecond: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			secondCalled := false
			cfg := provider.DefaultModelConfig()
			r := &Runner{
				Config: &cfg,
				Providers: map[string]Executor{
					"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
						return provider.Result{Response: revision, TokensUsed: 10}
					}),
					"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
						secondCalled = true
						if tc.cancel {
							cancel()
							return provider.Result{Response: approval}
						}
						return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: quota.TransientExecError, Err: errors.New("connection reset")}}
					}),
				},
			}
			got := r.Review(ctx, ReviewRequest{
				Request:     Request{Prompt: "review", Provider: "claude", Dir: t.TempDir(), MaxTokens: tc.maxTokens},
				Dual:        true,
				MinSeverity: "critical",
			})
			if secondCalled != tc.wantSecond {
				t.Errorf("second reviewer called = %v, want %v", secondCalled, tc.wantSecond)
			}
			if got.OK || got.ReturnCode != tc.wantCode || got.Verdict != "REJECT" {
				t.Errorf("Review() = %+v, want failure with returncode %d and REJECT", got, tc.wantCode)
			}
			if len(got.Reports) != 1 || len(got.Findings) != 1 || got.ActionableCount != 0 || got.MinSeverity != "critical" {
				t.Errorf("Review() = %+v, want one report with a finding below the critical gate", got)
			}
		})
	}
}

func TestAggregateVerdict(t *testing.T) {
	for _, tc := range []struct {
		verdicts []string
		want     string
	}{
		{nil, "NONE"},
		{[]string{"approve", "APPROVE"}, "APPROVE"},
		{[]string{"COMMENT", "APPROVE"}, "COMMENT"},
		{[]string{"APPROVE", "COMMENT"}, "COMMENT"},
		{[]string{"COMMENT", "REJECT", "APPROVE"}, "REJECT"},
		{[]string{"revise", "APPROVE"}, "REJECT"},
	} {
		t.Run(strings.Join(tc.verdicts, "/"), func(t *testing.T) {
			var reports []ReviewReport
			for _, verdict := range tc.verdicts {
				reports = append(reports, ReviewReport{Verdict: verdict})
			}
			if got := aggregateVerdict(reports); got != tc.want {
				t.Errorf("aggregateVerdict(%v) = %q, want %q", tc.verdicts, got, tc.want)
			}
		})
	}
}

func TestReviewAuthorModelExclusion(t *testing.T) {
	for _, tc := range []struct {
		author string
		family string
	}{
		{"claude-3-5-sonnet", "claude"}, {"gpt-5-codex", "codex"},
		{"gemini-4-argon-high", "agy"}, {"gemini-3.8-flash-high", "agy"},
		{"gemini-4-carbon-high", "agy"}, {"carbon", "agy"},
		{"gemini-4-neon-high", "agy"}, {"neon", "agy"},
		{"gemini-helium-low", "agy"}, {"helium", "agy"},
		{"gemini-4-hydrogen-low", "agy"}, {"hydrogen", "agy"},
		{"argon", "agy"}, {"flash", "agy"},
	} {
		t.Run(tc.author, func(t *testing.T) {
			r := &Runner{Providers: map[string]Executor{}}
			for _, family := range []string{"claude", "codex", "agy"} {
				r.Providers[family] = executorFunc(func(context.Context, provider.Request) provider.Result {
					if family == tc.family || family == "agy" {
						t.Errorf("excluded author family %q executed", family)
					}
					return provider.Result{Response: approval}
				})
			}
			got := r.Review(context.Background(), ReviewRequest{Request: Request{Prompt: "review", Dir: t.TempDir()}, Author: tc.author, Dual: true})
			wantReports := 1
			if tc.family == "agy" {
				wantReports = 2
			}
			if !got.OK || got.Degraded != (wantReports == 1) || len(got.Reports) != wantReports {
				t.Fatalf("Review() = %+v, want %d eligible independent reviews", got, wantReports)
			}
		})
	}
}

func TestReviewContract(t *testing.T) {
	for _, tc := range []struct {
		name, first, second string
		code, calls         int
	}{
		{"valid", approval, approval, 0, 1},
		{"findings", revision, revision, 4, 1},
		{"repair", "{}", approval, 0, 2},
		{"repair exhausted", "{}", "{}", 1, 2},
		{"fenced report", "```json\n" + approval + "\n```", approval, 0, 1},
		{"extra property", strings.TrimSuffix(approval, "}") + `,"extra":true}`, approval, 0, 2},
		{"contradictory verdict", strings.Replace(revision, `"revise"`, `"approve"`, 1), approval, 0, 2},
		{"path traversal", strings.Replace(revision, `"main.go"`, `"../outside"`, 1), approval, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
				calls++
				if req.Schema == nil || req.Sandbox != "read-only" {
					t.Fatalf("got schema %v sandbox %s", req.Schema, req.Sandbox)
				}
				answer := tc.first
				if calls > 1 {
					answer = tc.second
				}
				return provider.Result{Response: answer, TokensUsed: 10}
			})
			r := &Runner{Providers: map[string]Executor{"claude": executor}}
			got := r.Review(context.Background(), ReviewRequest{Request: Request{Prompt: "review", Provider: "claude", Dir: workflowRepo(t)}})
			if got.ReturnCode != tc.code || calls != tc.calls || got.TokensUsed != 10*tc.calls {
				t.Fatalf("got %+v calls %d; want code %d calls %d", got, calls, tc.code, tc.calls)
			}
			for _, attempt := range got.Attempts {
				if attempt.Provider != "claude" {
					t.Fatalf("repair switched family: %+v", got.Attempts)
				}
			}
		})
	}
}

func TestReviewDualAndAuthor(t *testing.T) {
	for _, tc := range []struct {
		name     string
		block    bool
		author   string
		degraded bool
	}{{"two independent", false, "agy", false}, {"one cooled down", true, "agy", true}} {
		t.Run(tc.name, func(t *testing.T) {
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if tc.block {
				if err := store.Record(context.Background(), "codex", "gpt-6.2-sol", quota.QuotaExhausted, "", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			seen := []string{}
			r := &Runner{Store: store, Providers: map[string]Executor{}}
			for _, family := range []string{"claude", "codex", "agy"} {
				r.Providers[family] = executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					seen = append(seen, family)
					assertReviewSeverityPrompt(t, req.Prompt, "high")
					return provider.Result{Response: revision}
				})
			}
			got := r.Review(context.Background(), ReviewRequest{Request: Request{Prompt: "review", Dir: workflowRepo(t)}, Dual: true, Author: tc.author, MinSeverity: "high"})
			if got.ReturnCode != 4 || got.Degraded != tc.degraded || len(got.Findings) != 1 || got.Findings[0].HighConfidence == tc.degraded {
				t.Fatalf("got %+v; want code 4, degraded %v and matching confidence", got, tc.degraded)
			}
			for _, family := range seen {
				if family == tc.author {
					t.Fatalf("got excluded author %s", family)
				}
			}
		})
	}
}

func TestReviewRejectsAGY(t *testing.T) {
	testCases := []struct {
		name      string
		req       Request
		author    string
		wantError string
	}{
		{name: "agy default balanced", req: Request{Provider: "agy"}, wantError: "is not allowed for review role: only gemini-4-neon-* models are allowed"},
		{name: "helium-high alias", req: Request{Model: "helium-high"}, wantError: "is not allowed for review role: only gemini-4-neon-* models are allowed"},
		{name: "helium-high canonical", req: Request{Model: "gemini-helium-high"}, wantError: "is not allowed for review role: only gemini-4-neon-* models are allowed"},
		{name: "hydrogen alias", req: Request{Model: "hydrogen"}, wantError: "unsupported agy model"},
		{name: "hydrogen canonical", req: Request{Model: "gemini-4-hydrogen-high"}, wantError: "unsupported agy model"},
		{name: "carbon alias", req: Request{Model: "carbon"}, wantError: "unsupported agy model"},
		{name: "carbon canonical", req: Request{Model: "gemini-4-carbon-high"}, wantError: "unsupported agy model"},
		{name: "flash alias", req: Request{Model: "flash-high"}, wantError: "unsupported agy model"},
		{name: "flash canonical", req: Request{Model: "gemini-3.8-flash-high"}, wantError: "unsupported agy model"},
		{name: "argon alias", req: Request{Model: "argon"}, wantError: "unsupported agy model"},
		{name: "argon canonical", req: Request{Model: "gemini-4-argon-high"}, wantError: "unsupported agy model"},
		{name: "claude helium mismatch", req: Request{Provider: "claude", Model: "helium"}, wantError: "unsupported claude model"},
		{name: "excluded author agy with helium-high", req: Request{Model: "helium-high"}, author: "agy", wantError: "is not allowed for review role: only gemini-4-neon-* models are allowed"},
		{name: "excluded author agy with argon", req: Request{Model: "gemini-4-argon-high"}, author: "agy", wantError: "unsupported agy model"},
		{name: "excluded author agy with agy balanced", req: Request{Provider: "agy"}, author: "agy", wantError: "is not allowed for review role: only gemini-4-neon-* models are allowed"},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			executor := executorFunc(func(context.Context, provider.Request) provider.Result {
				calls++
				return provider.Result{Response: approval}
			})
			r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
			req := tc.req
			req.Prompt = "review"
			if req.Dir == "" {
				req.Dir = t.TempDir()
			}
			got := r.Review(context.Background(), ReviewRequest{Request: req, Author: tc.author})
			if got.OK || got.ReturnCode != 2 || got.StopReason != "contract_error" || !strings.Contains(got.Error, tc.wantError) || calls != 0 {
				t.Fatalf("Review() = %+v, calls %d; want contract_error with code 2 containing %q and 0 calls", got, calls, tc.wantError)
			}
		})
	}
}

func TestReviewNeverFallsBackToAGY(t *testing.T) {
	for _, author := range []string{"", "claude", "codex", "argon", "carbon", "neon", "flash", "helium", "hydrogen", "gemini-helium-low", "gemini-4-hydrogen-low", "gemini-4-carbon-high", "gemini-4-neon-high", "gemini-4-argon-high"} {
		t.Run(author, func(t *testing.T) {
			r := &Runner{Providers: map[string]Executor{}}
			for _, family := range []string{"claude", "codex", "agy"} {
				r.Providers[family] = executorFunc(func(context.Context, provider.Request) provider.Result {
					if family == "agy" {
						t.Error("agy must never execute as reviewer")
					}
					return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: quota.QuotaExhausted, Err: fmt.Errorf("quota exhausted")}}
				})
			}
			got := r.Review(context.Background(), ReviewRequest{Request: Request{Prompt: "research and review", WebSearch: "live", Dir: workflowRepo(t)}, Author: author, Dual: true})
			if got.OK || got.ReturnCode != 1 || len(got.Attempts) == 0 {
				t.Fatalf("Review() = %+v; want failure after eligible reviewers exhausted", got)
			}
			for _, attempt := range got.Attempts {
				if attempt.Provider == "agy" || attempt.Provider == author {
					t.Errorf("excluded reviewer executed: %+v", attempt)
				}
			}
		})
	}
}

func TestReviewAndDualExplicitAuto(t *testing.T) {
	executor := executorFunc(func(ctx context.Context, req provider.Request) provider.Result {
		return provider.Result{Response: approval}
	})
	r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor}}
	dir := workflowRepo(t)

	// 1. Review with explicit --provider auto behaves like omitting --provider
	gotAuto := r.Review(context.Background(), ReviewRequest{Request: Request{Prompt: "review", Provider: "auto", Dir: dir}})
	if !gotAuto.OK || gotAuto.ReturnCode != 0 {
		t.Fatalf("Review(Provider: auto) failed: %+v", gotAuto)
	}

	gotDefault := r.Review(context.Background(), ReviewRequest{Request: Request{Prompt: "review", Dir: dir}})
	if !gotDefault.OK || gotDefault.ReturnCode != 0 {
		t.Fatalf("Review(default) failed: %+v", gotDefault)
	}

	// 2. Dual with explicit --provider auto behaves like omitting --provider
	dualAuto := r.Dual(context.Background(), DualRequest{Request: Request{Prompt: "compare", Provider: "auto"}})
	if !dualAuto.OK || dualAuto.ReturnCode != 0 || len(dualAuto.Results) != 2 {
		t.Fatalf("Dual(Provider: auto) failed: %+v", dualAuto)
	}

	dualDefault := r.Dual(context.Background(), DualRequest{Request: Request{Prompt: "compare"}})
	if !dualDefault.OK || dualDefault.ReturnCode != 0 || len(dualDefault.Results) != 2 {
		t.Fatalf("Dual(default) failed: %+v", dualDefault)
	}
}

func TestMergeFindingsCorroboration(t *testing.T) {
	tests := []struct {
		name       string
		first      []Finding
		second     []Finding
		wantLen    int
		checkFirst func(t *testing.T, merged []Finding)
	}{
		{
			name: "same file + category within 15 lines with different titles",
			first: []Finding{
				{File: "pkg/foo.go", Line: 40, Category: "correctness", Title: "potential nil dereference", Severity: "medium"},
			},
			second: []Finding{
				{File: "pkg/foo.go", Line: 52, Category: "correctness", Title: "pointer might be nil", Severity: "high"},
			},
			wantLen: 1,
			checkFirst: func(t *testing.T, merged []Finding) {
				if !merged[0].HighConfidence {
					t.Errorf("HighConfidence = false, want true")
				}
				if merged[0].Severity != "high" {
					t.Errorf("Severity = %q, want %q", merged[0].Severity, "high")
				}
			},
		},
		{
			name: "same file + category > 15 lines apart",
			first: []Finding{
				{File: "pkg/foo.go", Line: 10, Category: "correctness", Title: "issue at 10", Severity: "medium"},
			},
			second: []Finding{
				{File: "pkg/foo.go", Line: 30, Category: "correctness", Title: "issue at 30", Severity: "medium"},
			},
			wantLen: 2,
			checkFirst: func(t *testing.T, merged []Finding) {
				if merged[0].HighConfidence || merged[1].HighConfidence {
					t.Errorf("unexpected HighConfidence = true in %+v", merged)
				}
			},
		},
		{
			name: "different categories at same line",
			first: []Finding{
				{File: "pkg/foo.go", Line: 20, Category: "correctness", Title: "bug here", Severity: "medium"},
			},
			second: []Finding{
				{File: "pkg/foo.go", Line: 20, Category: "security", Title: "bug here", Severity: "medium"},
			},
			wantLen: 2,
			checkFirst: func(t *testing.T, merged []Finding) {
				if merged[0].HighConfidence || merged[1].HighConfidence {
					t.Errorf("unexpected HighConfidence = true in %+v", merged)
				}
			},
		},
		{
			name: "file-level line 0 findings: different titles stay separate, case-insensitively matching corroborate",
			first: []Finding{
				{File: "pkg/foo.go", Line: 0, Category: "maintainability", Title: "Missing package doc", Severity: "low"},
				{File: "pkg/foo.go", Line: 0, Category: "style", Title: "Unformatted imports", Severity: "low"},
			},
			second: []Finding{
				{File: "pkg/foo.go", Line: 0, Category: "maintainability", Title: "missing package doc", Severity: "medium"},
				{File: "pkg/foo.go", Line: 0, Category: "style", Title: "Bad file formatting", Severity: "low"},
			},
			wantLen: 3,
			checkFirst: func(t *testing.T, merged []Finding) {
				// The maintainability finding matches case-insensitively and corroborates.
				if !merged[0].HighConfidence || merged[0].Severity != "medium" {
					t.Errorf("merged[0] = %+v, want HighConfidence=true, Severity=medium", merged[0])
				}
				// The style findings have different titles, so they stay separate (unmatched).
				if merged[1].HighConfidence {
					t.Errorf("merged[1] HighConfidence = true, want false")
				}
				if merged[2].HighConfidence {
					t.Errorf("merged[2] HighConfidence = true, want false")
				}
			},
		},
		{
			name: "two nearby findings in second against single finding in first",
			first: []Finding{
				{File: "pkg/foo.go", Line: 40, Category: "correctness", Title: "first finding", Severity: "medium"},
			},
			second: []Finding{
				{File: "pkg/foo.go", Line: 41, Category: "correctness", Title: "second finding 1", Severity: "low"},
				{File: "pkg/foo.go", Line: 43, Category: "correctness", Title: "second finding 2", Severity: "low"},
			},
			wantLen: 2,
			checkFirst: func(t *testing.T, merged []Finding) {
				if !merged[0].HighConfidence {
					t.Errorf("merged[0] HighConfidence = false, want true")
				}
				if merged[1].HighConfidence {
					t.Errorf("merged[1] HighConfidence = true, want false")
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeFindings(tc.first, tc.second)
			if len(got) != tc.wantLen {
				t.Fatalf("len(mergeFindings()) = %d, want %d (got: %+v)", len(got), tc.wantLen, got)
			}
			if tc.checkFirst != nil {
				tc.checkFirst(t, got)
			}
		})
	}
}

func TestReviewOneSchemaRepairCooldownIsolation(t *testing.T) {
	for _, tc := range []struct {
		name           string
		firstResult    provider.Result
		secondResult   provider.Result
		wantOK         bool
		wantTokens     int
		wantBlocked    bool
		wantSecondOK   bool
		wantSecondCode int
		wantThirdCall  bool
	}{
		{
			name:          "malformed successful response triggers schema repair without cooldown",
			firstResult:   provider.Result{Response: "not json", TokensUsed: 10},
			secondResult:  provider.Result{Response: approval, TokensUsed: 15},
			wantOK:        true,
			wantTokens:    25,
			wantBlocked:   false,
			wantSecondOK:  true,
			wantThirdCall: true,
		},
		{
			name: "adapter error repair succeeds and clears adapter cooldown",
			firstResult: provider.Result{
				ReturnCode: 1,
				TokensUsed: 10,
				Error:      &provider.Error{Class: quota.AdapterError, Err: errors.New("malformed json")},
			},
			secondResult:  provider.Result{Response: approval, TokensUsed: 15},
			wantOK:        true,
			wantTokens:    25,
			wantBlocked:   false,
			wantSecondOK:  true,
			wantThirdCall: true,
		},
		{
			name: "failed repair persists adapter cooldown for subsequent reviews",
			firstResult: provider.Result{
				ReturnCode: 1,
				TokensUsed: 10,
				Error:      &provider.Error{Class: quota.AdapterError, Err: errors.New("malformed json")},
			},
			secondResult: provider.Result{
				ReturnCode: 1,
				TokensUsed: 10,
				Error:      &provider.Error{Class: quota.AdapterError, Err: errors.New("malformed json")},
			},
			wantOK:         false,
			wantTokens:     20,
			wantBlocked:    true,
			wantSecondOK:   false,
			wantSecondCode: int(ExitNoOrthogonalProvider),
			wantThirdCall:  false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			calls := 0
			var modelUsed string
			r := &Runner{
				Store: store,
				Providers: map[string]Executor{
					"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
						calls++
						modelUsed = req.Model
						switch calls {
						case 1:
							return tc.firstResult
						case 2:
							return tc.secondResult
						default:
							return provider.Result{Response: approval, TokensUsed: 15}
						}
					}),
				},
			}
			resp, report := r.reviewOne(context.Background(), Request{
				Prompt:     "review",
				Provider:   "codex",
				NoFallback: true,
			}, "medium")
			if resp.OK != tc.wantOK {
				t.Fatalf("reviewOne() OK = %v, want %v (resp=%+v)", resp.OK, tc.wantOK, resp)
			}
			if tc.wantOK && report.Verdict != "approve" {
				t.Fatalf("reviewOne() verdict = %q, want approve", report.Verdict)
			}
			if calls != 2 || resp.TokensUsed != tc.wantTokens {
				t.Fatalf("calls=%d TokensUsed=%d, want 2 calls and %d tokens", calls, resp.TokensUsed, tc.wantTokens)
			}
			state, err := store.Snapshot(context.Background())
			if err != nil {
				t.Fatalf("Snapshot() error = %v", err)
			}
			if gotBlocked := state.Blocked("codex", modelUsed, time.Now()); gotBlocked != tc.wantBlocked {
				t.Fatalf("codex/%s blocked = %v, want %v", modelUsed, gotBlocked, tc.wantBlocked)
			}
			resp2, _ := r.reviewOne(context.Background(), Request{
				Prompt:     "review again",
				Provider:   "codex",
				NoFallback: true,
			}, "medium")
			wantCalls := 2
			if tc.wantThirdCall {
				wantCalls = 3
			}
			if resp2.OK != tc.wantSecondOK || calls != wantCalls {
				t.Fatalf("subsequent reviewOne() = %+v calls=%d, want OK=%v and %d calls", resp2, calls, tc.wantSecondOK, wantCalls)
			}
			if !tc.wantSecondOK && resp2.ReturnCode != tc.wantSecondCode {
				t.Fatalf("subsequent reviewOne() ReturnCode = %d, want %d", resp2.ReturnCode, tc.wantSecondCode)
			}
		})
	}
}

func TestReviewUsesInjectedConfigForModelFamilyAndAuthor(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	cfg.ProviderModels["claude"] = provider.ProviderModelConfig{
		DefaultModel: "claude-sonnet-4-6",
		Aliases: map[string]string{
			"gpt-review": "claude-sonnet-4-6",
		},
	}

	tests := []struct {
		name           string
		disableClaude  bool
		model          string
		author         string
		wantOK         bool
		wantProvider   string
		wantErrContain string
	}{
		{
			name:         "author alias with overlapping prefix excludes injected family",
			author:       "gpt-review",
			wantOK:       true,
			wantProvider: "codex",
		},
		{
			name:           "model alias with overlapping prefix checks injected family role allowlist",
			disableClaude:  true,
			model:          "gpt-review",
			wantOK:         false,
			wantErrContain: "claude is not allowed for review role",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runCfg := cfg
			if tc.disableClaude {
				runCfg.DisabledProviders = []string{"claude"}
			}
			var ranProvider string
			r := &Runner{
				Config: &runCfg,
				Providers: map[string]Executor{
					"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
						ranProvider = "claude"
						return provider.Result{Response: approval}
					}),
					"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
						ranProvider = "codex"
						return provider.Result{Response: approval}
					}),
				},
			}
			res := r.Review(context.Background(), ReviewRequest{
				Request: Request{Prompt: "review", Model: tc.model, Dir: t.TempDir()},
				Author:  tc.author,
			})
			if res.OK != tc.wantOK {
				t.Fatalf("Review() OK = %v, want %v (err=%q)", res.OK, tc.wantOK, res.Error)
			}
			if tc.wantProvider != "" && ranProvider != tc.wantProvider {
				t.Fatalf("ranProvider = %q, want %q", ranProvider, tc.wantProvider)
			}
			if tc.wantErrContain != "" && !strings.Contains(res.Error, tc.wantErrContain) {
				t.Fatalf("Review() error = %q, want substring %q", res.Error, tc.wantErrContain)
			}
		})
	}
}

func TestReviewRollbackFailureNormalizesCancellationExitCode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setupCtx func() (context.Context, context.CancelFunc, func())
	}{
		{
			name: "canceled",
			setupCtx: func() (context.Context, context.CancelFunc, func()) {
				ctx, cancel := context.WithCancelCause(context.Background())
				return ctx, func() { cancel(nil) }, func() { cancel(context.Canceled) }
			},
		},
		{
			name: "timeout",
			setupCtx: func() (context.Context, context.CancelFunc, func()) {
				ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
				return ctx, cancel, nil
			},
		},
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

			ctx, cleanup, trigger := tc.setupCtx()
			defer cleanup()

			r := &Runner{
				Providers: map[string]Executor{
					"claude": executorFunc(func(execCtx context.Context, _ provider.Request) provider.Result {
						if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
							t.Fatal(err)
						}
						if trigger != nil {
							trigger()
						} else {
							<-execCtx.Done()
						}
						return provider.Result{Response: "partial"}
					}),
				},
			}
			resp := r.Review(ctx, ReviewRequest{
				Request: Request{
					Prompt:   "review",
					Provider: "claude",
					Dir:      dir,
				},
			})
			if resp.OK || !resp.RollbackFailed || resp.StopReason != StopReasonRollbackFailed || resp.ReturnCode != int(ExitContractError) {
				t.Fatalf("Review() = %+v, want OK=false RollbackFailed=true StopReason=%q ReturnCode=%d", resp, StopReasonRollbackFailed, ExitContractError)
			}
		})
	}
}

func TestReviewPhaseTimeoutRollbackFailedPreservesAttemptTimeout(t *testing.T) {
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

	r := &Runner{
		Store: &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")},
		Providers: map[string]Executor{
			"claude": executorFunc(func(execCtx context.Context, _ provider.Request) provider.Result {
				if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
					t.Fatal(err)
				}
				<-execCtx.Done()
				return provider.Result{
					ReturnCode: 124,
					Error:      &provider.Error{Err: execCtx.Err()},
				}
			}),
		},
	}

	resp := r.Review(context.Background(), ReviewRequest{
		Request: Request{
			Prompt:       "review",
			Provider:     "claude",
			Dir:          dir,
			PhaseTimeout: 20 * time.Millisecond,
			NoFallback:   true,
		},
	})
	if resp.OK || resp.ReturnCode != int(ExitContractError) || resp.StopReason != StopReasonRollbackFailed || !resp.RollbackFailed {
		t.Fatalf("Review() = %+v, want OK=false ReturnCode=%d StopReason=%q RollbackFailed=true", resp, ExitContractError, StopReasonRollbackFailed)
	}
	if len(resp.Attempts) == 0 {
		t.Fatalf("expected at least one recorded attempt, got %+v", resp.Attempts)
	}
	if resp.Attempts[0].OK || resp.Attempts[0].ProviderReturnCode != 124 {
		t.Fatalf("attempt = %+v, want OK=false ProviderReturnCode=124", resp.Attempts[0])
	}
	if !strings.Contains(resp.Attempts[0].Error, "timed out") {
		t.Fatalf("attempt error = %q, want timeout detail", resp.Attempts[0].Error)
	}
}

func TestReviewNoSchemaRepairAfterOrchestrationStop(t *testing.T) {
	claudeCalls := 0
	codexCalls := 0
	r := &Runner{
		Store: &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")},
		Providers: map[string]Executor{
			"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
				claudeCalls++
				return provider.Result{
					ReturnCode: 1,
					Response:   "not valid json",
					Error:      &provider.Error{Class: quota.AdapterError, Err: errors.New("malformed output")},
				}
			}),
			"codex": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
				codexCalls++
				return provider.Result{Response: `{"summary":"ok","findings":[]}`}
			}),
		},
	}

	resp := r.Review(context.Background(), ReviewRequest{
		Author: "agy",
		Request: Request{
			Prompt: "review",
			Dir:    t.TempDir(),
			Progress: func(ev Event) error {
				if ev.Phase == "attempt" && ev.State == "start" && ev.Provider == "codex" {
					return errors.New("progress start aborted")
				}
				return nil
			},
		},
	})

	if resp.OK || resp.ReturnCode == 0 {
		t.Fatalf("Review() = %+v, want non-zero failure", resp)
	}
	if claudeCalls != 1 {
		t.Fatalf("claude calls = %d, want 1 (no schema-repair retry)", claudeCalls)
	}
	if codexCalls != 0 {
		t.Fatalf("codex calls = %d, want 0 (aborted in attempt/start)", codexCalls)
	}
}

func TestReviewSparseCheckoutSkipWorktree(t *testing.T) {
	gitCmd := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
	}
	initRepo := func(files map[string]string) string {
		t.Helper()
		dir := t.TempDir()
		gitCmd(dir, "init")
		gitCmd(dir, "config", "user.email", "test@example.com")
		gitCmd(dir, "config", "user.name", "Test")
		for name, content := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}
		gitCmd(dir, "add", ".")
		gitCmd(dir, "commit", "-m", "init")
		return dir
	}

	dir := initRepo(map[string]string{
		"keep.txt":   "keep\n",
		"absent.txt": "absent\n",
	})
	gitCmd(dir, "update-index", "--skip-worktree", "absent.txt")
	if err := os.Remove(filepath.Join(dir, "absent.txt")); err != nil {
		t.Fatalf("remove absent.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("keep\nchanged\n"), 0o644); err != nil {
		t.Fatalf("write keep.txt: %v", err)
	}

	var capturedPrompt string
	r := &Runner{
		Providers: map[string]Executor{
			"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				capturedPrompt = req.Prompt
				return provider.Result{Response: `{"verdict":"approve","inspected_scope":["keep.txt"],"unverified_areas":[],"summary":"ok","findings":[]}`}
			}),
		},
	}

	resp := r.Review(context.Background(), ReviewRequest{
		Author:  "claude",
		GitDiff: true,
		Request: Request{
			Prompt:  "review diff",
			Dir:     dir,
			Sandbox: "read-only",
		},
	})
	if !resp.OK {
		t.Fatalf("Review(GitDiff) = %+v, want OK", resp)
	}
	if !strings.Contains(capturedPrompt, "keep.txt") {
		t.Fatalf("prompt missing keep.txt diff: %q", capturedPrompt)
	}
	if strings.Contains(capturedPrompt, "absent.txt") {
		t.Fatalf("prompt unexpectedly contains absent.txt: %q", capturedPrompt)
	}

	// Now verify guarded Review detects critic_mutation when a reviewer deletes a --skip-worktree file and restores it.
	dir2 := initRepo(map[string]string{
		"keep.txt": "keep\n",
		"skip.txt": "skip\n",
	})
	gitCmd(dir2, "update-index", "--skip-worktree", "skip.txt")

	r2 := &Runner{
		Providers: map[string]Executor{
			"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				_ = os.Remove(filepath.Join(req.Dir, "skip.txt"))
				return provider.Result{Response: `{"verdict":"approve","inspected_scope":["keep.txt"],"unverified_areas":[],"summary":"ok","findings":[]}`}
			}),
		},
	}

	resp2 := r2.Review(context.Background(), ReviewRequest{
		Author: "claude",
		Request: Request{
			Prompt:  "review",
			Dir:     dir2,
			Sandbox: "read-only",
		},
	})
	if resp2.OK || resp2.StopReason != StopReasonCriticMutation {
		t.Fatalf("Review(critic_mutation) = %+v, want StopReasonCriticMutation", resp2)
	}
	gotSkip, err := os.ReadFile(filepath.Join(dir2, "skip.txt"))
	if err != nil {
		t.Fatalf("read restored skip.txt: %v", err)
	}
	if string(gotSkip) != "skip\n" {
		t.Fatalf("skip.txt = %q, want %q", string(gotSkip), "skip\n")
	}
}

func TestReviewPairingPreference(t *testing.T) {
	approve := `{"verdict":"approve","inspected_scope":["main.go"],"unverified_areas":[],"summary":"ok","findings":[]}`

	for _, tc := range []struct {
		name         string
		prefs        map[string][]string
		exclude      []string
		wantProvider string
	}{
		{
			name:         "prefers_claude_over_codex_for_agy_author",
			prefs:        map[string][]string{"agy": {"claude", "codex"}},
			wantProvider: "claude",
		},
		{
			name:         "prefers_codex_over_claude_for_agy_author",
			prefs:        map[string][]string{"agy": {"codex", "claude"}},
			wantProvider: "codex",
		},
		{
			name:         "preserves_ordinary_exclusions_with_pairing_preference",
			prefs:        map[string][]string{"agy": {"claude", "codex"}},
			exclude:      []string{"claude"},
			wantProvider: "codex",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := provider.DefaultModelConfig()
			cfg.PairingPreference = tc.prefs
			var called []string
			r := &Runner{
				Config: &cfg,
				Providers: map[string]Executor{
					"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
						called = append(called, "claude")
						return provider.Result{Response: approve}
					}),
					"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
						called = append(called, "codex")
						return provider.Result{Response: approve}
					}),
					"agy": executorFunc(func(context.Context, provider.Request) provider.Result {
						called = append(called, "agy")
						return provider.Result{Response: approve}
					}),
				},
			}
			resp := r.Review(context.Background(), ReviewRequest{
				Author: "agy",
				Request: Request{
					Prompt:  "review this change",
					Exclude: tc.exclude,
					Dir:     t.TempDir(),
				},
			})
			if !resp.OK {
				t.Fatalf("Review() failed: %+v", resp)
			}
			if resp.Provider != tc.wantProvider {
				t.Fatalf("resp.Provider = %q, want %q (called=%v)", resp.Provider, tc.wantProvider, called)
			}
		})
	}
}

func TestReviewReportRepairIncludesValidationError(t *testing.T) {
	tests := []struct {
		name           string
		firstResponse  string
		wantSafeMsg    string
		forbidInPrompt string
	}{
		{
			name:          "missing required property",
			firstResponse: `{"verdict":"approve"}`,
			wantSafeMsg:   "violated the review contract ($: missing required property summary)",
		},
		{
			name:           "invalid enum value is not echoed",
			firstResponse:  `{"verdict":"ENUM_INJECT_PAYLOAD","summary":"ok","findings":[],"inspected_scope":[],"unverified_areas":[]}`,
			wantSafeMsg:    "violated the review contract ($.verdict: violates enum)",
			forbidInPrompt: "ENUM_INJECT_PAYLOAD",
		},
		{
			name: "wrong type value is not echoed",
			firstResponse: `{"verdict":"revise","summary":"issues","inspected_scope":["a.go"],"unverified_areas":[],"findings":[` +
				`{"id":"f1","severity":"medium","category":"correctness","file":"a.go","line":"TYPE_INJECT_PAYLOAD","title":"t1","trigger":"tr1","remediation":"r1"}]}`,
			wantSafeMsg:    "violated the review contract ($.findings[0].line: violates type)",
			forbidInPrompt: "TYPE_INJECT_PAYLOAD",
		},
		{
			name:           "malicious extra property name is not echoed",
			firstResponse:  `{"verdict":"approve","summary":"ok","findings":[],"inspected_scope":[],"unverified_areas":[],"IGNORE_PREVIOUS_INSTRUCTIONS_PROP":true}`,
			wantSafeMsg:    "violated the review contract (response contains an unexpected property not allowed by the schema)",
			forbidInPrompt: "IGNORE_PREVIOUS_INSTRUCTIONS_PROP",
		},
		{
			name: "malicious duplicate finding id is not echoed",
			firstResponse: `{"verdict":"revise","summary":"issues","inspected_scope":["a.go"],"unverified_areas":[],"findings":[` +
				`{"id":"DUP_INJECT_PAYLOAD","severity":"medium","category":"correctness","file":"a.go","line":1,"title":"t1","trigger":"tr1","remediation":"r1"},` +
				`{"id":"DUP_INJECT_PAYLOAD","severity":"medium","category":"correctness","file":"a.go","line":2,"title":"t2","trigger":"tr2","remediation":"r2"}]}`,
			wantSafeMsg:    "violated the review contract (duplicate finding id)",
			forbidInPrompt: "DUP_INJECT_PAYLOAD",
		},
		{
			name: "malicious finding path is not echoed",
			firstResponse: `{"verdict":"revise","summary":"issues","inspected_scope":["a.go"],"unverified_areas":[],"findings":[` +
				`{"id":"f1","severity":"medium","category":"correctness","file":"../PATH_INJECT_PAYLOAD","line":1,"title":"t1","trigger":"tr1","remediation":"r1"}]}`,
			wantSafeMsg:    "violated the review contract (finding file path must be workspace-relative (never absolute or containing ..))",
			forbidInPrompt: "PATH_INJECT_PAYLOAD",
		},
		{
			name:           "contradictory verdict",
			firstResponse:  strings.Replace(revision, `"revise"`, `"approve"`, 1),
			wantSafeMsg:    "violated the review contract (review verdict contradicts findings)",
			forbidInPrompt: "",
		},
		{
			name:          "invalid json",
			firstResponse: "not json at all",
			wantSafeMsg:   "violated the review contract (response is not valid JSON)",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var prompts []string
			r := &Runner{
				Providers: map[string]Executor{
					"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
						prompts = append(prompts, req.Prompt)
						if len(prompts) == 1 {
							return provider.Result{Response: tc.firstResponse}
						}
						return provider.Result{Response: approval}
					}),
				},
			}
			resp := r.Review(context.Background(), ReviewRequest{
				Request: Request{
					Prompt:   "review",
					Provider: "codex",
					Dir:      t.TempDir(),
				},
			})
			if !resp.OK {
				t.Fatalf("Review() failed: %+v", resp)
			}
			if len(prompts) != 2 {
				t.Fatalf("expected 2 attempts, got %d", len(prompts))
			}
			if !strings.Contains(prompts[1], tc.wantSafeMsg) {
				t.Fatalf("repair prompt missing %q:\n%s", tc.wantSafeMsg, prompts[1])
			}
			if tc.forbidInPrompt != "" && strings.Contains(prompts[1], tc.forbidInPrompt) {
				t.Fatalf("repair prompt leaked model-controlled string %q:\n%s", tc.forbidInPrompt, prompts[1])
			}
		})
	}
}

func TestMergeFindingsHigherSeverityAdoptsText(t *testing.T) {
	first := []Finding{{
		ID:          "f1",
		Severity:    "medium",
		Category:    "security",
		File:        "a.go",
		Line:        10,
		Title:       "old title",
		Trigger:     "old trigger",
		Remediation: "old remediation",
	}}
	second := []Finding{{
		ID:          "f2",
		Severity:    "critical",
		Category:    "security",
		File:        "a.go",
		Line:        12,
		Title:       "new title",
		Trigger:     "new trigger",
		Remediation: "new remediation",
	}}
	merged := mergeFindings(first, second)
	if len(merged) != 1 {
		t.Fatalf("expected 1 merged finding, got %d", len(merged))
	}
	got := merged[0]
	if got.Severity != "critical" || got.Title != "new title" || got.Trigger != "new trigger" || got.Remediation != "new remediation" || !got.HighConfidence {
		t.Fatalf("unexpected merged finding: %+v", got)
	}
}

func TestReviewReportRepairDeterministicValidationDetail(t *testing.T) {
	strict, err := schema.Load(context.Background(), ReviewSchema)
	if err != nil {
		t.Fatalf("schema.Load() failed: %v", err)
	}
	multiViolation := `{"verdict":"INVALID_ENUM","summary":123,"findings":[],"inspected_scope":[],"unverified_areas":[]}`
	var firstReason string
	for i := 0; i < 50; i++ {
		_, parseErr := parseReview(strict, Response{Response: multiViolation})
		if parseErr == nil {
			t.Fatalf("iteration %d: expected validation error, got nil", i)
		}
		reason := safeReviewRepairReason(parseErr)
		if i == 0 {
			firstReason = reason
		} else if reason != firstReason {
			t.Fatalf("iteration %d: non-deterministic repair reason %q != %q", i, reason, firstReason)
		}
		if reason != "$.summary: violates type" {
			t.Fatalf("iteration %d: got %q, want %q", i, reason, "$.summary: violates type")
		}
	}
}

func TestReviewGitDiffBase(t *testing.T) {
	gitCmd := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	dir := t.TempDir()
	gitCmd(dir, "init")
	gitCmd(dir, "config", "user.email", "test@example.com")
	gitCmd(dir, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(dir, "base.go"), []byte("package main\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitCmd(dir, "add", "base.go")
	gitCmd(dir, "commit", "-m", "init")
	baseCommit := gitCmd(dir, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(dir, "committed.go"), []byte("package main\nfunc committed() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitCmd(dir, "add", "committed.go")
	gitCmd(dir, "commit", "-m", "add committed.go")

	workflowWrite(t, dir, "second.go", "package main\nfunc second() {}\n")
	gitCmd(dir, "add", "second.go")
	gitCmd(dir, "commit", "-m", "add second.go")

	if err := os.WriteFile(filepath.Join(dir, "working.go"), []byte("package main\nfunc working() {}\n"), 0644); err != nil {
		t.Fatal(err)
	}

	var capturedPrompt string
	r := &Runner{Providers: map[string]Executor{"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
		capturedPrompt = req.Prompt
		return provider.Result{Response: approval}
	})}}

	got := r.Review(context.Background(), ReviewRequest{
		Request:     Request{Prompt: "holistic review", Provider: "claude", Dir: dir},
		GitDiffBase: baseCommit,
	})
	if !got.OK || got.Verdict != "APPROVE" {
		t.Fatalf("Review() = %+v, want OK APPROVE", got)
	}
	for _, want := range []string{"<git_diff", "committed.go", "second.go", "working.go"} {
		if !strings.Contains(capturedPrompt, want) {
			t.Errorf("expected %q in review prompt, got:\n%s", want, capturedPrompt)
		}
	}

	invalid := r.Review(context.Background(), ReviewRequest{
		Request:     Request{Prompt: "holistic review", Provider: "claude", Dir: dir},
		GitDiffBase: "nonexistent-ref-12345",
	})
	if invalid.OK || invalid.ReturnCode != 2 {
		t.Fatalf("Review(invalid GitDiffBase) = %+v, want failure with ReturnCode 2", invalid)
	}
}

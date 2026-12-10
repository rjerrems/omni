package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
)

func TestAdapterErrorFailsOver(t *testing.T) {
	store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	calls := map[string]int{}
	r := &Runner{Store: store, Providers: map[string]Executor{}}
	for _, family := range []string{"claude", "codex", "agy"} {
		r.Providers[family] = executorFunc(func(context.Context, provider.Request) provider.Result {
			calls[family]++
			if family == "claude" {
				return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: quota.AdapterError, Err: errors.New("invalid provider json: invalid character '`'")}}
			}
			return provider.Result{Response: "answer"}
		})
	}
	got := r.Run(context.Background(), Request{Prompt: "hello", Provider: "claude"})
	if !got.OK || got.ReturnCode != 0 || !got.FallbackUsed || len(got.Attempts) != 2 || calls["claude"] != 1 {
		t.Fatalf("Run() = %+v, calls = %v; want failover after adapter error", got, calls)
	}
	if first := got.Attempts[0]; first.Provider != "claude" || first.ErrorClass != quota.AdapterError {
		t.Errorf("first attempt = %+v; want claude adapter_error", first)
	}
	state, err := store.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !state.Blocked("claude", got.Attempts[0].Model, time.Now()) {
		t.Error("adapter error did not cool down the provider")
	}
}

func TestAdapterErrorExhaustionIsProviderError(t *testing.T) {
	executor := executorFunc(func(context.Context, provider.Request) provider.Result {
		return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: quota.AdapterError, Err: errors.New("provider json contains no response")}}
	})
	r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
	got := r.Run(context.Background(), Request{Prompt: "hello"})
	if got.OK || got.ReturnCode != 1 || got.StopReason != "provider_error" || len(got.Attempts) != 3 {
		t.Fatalf("Run() = %+v; want provider_error after trying every family", got)
	}
}

func TestAttemptTimeoutFailsOver(t *testing.T) {
	store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	r := &Runner{Store: store, Providers: map[string]Executor{
		"claude": executorFunc(func(ctx context.Context, _ provider.Request) provider.Result {
			<-ctx.Done()
			return provider.Result{ReturnCode: 143, TokensUsed: 4, Error: &provider.Error{Err: ctx.Err()}}
		}),
		"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
			return provider.Result{Response: "answer", TokensUsed: 6}
		}),
	}}
	got := r.Run(context.Background(), Request{Prompt: "hello", Provider: "claude", PhaseTimeout: 20 * time.Millisecond})
	if !got.OK || got.Provider != "codex" || len(got.Attempts) != 2 || got.TokensUsed != 10 {
		t.Fatalf("Run() = %+v; want failover to codex after the claude attempt timed out", got)
	}
	timedOut := got.Attempts[0]
	if timedOut.Provider != "claude" || timedOut.StopReason != "timeout" || timedOut.ErrorClass != quota.TransientExecError || !strings.Contains(timedOut.Error, "timed out") {
		t.Errorf("first attempt = %+v; want recorded claude timeout", timedOut)
	}
}

func TestOverallTimeoutRecordsInFlightAttempt(t *testing.T) {
	calls := 0
	executor := executorFunc(func(ctx context.Context, _ provider.Request) provider.Result {
		calls++
		<-ctx.Done()
		return provider.Result{ReturnCode: 143, TokensUsed: 3, Error: &provider.Error{Err: ctx.Err()}}
	})
	r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	got := r.Run(ctx, Request{Prompt: "hello", Provider: "claude", PhaseTimeout: time.Minute})
	if got.OK || got.ReturnCode != 124 || got.StopReason != "timeout" || calls != 1 {
		t.Fatalf("Run() = %+v, calls = %d; want one attempt ending the run with timeout", got, calls)
	}
	if got.Provider != "claude" || got.Model == "" || len(got.Attempts) != 1 || got.Attempts[0].Provider != "claude" || got.TokensUsed != 3 {
		t.Errorf("Run() = %+v; want in-flight claude attempt in the envelope", got)
	}
}

func TestDegradedOutput(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		degraded       bool
	}{
		{"empty", "", true},
		{"whitespace", " \n\t", true},
		{"agy greeting", "How can I help you today? Feel free to share your task, question, or codebase requirements!\n", true},
		{"assist greeting", "Hello! What can I help you with?", true},
		{"answer", "Use a mutex around the map; the race is in Store.Record.", false},
		{"short answer", "42", false},
		{"long answer with courtesy close", strings.Repeat("Detailed recommendation. ", 30) + "Let me know how I can help further.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := degradedOutput(tc.response); (got != "") != tc.degraded {
				t.Errorf("degradedOutput(%q) = %q; want degraded %v", tc.response, got, tc.degraded)
			}
		})
	}
}

func TestDualSynthesisNeverExecutesAGY(t *testing.T) {
	branch := executorFunc(func(context.Context, provider.Request) provider.Result {
		return provider.Result{Response: "perspective", TokensUsed: 10}
	})
	r := &Runner{Providers: map[string]Executor{"claude": branch, "codex": branch, "agy": executorFunc(func(context.Context, provider.Request) provider.Result {
		t.Error("agy must not synthesize")
		return provider.Result{Response: "How can I help you today?", TokensUsed: 2}
	})}}
	got := r.Dual(context.Background(), DualRequest{Request: Request{Prompt: "compare", Provider: "claude"}, Synthesize: true})
	if !got.OK || got.Synthesis != nil || !got.Degraded || got.TotalTokens != 20 {
		t.Fatalf("Dual() = %+v; want successful branches with degraded, missing synthesis", got)
	}
	if len(got.Warnings) != 1 || !strings.HasPrefix(got.Warnings[0], "synthesis unavailable: ") {
		t.Errorf("Warnings = %q; want unavailable synthesis warning", got.Warnings)
	}
}

func TestDualWithoutSynthesisIsNotDegraded(t *testing.T) {
	executor := executorFunc(func(context.Context, provider.Request) provider.Result {
		return provider.Result{Response: "perspective"}
	})
	r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor, "agy": executor}}
	got := r.Dual(context.Background(), DualRequest{Request: Request{Prompt: "compare", Provider: "claude"}})
	if !got.OK || got.Synthesis != nil || got.Degraded {
		t.Fatalf("Dual() = %+v; want two successful branches without degradation", got)
	}
}

func TestRefineBuilderGreetingFailsOver(t *testing.T) {
	for _, tc := range []struct {
		name         string
		response     string
		edit         bool
		wantBuilder  string
		claudeBuilds int
	}{
		{name: "greeting without edits", response: "How can I help you today?", wantBuilder: "agy", claudeBuilds: 1},
		{name: "empty without edits", response: "", wantBuilder: "agy", claudeBuilds: 1},
		{name: "empty with edits", response: "", edit: true, wantBuilder: "claude", claudeBuilds: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := workflowRepo(t)
			claudeBuilds := 0
			r := &Runner{Providers: map[string]Executor{
				"claude": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						return provider.Result{Response: approval}
					}
					claudeBuilds++
					if tc.edit {
						workflowWrite(t, dir, "main.go", "built by claude")
					}
					return provider.Result{Response: tc.response}
				}),
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					if req.Schema != nil {
						return provider.Result{Response: approval}
					}
					workflowWrite(t, dir, "main.go", "built by codex")
					return provider.Result{Response: "implemented"}
				}),
				"agy": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					if req.Schema != nil || !strings.HasPrefix(req.Model, "gemini-4-hydrogen-") {
						t.Errorf("invalid Hydrogen builder request: %+v", req)
					}
					workflowWrite(t, dir, "main.go", "built by agy")
					return provider.Result{Response: "implemented"}
				}),
			}}
			got := r.Refine(context.Background(), RefineRequest{Request: Request{Prompt: "implement", Provider: "claude", Dir: dir}})
			if !got.OK || got.Builder != tc.wantBuilder || got.Critic != "codex" || claudeBuilds != tc.claudeBuilds {
				t.Fatalf("Refine() = %+v, claude builds = %d; want convergence with builder %s", got, claudeBuilds, tc.wantBuilder)
			}
		})
	}
}

func TestRefineActionableCountHonorsSeverityGate(t *testing.T) {
	const mixed = `{"verdict":"revise","summary":"issues","findings":[` +
		`{"id":"F1","severity":"high","category":"correctness","file":"main.go","line":1,"title":"wrong","trigger":"call it","remediation":"fix it"},` +
		`{"id":"F2","severity":"low","category":"style","file":"main.go","line":2,"title":"naming","trigger":"read it","remediation":"rename it"}` +
		`],"inspected_scope":["main.go"],"unverified_areas":[]}`
	const minor = `{"verdict":"revise","summary":"nit","findings":[` +
		`{"id":"F2","severity":"low","category":"style","file":"main.go","line":2,"title":"naming","trigger":"read it","remediation":"rename it"}` +
		`],"inspected_scope":["main.go"],"unverified_areas":[]}`
	for _, tc := range []struct {
		name, report   string
		wantCode       int
		wantActionable int
		wantUnresolved int
	}{
		{name: "gated findings remain", report: mixed, wantCode: 4, wantActionable: 1, wantUnresolved: 2},
		{name: "only findings below gate", report: minor, wantCode: 0, wantActionable: 0, wantUnresolved: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := executorFunc(func(_ context.Context, req provider.Request) provider.Result {
				if req.Schema != nil {
					return provider.Result{Response: tc.report}
				}
				return provider.Result{Response: "built"}
			})
			r := &Runner{Providers: map[string]Executor{"claude": executor, "codex": executor}}
			got := r.Refine(context.Background(), RefineRequest{Request: Request{Prompt: "implement", Provider: "claude", Dir: workflowRepo(t)}, MaxRounds: 1, MinSeverity: "medium"})
			if got.ReturnCode != tc.wantCode || got.ActionableCount != tc.wantActionable || len(got.UnresolvedFindings) != tc.wantUnresolved {
				t.Fatalf("Refine() = code %d, actionable %d, unresolved %d; want %d, %d, %d", got.ReturnCode, got.ActionableCount, len(got.UnresolvedFindings), tc.wantCode, tc.wantActionable, tc.wantUnresolved)
			}
		})
	}
}

func TestReviewReportIdentifiesReviewer(t *testing.T) {
	r := &Runner{Providers: map[string]Executor{
		"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
			return provider.Result{ReturnCode: 1, Error: &provider.Error{Class: quota.AdapterError, Err: fmt.Errorf("response is not json")}}
		}),
		"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
			return provider.Result{Response: revision}
		}),
	}}
	got := r.Review(context.Background(), ReviewRequest{Request: Request{Prompt: "review", Provider: "claude", Dir: workflowRepo(t)}})
	if got.ReturnCode != 4 || len(got.Reports) != 1 {
		t.Fatalf("Review() = %+v; want one report after failover", got)
	}
	if report := got.Reports[0]; report.Provider != "codex" || report.Model != got.Model || report.Model == "" {
		t.Errorf("report author = %s/%s; want codex/%s", report.Provider, report.Model, got.Model)
	}
}

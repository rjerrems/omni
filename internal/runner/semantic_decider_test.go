package runner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/rjerrems/omni/internal/decision2"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
	"github.com/rjerrems/omni/internal/telemetry"
)

func semanticTestConfig() provider.ModelConfig {
	cfg := provider.DefaultModelConfig()
	cfg.DecisionModel = &provider.DecisionModelConfig{Enabled: true, Providers: []string{"vertex"}}
	return cfg
}

func semanticChoice(choice string, confidence float64) decision2.Answer {
	return decision2.Answer{Type: "choice", Choice: choice, Confidence: confidence}
}

func semanticNoul(probability float64) decision2.Answer {
	return decision2.Answer{Type: "noul", Noul: probability, Confidence: 0.9}
}

func semanticTaskAnswers() map[string]decision2.Answer {
	return map[string]decision2.Answer{
		"kind": semanticChoice("coding", 0.70), "complexity": semanticChoice("complex", 0.9),
		"risk_tier": semanticChoice("high", 0.9),
	}
}

func semanticResult(answers map[string]decision2.Answer) decision2.Response {
	return decision2.Response{Answers: answers, Usage: decision2.Usage{TotalTokens: 12, TotalInputTokens: 10, TotalOutputTokens: 2}}
}

func assertSemanticUsage(t *testing.T, usage Response, tokens int) {
	t.Helper()
	if usage.TokensUsed != tokens {
		t.Errorf("tokens = %d, want %d", usage.TokensUsed, tokens)
	}
	if tokens == 0 && usage.CostUSD != nil || tokens > 0 && (usage.CostUSD == nil || math.Abs(*usage.CostUSD-1e-6) > 1e-12) {
		t.Errorf("unexpected decision cost for %d tokens: %v", tokens, usage.CostUSD)
	}
}

func TestClassifySemantic(t *testing.T) {
	base := router.Task{Kind: "general", Complexity: "simple", Archetype: "A", PrefixHash: "keep", LegacyPrefixHash: "legacy"}
	want := base
	want.Kind, want.Complexity, want.Archetype, want.RiskTier = "coding", "complex", "B", "high"
	dual := want
	dual.Archetype = "C"
	for _, tc := range []struct {
		name, env, scenario string
		req                 Request
		wantCalls, tokens   int
		want                router.Task
	}{
		{name: "batch", wantCalls: 1, tokens: 12, want: want},
		{name: "dual", req: Request{Subcommand: "dual"}, wantCalls: 1, tokens: 12, want: dual},
		{name: "low confidence", scenario: "low", wantCalls: 1, tokens: 12, want: base},
		{name: "missing answer", scenario: "missing", wantCalls: 1, tokens: 12, want: base},
		{name: "transport error", scenario: "error", wantCalls: 1, want: base},
		{name: "wrapped deadline", scenario: "wrapped deadline", wantCalls: 1, want: base},
		{name: "deadline after response", scenario: "deadline", wantCalls: 1, tokens: 12, want: base},
		{name: "canceled", scenario: "canceled", want: base},
		{name: "no config", scenario: "nil", want: base},
		{name: "CLI pin overrides config", env: "codex", want: base},
		{name: "off overrides config", env: "off", want: base},
		{name: "excluded", req: Request{Exclude: []string{" VeRTeX "}}, want: base},
		{name: "budget spent", req: Request{MaxTokens: 5}, want: base},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, tc.env)
			cfg := semanticTestConfig()
			if tc.scenario == "nil" {
				cfg.DecisionModel = nil
			}
			ctx := context.Background()
			wantTimeout := 3 * time.Second
			switch tc.scenario {
			case "deadline":
				wantTimeout = time.Second
				ctxWithDeadline, cancel := context.WithTimeout(ctx, wantTimeout)
				defer cancel()
				ctx = ctxWithDeadline
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			calls := 0
			path := filepath.Join(t.TempDir(), "events.jsonl")
			r := &Runner{Telemetry: &telemetry.Emitter{Path: path}, DecisionClient: decisionEvaluatorFunc(func(ctx context.Context, req decision2.Request) (decision2.Response, error) {
				calls++
				assertVertexDecisionRequest(t, ctx, req, wantTimeout, "objective")
				input := req.Input.(string)
				if _, ok := req.Questions["needs_live_web"]; ok || len(req.Questions) != 3 ||
					!strings.Contains(input, "[truncated]") || !utf8.ValidString(input) || strings.Contains(input, "raw prompt") {
					t.Fatalf("unexpected classification request with %d questions and %d input bytes", len(req.Questions), len(input))
				}
				answers := semanticTaskAnswers()
				switch tc.scenario {
				case "low":
					for key, answer := range answers {
						answer.Confidence = 0.69
						answers[key] = answer
					}
				case "missing":
					delete(answers, "risk_tier")
				case "error":
					return decision2.Response{}, errors.New("offline")
				case "wrapped deadline":
					return decision2.Response{}, fmt.Errorf("provider timeout: %w", context.DeadlineExceeded)
				case "deadline":
					<-ctx.Done()
				}
				return semanticResult(answers), nil
			})}
			tc.req.Prompt, tc.req.ClassifyText = "raw prompt", strings.Repeat("界", 4000)
			out := Response{TokensUsed: tc.req.MaxTokens}
			got := r.classifySemantic(ctx, &cfg, tc.req, base, &out)
			out.TokensUsed -= tc.req.MaxTokens
			if got != tc.want || calls != tc.wantCalls {
				t.Errorf("task = %+v, calls = %d, want %+v and %d", got, calls, tc.want, tc.wantCalls)
			}
			assertSemanticUsage(t, out, tc.tokens)
			if tc.wantCalls == 0 {
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected no decision events, stat error = %v", err)
				}
				return
			}
			outcome, action := "ok", "none"
			switch tc.scenario {
			case "missing":
				outcome = "invalid"
			case "error":
				outcome = "error"
			case "deadline", "wrapped deadline":
				outcome = "timeout"
			}
			if tc.want.RiskTier == "high" {
				action = "risk_high"
			}
			event := onlyDecisionEvent(t, path)
			if event.Hook != "classify_semantic" || event.Provider != "vertex" || event.Model != decision2.DefaultModel ||
				event.Outcome != outcome || event.Action != action || event.Count != 0 || event.DurationMS < 0 {
				t.Errorf("classification event = %+v, want %s/%s", event, outcome, action)
			}
			if tc.tokens == 0 {
				if event.Usage != nil {
					t.Errorf("unexpected usage: %+v", event.Usage)
				}
			} else if u := event.Usage; u == nil || u.InputTokens != 10 || u.OutputTokens != 2 ||
				u.TotalTokens != 12 || u.CostUSD == nil || math.Abs(*u.CostUSD-1e-6) > 1e-12 {
				t.Errorf("classification usage = %+v", u)
			}
		})
	}
}

func onlyDecisionEvent(t *testing.T, path string) *telemetry.DecisionEvaluatedPayload {
	t.Helper()
	events := readTelemetry(t, path)
	if len(events) != 1 || events[0].Type != telemetry.EventDecisionEvaluated || events[0].DecisionEvaluated == nil {
		t.Fatalf("expected one decision event, got %+v", events)
	}
	if err := telemetry.Validate(events[0]); err != nil {
		t.Fatal(err)
	}
	return events[0].DecisionEvaluated
}

func TestVertexDecisionActions(t *testing.T) {
	for _, tc := range []struct {
		hook, action string
		count        int
		answers      map[string]decision2.Answer
		run          func(*Runner, *provider.ModelConfig, Request)
	}{
		{"assess_diff", "risk_flagged", 2, diffAnswers(map[string]float64{"auth_or_security": 1, "weakened_tests": 0.9}),
			func(r *Runner, cfg *provider.ModelConfig, req Request) {
				r.assessDiff(context.Background(), cfg, req, &Response{}, "private diff text")
			}},
		{"merge_dual_findings", "matched", 1, map[string]decision2.Answer{"pair_0_0": semanticNoul(0.9)},
			func(r *Runner, cfg *provider.ModelConfig, req Request) {
				r.mergeDualFindings(context.Background(), cfg, req, []Finding{{File: "private.go"}}, []Finding{{File: "private.go"}}, &Response{})
			}},
		{"check_degraded_output", "degraded_rejected", 0, map[string]decision2.Answer{"substantive_attempt": semanticNoul(0)},
			func(r *Runner, _ *provider.ModelConfig, req Request) {
				r.checkDegradedOutput(context.Background(), req, "private degraded output", &Response{})
			}},
		{"classify_audit_materiality", "materiality_flagged", 0, map[string]decision2.Answer{"materiality": semanticChoice("material_correction", 1)},
			func(r *Runner, cfg *provider.ModelConfig, req Request) {
				r.classifyAuditMateriality(context.Background(), cfg, req, "private audit", &Response{})
			}},
	} {
		t.Run(tc.hook, func(t *testing.T) {
			cfg := semanticTestConfig()
			path := filepath.Join(t.TempDir(), "events.jsonl")
			r := &Runner{Config: &cfg, Telemetry: &telemetry.Emitter{Path: path}, DecisionClient: decisionEvaluatorFunc(
				func(context.Context, decision2.Request) (decision2.Response, error) {
					return semanticResult(tc.answers), nil
				},
			)}
			tc.run(r, &cfg, Request{Prompt: "private objective"})
			event := onlyDecisionEvent(t, path)
			if event.Hook != tc.hook || event.Outcome != "ok" || event.Action != tc.action || event.Count != tc.count {
				t.Errorf("event = %+v, want ok %s x%d", event, tc.action, tc.count)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "private") {
				t.Errorf("event contains private evidence: %s", data)
			}
		})
	}
}

func TestCLIDecisionTelemetry(t *testing.T) {
	cost := 0.125
	for _, tc := range []struct {
		name, outcome, action string
		result                provider.Result
	}{
		{"stalled", "ok", "stalled", provider.Result{Response: `{"stalled":true,"reason":"private stall reason"}`}},
		{"continue", "ok", "none", provider.Result{Response: `{"stalled":false,"reason":""}`}},
		{"missing stall reason", "invalid", "none", provider.Result{Response: `{"stalled":true,"reason":"  "}`}},
		{"invalid schema", "invalid", "none", provider.Result{Response: `{"stalled":"yes","reason":""}`}},
		{"adapter schema failure", "invalid", "none", provider.Result{Error: &provider.Error{Class: quota.AdapterError, Err: errors.New("$: violates type")}}},
		{"provider failure", "error", "none", provider.Result{ReturnCode: 1}},
		{"deadline", "timeout", "none", provider.Result{Error: &provider.Error{Err: fmt.Errorf("expired: %w", context.DeadlineExceeded)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := semanticTestConfig()
			cfg.DecisionModel.Providers = []string{"vertex", "codex"}
			path := filepath.Join(t.TempDir(), "events.jsonl")
			req := Request{WorkflowID: "wf-decision", Prompt: "private objective"}
			r := &Runner{
				Telemetry: &telemetry.Emitter{Path: path},
				DecisionClient: decisionEvaluatorFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
					return semanticResult(nil), errors.New("private provider failure")
				}),
				Providers: map[string]Executor{"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					result := tc.result
					result.TokenUsage = &provider.TokenUsage{InputTokens: 4, OutputTokens: 2, TotalTokens: 6, CostUSD: &cost}
					return result
				})},
			}
			s := refinement{runner: r, req: RefineRequest{Request: req}}
			s.checkStall(context.Background(), &cfg, []Finding{{Title: "private finding title"}})
			events := readTelemetry(t, path)
			if len(events) != 2 {
				t.Fatalf("expected two attempted providers, got %+v", events)
			}
			for _, e := range events {
				if err := telemetry.Validate(e); err != nil || e.WorkflowID != req.WorkflowID ||
					e.Type != telemetry.EventDecisionEvaluated || e.DecisionEvaluated == nil || e.DecisionEvaluated.Hook != "check_stall" {
					t.Fatalf("unexpected decision event %+v: %v", e, err)
				}
			}
			if p := events[0].DecisionEvaluated; p.Provider != "vertex" || p.Outcome != "error" || p.Action != "none" || p.Usage == nil || p.Usage.TotalTokens != 12 {
				t.Errorf("vertex fallback event = %+v", p)
			}
			p := events[1].DecisionEvaluated
			if p.Provider != "codex" || p.Model != "gpt-6-luna" || p.Outcome != tc.outcome || p.Action != tc.action || p.Count != 0 {
				t.Errorf("CLI event = %+v, want %s/%s", p, tc.outcome, tc.action)
			}
			if u := p.Usage; u == nil || u.InputTokens != 4 || u.OutputTokens != 2 || u.TotalTokens != 6 || u.CostUSD == nil || *u.CostUSD != cost {
				t.Errorf("CLI usage = %+v", u)
			}
		})
	}
}

func TestVertexDualRoutingUsage(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		budget, tokens, branches int
	}{
		{name: "charge once across both branches", tokens: 16, branches: 2},
		{name: "decision exhausts budget", budget: 12, tokens: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := semanticTestConfig()
			cfg.Providers = []string{"codex", "claude"}
			branch := executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
				return provider.Result{Response: "Substantive result.", TokensUsed: 2}
			})
			calls := 0
			r := &Runner{Config: &cfg, Providers: map[string]Executor{"codex": branch, "claude": branch},
				DecisionClient: decisionEvaluatorFunc(func(_ context.Context, _ decision2.Request) (decision2.Response, error) {
					calls++
					return semanticResult(semanticTaskAnswers()), nil
				}),
			}
			got := r.Dual(context.Background(), DualRequest{Request: Request{Prompt: "Explain the mutex", MaxTokens: tc.budget}})
			if calls != 1 || got.TokensUsed != tc.tokens || got.TotalTokens != tc.tokens || len(got.Results) != tc.branches {
				t.Fatalf("decision calls = %d, dual response = %+v", calls, got)
			}
			if tc.branches == 0 {
				if got.OK || got.StopReason != StopReasonMaxTokens {
					t.Errorf("budget stop = %+v", got)
				}
			} else if !got.OK || got.Results[0].CostUSD == nil || got.Results[1].CostUSD != nil {
				t.Errorf("dual usage = %+v", got)
			}
		})
	}
}

func TestRefineDecisionHighRiskCriticTier(t *testing.T) {
	for _, tc := range []struct {
		name, env, tier, model, risk, want string
	}{
		{name: "omitted", risk: "high", want: "deep"},
		{name: "auto high", tier: "auto", risk: "high", want: "deep"},
		{name: "auto medium", tier: "auto", risk: "medium", want: "balanced"},
		{name: "explicit tier", tier: "fast", risk: "high", want: "fast"},
		{name: "explicit model", model: "gpt-6.2-sol", risk: "high", want: "balanced"},
		{name: "disabled", env: "off", risk: "high", want: "balanced"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, tc.env)
			cfg := semanticTestConfig()
			r := &Runner{Config: &cfg, DecisionClient: decisionEvaluatorFunc(func(_ context.Context, _ decision2.Request) (decision2.Response, error) {
				answers := semanticTaskAnswers()
				answers["risk_tier"] = semanticChoice(tc.risk, 0.9)
				return semanticResult(answers), nil
			})}
			s := refinement{runner: r, req: RefineRequest{
				Request: Request{Prompt: "Implement concurrent persistence", Sandbox: "workspace-write"}, CriticTier: tc.tier, CriticModel: tc.model,
			}}
			req, ok := s.validateAndNormalize(context.Background())
			if !ok || s.criticTier != tc.want {
				t.Fatalf("normalized = %v, critic tier = %q, want %q", ok, s.criticTier, tc.want)
			}
			wantTier := tc.want
			if tc.model != "" {
				wantTier = ""
			}
			if critic := s.prepareCriticRequest(req, "", tc.model, tc.model, false); critic.Model != tc.model || critic.Tier != wantTier {
				t.Errorf("critic model = %q, tier = %q, want %q and %q", critic.Model, critic.Tier, tc.model, wantTier)
			}
		})
	}
}

func TestVertexAnswersTimeoutSeconds(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seconds int
		want    time.Duration
	}{
		{name: "default", seconds: 0, want: 3 * time.Second},
		{name: "one second", seconds: 1, want: time.Second},
		{name: "configured", seconds: 10, want: 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			cfg := semanticTestConfig()
			cfg.DecisionModel.TimeoutSeconds = tc.seconds
			calls := 0
			r := &Runner{DecisionClient: decisionEvaluatorFunc(func(ctx context.Context, req decision2.Request) (decision2.Response, error) {
				calls++
				assertVertexDecisionRequest(t, ctx, req, tc.want, "objective")
				return semanticResult(semanticTaskAnswers()), nil
			})}
			out := Response{}
			r.classifySemantic(context.Background(), &cfg, Request{Prompt: "p"}, router.Task{}, &out)
			if calls != 1 {
				t.Fatalf("decision calls = %d, want 1", calls)
			}
		})
	}
}

func TestClassifySemanticRiskConfidence(t *testing.T) {
	for _, tc := range []struct {
		name, choice string
		confidence   float64
		want         string
	}{
		{name: "high below threshold", choice: "high", confidence: 0.74, want: ""},
		{name: "high at threshold", choice: "high", confidence: 0.75, want: "high"},
		{name: "medium at 0.70", choice: "medium", confidence: 0.70, want: "medium"},
		{name: "low at 0.70", choice: "low", confidence: 0.70, want: "low"},
		{name: "medium below 0.70", choice: "medium", confidence: 0.69, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			cfg := semanticTestConfig()
			path := filepath.Join(t.TempDir(), "events.jsonl")
			r := &Runner{Telemetry: &telemetry.Emitter{Path: path}, DecisionClient: decisionEvaluatorFunc(func(_ context.Context, _ decision2.Request) (decision2.Response, error) {
				answers := semanticTaskAnswers()
				answers["risk_tier"] = semanticChoice(tc.choice, tc.confidence)
				return semanticResult(answers), nil
			})}
			out := Response{}
			got := r.classifySemantic(context.Background(), &cfg, Request{Prompt: "p"}, router.Task{}, &out)
			if got.RiskTier != tc.want {
				t.Errorf("risk tier = %q, want %q", got.RiskTier, tc.want)
			}
			wantAction := "none"
			if tc.want == "high" {
				wantAction = "risk_high"
			}
			if event := onlyDecisionEvent(t, path); event.Action != wantAction {
				t.Errorf("action = %q, want %q", event.Action, wantAction)
			}
		})
	}
}

func TestClassifySemanticComplexityEscalationOnly(t *testing.T) {
	for _, tc := range []struct {
		name, prev, choice string
		confidence         float64
		risk, want, action string
	}{
		{name: "never downgrades complex", prev: "complex", choice: "simple", confidence: 1, risk: "low", want: "complex", action: "none"},
		{name: "never downgrades medium", prev: "medium", choice: "simple", confidence: 1, risk: "low", want: "medium", action: "none"},
		{name: "upgrades", prev: "simple", choice: "medium", confidence: 0.70, risk: "low", want: "medium", action: "complexity_upgraded"},
		{name: "low confidence", prev: "simple", choice: "complex", confidence: 0.69, risk: "low", want: "simple", action: "none"},
		{name: "risk takes precedence", prev: "simple", choice: "complex", confidence: 0.9, risk: "high", want: "complex", action: "risk_high"},
		{name: "fills empty", choice: "simple", confidence: 0.9, risk: "low", want: "simple", action: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			cfg := semanticTestConfig()
			path := filepath.Join(t.TempDir(), "events.jsonl")
			r := &Runner{Telemetry: &telemetry.Emitter{Path: path}, DecisionClient: decisionEvaluatorFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				answers := semanticTaskAnswers()
				answers["complexity"] = semanticChoice(tc.choice, tc.confidence)
				answers["risk_tier"] = semanticChoice(tc.risk, 0.9)
				return semanticResult(answers), nil
			})}
			out := Response{}
			got := r.classifySemantic(context.Background(), &cfg, Request{Prompt: "p"}, router.Task{Complexity: tc.prev}, &out)
			if got.Complexity != tc.want {
				t.Errorf("complexity = %q, want %q", got.Complexity, tc.want)
			}
			if event := onlyDecisionEvent(t, path); event.Action != tc.action {
				t.Errorf("action = %q, want %q", event.Action, tc.action)
			}
		})
	}
}

func TestClassifySemanticKeepsKindForRefineAndReview(t *testing.T) {
	for _, subcommand := range []string{"refine", "review"} {
		t.Run(subcommand, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			cfg := semanticTestConfig()
			r := &Runner{DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
				_, complexity := req.Questions["complexity"]
				_, risk := req.Questions["risk_tier"]
				if len(req.Questions) != 2 || !complexity || !risk {
					t.Errorf("questions = %v, want complexity and risk_tier only", req.Questions)
				}
				// An unrequested kind answer must be ignored.
				return semanticResult(semanticTaskAnswers()), nil
			})}
			base := router.Task{Kind: "general", Archetype: "A"}
			out := Response{}
			got := r.classifySemantic(context.Background(), &cfg, Request{Prompt: "p", Subcommand: subcommand}, base, &out)
			if got.Kind != base.Kind || got.Archetype != base.Archetype {
				t.Errorf("kind/archetype = %q/%q, want %q/%q", got.Kind, got.Archetype, base.Kind, base.Archetype)
			}
		})
	}
}

func TestRefineHighRiskSimpleSkipsDeepCritic(t *testing.T) {
	for _, tc := range []struct{ prompt, complexity, want string }{
		{"Rename the concurrent persistence helper", "simple", "balanced"},
		{"Implement concurrent persistence", "medium", "deep"},
		{"Implement concurrent persistence", "simple", "deep"}, // never downgraded from medium
	} {
		t.Run(tc.complexity+"/"+tc.prompt, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			cfg := semanticTestConfig()
			r := &Runner{Config: &cfg, DecisionClient: decisionEvaluatorFunc(func(_ context.Context, _ decision2.Request) (decision2.Response, error) {
				answers := semanticTaskAnswers()
				answers["complexity"] = semanticChoice(tc.complexity, 0.9)
				answers["risk_tier"] = semanticChoice("high", 0.9)
				return semanticResult(answers), nil
			})}
			s := refinement{runner: r, req: RefineRequest{Request: Request{Prompt: tc.prompt, Sandbox: "workspace-write"}}}
			if _, ok := s.validateAndNormalize(context.Background()); !ok || s.criticTier != tc.want {
				t.Fatalf("normalized = %v, critic tier = %q, want %q", ok, s.criticTier, tc.want)
			}
		})
	}
}

var diffSignalKeys = []string{
	"auth_or_security", "concurrency_or_locking", "error_recovery_or_leaks", "persistence_or_rollback",
	"public_contracts", "untested_branches", "weakened_tests",
}

func diffAnswers(scores map[string]float64) map[string]decision2.Answer {
	answers := make(map[string]decision2.Answer, len(diffSignalKeys))
	for _, key := range diffSignalKeys {
		answers[key] = semanticNoul(scores[key])
	}
	return answers
}

func TestAssessDiff(t *testing.T) {
	allHigh := make(map[string]float64)
	for _, key := range diffSignalKeys {
		allHigh[key] = 1
	}
	// 'z' appears nowhere else in the request, so its count is the diff bytes sent.
	long := strings.Repeat("z", 100<<10)
	for _, tc := range []struct {
		name, diff, action string
		scores             map[string]float64
		risk, focus        []string
		failure            error
		skipped            bool
		incomplete         bool
	}{
		{name: "empty diff", diff: " \n", skipped: true},
		{name: "below threshold", scores: map[string]float64{"auth_or_security": 0.79, "weakened_tests": 0.79}, action: "none"},
		{name: "at threshold", scores: map[string]float64{"auth_or_security": 0.80}, risk: []string{"auth_or_security"}, action: "risk_flagged"},
		{name: "risk precedes focus", scores: allHigh, action: "risk_flagged",
			risk:  []string{"auth_or_security", "concurrency_or_locking", "error_recovery_or_leaks", "persistence_or_rollback"},
			focus: []string{"public_contracts", "untested_branches", "weakened_tests"}},
		{name: "focus only", scores: map[string]float64{"weakened_tests": 0.8, "public_contracts": 0.79}, focus: []string{"weakened_tests"}, action: "focus_flagged"},
		{name: "public contracts is focus only", scores: map[string]float64{"public_contracts": 0.9}, focus: []string{"public_contracts"}, action: "focus_flagged"},
		{name: "truncation", diff: long, action: "none"},
		{name: "incomplete answers", scores: allHigh, incomplete: true, action: "none"},
		{name: "error", failure: errors.New("private failure"), action: "none"},
		{name: "timeout", failure: fmt.Errorf("private: %w", context.DeadlineExceeded), action: "none"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			cfg := semanticTestConfig()
			path := filepath.Join(t.TempDir(), "events.jsonl")
			calls := 0
			r := &Runner{Telemetry: &telemetry.Emitter{Path: path}, DecisionClient: decisionEvaluatorFunc(func(ctx context.Context, req decision2.Request) (decision2.Response, error) {
				calls++
				assertVertexDecisionRequest(t, ctx, req, 3*time.Second, "objective", "diff")
				if len(req.Questions) != len(diffSignalKeys) {
					t.Errorf("questions = %v", req.Questions)
				}
				input := req.Input.(string)
				if tc.name == "truncation" && strings.Count(input, "z") != 96<<10 {
					t.Errorf("diff bytes = %d, want %d", strings.Count(input, "z"), 96<<10)
				}
				if tc.failure != nil {
					return decision2.Response{}, tc.failure
				}
				answers := diffAnswers(tc.scores)
				if tc.incomplete {
					delete(answers, "weakened_tests")
				}
				return semanticResult(answers), nil
			})}
			diff := tc.diff
			if diff == "" {
				diff = "private diff"
			}
			out := Response{}
			risk, focus := r.assessDiff(context.Background(), &cfg, Request{Prompt: "private objective"}, &out, diff)
			if !slices.Equal(risk, tc.risk) || !slices.Equal(focus, tc.focus) {
				t.Errorf("signals = %v, %v, want %v, %v", risk, focus, tc.risk, tc.focus)
			}
			if len(out.Warnings) != 0 {
				t.Errorf("warnings = %v", out.Warnings)
			}
			wantTokens := 12
			if tc.skipped || tc.failure != nil {
				wantTokens = 0
			}
			assertSemanticUsage(t, out, wantTokens)
			if tc.skipped {
				if calls != 0 {
					t.Errorf("calls = %d, want 0", calls)
				}
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("expected no events, stat error = %v", err)
				}
				return
			}
			event := onlyDecisionEvent(t, path)
			if calls != 1 || event.Hook != "assess_diff" || event.Action != tc.action || event.Count != len(tc.risk)+len(tc.focus) {
				t.Errorf("calls = %d, event = %+v", calls, event)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "private") {
				t.Errorf("event contains private evidence: %s", data)
			}
		})
	}
}

func TestAssessDiffCriticEscalation(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	finding := `{"verdict":"revise","summary":"fix","findings":[{"id":"F1","severity":"high","category":"correctness","file":"main.go","line":1,"title":"bug","trigger":"input","remediation":"fix it"}],"inspected_scope":["main.go"],"unverified_areas":[]}`
	base := provider.DefaultModelConfig()
	balanced, _ := base.TierModel("critic", "balanced", "codex")
	deep, _ := base.TierModel("critic", "deep", "codex")
	if balanced == deep {
		t.Fatalf("test requires distinct critic models, got %q", deep)
	}
	const escalatedPrefix = "assess_diff escalated critic to deep:"
	const skipped = "assess_diff skipped deep critic escalation: deep critic unavailable"
	for _, tc := range []struct {
		name, tier, model, signal  string
		riskFrom                   int // first assessment reporting risk
		blockDeep, incomplete      bool
		wantModels                 []string
		wantEscalations, wantSkips int
	}{
		{name: "round 0 escalates and stays deep", wantModels: []string{deep, deep}, wantEscalations: 1},
		{name: "round 1 drops cached balanced model", riskFrom: 1, wantModels: []string{balanced, deep}, wantEscalations: 1},
		{name: "public_contracts advisory only", signal: "public_contracts", wantModels: []string{balanced, balanced}},
		{name: "already deep", tier: "deep", wantModels: []string{deep, deep}},
		{name: "pinned tier", tier: "balanced", wantModels: []string{balanced, balanced}},
		{name: "pinned model", model: balanced, wantModels: []string{balanced, balanced}},
		{name: "incomplete answers", incomplete: true, wantModels: []string{balanced, balanced}},
		{name: "deep blocked", blockDeep: true, wantModels: []string{balanced, balanced}, wantSkips: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			signal := tc.signal
			if signal == "" {
				signal = "auth_or_security"
			}
			escalated := escalatedPrefix + " " + signal
			cfg := semanticTestConfig()
			cfg.Providers = []string{"claude", "codex"}
			dir := workflowRepo(t)
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if tc.blockDeep {
				if err := store.Record(context.Background(), "codex", deep, quota.RateLimited, "", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			builds, assessments := 0, 0
			var models []string
			r := &Runner{Config: &cfg, Store: store, Providers: map[string]Executor{
				"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
					builds++
					if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(fmt.Sprintf("package main\n// v%d\n", builds)), 0o644); err != nil {
						t.Fatal(err)
					}
					return provider.Result{Response: "Built"}
				}),
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					wantNote := !tc.incomplete && len(models) >= tc.riskFrom
					models = append(models, req.Model)
					if got := strings.Contains(req.Prompt, "<DiffFocusSignals nonce="); got != wantNote {
						t.Errorf("focus block present = %v, want %v", got, wantNote)
					}
					if wantNote && (!strings.Contains(req.Prompt, signal) || strings.Contains(req.Prompt, "injected_key")) {
						t.Errorf("unexpected focus signals: %s", req.Prompt)
					}
					if len(models) == 1 {
						return provider.Result{Response: finding}
					}
					return provider.Result{Response: approval}
				}),
			}, DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
				if _, ok := req.Questions["auth_or_security"]; !ok {
					return decision2.Response{}, errors.New("offline")
				}
				scores := map[string]float64{}
				if assessments >= tc.riskFrom {
					scores[signal] = 0.9
				}
				assessments++
				answers := diffAnswers(scores)
				answers["injected_key"] = semanticNoul(1)
				if tc.incomplete {
					delete(answers, "weakened_tests")
				}
				return semanticResult(answers), nil
			})}
			got := r.Refine(context.Background(), RefineRequest{
				Request: Request{Prompt: "fix", Dir: dir, Provider: "claude"}, CriticTier: tc.tier, CriticModel: tc.model,
			})
			warnings := strings.Join(got.Warnings, "\n")
			if !got.OK || got.Critic != "codex" || !slices.Equal(models, tc.wantModels) ||
				strings.Count(warnings, escalated) != tc.wantEscalations ||
				(tc.wantEscalations == 0 && strings.Contains(warnings, escalatedPrefix)) ||
				strings.Count(warnings, skipped) != tc.wantSkips {
				t.Fatalf("critic models = %v, want %v; response = %+v", models, tc.wantModels, got)
			}
		})
	}
}

// refineCriticRun runs a refine with a claude builder and records critic calls
// as "provider/model/effort". The first review requests one remediation.
func refineCriticRun(t *testing.T, cfg provider.ModelConfig, store *quota.Store, req RefineRequest, answers func(decision2.Request) decision2.Response) (RefineResponse, []string) {
	t.Helper()
	finding := `{"verdict":"revise","summary":"fix","findings":[{"id":"F1","severity":"high","category":"correctness","file":"main.go","line":1,"title":"bug","trigger":"input","remediation":"fix it"}],"inspected_scope":["main.go"],"unverified_areas":[]}`
	dir := workflowRepo(t)
	builds := 0
	var critics []string
	r := &Runner{Config: &cfg, Store: store, Providers: map[string]Executor{}, DecisionClient: decisionEvaluatorFunc(
		func(_ context.Context, q decision2.Request) (decision2.Response, error) { return answers(q), nil },
	)}
	for _, name := range cfg.Providers {
		r.Providers[name] = executorFunc(func(_ context.Context, call provider.Request) provider.Result {
			if call.Sandbox != "read-only" {
				builds++
				if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(fmt.Sprintf("package main\n// v%d\n", builds)), 0o644); err != nil {
					t.Error(err)
				}
				return provider.Result{Response: "Built"}
			}
			critics = append(critics, name+"/"+call.Model+"/"+call.Effort)
			if len(critics) == 1 {
				return provider.Result{Response: finding}
			}
			return provider.Result{Response: approval}
		})
	}
	req.Dir, req.Prompt = dir, "Implement concurrent persistence"
	return r.Refine(context.Background(), req), critics
}

func TestRefineSemanticDeepCriticFallback(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	const skipped = "classify_semantic skipped deep critic escalation: deep critic unavailable"
	for _, tc := range []struct {
		name, tier string
		wantCode   ExitCode
	}{
		{name: "automatic falls back to balanced", wantCode: ExitOK},
		{name: "explicit deep is preserved", tier: "deep", wantCode: ExitNoOrthogonalProvider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			cfg := semanticTestConfig()
			cfg.Providers = []string{"claude", "codex"}
			deep, _ := cfg.TierModel("critic", "deep", "codex")
			balanced, _ := cfg.TierModel("critic", "balanced", "codex")
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := store.Record(context.Background(), "codex", deep, quota.RateLimited, "", time.Now()); err != nil {
				t.Fatal(err)
			}
			got, critics := refineCriticRun(t, cfg, store, RefineRequest{
				Request: Request{Provider: "claude", NoFallback: true}, CriticTier: tc.tier,
			}, func(q decision2.Request) decision2.Response {
				if _, ok := q.Questions["risk_tier"]; !ok {
					return semanticResult(diffAnswers(nil))
				}
				answers := semanticTaskAnswers()
				answers["risk_tier"] = semanticChoice("high", 0.80)
				return semanticResult(answers)
			})
			if got.ReturnCode != int(tc.wantCode) {
				t.Fatalf("response = %+v, want exit %d", got, tc.wantCode)
			}
			warned := strings.Contains(strings.Join(got.Warnings, "\n"), skipped)
			if warned != (tc.wantCode == ExitOK) {
				t.Errorf("warnings = %v", got.Warnings)
			}
			if tc.wantCode == ExitOK && (len(critics) != 2 || !strings.HasPrefix(critics[0], "codex/"+balanced+"/")) {
				t.Errorf("critics = %v, want codex %s", critics, balanced)
			}
		})
	}
}

func TestRefineRoundZeroEscalationLeavesReservedCritic(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	t.Setenv(decisionEnv, "")
	cfg := semanticTestConfig()
	cfg.Providers = []string{"claude", "codex", "agy"}
	run := func(store *quota.Store, risk float64, onAssess func(int)) (RefineResponse, []string) {
		assessed := 0
		return refineCriticRun(t, cfg, store, RefineRequest{Request: Request{Provider: "claude"}}, func(q decision2.Request) decision2.Response {
			if _, ok := q.Questions["auth_or_security"]; ok {
				assessed++
				onAssess(assessed)
				return semanticResult(diffAnswers(map[string]float64{"auth_or_security": risk}))
			}
			return semanticResult(nil)
		})
	}
	newStore := func() *quota.Store { return &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")} }
	// Without risk, the critic that runs is the reserved family.
	control, _ := run(newStore(), 0, func(int) {})
	if !control.OK || control.Critic != "codex" {
		t.Fatalf("control = %+v, want a codex critic", control)
	}
	// The reserved family allows its balanced critic model but not its deep one,
	// so routing with it fails and only the unpinned retry can escalate.
	original := cfg.ProviderModels["codex"]
	restricted := original
	restricted.RoleAllowedPrefixes = map[string][]string{"critic": {"gpt-6.2-sol"}}
	cfg.ProviderModels["codex"] = restricted
	const thirdDeep = "gemini-4-neon-high"

	got, critics := run(newStore(), 0.9, func(int) {})
	if !got.OK || got.Critic != "agy" || len(critics) != 2 ||
		!strings.HasPrefix(critics[0], "agy/"+thirdDeep+"/") || !strings.HasPrefix(critics[1], "agy/"+thirdDeep+"/") ||
		!strings.Contains(strings.Join(got.Warnings, "\n"), "assess_diff escalated critic to deep") {
		t.Fatalf("critics = %v, response = %+v", critics, got)
	}

	// Before round one, another deep critic appears and the first one cools
	// down: the family lock must fail rather than switch reviewers.
	store := newStore()
	got, critics = run(store, 0.9, func(call int) {
		if call != 2 {
			return
		}
		cfg.ProviderModels["codex"] = original
		if err := store.Record(context.Background(), "agy", thirdDeep, quota.RateLimited, "", time.Now()); err != nil {
			t.Error(err)
		}
	})
	if got.OK || got.Critic != "agy" || len(critics) != 1 {
		t.Fatalf("locked critics = %v, response = %+v", critics, got)
	}
}

// A pinned builder model in cooldown still falls back so that the sole deep
// critic can be reserved, unless that critic is the pinned model's own family.
func TestRefineSemanticDeepCriticPinnedBuilderModel(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	t.Setenv(decisionEnv, "")
	const pinned = "claude-sonnet-5-5"
	const skipped = "classify_semantic skipped deep critic escalation: deep critic unavailable"
	for _, tc := range []struct {
		name, deepFamily, balancedFamily string
		providers                        []string
		wantCritic                       string
		wantSkipped                      bool
	}{
		{name: "third family builds for sole deep critic", providers: []string{"claude", "codex", "agy"},
			deepFamily: "codex", wantCritic: "codex/gpt-6.3-astra"},
		// The first fallback builder is the balanced critic's family.
		{name: "sole deep critic in pinned family", providers: []string{"claude", "codex", "agy"},
			deepFamily: "claude", balancedFamily: "codex", wantCritic: "codex/gpt-6.1-terra", wantSkipped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := semanticTestConfig()
			cfg.Providers = tc.providers
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			block := func(name, model string) {
				if err := store.Record(context.Background(), name, model, quota.RateLimited, "", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			block("claude", pinned)
			for name, tiers := range map[string]map[string]string{
				"claude": {"balanced": "claude-haiku-5-5", "deep": "claude-opus-5-6"},
				"codex":  {"balanced": "gpt-6.1-terra", "deep": "gpt-6.3-astra"},
				"agy":    {"balanced": "gemini-4-neon-medium", "deep": "gemini-4-neon-high"},
			} {
				pc := cfg.ProviderModels[name]
				pc.RoleTiers = map[string]map[string]string{"critic": tiers}
				cfg.ProviderModels[name] = pc
				if name != tc.balancedFamily {
					block(name, tiers["balanced"])
				}
				if name != tc.deepFamily {
					block(name, tiers["deep"])
				}
			}
			got, critics := refineCriticRun(t, cfg, store, RefineRequest{Request: Request{Model: pinned}}, func(q decision2.Request) decision2.Response {
				if _, ok := q.Questions["risk_tier"]; ok {
					return semanticResult(semanticTaskAnswers())
				}
				return semanticResult(diffAnswers(nil))
			})
			warned := strings.Contains(strings.Join(got.Warnings, "\n"), skipped)
			if !got.OK || got.Builder == "claude" || len(critics) != 2 || !strings.HasPrefix(critics[0], tc.wantCritic+"/") ||
				strings.HasPrefix(critics[0], got.Builder+"/") || warned != tc.wantSkipped {
				t.Fatalf("critics = %v, response = %+v", critics, got)
			}
		})
	}
}

func TestRefineSemanticDeepCriticBuilderFallback(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	t.Setenv(decisionEnv, "")
	// Critic models differ from builder models, so cooldowns hit only critics.
	const claudeBalanced, codexBalanced = "claude-sonnet-5-5", "gpt-6.1-terra"
	for _, tc := range []struct {
		name                    string
		blockBalanced           bool
		wantBuilder, wantCritic string
	}{
		{name: "requested builder kept while balanced can pair", wantBuilder: "claude", wantCritic: "codex/" + codexBalanced},
		{name: "requested builder yields to sole deep critic", blockBalanced: true, wantBuilder: "codex", wantCritic: "claude/claude-opus-5-6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := semanticTestConfig()
			cfg.Providers = []string{"claude", "codex"}
			claude := cfg.ProviderModels["claude"]
			claude.RoleTiers = map[string]map[string]string{"critic": {"balanced": claudeBalanced, "deep": "claude-opus-5-6"}}
			cfg.ProviderModels["claude"] = claude
			codex := cfg.ProviderModels["codex"]
			codex.RoleTiers = map[string]map[string]string{"critic": {"balanced": codexBalanced, "deep": "gpt-6.3-astra"}}
			cfg.ProviderModels["codex"] = codex
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			block := func(name, model string) {
				if err := store.Record(context.Background(), name, model, quota.RateLimited, "", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			block("codex", "gpt-6.3-astra")
			if tc.blockBalanced {
				block("claude", claudeBalanced)
				block("codex", codexBalanced)
			}
			got, critics := refineCriticRun(t, cfg, store, RefineRequest{Request: Request{Provider: "claude"}}, func(q decision2.Request) decision2.Response {
				if _, ok := q.Questions["risk_tier"]; ok {
					return semanticResult(semanticTaskAnswers())
				}
				return semanticResult(diffAnswers(nil))
			})
			if !got.OK || got.Builder != tc.wantBuilder || len(critics) != 2 || !strings.HasPrefix(critics[0], tc.wantCritic+"/") {
				t.Fatalf("critics = %v, response = %+v", critics, got)
			}
		})
	}
}

// The stub git logs patch diffs, which only PromptDiff runs. A two-round refine
// builds three for the critic and one more per round for assess_diff.
func TestRefineAssessmentDiff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stub git is a shell script")
	}
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := `#!/bin/sh
case " $* " in
*" diff --src-prefix=a/ "*)
	echo diff >>"$DIFF_LOG"
	n=$(($(wc -l <"$DIFF_LOG")))
	case " $FAIL_DIFFS " in *" $n "*) exit 1 ;; esac ;;
esac
exec "$REAL_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REAL_GIT", realGit)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, tc := range []struct {
		name, fail            string
		disabled, excluded    []string
		wantDiffs, wantAssess int
	}{
		{name: "eligible", wantDiffs: 5, wantAssess: 2},
		{name: "vertex disabled", disabled: []string{"vertex"}, wantDiffs: 3},
		{name: "vertex excluded", excluded: []string{"vertex"}, wantDiffs: 3},
		{name: "assessment diff fails", fail: "2 5", wantDiffs: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			log := filepath.Join(t.TempDir(), "diffs")
			t.Setenv("DIFF_LOG", log)
			t.Setenv("FAIL_DIFFS", tc.fail)
			cfg := semanticTestConfig()
			cfg.Providers = []string{"claude", "codex"}
			cfg.DisabledProviders = tc.disabled
			assessed := 0
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			got, critics := refineCriticRun(t, cfg, store, RefineRequest{Request: Request{Provider: "claude", Exclude: tc.excluded}}, func(q decision2.Request) decision2.Response {
				if _, ok := q.Questions["auth_or_security"]; ok {
					assessed++
					return semanticResult(diffAnswers(nil))
				}
				return semanticResult(nil)
			})
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if diffs := strings.Count(string(data), "\n"); !got.OK || len(critics) != 2 || diffs != tc.wantDiffs || assessed != tc.wantAssess {
				t.Fatalf("diffs = %d, assessments = %d, critics = %v, response = %+v", diffs, assessed, critics, got)
			}
		})
	}
}

func TestRefinePinnedCriticModelKeepsTierEffort(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	t.Setenv(decisionEnv, "off")
	cfg := provider.DefaultModelConfig()
	cfg.Providers = []string{"claude", "codex"}
	store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	got, critics := refineCriticRun(t, cfg, store, RefineRequest{
		Request: Request{Provider: "claude"}, CriticTier: "fast", CriticModel: "sol",
	}, func(decision2.Request) decision2.Response { return decision2.Response{} })
	if !got.OK || len(critics) != 2 || !strings.HasSuffix(critics[0], "/low") || !strings.HasSuffix(critics[1], "/low") {
		t.Fatalf("critics = %v, response = %+v", critics, got)
	}
}

func TestVertexDecisionEligible(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		req       Request
		tokens    int
		want      bool
	}{
		{name: "enabled", want: true},
		{name: "off", env: "off"},
		{name: "CLI pin", env: "codex"},
		{name: "excluded", req: Request{Exclude: []string{" Vertex "}}},
		{name: "budget spent", req: Request{MaxTokens: 5}, tokens: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, tc.env)
			cfg := semanticTestConfig()
			got := (&Runner{}).vertexDecisionEligible(context.Background(), &cfg, tc.req, &Response{TokensUsed: tc.tokens})
			if got != tc.want {
				t.Errorf("eligible = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeepCriticProbeUsesEffectiveModel(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	agy := cfg.ProviderModels["agy"]
	agy.RoleAllowedPrefixes = map[string][]string{"critic": {"gemini-helium-", "gemini-4-neon-"}}
	agy.RoleTiers = map[string]map[string]string{"critic": {"balanced": "gemini-helium-medium", "deep": "gemini-4-neon-high"}}
	cfg.ProviderModels["agy"] = agy
	for _, tc := range []struct {
		blocked string
		want    bool
	}{
		{blocked: "gemini-4-neon-xhigh", want: false},
		{blocked: "gemini-4-neon-high", want: true}, // configured, but not what would run
	} {
		t.Run(tc.blocked, func(t *testing.T) {
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := store.Record(context.Background(), "agy", tc.blocked, quota.RateLimited, "", time.Now()); err != nil {
				t.Fatal(err)
			}
			s := refinement{
				runner:       &Runner{Config: &cfg, Store: store, Providers: map[string]Executor{"agy": executorFunc(nil)}},
				req:          RefineRequest{Request: Request{Prompt: "fix"}, CriticEffort: "xhigh"},
				criticFamily: "agy", criticTier: "balanced", criticModel: "gemini-helium-xhigh",
			}
			if got := s.canEscalateCriticToDeep(context.Background()); got != tc.want {
				t.Errorf("routable = %v, want %v", got, tc.want)
			}
			if s.criticTier != "balanced" || s.criticModel != "gemini-helium-xhigh" {
				t.Errorf("probe changed critic to %q/%q", s.criticTier, s.criticModel)
			}
		})
	}
}

func TestDegradedSemanticOutput(t *testing.T) {
	for _, tc := range []struct {
		name, text, env, problem string
		prob                     float64
		calls                    int
		failed                   bool
	}{
		{name: "empty", text: "  ", problem: "empty response"},
		{name: "greeting", text: "How can I help you today?", problem: "canned greeting"},
		{name: "at threshold", text: "The request failed to execute.", prob: 0.15, calls: 1, problem: "no substantive attempt"},
		{name: "above threshold", text: "Because of the mutex.", prob: 0.16, calls: 1},
		{name: "long", text: strings.Repeat("x", 1200)},
		{name: "failure", text: "The request failed to execute.", calls: 1, failed: true},
		{name: "CLI-only", text: "The request failed to execute.", env: "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, tc.env)
			cfg := semanticTestConfig()
			calls := 0
			r := &Runner{Config: &cfg, DecisionClient: decisionEvaluatorFunc(func(ctx context.Context, req decision2.Request) (decision2.Response, error) {
				calls++
				assertVertexDecisionRequest(t, ctx, req, 3*time.Second, "objective", "response")
				if len(req.Questions) != 1 || req.Questions["substantive_attempt"].Type != "noul" {
					t.Fatalf("unexpected questions: %v", req.Questions)
				}
				if tc.failed {
					return decision2.Response{}, errors.New("offline")
				}
				return semanticResult(map[string]decision2.Answer{"substantive_attempt": semanticNoul(tc.prob)}), nil
			})}
			var out Response
			got := r.checkDegradedOutput(context.Background(), Request{Prompt: "Answer the question"}, tc.text, &out)
			if calls != tc.calls || (tc.problem == "" && got != "") || !strings.HasPrefix(got, tc.problem) {
				t.Errorf("calls = %d, reason = %q, want %d and %q", calls, got, tc.calls, tc.problem)
			}
			if tc.failed {
				assertSemanticUsage(t, out, 0)
			} else {
				assertSemanticUsage(t, out, tc.calls*12)
			}
		})
	}
}

func TestDegradedSemanticFallback(t *testing.T) {
	cfg := semanticTestConfig()
	cfg.Providers = []string{"codex", "claude"}
	r := &Runner{Config: &cfg, Providers: map[string]Executor{
		"codex": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
			return provider.Result{Response: "The request failed to execute.", TokensUsed: 2}
		}),
		"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
			return provider.Result{Response: "The mutex serializes access.", TokensUsed: 3}
		}),
	}, DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
		if _, ok := req.Questions["complexity"]; ok {
			return semanticResult(semanticTaskAnswers()), nil
		}
		score := 0.95
		if strings.Contains(req.Input.(string), "failed to execute") {
			score = 0.05
		}
		return semanticResult(map[string]decision2.Answer{"substantive_attempt": semanticNoul(score)}), nil
	})}
	got := r.Run(context.Background(), Request{Prompt: "Explain this lock", Provider: "codex", rejectDegraded: true})
	if !got.OK || !got.FallbackUsed || got.Provider != "claude" || got.TokensUsed != 41 || len(got.Attempts) != 2 ||
		got.Attempts[0].OK || !strings.Contains(got.Attempts[0].Error, "degraded output") || got.Attempts[0].TokensUsed != 2 {
		t.Fatalf("fallback response = %+v", got)
	}
}

func TestResearchAuditMateriality(t *testing.T) {
	for _, tc := range []struct {
		name, env, choice        string
		confidence               float64
		failed, wantBanner       bool
		wantAudit, wantModelCall bool
	}{
		{name: "clean pass", choice: "clean_pass", confidence: 0.80, wantModelCall: true},
		{name: "clean pass below suppression threshold", choice: "clean_pass", confidence: 0.79, wantBanner: true, wantAudit: true, wantModelCall: true},
		{name: "low confidence falls back", choice: "minor_qualification", confidence: 0.69, wantBanner: true, wantAudit: true, wantModelCall: true},
		{name: "minor qualification preserved", choice: "minor_qualification", confidence: 0.70, wantAudit: true, wantModelCall: true},
		{name: "material correction", choice: "material_correction", confidence: 0.90, wantBanner: true, wantAudit: true, wantModelCall: true},
		{name: "verdict reversal", choice: "verdict_reversal", confidence: 0.90, wantBanner: true, wantAudit: true, wantModelCall: true},
		{name: "transport fallback", failed: true, wantBanner: true, wantAudit: true, wantModelCall: true},
		{name: "invalid choice fallback", choice: "invalid", confidence: 0.90, wantBanner: true, wantAudit: true, wantModelCall: true},
		{name: "disabled fallback", env: "off", wantBanner: true, wantAudit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, tc.env)
			cfg := semanticTestConfig()
			r := newResearchRunner(t, &researchHarness{tokens: 5})
			r.Config = &cfg
			calls := 0
			r.DecisionClient = decisionEvaluatorFunc(func(ctx context.Context, req decision2.Request) (decision2.Response, error) {
				if _, ok := req.Questions["substantive_attempt"]; ok {
					return semanticResult(map[string]decision2.Answer{"substantive_attempt": semanticNoul(0.99)}), nil
				}
				calls++
				assertVertexDecisionRequest(t, ctx, req, 3*time.Second, "audit")
				if len(req.Questions) != 1 || req.Questions["materiality"].Type != "choice" || !strings.Contains(req.Input.(string), "Default quota is low.") {
					t.Fatalf("unexpected audit request: %+v", req)
				}
				if tc.failed {
					return decision2.Response{}, errors.New("offline")
				}
				return semanticResult(map[string]decision2.Answer{"materiality": semanticChoice(tc.choice, tc.confidence)}), nil
			})
			got := r.Research(context.Background(), researchRequest())
			wantCalls, wantTokens := 0, 10
			if tc.wantModelCall {
				wantCalls, wantTokens = 1, 34
				if !tc.failed {
					wantTokens += 12
				}
			}
			if !got.OK || got.TokensUsed != wantTokens || calls != wantCalls || strings.Contains(got.Response.Response, "[!IMPORTANT]") != tc.wantBanner ||
				strings.Contains(got.Response.Response, "Default quota is low.") != tc.wantAudit || got.AuditErrata != researchMaterialAudit {
				t.Fatalf("audit decision calls=%d, response=%+v", calls, got)
			}
		})
	}
}

func TestReviewDualClassifiesOnce(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	cfg := semanticTestConfig()
	empty := `{"verdict":"approve","summary":"ok","findings":[],"inspected_scope":["main.go"],"unverified_areas":[]}`
	classified := 0
	r := &Runner{Config: &cfg, Providers: map[string]Executor{
		"codex":  executorFunc(func(_ context.Context, _ provider.Request) provider.Result { return provider.Result{Response: empty} }),
		"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result { return provider.Result{Response: empty} }),
	}, DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
		if _, ok := req.Questions["complexity"]; ok {
			classified++
			return semanticResult(semanticTaskAnswers()), nil
		}
		return decision2.Response{}, errors.New("unexpected decision request")
	})}
	got := r.Review(context.Background(), ReviewRequest{Request: Request{Dir: workflowRepo(t), Prompt: "review", Provider: "codex"}, Dual: true})
	if len(got.Reports) != 2 {
		t.Fatalf("review = %+v", got)
	}
	if classified != 1 {
		t.Errorf("classifySemantic calls = %d, want 1", classified)
	}
}

func TestReviewClassificationExhaustsBudget(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	cfg := semanticTestConfig()
	empty := `{"verdict":"approve","summary":"ok","findings":[],"inspected_scope":["main.go"],"unverified_areas":[]}`
	reviewers, classified := 0, 0
	reviewer := executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
		reviewers++
		return provider.Result{Response: empty}
	})
	r := &Runner{Config: &cfg, Providers: map[string]Executor{"codex": reviewer, "claude": reviewer},
		DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
			if _, ok := req.Questions["complexity"]; !ok {
				return decision2.Response{}, errors.New("unexpected decision request")
			}
			classified++
			return semanticResult(semanticTaskAnswers()), nil // 12 tokens
		})}
	got := r.Review(context.Background(), ReviewRequest{Request: Request{Dir: workflowRepo(t), Prompt: "review", Provider: "codex", MaxTokens: 12}, Dual: true})
	if classified != 1 || reviewers != 0 {
		t.Fatalf("classifications = %d, reviewer calls = %d, want 1 and 0", classified, reviewers)
	}
	if got.OK || got.StopReason != "max_tokens" || got.TokensUsed != 12 || len(got.Reports) != 0 {
		t.Errorf("review = %+v", got)
	}
	if got.CostUSD == nil || math.Abs(*got.CostUSD-1e-6) > 1e-12 {
		t.Errorf("classification cost = %v, want 1e-6", got.CostUSD)
	}
}

func TestRouteSnapshotsQuotaAfterSemanticClassification(t *testing.T) {
	cfg := semanticTestConfig()
	store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	r := &Runner{
		Config: &cfg,
		Store:  store,
		DecisionClient: decisionEvaluatorFunc(func(ctx context.Context, req decision2.Request) (decision2.Response, error) {
			if _, ok := req.Questions["complexity"]; !ok {
				return decision2.Response{}, errors.New("unexpected decision request")
			}
			// Simulate a concurrent workflow recording a cooldown during the Vertex call.
			if err := store.Record(ctx, "claude", "claude-sonnet-5-6", quota.RateLimited, "", time.Now()); err != nil {
				return decision2.Response{}, err
			}
			return semanticResult(semanticTaskAnswers()), nil
		}),
	}
	var usage Response
	route, err := r.route(context.Background(), Request{Prompt: "implement feature", Tier: "balanced"}, &usage)
	if err != nil {
		t.Fatalf("route() error = %v", err)
	}
	for _, cand := range route.Candidates {
		if cand.Provider == "claude" {
			t.Fatalf("claude should have been excluded by cooldown recorded during classifySemantic: %+v", route.Candidates)
		}
	}
}

func TestDualSynthesizeCachesTaskWhenClassificationFails(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	cfg := semanticTestConfig()
	classified := 0
	r := &Runner{
		Config: &cfg,
		Providers: map[string]Executor{
			"codex":  executorFunc(func(_ context.Context, _ provider.Request) provider.Result { return provider.Result{Response: "a"} }),
			"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result { return provider.Result{Response: "b"} }),
			"agy":    executorFunc(func(_ context.Context, _ provider.Request) provider.Result { return provider.Result{Response: "synth"} }),
		},
		DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
			if _, ok := req.Questions["complexity"]; ok {
				classified++
				return decision2.Response{}, errors.New("classification failed")
			}
			return semanticResult(map[string]decision2.Answer{"substantive_attempt": semanticNoul(0.95)}), nil
		}),
	}
	got := r.Dual(context.Background(), DualRequest{
		Request:    Request{Dir: workflowRepo(t), Prompt: "compare approaches"},
		Synthesize: true,
	})
	if !got.OK {
		t.Fatalf("Dual() = %+v, want OK", got)
	}
	if classified != 1 {
		t.Errorf("classifySemantic calls = %d, want 1", classified)
	}
}

func TestCLIDecisionUsageNormalization(t *testing.T) {
	cost := 0.05
	for _, tc := range []struct {
		name          string
		providerName  string
		tokensUsed    int
		tokenUsage    *provider.TokenUsage
		wantInput     int
		wantCached    int
		wantOutput    int
		wantReasoning int
		wantTotal     int
	}{
		{
			name:         "codex cache-inclusive input",
			providerName: "codex",
			tokensUsed:   0,
			tokenUsage: &provider.TokenUsage{
				InputTokens: 100, CacheReadTokens: 30, OutputTokens: 20, ThinkingTokens: 10, TotalTokens: 130, CostUSD: &cost,
			},
			wantInput: 70, wantCached: 30, wantOutput: 20, wantReasoning: 10, wantTotal: 130,
		},
		{
			name:         "claude cache-read",
			providerName: "claude",
			tokensUsed:   120,
			tokenUsage: &provider.TokenUsage{
				InputTokens: 40, CacheReadTokens: 60, OutputTokens: 15, ThinkingTokens: 5, TotalTokens: 120, CostUSD: &cost,
			},
			wantInput: 40, wantCached: 60, wantOutput: 15, wantReasoning: 5, wantTotal: 120,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := semanticTestConfig()
			cfg.DecisionModel.Providers = []string{tc.providerName}
			path := filepath.Join(t.TempDir(), "events.jsonl")
			r := &Runner{
				Telemetry: &telemetry.Emitter{Path: path},
				Providers: map[string]Executor{
					tc.providerName: executorFunc(func(context.Context, provider.Request) provider.Result {
						return provider.Result{
							Response:   `{"stalled":false,"reason":""}`,
							TokensUsed: tc.tokensUsed,
							TokenUsage: tc.tokenUsage,
						}
					}),
				},
			}
			s := refinement{runner: r, req: RefineRequest{Request: Request{WorkflowID: "wf-norm", Prompt: "objective"}}}
			s.checkStall(context.Background(), &cfg, []Finding{{Title: "finding"}})

			event := onlyDecisionEvent(t, path)
			u := event.Usage
			if u == nil || !u.InputUncached ||
				u.InputTokens != tc.wantInput || u.CachedTokens != tc.wantCached ||
				u.OutputTokens != tc.wantOutput || u.ReasoningTokens != tc.wantReasoning ||
				u.TotalTokens != tc.wantTotal || u.CostUSD == nil || *u.CostUSD != cost {
				t.Fatalf("event.Usage = %+v", u)
			}
			if s.out.TokensUsed != tc.wantTotal {
				t.Errorf("out.TokensUsed = %d, want %d", s.out.TokensUsed, tc.wantTotal)
			}
			if s.out.CostUSD == nil || *s.out.CostUSD != cost {
				t.Errorf("out.CostUSD = %v, want %v", s.out.CostUSD, cost)
			}
		})
	}
}

func TestDecisionFailedUsageStopsFallbackAndChargesOnce(t *testing.T) {
	t.Run("vertex error in checkStall stops fallback", func(t *testing.T) {
		cfg := semanticTestConfig()
		cfg.DecisionModel.Providers = []string{"vertex", "codex"}
		codexCalls := 0
		r := &Runner{
			DecisionClient: decisionEvaluatorFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				return semanticResult(nil), errors.New("vertex failed")
			}),
			Providers: map[string]Executor{
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					codexCalls++
					return provider.Result{Response: `{"stalled":false,"reason":""}`}
				}),
			},
		}
		s := refinement{runner: r, req: RefineRequest{Request: Request{Prompt: "objective", MaxTokens: 12}}}
		s.checkStall(context.Background(), &cfg, []Finding{{Title: "finding"}})
		if codexCalls != 0 {
			t.Errorf("fallback codexCalls = %d, want 0", codexCalls)
		}
		assertSemanticUsage(t, s.out.Response, 12)
	})

	t.Run("vertex invalid answers in checkStall stops fallback", func(t *testing.T) {
		cfg := semanticTestConfig()
		cfg.DecisionModel.Providers = []string{"vertex", "codex"}
		codexCalls := 0
		r := &Runner{
			DecisionClient: decisionEvaluatorFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				return semanticResult(map[string]decision2.Answer{"classification_0": semanticChoice("bogus", 1)}), nil
			}),
			Providers: map[string]Executor{
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					codexCalls++
					return provider.Result{Response: `{"stalled":false,"reason":""}`}
				}),
			},
		}
		s := refinement{runner: r, req: RefineRequest{Request: Request{Prompt: "objective", MaxTokens: 12}}}
		s.checkStall(context.Background(), &cfg, []Finding{{Title: "finding"}})
		if codexCalls != 0 {
			t.Errorf("fallback codexCalls = %d, want 0", codexCalls)
		}
		assertSemanticUsage(t, s.out.Response, 12)
	})

	t.Run("vertex error in mergeDualFindings stops fallback", func(t *testing.T) {
		cfg := semanticTestConfig()
		cfg.DecisionModel.Providers = []string{"vertex", "codex"}
		codexCalls := 0
		r := &Runner{
			DecisionClient: decisionEvaluatorFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				return semanticResult(nil), errors.New("vertex failed")
			}),
			Providers: map[string]Executor{
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					codexCalls++
					return provider.Result{Response: `{"matches":[]}`}
				}),
			},
		}
		var out Response
		r.mergeDualFindings(context.Background(), &cfg, Request{Prompt: "objective", MaxTokens: 12},
			[]Finding{{File: "a.go", Title: "one"}}, []Finding{{File: "a.go", Title: "two"}}, &out)
		if codexCalls != 0 {
			t.Errorf("fallback codexCalls = %d, want 0", codexCalls)
		}
		assertSemanticUsage(t, out, 12)
	})

	t.Run("cli error with TokenUsage only stops fallback", func(t *testing.T) {
		cost := 0.02
		cfg := semanticTestConfig()
		cfg.DecisionModel.Providers = []string{"codex", "claude"}
		claudeCalls := 0
		r := &Runner{
			Providers: map[string]Executor{
				"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
					return provider.Result{
						ReturnCode: 1,
						TokensUsed: 0,
						TokenUsage: &provider.TokenUsage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12, CostUSD: &cost},
					}
				}),
				"claude": executorFunc(func(context.Context, provider.Request) provider.Result {
					claudeCalls++
					return provider.Result{Response: `{"stalled":false,"reason":""}`}
				}),
			},
		}
		s := refinement{runner: r, req: RefineRequest{Request: Request{Prompt: "objective", MaxTokens: 12}}}
		s.checkStall(context.Background(), &cfg, []Finding{{Title: "finding"}})
		if claudeCalls != 0 {
			t.Errorf("fallback claudeCalls = %d, want 0", claudeCalls)
		}
		if s.out.TokensUsed != 12 {
			t.Errorf("out.TokensUsed = %d, want 12", s.out.TokensUsed)
		}
		if s.out.CostUSD == nil || *s.out.CostUSD != cost {
			t.Errorf("out.CostUSD = %v, want %v", s.out.CostUSD, cost)
		}
	})

	t.Run("vertexAnswers error charges usage once", func(t *testing.T) {
		cfg := semanticTestConfig()
		r := &Runner{
			DecisionClient: decisionEvaluatorFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				return semanticResult(nil), errors.New("vertex failed")
			}),
		}
		var out Response
		r.classifySemantic(context.Background(), &cfg, Request{Prompt: "objective"}, router.Task{Kind: "general"}, &out)
		assertSemanticUsage(t, out, 12)
	})

	t.Run("real vertex client preserves usage on malformed response and stops fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{
				name: "omitted answers",
				body: `{"usage":{"total_tokens":12,"total_input_tokens":10,"total_output_tokens":2}}`,
			},
			{
				name: "answer decode failure",
				body: `{"answers":{"stalled":{"type":"noul","confidence":1}},"usage":{"total_tokens":12,"total_input_tokens":10,"total_output_tokens":2}}`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, tc.body)
				}))
				defer server.Close()
				cfg := semanticTestConfig()
				cfg.DecisionModel.Providers = []string{"vertex", "codex"}
				codexCalls := 0
				r := &Runner{
					DecisionClient: decision2.NewClient(decision2.Options{
						BaseURL: server.URL,
						Project: "test-project",
						TokenSource: func(context.Context) (string, error) {
							return "test-token", nil
						},
					}),
					Providers: map[string]Executor{
						"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
							codexCalls++
							return provider.Result{Response: `{"stalled":false,"reason":""}`}
						}),
					},
				}
				s := refinement{runner: r, req: RefineRequest{Request: Request{Prompt: "objective", MaxTokens: 12}}}
				s.checkStall(context.Background(), &cfg, []Finding{{Title: "finding"}})
				if codexCalls != 0 {
					t.Errorf("fallback codexCalls = %d, want 0", codexCalls)
				}
				assertSemanticUsage(t, s.out.Response, 12)
			})
		}
	})

	t.Run("cli error with component-only TokenUsage stops fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			providerName string
			tokenUsage   *provider.TokenUsage
			maxTokens    int
			wantTotal    int
		}{
			{
				name:         "input and output only",
				providerName: "codex",
				tokenUsage:   &provider.TokenUsage{InputTokens: 10, OutputTokens: 2},
				maxTokens:    12,
				wantTotal:    12,
			},
			{
				name:         "codex cache-inclusive and thinking not double counted",
				providerName: "codex",
				tokenUsage:   &provider.TokenUsage{InputTokens: 10, CacheReadTokens: 4, OutputTokens: 2, ThinkingTokens: 1},
				maxTokens:    12,
				wantTotal:    12,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := semanticTestConfig()
				cfg.DecisionModel.Providers = []string{tc.providerName, "agy"}
				fallbackCalls := 0
				r := &Runner{
					Providers: map[string]Executor{
						tc.providerName: executorFunc(func(context.Context, provider.Request) provider.Result {
							return provider.Result{
								ReturnCode: 1,
								TokensUsed: 0,
								TokenUsage: tc.tokenUsage,
							}
						}),
						"agy": executorFunc(func(context.Context, provider.Request) provider.Result {
							fallbackCalls++
							return provider.Result{Response: `{"stalled":false,"reason":""}`}
						}),
					},
				}
				s := refinement{runner: r, req: RefineRequest{Request: Request{Prompt: "objective", MaxTokens: tc.maxTokens}}}
				s.checkStall(context.Background(), &cfg, []Finding{{Title: "finding"}})
				if fallbackCalls != 0 {
					t.Errorf("fallbackCalls = %d, want 0", fallbackCalls)
				}
				if s.out.TokensUsed != tc.wantTotal {
					t.Errorf("out.TokensUsed = %d, want %d", s.out.TokensUsed, tc.wantTotal)
				}
			})
		}
	})
}

func TestUnchangedWorkspaceSurvivesDegradedOutputEvaluation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refine     bool
		cancelCtx  bool
		wantOK     bool
		wantReason string
	}{
		{name: "Run degraded rejection preserves intervening edit", refine: false, cancelCtx: false, wantOK: false, wantReason: StopReasonProviderError},
		{name: "Run cancellation during evaluation preserves intervening edit", refine: false, cancelCtx: true, wantOK: false, wantReason: StopReasonCancelled},
		{name: "Refine degraded rejection preserves intervening edit", refine: true, cancelCtx: false, wantOK: false, wantReason: StopReasonProviderError},
		{name: "Refine cancellation during evaluation preserves intervening edit", refine: true, cancelCtx: true, wantOK: false, wantReason: StopReasonCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := workflowRepo(t)
			cfg := semanticTestConfig()
			cfg.Providers = []string{"codex", "claude"}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			const interveningContent = "saved during vertex wait\n"
			interveningPath := filepath.Join(dir, "unrelated.txt")

			r := &Runner{
				Config: &cfg,
				Providers: map[string]Executor{
					"codex": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
						return provider.Result{Response: "The request failed to execute.", TokensUsed: 2}
					}),
					"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
						return provider.Result{Response: `{"verdict":"pass","summary":"ok","findings":[]}`, TokensUsed: 2}
					}),
				},
				DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
					if _, ok := req.Questions["complexity"]; ok {
						return semanticResult(semanticTaskAnswers()), nil
					}
					if _, ok := req.Questions["substantive_attempt"]; ok {
						if err := os.WriteFile(interveningPath, []byte(interveningContent), 0o644); err != nil {
							t.Fatalf("write intervening file: %v", err)
						}
						if tc.cancelCtx {
							cancel()
						}
						return semanticResult(map[string]decision2.Answer{"substantive_attempt": semanticNoul(0.05)}), nil
					}
					return semanticResult(map[string]decision2.Answer{}), nil
				}),
			}

			if tc.refine {
				got := r.Refine(ctx, RefineRequest{
					Request: Request{
						Prompt:     "implement feature",
						Provider:   "codex",
						NoFallback: true,
						Dir:        dir,
					},
				})
				if got.OK != tc.wantOK || got.StopReason != tc.wantReason {
					t.Fatalf("Refine() = (OK=%v, StopReason=%q, Err=%q), want (%v, %q)", got.OK, got.StopReason, got.Error, tc.wantOK, tc.wantReason)
				}
				if _, err := os.ReadFile(interveningPath); err != nil {
					t.Fatalf("intervening file missing after Refine (Attempts=%+v, Err=%q): %v", got.Attempts, got.Error, err)
				}
			} else {
				got := r.Run(ctx, Request{
					Prompt:         "implement feature",
					Provider:       "codex",
					NoFallback:     true,
					Dir:            dir,
					rejectDegraded: true,
				})
				if got.OK != tc.wantOK || got.StopReason != tc.wantReason {
					t.Fatalf("Run() = (OK=%v, StopReason=%q, Err=%q), want (%v, %q)", got.OK, got.StopReason, got.Error, tc.wantOK, tc.wantReason)
				}
			}

			data, err := os.ReadFile(interveningPath)
			if err != nil {
				t.Fatalf("intervening file missing after evaluation: %v", err)
			}
			if string(data) != interveningContent {
				t.Fatalf("intervening file = %q, want %q", string(data), interveningContent)
			}
		})
	}
}

func TestUnchangedWorkspaceAfterRolledBackFailover(t *testing.T) {
	for _, tc := range []struct {
		name       string
		refine     bool
		cancelCtx  bool
		wantReason string
	}{
		{name: "Run failover degraded rejection preserves intervening edit", refine: false, cancelCtx: false, wantReason: StopReasonProviderError},
		{name: "Run failover cancellation during evaluation preserves intervening edit", refine: false, cancelCtx: true, wantReason: StopReasonCancelled},
		{name: "Refine failover degraded rejection preserves intervening edit", refine: true, cancelCtx: false, wantReason: StopReasonProviderError},
		{name: "Refine failover cancellation during evaluation preserves intervening edit", refine: true, cancelCtx: true, wantReason: StopReasonCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := workflowRepo(t)
			cfg := semanticTestConfig()
			if tc.refine {
				cfg.Providers = []string{"codex", "agy", "claude"}
			} else {
				cfg.Providers = []string{"codex", "agy"}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			const interveningContent = "saved during vertex wait\n"
			firstAttemptPath := filepath.Join(dir, "first_attempt.txt")
			interveningPath := filepath.Join(dir, "unrelated.txt")

			r := &Runner{
				Config: &cfg,
				Providers: map[string]Executor{
					"codex": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
						if err := os.WriteFile(firstAttemptPath, []byte("dirty from first attempt\n"), 0o644); err != nil {
							t.Fatalf("write first attempt file: %v", err)
						}
						return provider.Result{
							ReturnCode: 1,
							Error:      &provider.Error{Class: quota.AdapterError, Err: errors.New("transient failure")},
						}
					}),
					"agy": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
						return provider.Result{Response: "The request failed to execute.", TokensUsed: 2}
					}),
					"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
						return provider.Result{Response: `{"verdict":"pass","summary":"ok","findings":[]}`, TokensUsed: 2}
					}),
				},
				DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
					if _, ok := req.Questions["complexity"]; ok {
						return semanticResult(semanticTaskAnswers()), nil
					}
					if _, ok := req.Questions["substantive_attempt"]; ok {
						if _, err := os.Stat(firstAttemptPath); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("first_attempt.txt should have been rolled back before failover evaluation, stat err = %v", err)
						}
						if err := os.WriteFile(interveningPath, []byte(interveningContent), 0o644); err != nil {
							t.Fatalf("write intervening file: %v", err)
						}
						if tc.cancelCtx {
							cancel()
							return semanticResult(map[string]decision2.Answer{"substantive_attempt": semanticNoul(0.95)}), nil
						}
						return semanticResult(map[string]decision2.Answer{"substantive_attempt": semanticNoul(0.05)}), nil
					}
					return semanticResult(map[string]decision2.Answer{}), nil
				}),
			}

			if tc.refine {
				got := r.Refine(ctx, RefineRequest{
					Request: Request{
						Prompt:   "implement feature",
						Provider: "codex",
						Dir:      dir,
					},
				})
				if got.OK || got.StopReason != tc.wantReason {
					t.Fatalf("Refine() = (OK=%v, StopReason=%q, Err=%q), want (false, %q)", got.OK, got.StopReason, got.Error, tc.wantReason)
				}
				if len(got.Attempts) != 2 {
					t.Fatalf("Refine() attempts = %d, want 2", len(got.Attempts))
				}
			} else {
				got := r.Run(ctx, Request{
					Prompt:         "implement feature",
					Provider:       "codex",
					Sandbox:        "workspace-write",
					Dir:            dir,
					rejectDegraded: true,
				})
				if got.OK || got.StopReason != tc.wantReason {
					t.Fatalf("Run() = (OK=%v, StopReason=%q, Err=%q), want (false, %q)", got.OK, got.StopReason, got.Error, tc.wantReason)
				}
				if !got.FallbackUsed || len(got.Attempts) != 2 {
					t.Fatalf("Run() FallbackUsed=%v Attempts=%d, want true and 2", got.FallbackUsed, len(got.Attempts))
				}
			}

			if _, err := os.Stat(firstAttemptPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("first_attempt.txt should remain rolled back, stat err = %v", err)
			}
			data, err := os.ReadFile(interveningPath)
			if err != nil {
				t.Fatalf("intervening file missing after failover evaluation: %v", err)
			}
			if string(data) != interveningContent {
				t.Fatalf("intervening file = %q, want %q", string(data), interveningContent)
			}
		})
	}
}

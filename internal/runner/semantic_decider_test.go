package runner

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		"risk_tier": semanticChoice("high", 0.9), "needs_live_web": semanticNoul(0.9),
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
	want.Kind, want.Complexity, want.Archetype, want.RiskTier, want.NeedsLiveWeb = "coding", "complex", "B", "high", true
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
				if len(req.Questions) != 4 || req.Questions["needs_live_web"].Type != "noul" ||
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
		{"check_diff_policy", "policy_flagged", 2, map[string]decision2.Answer{
			"weakened_tests": semanticNoul(1), "unrelated_refactor": semanticNoul(0.9), "secret_or_security_regression": semanticNoul(0),
		}, func(r *Runner, cfg *provider.ModelConfig, req Request) {
			r.checkDiffPolicy(context.Background(), cfg, req, &Response{}, "private diff text")
		}},
		{"calibrate_findings", "demoted", 1, map[string]decision2.Answer{
			"sev_0": semanticChoice("false_positive", 1), "grounded_0": semanticNoul(0),
		}, func(r *Runner, cfg *provider.ModelConfig, req Request) {
			r.calibrateFindings(context.Background(), cfg, req, &Response{}, "private diff text", "medium", []Finding{{Severity: "medium", Title: "private finding title"}}, 0)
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
		{name: "high below threshold", choice: "high", confidence: 0.84, want: ""},
		{name: "high at threshold", choice: "high", confidence: 0.85, want: "high"},
		{name: "medium at 0.70", choice: "medium", confidence: 0.70, want: "medium"},
		{name: "low at 0.70", choice: "low", confidence: 0.70, want: "low"},
		{name: "medium below 0.70", choice: "medium", confidence: 0.69, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			cfg := semanticTestConfig()
			r := &Runner{DecisionClient: decisionEvaluatorFunc(func(_ context.Context, _ decision2.Request) (decision2.Response, error) {
				answers := semanticTaskAnswers()
				answers["risk_tier"] = semanticChoice(tc.choice, tc.confidence)
				return semanticResult(answers), nil
			})}
			out := Response{}
			got := r.classifySemantic(context.Background(), &cfg, Request{Prompt: "p"}, router.Task{}, &out)
			if got.RiskTier != tc.want {
				t.Errorf("risk tier = %q, want %q", got.RiskTier, tc.want)
			}
		})
	}
}

func TestRefineHighRiskSimpleSkipsDeepCritic(t *testing.T) {
	for _, tc := range []struct{ complexity, want string }{
		{"simple", "balanced"},
		{"medium", "deep"},
	} {
		t.Run(tc.complexity, func(t *testing.T) {
			t.Setenv(decisionEnv, "")
			cfg := semanticTestConfig()
			r := &Runner{Config: &cfg, DecisionClient: decisionEvaluatorFunc(func(_ context.Context, _ decision2.Request) (decision2.Response, error) {
				answers := semanticTaskAnswers()
				answers["complexity"] = semanticChoice(tc.complexity, 0.9)
				answers["risk_tier"] = semanticChoice("high", 0.9)
				return semanticResult(answers), nil
			})}
			s := refinement{runner: r, req: RefineRequest{Request: Request{Prompt: "Implement concurrent persistence", Sandbox: "workspace-write"}}}
			if _, ok := s.validateAndNormalize(context.Background()); !ok || s.criticTier != tc.want {
				t.Fatalf("normalized = %v, critic tier = %q, want %q", ok, s.criticTier, tc.want)
			}
		})
	}
}

func TestCalibrateFindings(t *testing.T) {
	for _, tc := range []struct {
		name, original, label, env string
		conf, grounded, scope      float64
		round                      int
		demote, failed, missing    bool
	}{
		{name: "false positive", original: "medium", label: "false_positive", conf: 0.80, grounded: 0.24, demote: true},
		{name: "nit", original: "high", label: "nit", conf: 0.9, grounded: 0.1, demote: true},
		{name: "genuine bug", original: "high", label: "high", conf: 0.99, grounded: 0.99},
		{name: "grounding threshold is strict", original: "medium", label: "nit", conf: 0.99, grounded: 0.25},
		{name: "uncertain severity", original: "medium", label: "nit", conf: 0.79, grounded: 0.1},
		{name: "scope creep", original: "medium", label: "medium", conf: 0.7, grounded: 0.8, scope: 0.85, round: 1, demote: true},
		{name: "scope creep severity veto", original: "medium", label: "critical", conf: 0.7, scope: 0.99, round: 1},
		{name: "scope creep high graded low", original: "high", label: "low", conf: 0.80, grounded: 0.8, scope: 0.85, round: 1, demote: true},
		{name: "scope creep high graded nit", original: "high", label: "nit", conf: 0.9, grounded: 0.8, scope: 0.9, round: 1, demote: true},
		{name: "scope creep high graded false positive", original: "high", label: "false_positive", conf: 0.9, grounded: 0.8, scope: 0.9, round: 1, demote: true},
		{name: "scope creep high graded medium", original: "high", label: "medium", conf: 0.9, grounded: 0.8, scope: 0.99, round: 1},
		{name: "scope creep high graded high", original: "high", label: "high", conf: 0.9, grounded: 0.8, scope: 0.99, round: 1},
		{name: "scope creep high graded critical", original: "high", label: "critical", conf: 0.9, grounded: 0.8, scope: 0.99, round: 1},
		{name: "scope creep high below confidence threshold", original: "high", label: "low", conf: 0.79, grounded: 0.8, scope: 0.99, round: 1},
		{name: "scope creep high below scope threshold", original: "high", label: "low", conf: 0.9, grounded: 0.8, scope: 0.84, round: 1},
		{name: "scope creep high ignored in initial round", original: "high", label: "low", conf: 0.9, grounded: 0.8, scope: 0.99},
		{name: "scope creep initial round ignored", original: "medium", label: "medium", scope: 0.99},
		{name: "below gate", original: "low"},
		{name: "empty report"},
		{name: "error", original: "medium", failed: true},
		{name: "missing grounding", original: "medium", label: "nit", conf: 0.99, missing: true},
		{name: "CLI-only", original: "medium", env: "codex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(decisionEnv, tc.env)
			cfg := semanticTestConfig()
			var findings []Finding
			if tc.original != "" {
				findings = []Finding{{ID: "note", Severity: "nit"}, {ID: "F1", Severity: tc.original, Title: "Concrete report"}}
			}
			calls := 0
			r := &Runner{DecisionClient: decisionEvaluatorFunc(func(ctx context.Context, req decision2.Request) (decision2.Response, error) {
				calls++
				assertVertexDecisionRequest(t, ctx, req, 3*time.Second, "objective", "diff", "findings")
				wantQuestions := 2
				if tc.round > 0 {
					wantQuestions++
				}
				if len(req.Questions) != wantQuestions || req.Questions["sev_1"].Type != "choice" || req.Questions["grounded_1"].Type != "noul" ||
					!strings.Contains(req.Input.(string), "[truncated]") {
					t.Fatalf("unexpected calibration questions: %v", req.Questions)
				}
				if tc.failed {
					return decision2.Response{}, errors.New("offline")
				}
				answers := map[string]decision2.Answer{"sev_1": semanticChoice(tc.label, tc.conf)}
				if !tc.missing {
					answers["grounded_1"] = semanticNoul(tc.grounded)
				}
				if tc.round > 0 {
					answers["scope_creep_1"] = semanticNoul(tc.scope)
				}
				return semanticResult(answers), nil
			})}
			var out Response
			got := r.calibrateFindings(context.Background(), &cfg, Request{Prompt: "fix"}, &out, strings.Repeat("x", decisionDiffLimit+10), "medium", findings, tc.round)
			wantSeverity := tc.original
			if tc.demote {
				wantSeverity = "nit"
				if len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "F1") || !strings.Contains(out.Warnings[0], "Concrete report") {
					t.Errorf("missing audit warning: %v", out.Warnings)
				}
			} else if len(out.Warnings) != 0 {
				t.Errorf("unexpected warnings: %v", out.Warnings)
			}
			if len(got) != len(findings) || len(got) > 0 && (got[0] != findings[0] || got[1].Severity != wantSeverity || findings[1].Severity != tc.original) {
				t.Errorf("calibration = %+v, want severity %q and original unmodified", got, wantSeverity)
			}
			wantCalls, wantTokens := 0, 0
			if tc.original != "" && tc.original != "low" && tc.env == "" {
				wantCalls = 1
				if !tc.failed {
					wantTokens = 12
				}
			}
			if calls != wantCalls {
				t.Errorf("calls = %d, want %d", calls, wantCalls)
			}
			assertSemanticUsage(t, out, wantTokens)
		})
	}
}

func TestCalibrateReviewGate(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	t.Setenv(decisionEnv, "")
	cfg := semanticTestConfig()
	r := &Runner{Config: &cfg, Providers: map[string]Executor{
		"codex": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
			return provider.Result{Response: revision}
		}),
	}, DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
		if _, ok := req.Questions["kind"]; ok {
			return semanticResult(semanticTaskAnswers()), nil
		}
		if !strings.Contains(req.Input.(string), "diff --git a/main.go b/main.go") {
			t.Fatalf("calibration missing git diff: %v", req.Input)
		}
		return semanticResult(map[string]decision2.Answer{
			"sev_0": semanticChoice("false_positive", 0.95), "grounded_0": semanticNoul(0.1),
		}), nil
	})}
	got := r.Review(context.Background(), ReviewRequest{GitDiff: true, Request: Request{Dir: workflowRepo(t), Prompt: "review", Provider: "codex"}})
	if !got.OK || got.ActionableCount != 0 || got.TokensUsed != 24 || got.Verdict != "PASS" ||
		len(got.Findings) != 1 || got.Findings[0].Severity != "nit" || got.Reports[0].Findings[0].Severity != "high" {
		t.Fatalf("calibrated review = %+v", got)
	}
}

func TestCalibrateReviewSkipsEmptyDiff(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	t.Setenv(decisionEnv, "")
	cfg := semanticTestConfig()
	r := &Runner{Config: &cfg, Providers: map[string]Executor{
		"codex": executorFunc(func(context.Context, provider.Request) provider.Result {
			return provider.Result{Response: revision}
		}),
	}, DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
		if _, ok := req.Questions["kind"]; !ok {
			t.Fatalf("unexpected decision without a diff: %v", req.Questions)
		}
		return semanticResult(semanticTaskAnswers()), nil
	})}
	got := r.Review(context.Background(), ReviewRequest{Request: Request{Dir: workflowRepo(t), Prompt: "review", Provider: "codex"}})
	if got.OK || got.StopReason != "unresolved_findings" || got.ActionableCount != 1 || got.TokensUsed != 12 ||
		len(got.Findings) != 1 || len(got.Reports) != 1 || len(got.Reports[0].Findings) != 1 ||
		got.Findings[0] != got.Reports[0].Findings[0] || got.Findings[0].Severity != "high" {
		t.Fatalf("review without diff = %+v", got)
	}
	var out Response
	findings := r.calibrateFindings(t.Context(), &cfg, Request{Prompt: "review"}, &out, " \n\t", "medium", got.Findings, 0)
	if len(findings) != 1 || findings[0] != got.Findings[0] || out.TokensUsed != 0 {
		t.Fatalf("calibration with whitespace-only diff = %+v, usage = %d", findings, out.TokensUsed)
	}
}

func TestDiffPolicyCriticContext(t *testing.T) {
	t.Setenv("OMNI_LOCK_DIR", t.TempDir())
	for _, tc := range []struct {
		name                  string
		failed, malformed     bool
		wantNote, wantWarning bool
	}{
		{name: "both signals at threshold", wantNote: true, wantWarning: true},
		{name: "transport error", failed: true},
		{name: "incomplete answers", malformed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := semanticTestConfig()
			dir := workflowRepo(t)
			var policyCalls, criticCalls, calibrationCalls int
			r := &Runner{Config: &cfg, Providers: map[string]Executor{
				"claude": executorFunc(func(_ context.Context, _ provider.Request) provider.Result {
					if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n// changed\n"), 0644); err != nil {
						t.Fatal(err)
					}
					return provider.Result{Response: "Built", TokensUsed: 2}
				}),
				"codex": executorFunc(func(_ context.Context, req provider.Request) provider.Result {
					criticCalls++
					if got := strings.Contains(req.Prompt, "<PolicyGuardSignals nonce="); got != tc.wantNote {
						t.Errorf("critic policy note present = %v, want %v", got, tc.wantNote)
					}
					if tc.wantNote && (!strings.Contains(req.Prompt, "weakened_tests") || !strings.Contains(req.Prompt, "secret_or_security_regression") ||
						strings.Contains(req.Prompt, "unrelated_refactor") || strings.Contains(req.Prompt, "injected_key")) {
						t.Errorf("incorrect policy signals in critic prompt: %s", req.Prompt)
					}
					if tc.wantNote {
						return provider.Result{Response: revision, TokensUsed: 3}
					}
					return provider.Result{Response: approval, TokensUsed: 3}
				}),
			}, DecisionClient: decisionEvaluatorFunc(func(ctx context.Context, req decision2.Request) (decision2.Response, error) {
				if _, ok := req.Questions["kind"]; ok {
					return semanticResult(semanticTaskAnswers()), nil
				}
				if _, ok := req.Questions["sev_0"]; ok {
					calibrationCalls++
					return semanticResult(map[string]decision2.Answer{
						"sev_0": semanticChoice("false_positive", 0.95), "grounded_0": semanticNoul(0.1),
					}), nil
				}
				policyCalls++
				assertVertexDecisionRequest(t, ctx, req, 3*time.Second, "objective", "diff")
				if len(req.Questions) != 3 || criticCalls != 0 || !strings.Contains(req.Input.(string), "+// changed") {
					t.Errorf("bad diff policy request or phase ordering: %v", req.Questions)
				}
				switch {
				case tc.failed:
					return decision2.Response{}, errors.New("offline")
				case tc.malformed:
					return semanticResult(map[string]decision2.Answer{"weakened_tests": semanticNoul(0.99)}), nil
				default:
					return semanticResult(map[string]decision2.Answer{
						"weakened_tests": semanticNoul(0.85), "unrelated_refactor": semanticNoul(0.84),
						"secret_or_security_regression": semanticNoul(0.99), "injected_key": semanticNoul(1),
					}), nil
				}
			})}
			got := r.Refine(context.Background(), RefineRequest{
				Request: Request{Prompt: "fix", Dir: dir, Provider: "claude"}, CriticModel: cfg.ProviderModels["codex"].DefaultModel,
			})
			wantTokens := 29
			switch {
			case tc.wantNote:
				wantTokens = 41
				if calibrationCalls != 1 || len(got.Findings) != 1 || got.Findings[0].Severity != "nit" ||
					got.ActionableCount != 0 || !strings.Contains(strings.Join(got.Warnings, "\n"), "demoted") {
					t.Errorf("post-critic calibration calls=%d response=%+v", calibrationCalls, got)
				}
			case tc.failed:
				wantTokens = 17
			}
			if !got.OK || got.TokensUsed != wantTokens || policyCalls != 1 || criticCalls != 1 ||
				strings.Contains(strings.Join(got.Warnings, "\n"), "secret or security regression") != tc.wantWarning {
				t.Fatalf("policy calls=%d critic calls=%d response=%+v", policyCalls, criticCalls, got)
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
		if _, ok := req.Questions["kind"]; ok {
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
		if _, ok := req.Questions["kind"]; ok {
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
			if _, ok := req.Questions["kind"]; !ok {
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

func TestCalibrateSkipsNitFindings(t *testing.T) {
	cfg := semanticTestConfig()
	var asked map[string]decision2.Question
	r := &Runner{DecisionClient: decisionEvaluatorFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
		asked = req.Questions
		return semanticResult(map[string]decision2.Answer{"sev_1": semanticChoice("low", 0.9), "grounded_1": semanticNoul(0.9)}), nil
	})}
	findings := []Finding{{ID: "n", Severity: "nit"}, {ID: "l", Severity: "low"}}
	var out Response
	got := r.calibrateFindings(context.Background(), &cfg, Request{Prompt: "fix"}, &out, "diff", "nit", findings, 0)
	if len(asked) != 2 || asked["sev_0"].Type != "" || asked["sev_1"].Type != "choice" || len(got) != 2 {
		t.Fatalf("questions = %v, findings = %+v", asked, got)
	}
}

func TestRouteSnapshotsQuotaAfterSemanticClassification(t *testing.T) {
	cfg := semanticTestConfig()
	store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	r := &Runner{
		Config: &cfg,
		Store:  store,
		DecisionClient: decisionEvaluatorFunc(func(ctx context.Context, req decision2.Request) (decision2.Response, error) {
			if _, ok := req.Questions["kind"]; !ok {
				return decision2.Response{}, errors.New("unexpected decision request")
			}
			// Simulate a concurrent workflow recording a cooldown during the Vertex call.
			if err := store.Record(ctx, "claude", "claude-sonnet-5-5", quota.RateLimited, "", time.Now()); err != nil {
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
			if _, ok := req.Questions["kind"]; ok {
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
					if _, ok := req.Questions["kind"]; ok {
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
					if _, ok := req.Questions["kind"]; ok {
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

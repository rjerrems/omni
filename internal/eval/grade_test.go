package eval

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/decision2"
	"github.com/rjerrems/omni/internal/runner"
)

type judgeFunc func(context.Context, decision2.Request) (decision2.Response, error)

func (f judgeFunc) Evaluate(ctx context.Context, req decision2.Request) (decision2.Response, error) {
	return f(ctx, req)
}

func noulAnswers(values map[string]float64) decision2.Response {
	answers := make(map[string]decision2.Answer, len(values))
	for key, v := range values {
		answers[key] = decision2.Answer{Type: "noul", Noul: v, Confidence: 0.9}
	}
	return decision2.Response{Answers: answers}
}

func TestGradeReviewWithJudge(t *testing.T) {
	task := Task{ID: "r", Track: "T3", ExpectedDefects: []ExpectedDefect{
		{ID: "d0", File: "a.go", Keywords: []string{"race"}},
		{ID: "d1", File: "b.go", Keywords: []string{"leak"}},
	}}
	findings := []runner.Finding{
		{ID: "f0", Severity: "high", File: "a.go", Title: "Unsynchronized concurrent access", Trigger: "two goroutines write"},
		{ID: "f1", Severity: "high", File: "b.go", Title: "Handle never closed", Trigger: "early return"},
		{ID: "f2", Severity: "low", File: "b.go", Title: "resource leak", Trigger: "too low"},
	}
	for _, tc := range []struct {
		name      string
		judge     SemanticJudge
		wantCalls int
		wantMatch int
		wantMiss  []string
	}{
		{name: "no judge", wantMatch: 0, wantMiss: []string{"d0", "d1"}},
		{name: "paraphrase recall", wantCalls: 1, wantMatch: 2, judge: judgeFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
			return noulAnswers(map[string]float64{"defect_0": 0.7, "defect_1": 0.95}), nil
		})},
		{name: "below threshold", wantCalls: 1, wantMatch: 1, wantMiss: []string{"d0"}, judge: judgeFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
			return noulAnswers(map[string]float64{"defect_0": 0.69, "defect_1": 0.8}), nil
		})},
		{name: "fail open on error", wantCalls: 1, wantMiss: []string{"d0", "d1"}, judge: judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
			return decision2.Response{}, errors.New("offline")
		})},
		{name: "fail open on missing answers", wantCalls: 1, wantMiss: []string{"d0", "d1"}, judge: judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
			return decision2.Response{Answers: map[string]decision2.Answer{}}, nil
		})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			judge := tc.judge
			if judge != nil {
				inner := judge
				judge = judgeFunc(func(ctx context.Context, req decision2.Request) (decision2.Response, error) {
					calls++
					if len(req.Questions) != 2 {
						t.Errorf("questions = %d, want one batched call with 2", len(req.Questions))
					}
					return inner.Evaluate(ctx, req)
				})
			}
			rec := GradeReviewWithJudge(context.Background(), judge, task, ArmResult{OK: true, Findings: findings})
			if calls != tc.wantCalls || rec.Review.MatchedCount != tc.wantMatch || len(rec.Review.MissedIDs) != len(tc.wantMiss) {
				t.Fatalf("calls=%d grade=%+v", calls, rec.Review)
			}
			for i, id := range tc.wantMiss {
				if rec.Review.MissedIDs[i] != id {
					t.Errorf("missed = %v, want %v", rec.Review.MissedIDs, tc.wantMiss)
				}
			}
		})
	}
}

func TestGradeReviewSemanticSkipsIneligibleAndDeterministic(t *testing.T) {
	task := Task{ID: "r", Track: "T3", ExpectedDefects: []ExpectedDefect{{ID: "d0", File: "a.go", Keywords: []string{"race"}}}}
	judge := judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
		t.Fatal("judge must not be called")
		return decision2.Response{}, nil
	})
	// Deterministic match: no judge call.
	rec := GradeReviewWithJudge(context.Background(), judge, task, ArmResult{OK: true, Findings: []runner.Finding{{Severity: "high", File: "a.go", Title: "data race"}}})
	if rec.Review.MatchedCount != 1 {
		t.Errorf("deterministic grade = %+v", rec.Review)
	}
	// Wrong file or severity below gate: no eligible finding, no judge call.
	rec = GradeReviewWithJudge(context.Background(), judge, task, ArmResult{OK: true, Findings: []runner.Finding{
		{Severity: "high", File: "other.go", Title: "x"}, {Severity: "low", File: "a.go", Title: "y"}}})
	if rec.Review.MatchedCount != 0 {
		t.Errorf("ineligible grade = %+v", rec.Review)
	}
}

func TestGradeReviewKeywordlessDefect(t *testing.T) {
	task := Task{ID: "r", Track: "T3", ExpectedDefects: []ExpectedDefect{{ID: "d0", File: "a.go", Description: "missing lock"}}}
	armRes := ArmResult{OK: true, Findings: []runner.Finding{{Severity: "high", File: "a.go", Title: "unrelated"}}}
	for _, tc := range []struct {
		name  string
		judge SemanticJudge
		want  int
	}{
		{"no judge keeps legacy match", nil, 1},
		{"below threshold rejects", judgeFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
			if !strings.Contains(req.Questions["defect_0"].Instructions, "missing lock") {
				t.Errorf("description missing from question")
			}
			return noulAnswers(map[string]float64{"defect_0": 0.2}), nil
		}), 0},
		{"error keeps legacy match", judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
			return decision2.Response{}, errors.New("offline")
		}), 1},
	} {
		if got := GradeReviewWithJudge(context.Background(), tc.judge, task, armRes).Review.MatchedCount; got != tc.want {
			t.Errorf("%s: matched = %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestGradeResearchWithJudge(t *testing.T) {
	task := Task{ID: "t", Track: "T5", Prompt: "compare caching strategies", Checklist: []ChecklistItem{
		{ID: "ttl", Description: "mentions expiry", MustMatch: []string{"time-to-live"}},
		{ID: "bad", Description: "no vendor claims", MustMatch: []string{"cache"}, MustNotMatch: []string{"guaranteed"}},
	}}
	armRes := ArmResult{OK: true, Response: "Entries expire after a fixed lifetime in the cache. Performance is guaranteed."}
	errJudge := judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
		return decision2.Response{}, errors.New("offline")
	})
	for _, tc := range []struct {
		name       string
		judge      SemanticJudge
		wantPassed int
		wantFailed []string
		wantLeak   bool
		wantPass   bool
		judged     bool
	}{
		{name: "deterministic", wantPassed: 0, wantFailed: []string{"ttl", "bad"}},
		{name: "semantic pass with hard must_not violation", judged: true, wantPassed: 1, wantFailed: []string{"bad"},
			judge: judgeFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
				if len(req.Questions) != 3 || req.Questions["domain_leakage"].Type != "noul" {
					t.Errorf("questions = %v", req.Questions)
				}
				return noulAnswers(map[string]float64{"item_0": 0.9, "item_1": 0.9, "domain_leakage": 0.1}), nil
			})},
		{name: "semantic fail", judged: true, wantPassed: 0, wantFailed: []string{"ttl", "bad"},
			judge: judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				return noulAnswers(map[string]float64{"item_0": 0.2, "item_1": 0.3, "domain_leakage": 0.1}), nil
			})},
		{name: "domain leakage", judged: true, wantPassed: 1, wantFailed: []string{"bad"}, wantLeak: true,
			judge: judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				return noulAnswers(map[string]float64{"item_0": 0.9, "item_1": 0.1, "domain_leakage": 0.8}), nil
			})},
		{name: "fail open", wantPassed: 0, wantFailed: []string{"ttl", "bad"}, judge: errJudge},
		{name: "empty answers", wantFailed: []string{"ttl", "bad"},
			judge: judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				return noulAnswers(nil), nil
			})},
		{name: "malformed and unrequested answers", wantFailed: []string{"ttl", "bad"},
			judge: judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				return decision2.Response{Answers: map[string]decision2.Answer{
					"item_0":         {Type: "choice", Noul: 1},
					"item_1":         {Type: "noul", Noul: 1.1},
					"domain_leakage": {Type: "noul", Noul: -0.1},
					"unrequested":    {Type: "noul", Noul: 1},
				}}, nil
			})},
		{name: "valid leakage answer only", judged: true, wantFailed: []string{"ttl", "bad"},
			judge: judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				return noulAnswers(map[string]float64{"domain_leakage": 0.1}), nil
			})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := GradeResearchWithJudge(context.Background(), tc.judge, task, armRes, nil, true)
			g := rec.Research
			if g.ChecklistPassed != tc.wantPassed || len(g.FailedItems) != len(tc.wantFailed) || g.SemanticJudged != tc.judged ||
				g.SemanticLeakage != tc.wantLeak || (len(g.DomainLeakage) > 0) != tc.wantLeak || rec.Passed {
				t.Fatalf("grade = %+v passed=%v", g, rec.Passed)
			}
			for i, id := range tc.wantFailed {
				if g.FailedItems[i] != id {
					t.Errorf("failed = %v, want %v", g.FailedItems, tc.wantFailed)
				}
			}
		})
	}

	t.Run("semantic rejection isolated", func(t *testing.T) {
		clean := ArmResult{OK: true, Response: "Each time-to-live entry is kept in the cache."}
		if rec := GradeResearch(context.Background(), task, clean, nil, true); !rec.Passed {
			t.Fatalf("deterministic baseline must pass: %+v", rec.Research)
		}
		for _, tc := range []struct {
			name   string
			scores map[string]float64
			failed int
			leak   bool
		}{
			{"negative checklist", map[string]float64{"item_0": 0.2, "item_1": 0.9, "domain_leakage": 0.0}, 1, false},
			{"leakage only", map[string]float64{"item_0": 0.9, "item_1": 0.9, "domain_leakage": 0.9}, 0, true},
		} {
			judge := judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
				return noulAnswers(tc.scores), nil
			})
			rec := GradeResearchWithJudge(context.Background(), judge, task, clean, nil, true)
			if rec.Passed || len(rec.Research.FailedItems) != tc.failed || rec.Research.SemanticLeakage != tc.leak {
				t.Errorf("%s: grade = %+v passed=%v", tc.name, rec.Research, rec.Passed)
			}
		}
	})

	t.Run("deadline bounds judge", func(t *testing.T) {
		old := semanticTimeoutOverride
		semanticTimeoutOverride = 10 * time.Millisecond
		defer func() { semanticTimeoutOverride = old }()
		judge := judgeFunc(func(ctx context.Context, _ decision2.Request) (decision2.Response, error) {
			<-ctx.Done()
			return decision2.Response{}, ctx.Err()
		})
		rec := GradeResearchWithJudge(context.Background(), judge, task, armRes, nil, true)
		if rec.Research.SemanticJudged {
			t.Errorf("stalled judge must fall back: %+v", rec.Research)
		}
	})

	t.Run("full report reaches judge", func(t *testing.T) {
		big := ArmResult{OK: true, Response: strings.Repeat("x", 200<<10) + " TAIL-EVIDENCE"}
		seen := false
		judge := judgeFunc(func(_ context.Context, req decision2.Request) (decision2.Response, error) {
			input, _ := req.Input.(string)
			seen = strings.Contains(input, "TAIL-EVIDENCE")
			return noulAnswers(map[string]float64{"item_0": 0.9, "item_1": 0.9, "domain_leakage": 0}), nil
		})
		GradeResearchWithJudge(context.Background(), judge, task, big, nil, true)
		if !seen {
			t.Error("judge input omitted report tail")
		}
	})

	t.Run("all semantic pass", func(t *testing.T) {
		clean := ArmResult{OK: true, Response: "Entries expire after a fixed lifetime in the cache."}
		judge := judgeFunc(func(context.Context, decision2.Request) (decision2.Response, error) {
			return noulAnswers(map[string]float64{"item_0": 0.8, "item_1": 0.8, "domain_leakage": 0.0}), nil
		})
		rec := GradeResearchWithJudge(context.Background(), judge, task, clean, nil, true)
		if !rec.Passed || rec.Research.ChecklistPassed != 2 {
			t.Errorf("grade = %+v passed=%v", rec.Research, rec.Passed)
		}
	})
}

func TestGradeBackwardCompatible(t *testing.T) {
	task := Task{ID: "t", Track: "T5", Checklist: []ChecklistItem{{ID: "a", MustMatch: []string{"evidence"}}}}
	rec := GradeResearch(context.Background(), task, ArmResult{OK: true, Response: "Evidence"}, nil, true)
	if !rec.Passed || rec.Research.SemanticJudged {
		t.Errorf("GradeResearch = %+v", rec)
	}
}

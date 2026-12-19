package eval

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/rjerrems/omni/internal/decision2"
	"github.com/rjerrems/omni/internal/runner"
)

// SemanticJudge answers batched Vertex Decisions questions. *decision2.Client satisfies it.
type SemanticJudge interface {
	Evaluate(ctx context.Context, request decision2.Request) (decision2.Response, error)
}

const (
	semanticThreshold  = 0.70
	semanticTimeout    = 2 * time.Minute
	semanticInputMax   = 900 << 10
	semanticFieldLimit = 2 << 10
)

// semanticTimeoutOverride bounds each judge batch; tests shorten it.
var semanticTimeoutOverride = semanticTimeout

func truncateSemantic(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut] + " [truncated]"
}

// semanticNoul evaluates a batch and returns only well-formed noul answers.
// It returns nil on any error so callers fail open to deterministic grading.
func semanticNoul(ctx context.Context, judge SemanticJudge, input string, questions map[string]decision2.Question) map[string]float64 {
	if judge == nil || len(questions) == 0 || len(questions) > decision2.MaxQuestions || ctx.Err() != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, semanticTimeoutOverride)
	defer cancel()
	resp, err := judge.Evaluate(ctx, decision2.Request{Input: input, Questions: questions})
	if err != nil {
		return nil
	}
	scores := make(map[string]float64, len(questions))
	for key := range questions {
		a, ok := resp.Answers[key]
		if ok && a.Type == "noul" && a.Noul >= 0 && a.Noul <= 1 {
			scores[key] = a.Noul
		}
	}
	if len(scores) == 0 {
		return nil
	}
	return scores
}

type semanticFinding struct {
	Index       int    `json:"index"`
	File        string `json:"file"`
	Severity    string `json:"severity"`
	Title       string `json:"title"`
	Trigger     string `json:"trigger"`
	Remediation string `json:"remediation"`
}

// semanticReviewMatches reports which unmatched defect indices are semantically identified by
// a severity/file-eligible finding. Defects with no eligible finding are never sent.
func semanticReviewMatches(ctx context.Context, judge SemanticJudge, task Task, findings []runner.Finding, minRank int, unmatched []int) map[int]bool {
	if judge == nil || len(unmatched) == 0 {
		return nil
	}
	questions := make(map[string]decision2.Question)
	used := make(map[int]bool)
	for _, di := range unmatched {
		defect := task.ExpectedDefects[di]
		rank := severityRank(defect.MinSeverity, minRank)
		var eligible []int
		for fi, f := range findings {
			if severityRank(f.Severity, -1) >= rank && matchesReviewFile(defect.File, f.File) {
				eligible = append(eligible, fi)
			}
		}
		if len(eligible) == 0 {
			continue
		}
		for _, fi := range eligible {
			used[fi] = true
		}
		desc, _ := json.Marshal(map[string]any{"id": defect.ID, "file": defect.File, "keywords": defect.Keywords, "description": defect.Description})
		ids, _ := json.Marshal(eligible)
		questions[fmt.Sprintf("defect_%d", di)] = decision2.NoulQuestion(
			fmt.Sprintf("Does any finding among the indices %s identify the same underlying defect as this expected defect: %s? Paraphrases count; unrelated issues do not.", ids, desc),
			"A listed finding identifies the expected defect", "No listed finding identifies the expected defect")
	}
	if len(questions) == 0 {
		return nil
	}
	var list []semanticFinding
	for fi, f := range findings {
		if used[fi] {
			list = append(list, semanticFinding{fi, f.File, f.Severity,
				truncateSemantic(f.Title, semanticFieldLimit), truncateSemantic(f.Trigger, semanticFieldLimit), truncateSemantic(f.Remediation, semanticFieldLimit)})
		}
	}
	data, err := json.Marshal(map[string]any{"findings": list})
	if err != nil {
		return nil
	}
	scores := semanticNoul(ctx, judge, string(data), questions)
	matched := make(map[int]bool)
	for _, di := range unmatched {
		if s, ok := scores[fmt.Sprintf("defect_%d", di)]; ok {
			matched[di] = s >= semanticThreshold
		}
	}
	return matched
}

// semanticResearch grades the report against the checklist and off-topic leakage in one call.
// passed[i] is only meaningful when judged[i] is true; leakage only when leakJudged.
func semanticResearch(ctx context.Context, judge SemanticJudge, task Task, response string) (passed, judged []bool, leakage, leakJudged bool) {
	if judge == nil {
		return nil, nil, false, false
	}
	questions := make(map[string]decision2.Question, len(task.Checklist)+1)
	for i, item := range task.Checklist {
		criteria, _ := json.Marshal(map[string]any{"id": item.ID, "description": item.Description, "must_match": item.MustMatch, "must_not_match": item.MustNotMatch})
		questions[fmt.Sprintf("item_%d", i)] = decision2.NoulQuestion(
			"Does the report satisfy this checklist item semantically (paraphrases of must_match count; any must_not_match content fails it)? "+string(criteria),
			"The report satisfies the checklist item", "The report omits or contradicts the checklist item")
	}
	questions["domain_leakage"] = decision2.NoulQuestion(
		"Does the report include off-topic boilerplate leaked from unrelated domains that the task prompt did not request?",
		"Off-topic leaked content is present", "The report stays on the requested topic")
	input, err := json.Marshal(map[string]string{"task_prompt": task.Prompt, "report": response})
	if err != nil || len(input) > semanticInputMax {
		return nil, nil, false, false
	}
	scores := semanticNoul(ctx, judge, string(input), questions)
	if scores == nil {
		return nil, nil, false, false
	}
	passed, judged = make([]bool, len(task.Checklist)), make([]bool, len(task.Checklist))
	for i := range task.Checklist {
		if s, ok := scores[fmt.Sprintf("item_%d", i)]; ok {
			judged[i], passed[i] = true, s >= semanticThreshold
		}
	}
	s, ok := scores["domain_leakage"]
	return passed, judged, s >= semanticThreshold, ok
}

package runs

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestFormatReportRefineCoverageAndCriticNotes(t *testing.T) {
	payload, err := json.Marshal(map[string]any{
		"ok":                  true,
		"returncode":          0,
		"stop_reason":         "converged",
		"duration_s":          4.25,
		"tokens_used":         250,
		"builder":             "claude",
		"builder_model":       "claude-sonnet-4-6",
		"critic":              "codex",
		"critic_model":        "gpt-6.2-sol",
		"rounds_completed":    1,
		"max_rounds":          2,
		"actionable_count":    0,
		"test_files_modified": []string{"pkg/a_test.go", "pkg/b_test.go"},
		"warnings":            []string{"modified test file(s) not referenced by --verify: pkg/b_test.go"},
		"reports": []map[string]any{
			{
				"provider":         "codex",
				"model":            "gpt-6.2-sol",
				"verdict":          "revise",
				"summary":          "earlier round summary should be omitted",
				"unverified_areas": []string{"older unverified area"},
			},
			{
				"provider":         "codex",
				"model":            "gpt-6.2-sol",
				"verdict":          "approve",
				"summary":          "latest critic summary",
				"unverified_areas": []string{"pkg/b_test.go not run by --verify", "manual UI check"},
			},
		},
	})
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}

	out, err := FormatReport(Record{RunID: "refine-1", Command: "refine", Payload: payload}, "", "all")
	if err != nil {
		t.Fatalf("FormatReport: %v", err)
	}

	wantContains := []string{
		"Test Files Modified: pkg/a_test.go, pkg/b_test.go",
		"Warning: modified test file(s) not referenced by --verify: pkg/b_test.go",
		"Summary: latest critic summary",
		"Unverified Areas: pkg/b_test.go not run by --verify, manual UI check",
	}
	for _, want := range wantContains {
		if !strings.Contains(out, want) {
			t.Errorf("FormatReport output missing %q:\n%s", want, out)
		}
	}

	wantOmits := []string{
		"earlier round summary should be omitted",
		"older unverified area",
	}
	for _, omit := range wantOmits {
		if strings.Contains(out, omit) {
			t.Errorf("FormatReport output unexpectedly contains %q:\n%s", omit, out)
		}
	}
}

func TestFormatReportReviewVerdict(t *testing.T) {
	makeFindings := func(n int) []map[string]any {
		out := make([]map[string]any, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, map[string]any{
				"id":          "f1",
				"severity":    "low",
				"category":    "style",
				"file":        "a.go",
				"line":        1,
				"title":       "minor note",
				"trigger":     "t",
				"remediation": "r",
			})
		}
		return out
	}

	for _, tc := range []struct {
		name        string
		payload     map[string]any
		wantVerdict string
	}{
		{
			name: "PASS with below-gate findings and min_severity",
			payload: map[string]any{
				"ok":               true,
				"returncode":       0,
				"stop_reason":      "ok",
				"verdict":          "PASS",
				"actionable_count": 0,
				"min_severity":     "medium",
				"findings":         makeFindings(3),
			},
			wantVerdict: "Verdict: PASS (3 below medium gate) | Actionable: 0",
		},
		{
			name: "legacy saved run with REJECT and zero actionable",
			payload: map[string]any{
				"ok":               true,
				"returncode":       0,
				"stop_reason":      "ok",
				"verdict":          "REJECT",
				"actionable_count": 0,
				"findings":         makeFindings(2),
			},
			wantVerdict: "Verdict: PASS (2 below gate) | Actionable: 0",
		},
		{
			name: "failed saved run with a legacy PASS verdict",
			payload: map[string]any{
				"ok":               false,
				"returncode":       4,
				"stop_reason":      "max_tokens",
				"verdict":          "PASS",
				"actionable_count": 0,
				"min_severity":     "medium",
				"findings":         makeFindings(1),
			},
			wantVerdict: "Verdict: PASS | Actionable: 0",
		},
		{
			name: "REJECT with actionable findings",
			payload: map[string]any{
				"ok":               false,
				"returncode":       4,
				"stop_reason":      "unresolved_findings",
				"verdict":          "REJECT",
				"actionable_count": 1,
				"min_severity":     "medium",
				"findings":         makeFindings(1),
			},
			wantVerdict: "Verdict: REJECT | Actionable: 1",
		},
		{
			name: "APPROVE with zero findings",
			payload: map[string]any{
				"ok":               true,
				"returncode":       0,
				"stop_reason":      "ok",
				"verdict":          "APPROVE",
				"actionable_count": 0,
				"min_severity":     "medium",
				"findings":         []map[string]any{},
			},
			wantVerdict: "Verdict: APPROVE | Actionable: 0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			out, err := FormatReport(Record{RunID: "review-1", Command: "review", Payload: raw}, "", "summary")
			if err != nil {
				t.Fatalf("FormatReport: %v", err)
			}
			if !strings.Contains(out, tc.wantVerdict) {
				t.Errorf("FormatReport() = %q, want substring %q", out, tc.wantVerdict)
			}
		})
	}
}

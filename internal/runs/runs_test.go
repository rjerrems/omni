package runs

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreSaveLoadListAndPrune(t *testing.T) {
	ctx := context.Background()
	store := &Store{Dir: filepath.Join(t.TempDir(), "runs"), MaxKeep: 3}
	const workflowID = "wf-0123456789abcdef"

	var savedIDs []string
	for i := 0; i < 4; i++ {
		payload := []byte(`{"ok":true,"returncode":0,"stop_reason":"ok","duration_s":1.5,"tokens_used":42}`)
		rec, path, err := store.SaveWithWorkflowID(ctx, "dual", "/tmp/repo", workflowID, payload)
		if err != nil {
			t.Fatalf("Save(%d): %v", i, err)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("Stat(%s): %v", path, err)
		}
		savedIDs = append(savedIDs, rec.RunID)
		time.Sleep(2 * time.Millisecond)
	}

	listed, err := store.List(ctx, 10)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("len(List) = %d, want 3 after pruning", len(listed))
	}

	lastRec, _, err := store.Load(ctx, "last")
	if err != nil {
		t.Fatalf("Load(last): %v", err)
	}
	if lastRec.RunID != listed[0].RunID {
		t.Fatalf("Load(last) RunID = %q, want %q", lastRec.RunID, listed[0].RunID)
	}
	if lastRec.WorkflowID != workflowID || listed[0].WorkflowID != workflowID {
		t.Fatalf("workflow IDs after save = %q (load), %q (list), want %q", lastRec.WorkflowID, listed[0].WorkflowID, workflowID)
	}

	if _, _, err := store.Load(ctx, "../escape"); err == nil {
		t.Fatal("expected error for path-traversal run ID")
	}
}

func TestFormatReport(t *testing.T) {
	dualPayload, err := json.Marshal(map[string]any{
		"ok":           true,
		"returncode":   0,
		"stop_reason":  "ok",
		"duration_s":   12.34,
		"total_tokens": 900,
		"results": []map[string]any{
			{"ok": true, "provider": "claude", "model": "claude-opus-5-5", "response": "branch one text"},
			{"ok": true, "provider": "codex", "model": "gpt-6-astra", "response": "branch two text"},
		},
		"synthesis": map[string]any{
			"provider": "agy",
			"model":    "gemini-4-carbon-high",
			"response": "unified synthesis report",
		},
	})
	if err != nil {
		t.Fatalf("marshal dual: %v", err)
	}

	reviewPayload, err := json.Marshal(map[string]any{
		"ok":               false,
		"returncode":       4,
		"stop_reason":      "unresolved_findings",
		"duration_s":       5.0,
		"tokens_used":      300,
		"verdict":          "request_changes",
		"actionable_count": 1,
		"reports":          []map[string]any{{"provider": "codex", "model": "gpt-6.1-sol", "verdict": "request_changes"}},
		"findings": []map[string]any{{
			"severity":    "high",
			"category":    "correctness",
			"file":        "main.go",
			"line":        42,
			"title":       "nil deref",
			"trigger":     "missing check",
			"remediation": "add nil guard",
		}},
	})
	if err != nil {
		t.Fatalf("marshal review: %v", err)
	}

	refinePayload, err := json.Marshal(map[string]any{
		"ok":            true,
		"returncode":    0,
		"stop_reason":   "ok",
		"duration_s":    3.0,
		"builder":       "claude",
		"builder_model": "claude-sonnet-5-5",
		"critic":        "codex",
		"critic_model":  "gpt-6.1-sol",
	})
	if err != nil {
		t.Fatalf("marshal refine: %v", err)
	}

	for _, tc := range []struct {
		name     string
		rec      Record
		section  string
		contains []string
		omits    []string
	}{
		{
			name:     "refine header formats builder and critic",
			rec:      Record{RunID: "r3", Command: "refine", Payload: refinePayload},
			section:  "all",
			contains: []string{"Builder: claude/claude-sonnet-5-5 | Critic: codex/gpt-6.1-sol"},
		},
		{
			name:     "dual all prefers synthesis and links results",
			rec:      Record{RunID: "r1", Command: "dual", Payload: dualPayload},
			section:  "all",
			contains: []string{"Run ID: r1", "## Synthesis (agy/gemini-4-carbon-high)", "unified synthesis report", "--section results"},
			omits:    []string{"branch one text"},
		},
		{
			name:     "dual results section shows branches",
			rec:      Record{RunID: "r1", Command: "dual", Payload: dualPayload},
			section:  "results",
			contains: []string{"## Branch 1: claude/claude-opus-5-5", "branch one text", "## Branch 2: codex/gpt-6-astra", "branch two text"},
		},
		{
			name:     "review all formats findings",
			rec:      Record{RunID: "r2", Command: "review", Payload: reviewPayload},
			section:  "all",
			contains: []string{"Verdict: request_changes | Actionable: 1", "[high] (correctness) main.go:42 — nil deref", "Remediation: add nil guard"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := FormatReport(tc.rec, "/tmp/runs/"+tc.rec.RunID+".json", tc.section)
			if err != nil {
				t.Fatalf("FormatReport: %v", err)
			}
			for _, want := range tc.contains {
				if !strings.Contains(out, want) {
					t.Errorf("output missing %q\nfull output:\n%s", want, out)
				}
			}
			for _, unwanted := range tc.omits {
				if strings.Contains(out, unwanted) {
					t.Errorf("output unexpectedly contained %q", unwanted)
				}
			}
		})
	}
}

func TestForeignJSONIgnored(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := &Store{Dir: dir, MaxKeep: 1}
	for _, n := range []string{"quota.json", "000-config.json"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(`{"run_id":"x"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.Load(ctx, "last"); err == nil {
		t.Fatal("Load(last) should fail with only foreign files")
	}
	if _, _, err := store.Load(ctx, "quota"); err == nil {
		t.Fatal("Load(quota) should be rejected")
	}
	recs, err := store.List(ctx, 10)
	if err != nil || len(recs) != 0 {
		t.Fatalf("List = %v, %v; want empty", recs, err)
	}
	for i := 0; i < 3; i++ {
		if _, _, err := store.Save(ctx, "run", "", []byte(`{"ok":true}`)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	for _, n := range []string{"quota.json", "000-config.json"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Fatalf("foreign file %s pruned: %v", n, err)
		}
	}
}

func TestLoadMissingDir(t *testing.T) {
	store := &Store{Dir: filepath.Join(t.TempDir(), "nope")}
	if _, _, err := store.Load(context.Background(), "last"); err == nil {
		t.Fatal("expected error")
	}
	recs, err := store.List(context.Background(), 5)
	if err != nil || len(recs) != 0 {
		t.Fatalf("List = %v, %v", recs, err)
	}
}

func TestListSkipsCorrupt(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := &Store{Dir: dir}
	if _, _, err := store.Save(ctx, "run", "", []byte(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	bad := "29990101T000000.000000Z-run-abcdef.json"
	if err := os.WriteFile(filepath.Join(dir, bad), []byte("{not json"), 0600); err != nil {
		t.Fatal(err)
	}
	recs, err := store.List(ctx, 10)
	if err != nil || len(recs) != 1 {
		t.Fatalf("List = %d, %v; want 1", len(recs), err)
	}
}

func TestSymlinkRejected(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := &Store{Dir: dir}
	outside := filepath.Join(t.TempDir(), "secret.json")
	if err := os.WriteFile(outside, []byte(`{"run_id":"evil"}`), 0600); err != nil {
		t.Fatal(err)
	}
	id := "29990101T000000.000000Z-run-abcdef"
	if err := os.Symlink(outside, filepath.Join(dir, id+".json")); err != nil {
		t.Skip("symlink unsupported")
	}
	if _, _, err := store.Load(ctx, id); err == nil {
		t.Fatal("Load should reject symlink")
	}
	recs, err := store.List(ctx, 10)
	if err != nil || len(recs) != 0 {
		t.Fatalf("List = %v, %v; want empty", recs, err)
	}
}

func TestWriteAttemptsSection(t *testing.T) {
	rc := 3
	p := payloadView{Attempts: []attemptView{
		{Provider: "a", Model: "m", OK: false, StopReason: "quota", ProviderRC: &rc, Error: "boom", DurationSeconds: 1.5},
		{Provider: "b", Model: "n", OK: true, StopReason: "ok", DurationSeconds: 2},
	}}
	var b strings.Builder
	writeAttemptsSection(&b, p)
	out := b.String()
	for _, want := range []string{"ok=false stop=quota rc=3", "boom", "ok=true stop=ok (2.00s)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
}

func TestFormatReportResearch(t *testing.T) {
	payload := map[string]any{
		"ok": true, "returncode": 0, "stop_reason": "ok", "duration_s": 3.0, "tokens_used": 10,
		"response":          "# Final report [C1]",
		"families":          []any{"claude", "codex"},
		"synthesizer":       "claude",
		"synthesizer_model": "claude-opus-5-5",
		"critic":            "codex",
		"critic_model":      "gpt-6.1-sol",
		"claims": []any{map[string]any{
			"id": "C1", "claim": "The sky is blue.", "status": "corrected", "corrected_claim": "The sky is often blue.",
			"origin_family": "claude", "origin_model": "claude-opus-5-5", "source_ids": []any{"S1"},
			"verdicts": []any{map[string]any{"verifier_family": "codex", "verifier_model": "gpt-6.1-sol", "status": "corrected", "note": "Not at night."}},
		}},
		"sources": []any{map[string]any{"id": "S1", "url": "https://example.org/sky", "title": "Sky"}},
		"briefs": []any{map[string]any{"family": "claude", "model": "claude-opus-5-5", "lens": "broad",
			"brief": "BRIEF BODY", "open_questions": []any{"why blue?"}}},
		"open_questions":  []any{"what about sunsets?"},
		"critique_issues": []any{map[string]any{"severity": "minor", "location": "intro", "problem": "vague", "fix": "tighten"}},
		"stats":           map[string]any{"total_claims": 1, "verified_claims": 0, "corrected_claims": 1, "sources_count": 1},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	header := []string{
		"Command: research", "Families: claude, codex", "Synthesizer: claude/claude-opus-5-5",
		"Critic: codex/gpt-6.1-sol",
		"Claims: 1 (verified=0, corrected=1, disputed=0, unverified=0, unchecked=0) | Sources: 1",
	}
	for _, tc := range []struct {
		section  string
		contains []string
		omits    []string
	}{
		{"all", append([]string{"# Final report [C1]", "(Claim ledger and discovery briefs saved in", "--section claims, --section results, or --section synthesis)\n"}, header...), []string{"## Claims"}},
		{"summary", header, []string{"# Final report"}},
		{"response", append([]string{"# Final report [C1]"}, header...), []string{"## Claims"}},
		{"claims", append([]string{"- [C1] (corrected) The sky is blue.", "Corrected: The sky is often blue.",
			"Origin: claude/claude-opus-5-5", "Source: https://example.org/sky",
			"Verifier codex/gpt-6.1-sol: corrected — Not at night."}, header...), []string{"# Final report"}},
		{"results", []string{"## Branch 1: claude/claude-opus-5-5 (broad)", "BRIEF BODY", "- why blue?"}, []string{"(no branch results)"}},
		{"findings", []string{"## Critique Issues (1)", "- [minor] intro — vague", "Fix: tighten", "## Open Questions (1)", "- what about sunsets?"}, []string{"No findings."}},
		{"synthesis", append([]string{"## Synthesis (claude/claude-opus-5-5)", "# Final report [C1]"}, header...), []string{"(no synthesis result)"}},
	} {
		t.Run(tc.section, func(t *testing.T) {
			out, err := FormatReport(Record{RunID: "rid", Command: "research", Payload: data}, "", tc.section)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.contains {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
			for _, w := range tc.omits {
				if strings.Contains(out, w) {
					t.Errorf("unexpected %q in:\n%s", w, out)
				}
			}
		})
	}
}

func TestFormatReportResearchThreeStage(t *testing.T) {
	payload := payloadView{
		OK: true, StopReason: "ok", Response: "## Findings\n\nAgreed [S1, S2].",
		Families: []string{"claude", "codex", "agy"},
		Auditor:  "codex", AuditorModel: "audit-model",
		Synthesizer: "claude", SynthesizerModel: "synthesis-model",
		Sources: []sourceView{
			{ID: "S1", URL: "https://example.org/discovery", Title: "Discovery"},
			{ID: "S2", URL: "https://audit.example.org/check", Title: "Audit Check"},
		},
		Briefs: []briefView{
			{Family: "agy", Model: "discovery-model", Lens: "broad", Brief: "DISCOVERY BRIEF"},
			{Family: "codex", Model: "second-model", Lens: "risks", Brief: "SECOND BRIEF"},
		},
		AuditErrata: "    indented code  \nAUDIT NOTES\n\n",
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	header := []string{
		"Command: research", "Families: claude, codex, agy",
		"Synthesizer: claude/synthesis-model | Auditor: codex/audit-model", "\nSources: 2\n",
	}
	for _, tc := range []struct {
		section  string
		contains []string
		omits    []string
	}{
		{"all", []string{"## Findings\n\nAgreed [S1, S2].", "(Discovery briefs and audit notes saved in rid; inspect with: omni runs show rid --section results or --section synthesis)\n"}, []string{"DISCOVERY BRIEF", "AUDIT NOTES"}},
		{"summary", nil, []string{"## Findings", "DISCOVERY BRIEF", "AUDIT NOTES", "saved in"}},
		{"results", []string{"## Branch 1: agy/discovery-model (broad)\n\nDISCOVERY BRIEF\n", "## Branch 2: codex/second-model (risks)\n\nSECOND BRIEF\n", "\n## Audit Errata (codex/audit-model)\n\n    indented code  \nAUDIT NOTES\n"}, []string{"## Findings", "Open questions:", "(no branch results)"}},
		{"synthesis", []string{"## Synthesis (claude/synthesis-model)", "## Findings\n\nAgreed [S1, S2]."}, []string{"DISCOVERY BRIEF", "AUDIT NOTES", "(no synthesis result)"}},
	} {
		t.Run(tc.section, func(t *testing.T) {
			out, err := FormatReport(Record{RunID: "rid", Command: "research", Payload: data}, "", tc.section)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range append(header, tc.contains...) {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in:\n%s", want, out)
				}
			}
			for _, omit := range append([]string{"Claims:", "Claim ledger", "Critic:"}, tc.omits...) {
				if strings.Contains(out, omit) {
					t.Errorf("unexpected %q in:\n%s", omit, out)
				}
			}
		})
	}

	t.Run("audit notes without discovery briefs", func(t *testing.T) {
		for _, auditor := range []string{"codex", ""} {
			var out strings.Builder
			writeDualBranches(&out, payloadView{Auditor: auditor, AuditorModel: "audit-model", AuditErrata: "    indented code  \nAUDIT NOTES\n\n"})
			heading := "\n## Audit Errata"
			if auditor != "" {
				heading += " (codex/audit-model)"
			}
			if want := heading + "\n\n    indented code  \nAUDIT NOTES\n"; out.String() != want {
				t.Errorf("got %q, want %q", out.String(), want)
			}
		}
	})
}

func TestFormatReportResearchDerivedStats(t *testing.T) {
	payload := map[string]any{
		"ok": true, "returncode": 0, "stop_reason": "ok", "response": "r",
		"claims": []any{
			map[string]any{"id": "C1", "claim": "a", "status": "verified"},
			map[string]any{"id": "C2", "claim": "b", "status": "disputed"},
		},
		"sources": []any{map[string]any{"id": "S1", "url": "https://example.org"}},
		"stats":   map[string]any{"total_claims": 0},
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	out, err := FormatReport(Record{RunID: "rid", Command: "research", Payload: data}, "", "summary")
	if err != nil {
		t.Fatal(err)
	}
	want := "Claims: 2 (verified=1, corrected=0, disputed=1, unverified=0, unchecked=0) | Sources: 1"
	if !strings.Contains(out, want) {
		t.Errorf("missing %q in:\n%s", want, out)
	}
}

func TestFormatReportResearchV2(t *testing.T) {
	const footerBoth = "(Primary report and audit errata saved in rid; inspect with: omni runs show rid --section results)"
	const footerPrimary = "(Primary report saved in rid; inspect with: omni runs show rid --section results)"
	base := func(extra map[string]any) []byte {
		p := map[string]any{
			"ok": true, "response": "# V2 report", "families": []any{"claude", "codex"},
			"sources": []any{map[string]any{"id": "S1", "url": "https://example.org"}},
		}
		for k, v := range extra {
			p[k] = v
		}
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	for _, tc := range []struct {
		name     string
		payload  []byte
		section  string
		contains []string
		omits    []string
	}{
		{"audited all", base(map[string]any{"auditor": "codex", "auditor_model": "gpt-6.1-sol", "audit_errata": "ERRATA", "degraded": true, "warnings": []any{"warn one"}}), "all",
			[]string{"Families: claude, codex", "Auditor: codex/gpt-6.1-sol", "Sources: 1", "Degraded: true", "Warning: warn one", "# V2 report", footerBoth},
			[]string{"Synthesizer", "--section synthesis", footerPrimary}},
		{"no audit all", base(nil), "all",
			[]string{"Families: claude, codex", "Sources: 1", "# V2 report", footerPrimary},
			[]string{"Synthesizer", "Auditor", footerBoth, "--section synthesis"}},
		{"summary", base(map[string]any{"auditor": "codex", "auditor_model": "m"}), "summary",
			[]string{"Auditor: codex/m", "Sources: 1"}, []string{"Synthesizer", "# V2 report"}},
		{"synthesis fallback", base(nil), "synthesis",
			[]string{"# V2 report"}, []string{"(no synthesis result)", "## Synthesis"}},
		{"synthesis empty response", base(map[string]any{"response": ""}), "synthesis",
			[]string{"(no synthesis result)"}, nil},
		{"legacy all", base(map[string]any{"synthesizer": "claude", "synthesizer_model": "opus", "critic": "codex", "critic_model": "sol"}), "all",
			[]string{"Synthesizer: claude/opus", "Critic: codex/sol", "# V2 report", "(Discovery briefs and audit notes saved in rid; inspect with: omni runs show rid --section results or --section synthesis)"},
			[]string{"Primary report"}},
		{"legacy synthesis", base(map[string]any{"synthesizer": "claude", "synthesizer_model": "opus"}), "synthesis",
			[]string{"## Synthesis (claude/opus)", "# V2 report"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := FormatReport(Record{RunID: "rid", Command: "research", Payload: tc.payload}, "", tc.section)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.contains {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
			for _, w := range tc.omits {
				if strings.Contains(out, w) {
					t.Errorf("unexpected %q in:\n%s", w, out)
				}
			}
		})
	}
}

func TestFormatReportSynthesisNonResearchNoFallback(t *testing.T) {
	out, err := FormatReport(Record{RunID: "rid", Command: "run", Payload: []byte(`{"ok":true,"response":"plain answer"}`)}, "", "synthesis")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "(no synthesis result)") || strings.Contains(out, "plain answer") {
		t.Fatalf("non-research synthesis section should not fall back to response:\n%s", out)
	}
}

func TestFormatReportResearchFailedFamiliesAndWarnings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		payload  map[string]any
		contains []string
		omits    []string
	}{
		{
			name: "partial failed families and multiline warning flattened",
			payload: map[string]any{
				"ok": true, "returncode": 0, "stop_reason": "ok",
				"families":        []string{"agy", "claude", "codex"},
				"failed_families": []string{"claude"},
				"warnings":        []string{"discovery branch claude failed:\nline two\n\tline three"},
			},
			contains: []string{
				"Families: agy, codex (failed: claude)",
				"Warning: discovery branch claude failed: line two line three",
			},
			omits: []string{"\nline two"},
		},
		{
			name: "all families failed",
			payload: map[string]any{
				"ok": false, "returncode": 1, "stop_reason": "provider_error",
				"families":        []string{"claude", "codex"},
				"failed_families": []string{"claude", "codex"},
			},
			contains: []string{"Families: (failed: claude, codex)"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.payload)
			if err != nil {
				t.Fatal(err)
			}
			out, err := FormatReport(Record{RunID: "rid", Command: "research", Payload: data}, "", "summary")
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.contains {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
			for _, o := range tc.omits {
				if strings.Contains(out, o) {
					t.Errorf("unexpected %q in:\n%s", o, out)
				}
			}
		})
	}
}

func TestFormatReportRefineAndReviewDetails(t *testing.T) {
	mk := func(t *testing.T, v map[string]any) json.RawMessage {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	failV := map[string]any{"command": "go test", "returncode": 1, "stderr": "FAILBOOM"}
	passV := map[string]any{"command": "go vet", "returncode": 0}
	rc := 2
	for _, tc := range []struct {
		name     string
		command  string
		section  string
		payload  map[string]any
		contains []string
		omits    []string
	}{
		{
			name: "converged refine reports repaired checks", command: "refine", section: "all",
			payload: map[string]any{"ok": true, "max_rounds": 2, "rounds_completed": 1,
				"verification":        []any{failV, passV},
				"latest_verification": []any{passV}},
			contains: []string{"1 command(s) passed (1 earlier check(s) failed and were repaired)"},
			omits:    []string{"## Failed Verification"},
		},
		{
			name: "failing latest pass shows only latest failures", command: "refine", section: "all",
			payload: map[string]any{"ok": false, "max_rounds": 2, "rounds_completed": 1,
				"verification": []any{
					map[string]any{"command": "old-fail", "returncode": 1}, passV, failV},
				"latest_verification": []any{passV, failV}},
			contains: []string{"## Failed Verification", "`go test`", "FAILBOOM"},
			omits:    []string{"old-fail", "`go vet`"},
		},
		{
			name: "legacy converged run", command: "refine", section: "all",
			payload:  map[string]any{"ok": true, "rounds_completed": 1, "verification": []any{failV, passV}},
			contains: []string{"Rounds: 1 |", "1 earlier check(s) failed and were repaired"},
			omits:    []string{"## Failed Verification", "Rounds: 1/"},
		},
		{
			name: "rounds denominator", command: "refine", section: "summary",
			payload:  map[string]any{"max_rounds": 2, "rounds": 5, "rounds_completed": 1},
			contains: []string{"Rounds: 1/2 | Actionable: 0"},
		},
		{
			name: "rounds without max_rounds", command: "refine", section: "summary",
			payload:  map[string]any{"rounds_completed": 1},
			contains: []string{"Rounds: 1 | Actionable: 0"},
			omits:    []string{"Rounds: 1/"},
		},
		{
			name: "review summary and unverified areas", command: "review", section: "all",
			payload: map[string]any{"verdict": "approve", "reports": []any{
				map[string]any{"provider": "codex", "model": "m", "verdict": "approve", "summary": "looks fine", "unverified_areas": []string{"a", "b"}}}},
			contains: []string{"Summary: looks fine", "Unverified Areas: a, b"},
		},
		{
			name: "multi reviewer prefixes", command: "review", section: "all",
			payload: map[string]any{"reports": []any{
				map[string]any{"provider": "codex", "model": "m1", "summary": "one"},
				map[string]any{"provider": "claude", "model": "m2", "summary": "two"}}},
			contains: []string{"codex/m1] Summary: one", "claude/m2] Summary: two"},
		},
		{
			name: "review empty notes stay clean", command: "review", section: "all",
			payload: map[string]any{"reports": []any{map[string]any{"provider": "codex", "model": "m"}}},
			omits:   []string{"Summary:", "Unverified Areas:"},
		},
		{
			name: "dual attempts section", command: "dual", section: "attempts",
			payload: map[string]any{"results": []any{
				map[string]any{"provider": "claude", "model": "m1", "attempts": []any{
					map[string]any{"provider": "claude", "model": "m1", "ok": false, "stop_reason": "quota", "provider_returncode": rc, "duration_s": 1.0}}}}},
			contains: []string{"## Branch 1 Attempts (claude/m1)", "ok=false stop=quota rc=2"},
			omits:    []string{"(no attempts recorded)"},
		},
		{
			name: "dual attempts none", command: "dual", section: "attempts",
			payload:  map[string]any{"results": []any{map[string]any{"provider": "claude", "model": "m1"}}},
			contains: []string{"(no attempts recorded)"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := FormatReport(Record{RunID: "x", Command: tc.command, Payload: mk(t, tc.payload)}, "", tc.section)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range tc.contains {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
			for _, o := range tc.omits {
				if strings.Contains(out, o) {
					t.Errorf("unexpected %q in:\n%s", o, out)
				}
			}
		})
	}
}

func TestResolveDirUnderTesting(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Fatalf("os.UserHomeDir() = %q, %v", home, err)
	}
	tempDir := t.TempDir()
	customEnvDir := filepath.Join(t.TempDir(), "custom-runs")

	for _, tc := range []struct {
		name      string
		omniDir   string
		envDir    string
		quotaPath string
		want      string
	}{
		{
			name:      "empty quotaPath returns empty under go test",
			quotaPath: "",
			want:      "",
		},
		{
			name:      "real home default quotaPath returns empty under go test",
			quotaPath: filepath.Join(home, ".gemini", "config", "agent-runner", "quota.json"),
			want:      "",
		},
		{
			name:      "explicit temp quotaPath resolves sibling runs dir",
			quotaPath: filepath.Join(tempDir, "quota.json"),
			want:      filepath.Join(tempDir, "runs"),
		},
		{
			name:      "explicit AGENT_RUNNER_RUNS_DIR overrides guard",
			envDir:    customEnvDir,
			quotaPath: "",
			want:      customEnvDir,
		},
		{
			name:      "explicit OMNI_RUNS_DIR overrides AGENT_RUNNER_RUNS_DIR and guard",
			omniDir:   filepath.Join(tempDir, "omni-runs"),
			envDir:    customEnvDir,
			quotaPath: "",
			want:      filepath.Join(tempDir, "omni-runs"),
		},
		{
			name:      "OMNI_RUNS_DIR=off disables runs dir",
			omniDir:   "off",
			envDir:    customEnvDir,
			quotaPath: filepath.Join(tempDir, "quota.json"),
			want:      "",
		},
		{
			name:      "OMNI_RUNS_DIR=none disables runs dir",
			omniDir:   " NONE ",
			quotaPath: filepath.Join(tempDir, "quota.json"),
			want:      "",
		},
		{
			name:      "OMNI_RUNS_DIR overrides AGENT_RUNNER_RUNS_DIR=off",
			omniDir:   filepath.Join(tempDir, "omni-runs"),
			envDir:    "off",
			quotaPath: filepath.Join(tempDir, "quota.json"),
			want:      filepath.Join(tempDir, "omni-runs"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OMNI_RUNS_DIR", tc.omniDir)
			t.Setenv("AGENT_RUNNER_RUNS_DIR", tc.envDir)
			if got := ResolveDir(tc.quotaPath); got != tc.want {
				t.Fatalf("ResolveDir(%q) = %q, want %q", tc.quotaPath, got, tc.want)
			}
		})
	}

	t.Run("active StateDir under XDG_CONFIG_HOME returns empty under go test", func(t *testing.T) {
		fakeHome := t.TempDir()
		xdg := filepath.Join(fakeHome, "xdg")
		t.Setenv("HOME", fakeHome)
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("OMNI_HOME", "")
		t.Setenv("AGENT_RUNNER_HOME", "")
		t.Setenv("OMNI_RUNS_DIR", "")
		t.Setenv("AGENT_RUNNER_RUNS_DIR", "")
		cfgDir, err := os.UserConfigDir()
		if err != nil {
			t.Fatalf("os.UserConfigDir() = %v", err)
		}
		quotaPath := filepath.Join(cfgDir, "omni", "quota.json")
		if got := ResolveDir(quotaPath); got != "" {
			t.Fatalf("ResolveDir(%q) = %q, want empty", quotaPath, got)
		}
	})

	t.Run("relative quotaPath resolving to default home config dir returns empty", func(t *testing.T) {
		fakeHome, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defaultConfigDir := filepath.Join(fakeHome, ".gemini", "config", "agent-runner")
		if err := os.MkdirAll(defaultConfigDir, 0700); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		t.Chdir(defaultConfigDir)
		t.Setenv("HOME", fakeHome)
		t.Setenv("OMNI_RUNS_DIR", "")
		t.Setenv("AGENT_RUNNER_RUNS_DIR", "")
		if got := ResolveDir("quota.json"); got != "" {
			t.Fatalf("ResolveDir(%q) = %q, want empty", "quota.json", got)
		}
	})

	for _, tc := range []struct {
		name         string
		createConfig bool
	}{
		{name: "existing config directory", createConfig: true},
		{name: "missing config directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			geminiDir := filepath.Join(home, ".gemini")
			if err := os.Mkdir(geminiDir, 0700); err != nil {
				t.Fatal(err)
			}
			alias := filepath.Join(t.TempDir(), "gemini-link")
			if err := os.Symlink(geminiDir, alias); err != nil {
				t.Fatal(err)
			}
			configDir := filepath.Join("config", "agent-runner")
			if tc.createConfig {
				if err := os.MkdirAll(filepath.Join(geminiDir, configDir), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("HOME", home)
			t.Setenv("OMNI_RUNS_DIR", "")
			t.Setenv("AGENT_RUNNER_RUNS_DIR", "")
			quotaPath := filepath.Join(alias, configDir, "quota.json")
			if got := ResolveDir(quotaPath); got != "" {
				t.Errorf("ResolveDir(%q) = %q, want empty", quotaPath, got)
			}
		})
	}

	t.Run("symlink at runs component pointing to default runs dir returns empty", func(t *testing.T) {
		home := t.TempDir()
		defaultRunsDir := filepath.Join(home, ".gemini", "config", "agent-runner", "runs")
		if err := os.MkdirAll(defaultRunsDir, 0700); err != nil {
			t.Fatal(err)
		}
		tempConfigDir := t.TempDir()
		if err := os.Symlink(defaultRunsDir, filepath.Join(tempConfigDir, "runs")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("OMNI_RUNS_DIR", "")
		t.Setenv("AGENT_RUNNER_RUNS_DIR", "")
		quotaPath := filepath.Join(tempConfigDir, "quota.json")
		if got := ResolveDir(quotaPath); got != "" {
			t.Errorf("ResolveDir(%q) = %q, want empty", quotaPath, got)
		}
	})
}

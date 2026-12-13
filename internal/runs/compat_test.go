package runs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func copyRunsFixtures(t *testing.T, names ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "runs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatalf("mkdir temp runs: %v", err)
	}
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatalf("write temp run %s: %v", name, err)
		}
	}
	return dir
}

func TestV010RunsCompatibility(t *testing.T) {
	const (
		refineID = "20260101T000000.000000Z-refine-abcdef"
		reviewID = "20260101T000500.000000Z-review-123456"
	)
	ctx := context.Background()
	runsDir := copyRunsFixtures(t, refineID+".json", reviewID+".json")
	store := &Store{Dir: runsDir}

	listed, err := store.List(ctx, 10)
	if err != nil {
		t.Fatalf("List(v0.1.0): %v", err)
	}
	if len(listed) != 2 {
		t.Fatalf("len(List) = %d, want 2", len(listed))
	}
	if listed[0].RunID != reviewID || listed[1].RunID != refineID {
		t.Fatalf("List order = [%s, %s], want [%s, %s]", listed[0].RunID, listed[1].RunID, reviewID, refineID)
	}
	if listed[0].Payload != nil || listed[1].Payload != nil {
		t.Errorf("List should omit Payload on summary records")
	}

	lastRec, _, err := store.Load(ctx, "last")
	if err != nil {
		t.Fatalf("Load(last): %v", err)
	}
	if lastRec.RunID != reviewID {
		t.Errorf("Load(last) RunID = %q, want %q", lastRec.RunID, reviewID)
	}
	if lastRec.WorkflowID != "" {
		t.Errorf("legacy WorkflowID = %q, want empty", lastRec.WorkflowID)
	}

	refineRec, refineFile, err := store.Load(ctx, refineID)
	if err != nil {
		t.Fatalf("Load(%s): %v", refineID, err)
	}
	if refineRec.Command != "refine" || refineRec.ReturnCode != 4 || refineRec.TokensUsed != 3420 {
		t.Errorf("loaded refine record = %+v", refineRec)
	}

	for _, tc := range []struct {
		name     string
		rec      Record
		file     string
		section  string
		contains []string
		omits    []string
	}{
		{
			name:    "refine summary section",
			rec:     refineRec,
			file:    refineFile,
			section: "summary",
			contains: []string{
				"Run ID: " + refineID,
				"Run File: " + refineFile,
				"Command: refine | OK: false | Exit: 4 | Stop: unresolved_findings",
				"Builder: claude/claude-sonnet-5-5 | Critic: codex/gpt-6.2-sol",
				"Rounds: 2/2 | Actionable: 1",
			},
			omits: []string{
				"## Unresolved Findings",
				"## Verification",
			},
		},
		{
			name:    "refine findings section",
			rec:     refineRec,
			file:    refineFile,
			section: "findings",
			contains: []string{
				"## Unresolved Findings (1)",
				"[high] (correctness) pkg/worker.go:48 — Nil pointer dereference on fallback",
				"Remediation: Return early when cfg is nil.",
			},
		},
		{
			name:    "refine verification section",
			rec:     refineRec,
			file:    refineFile,
			section: "verification",
			contains: []string{
				"## Verification",
				"`go vet ./pkg/...` (exit=0, 0.42s)",
				"`go test ./pkg/...` (exit=1, 1.15s)",
				"stdout: --- FAIL: TestWorkerFallback (0.01s)",
			},
		},
		{
			name:    "refine attempts section",
			rec:     refineRec,
			file:    refineFile,
			section: "attempts",
			contains: []string{
				"## Attempts",
				"#1 claude/claude-sonnet-5-5: ok=true stop=ok rc=0 (6.10s)",
				"#2 codex/gpt-6.2-sol: ok=true stop=ok rc=0 (4.20s)",
			},
		},
		{
			name:    "refine all section",
			rec:     refineRec,
			file:    refineFile,
			section: "all",
			contains: []string{
				"Summary: Null check still missing on fallback path.",
				"Unverified Areas: integration test suite",
				"## Unresolved Findings (1)",
				"## Failed Verification",
			},
		},
		{
			name:    "review all section",
			rec:     lastRec,
			file:    filepath.Join(runsDir, reviewID+".json"),
			section: "all",
			contains: []string{
				"Verdict: PASS (1 below medium gate) | Actionable: 0",
				"Summary: Only a minor style note below gate.",
				"[low] (style) pkg/worker.go:12 — Prefer early return",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := FormatReport(tc.rec, tc.file, tc.section)
			if err != nil {
				t.Fatalf("FormatReport(%s): %v", tc.section, err)
			}
			for _, want := range tc.contains {
				if !strings.Contains(out, want) {
					t.Errorf("FormatReport(%s) missing %q\nfull output:\n%s", tc.section, want, out)
				}
			}
			for _, omit := range tc.omits {
				if strings.Contains(out, omit) {
					t.Errorf("FormatReport(%s) unexpectedly contains %q\nfull output:\n%s", tc.section, omit, out)
				}
			}
		})
	}
}

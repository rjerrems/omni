package telemetry

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestV010TelemetryCompatibility(t *testing.T) {
	fixture := filepath.Join("testdata", "v0.1.0_events.jsonl")
	now := time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name           string
		experimentsDir string
	}{
		{name: "GenerateReport", experimentsDir: ""},
		{name: "GenerateReportWithExperiments", experimentsDir: t.TempDir()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				rep Report
				err error
			)
			if tc.name == "GenerateReport" {
				rep, err = GenerateReport([]string{fixture}, 0, now)
			} else {
				rep, err = GenerateReportWithExperiments([]string{fixture}, tc.experimentsDir, 0, now)
			}
			if err != nil {
				t.Fatalf("%s(v0.1.0): %v", tc.name, err)
			}
			if rep.DataQuality.TotalEvents != 13 {
				t.Errorf("TotalEvents = %d, want 13", rep.DataQuality.TotalEvents)
			}
			if rep.DataQuality.MalformedLines != 0 {
				t.Errorf("MalformedLines = %d, want 0", rep.DataQuality.MalformedLines)
			}
			if rep.DataQuality.UnfinishedWorkflows != 0 {
				t.Errorf("UnfinishedWorkflows = %d, want 0", rep.DataQuality.UnfinishedWorkflows)
			}
			if rep.Refine.Total != 1 || rep.Refine.Converged != 1 || rep.Refine.VerifyPassed != 1 || rep.Refine.CriticObservations != 1 {
				t.Errorf("Refine = %+v, want total=1 converged=1 verify_passed=1 critic_observations=1", rep.Refine)
			}
			if len(rep.Subcommands) != 2 {
				t.Fatalf("len(Subcommands) = %d, want 2", len(rep.Subcommands))
			}

			if len(rep.Providers) != 3 {
				t.Fatalf("len(Providers) = %d, want 3", len(rep.Providers))
			}
			byProv := make(map[string]ProviderStats, len(rep.Providers))
			for _, p := range rep.Providers {
				byProv[p.Provider] = p
			}

			// Historical Codex event omits input_uncached:
			// (1M - 400k) * $2.00/1M + 400k * $0.10/1M + 200k * $10.00/1M = $1.20 + $0.04 + $2.00 = $3.24.
			codexStats, ok := byProv["codex"]
			if !ok {
				t.Fatal("missing codex provider stats")
			}
			if !near(codexStats.EstimatedCostUSD, 3.24, 1e-6) {
				t.Errorf("codex EstimatedCostUSD = %v, want 3.24 (historical cache subtraction)", codexStats.EstimatedCostUSD)
			}
			if codexStats.CostSource != "estimated" {
				t.Errorf("codex CostSource = %q, want estimated", codexStats.CostSource)
			}

			claudeStats, ok := byProv["claude"]
			if !ok {
				t.Fatal("missing claude provider stats")
			}
			// Reconciled claude/claude-sonnet-5-5 pricing:
			// 10k * $2.00/1M + 2k * $0.10/1M + 5k * $10.00/1M = $0.02 + $0.0002 + $0.05 = $0.0702.
			if !near(claudeStats.CostUSD, 0.12, 1e-6) || !near(claudeStats.EstimatedCostUSD, 0.0702, 1e-6) {
				t.Errorf("claude costs = reported=%v est=%v, want reported=0.12 est=0.0702", claudeStats.CostUSD, claudeStats.EstimatedCostUSD)
			}

			agyStats, ok := byProv["agy"]
			if !ok {
				t.Fatal("missing agy provider stats")
			}
			// AGY bills input uncached directly and bills reasoning separately at output rate:
			// 1M * $0.30/1M + (1M + 100k) * $2.50/1M = $0.30 + $2.75 = $3.05.
			if !near(agyStats.EstimatedCostUSD, 3.05, 1e-6) {
				t.Errorf("agy EstimatedCostUSD = %v, want 3.05", agyStats.EstimatedCostUSD)
			}

			if len(rep.Exclusions) != 1 || rep.Exclusions[0].Provider != "agy" || rep.Exclusions[0].Reason != "cooldown" {
				t.Errorf("Exclusions = %+v, want agy cooldown", rep.Exclusions)
			}

			txt := FormatReportText(rep)
			for _, want := range []string{
				"events: 13  malformed lines: 0  unfinished workflows: 0",
				"refine     total=1 ok=1 failed=0 unfinished=0  stop: converged=1",
				"run        total=1 ok=1 failed=0 unfinished=0  stop: ok=1",
				"builder codex/gpt-6.2-sol",
				"critic claude/claude-sonnet-5-5",
				"- agy/gemini-4-hydrogen-medium",
				"agy/gemini-4-hydrogen-medium cooldown x1",
			} {
				if !strings.Contains(txt, want) {
					t.Errorf("FormatReportText missing %q\nfull output:\n%s", want, txt)
				}
			}
		})
	}
}

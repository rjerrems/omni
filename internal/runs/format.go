package runs

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ValidSections lists the supported --section values for FormatReport.
var ValidSections = []string{"all", "summary", "response", "synthesis", "results", "findings", "verification", "claims", "attempts"}

// IsValidSection reports whether section is supported by FormatReport.
func IsValidSection(section string) bool {
	if section == "" {
		return true
	}
	for _, s := range ValidSections {
		if section == s {
			return true
		}
	}
	return false
}

type payloadView struct {
	OK                 bool           `json:"ok"`
	ReturnCode         int            `json:"returncode"`
	StopReason         string         `json:"stop_reason"`
	Provider           string         `json:"provider"`
	Model              string         `json:"model"`
	DurationSeconds    float64        `json:"duration_s"`
	TokensUsed         int            `json:"tokens_used"`
	TotalTokens        *int           `json:"total_tokens"`
	Response           string         `json:"response"`
	StructuredOutput   any            `json:"structured_output"`
	FallbackUsed       bool           `json:"fallback_used"`
	RollbackFailed     bool           `json:"rollback_failed"`
	Degraded           bool           `json:"degraded"`
	Error              string         `json:"error"`
	Warnings           []string       `json:"warnings"`
	Attempts           []attemptView  `json:"attempts"`
	Results            []branchView   `json:"results"`
	Synthesis          *synthesisView `json:"synthesis"`
	SynthesisAttempts  int            `json:"synthesis_attempts"`
	Verdict            string         `json:"verdict"`
	ActionableCount    int            `json:"actionable_count"`
	MinSeverity        string         `json:"min_severity"`
	Reports            []reportView   `json:"reports"`
	Findings           []findingView  `json:"findings"`
	UnresolvedFindings []findingView  `json:"unresolved_findings"`
	Rounds             int            `json:"rounds"`
	RoundsCompleted    int            `json:"rounds_completed"`
	Builder            string         `json:"builder"`
	BuilderModel       string         `json:"builder_model"`
	Critic             string         `json:"critic"`
	CriticModel        string         `json:"critic_model"`
	Verification       []verifyView   `json:"verification"`
	MaxRounds          int            `json:"max_rounds"`
	LatestVerification []verifyView   `json:"latest_verification"`
	TestFilesModified  []string       `json:"test_files_modified"`

	Families         []string          `json:"families"`
	FailedFamilies   []string          `json:"failed_families"`
	Auditor          string            `json:"auditor"`
	AuditorModel     string            `json:"auditor_model"`
	AuditErrata      string            `json:"audit_errata"`
	Synthesizer      string            `json:"synthesizer"`
	SynthesizerModel string            `json:"synthesizer_model"`
	Claims           []claimView       `json:"claims"`
	Sources          []sourceView      `json:"sources"`
	Briefs           []briefView       `json:"briefs"`
	OpenQuestions    []string          `json:"open_questions"`
	CritiqueIssues   []critiqueView    `json:"critique_issues"`
	Stats            *researchStatView `json:"stats"`
}

type claimView struct {
	ID             string        `json:"id"`
	Claim          string        `json:"claim"`
	OriginFamily   string        `json:"origin_family"`
	OriginModel    string        `json:"origin_model"`
	SourceIDs      []string      `json:"source_ids"`
	Status         string        `json:"status"`
	CorrectedClaim string        `json:"corrected_claim"`
	Verdicts       []verdictView `json:"verdicts"`
}

type verdictView struct {
	VerifierFamily string `json:"verifier_family"`
	VerifierModel  string `json:"verifier_model"`
	Status         string `json:"status"`
	Note           string `json:"note"`
	CorrectedClaim string `json:"corrected_claim"`
}

type sourceView struct {
	ID    string `json:"id"`
	URL   string `json:"url"`
	Title string `json:"title"`
}

type briefView struct {
	Family        string   `json:"family"`
	Model         string   `json:"model"`
	Lens          string   `json:"lens"`
	Brief         string   `json:"brief"`
	OpenQuestions []string `json:"open_questions"`
}

type critiqueView struct {
	Severity string `json:"severity"`
	Location string `json:"location"`
	Problem  string `json:"problem"`
	Fix      string `json:"fix"`
}

type researchStatView struct {
	TotalClaims      int `json:"total_claims"`
	VerifiedClaims   int `json:"verified_claims"`
	CorrectedClaims  int `json:"corrected_claims"`
	DisputedClaims   int `json:"disputed_claims"`
	UnverifiedClaims int `json:"unverified_claims"`
	UncheckedClaims  int `json:"unchecked_claims"`
	SourcesCount     int `json:"sources_count"`
}

type attemptView struct {
	Provider        string  `json:"provider"`
	Model           string  `json:"model"`
	OK              bool    `json:"ok"`
	StopReason      string  `json:"stop_reason"`
	ProviderRC      *int    `json:"provider_returncode"`
	Error           string  `json:"error"`
	DurationSeconds float64 `json:"duration_s"`
}

type branchView struct {
	OK               bool          `json:"ok"`
	ReturnCode       int           `json:"returncode"`
	Provider         string        `json:"provider"`
	Model            string        `json:"model"`
	DurationSeconds  float64       `json:"duration_s"`
	TokensUsed       int           `json:"tokens_used"`
	Response         string        `json:"response"`
	StructuredOutput any           `json:"structured_output"`
	Error            string        `json:"error"`
	Attempts         []attemptView `json:"attempts"`
}

type synthesisView struct {
	Provider        string  `json:"provider"`
	Model           string  `json:"model"`
	Response        string  `json:"response"`
	DurationSeconds float64 `json:"duration_s"`
	TokensUsed      int     `json:"tokens_used"`
}

type reportView struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Verdict  string `json:"verdict"`
	Summary  string `json:"summary"`

	UnverifiedAreas []string `json:"unverified_areas"`
}

type findingView struct {
	ID          string `json:"id"`
	Severity    string `json:"severity"`
	Category    string `json:"category"`
	File        string `json:"file"`
	Line        int    `json:"line"`
	Title       string `json:"title"`
	Trigger     string `json:"trigger"`
	Remediation string `json:"remediation"`
}

type verifyView struct {
	Command         string  `json:"command"`
	ReturnCode      int     `json:"returncode"`
	Stdout          string  `json:"stdout"`
	Stderr          string  `json:"stderr"`
	DurationSeconds float64 `json:"duration_s"`
}

// FormatReport renders a Record into a deterministic human- and LLM-readable report.
func FormatReport(rec Record, runFile, section string) (string, error) {
	if section == "" {
		section = "all"
	}
	if !IsValidSection(section) {
		return "", fmt.Errorf("invalid section %q (valid: %s)", section, strings.Join(ValidSections, ", "))
	}

	var p payloadView
	if len(rec.Payload) > 0 {
		if err := json.Unmarshal(rec.Payload, &p); err != nil {
			return "", fmt.Errorf("decode run payload: %w", err)
		}
	}

	var b strings.Builder
	writeHeader(&b, rec, runFile, p)
	if section == "summary" {
		return b.String(), nil
	}

	switch section {
	case "synthesis":
		writeSynthesis(&b, p, true, rec.Command == "research")
	case "results":
		writeDualBranches(&b, p)
	case "response":
		writeRunResponse(&b, p)
	case "findings":
		writeFindingsSection(&b, p)
	case "verification":
		writeVerificationSection(&b, p, true)
	case "claims":
		writeClaimsSection(&b, p)
	case "attempts":
		writeAttemptsSection(&b, p)
	case "all":
		writeAllBody(&b, rec.Command, rec.RunID, p)
	}
	return b.String(), nil
}

func writeHeader(b *strings.Builder, rec Record, runFile string, p payloadView) {
	tokens := p.TokensUsed
	if p.TotalTokens != nil {
		tokens = *p.TotalTokens
	}
	if rec.RunID != "" {
		fmt.Fprintf(b, "Run ID: %s\n", rec.RunID)
	}
	if runFile != "" {
		fmt.Fprintf(b, "Run File: %s\n", runFile)
	}
	fmt.Fprintf(b, "Command: %s | OK: %t | Exit: %d | Stop: %s | Duration: %.2fs | Tokens: %d\n",
		rec.Command, p.OK, p.ReturnCode, p.StopReason, p.DurationSeconds, tokens)

	switch rec.Command {
	case "dual":
		var branches []string
		for _, r := range p.Results {
			branches = append(branches, fmt.Sprintf("%s/%s (ok=%t)", r.Provider, r.Model, r.OK))
		}
		if len(branches) > 0 {
			fmt.Fprintf(b, "Branches: %s\n", strings.Join(branches, ", "))
		}
		if p.Synthesis != nil {
			fmt.Fprintf(b, "Synthesis: %s/%s\n", p.Synthesis.Provider, p.Synthesis.Model)
		}
	case "review":
		var revs []string
		for _, r := range p.Reports {
			revs = append(revs, fmt.Sprintf("%s/%s (%s)", r.Provider, r.Model, r.Verdict))
		}
		if len(revs) > 0 {
			fmt.Fprintf(b, "Reviewers: %s\n", strings.Join(revs, ", "))
		}
		displayVerdict := p.Verdict
		if p.OK && p.ActionableCount == 0 && len(p.Findings) > 0 && (p.Verdict == "PASS" || p.Verdict == "REJECT") {
			if p.MinSeverity != "" {
				displayVerdict = fmt.Sprintf("PASS (%d below %s gate)", len(p.Findings), p.MinSeverity)
			} else {
				displayVerdict = fmt.Sprintf("PASS (%d below gate)", len(p.Findings))
			}
		}
		fmt.Fprintf(b, "Verdict: %s | Actionable: %d\n", displayVerdict, p.ActionableCount)
	case "research":
		if len(p.FailedFamilies) > 0 {
			failedSet := make(map[string]bool, len(p.FailedFamilies))
			for _, f := range p.FailedFamilies {
				failedSet[f] = true
			}
			var succeeded []string
			for _, f := range p.Families {
				if !failedSet[f] {
					succeeded = append(succeeded, f)
				}
			}
			if len(succeeded) > 0 {
				fmt.Fprintf(b, "Families: %s (failed: %s)\n", strings.Join(succeeded, ", "), strings.Join(p.FailedFamilies, ", "))
			} else {
				fmt.Fprintf(b, "Families: (failed: %s)\n", strings.Join(p.FailedFamilies, ", "))
			}
		} else if len(p.Families) > 0 {
			fmt.Fprintf(b, "Families: %s\n", strings.Join(p.Families, ", "))
		}
		var roles []string
		if p.Synthesizer != "" {
			roles = append(roles, fmt.Sprintf("Synthesizer: %s/%s", p.Synthesizer, p.SynthesizerModel))
		}
		if p.Auditor != "" {
			roles = append(roles, fmt.Sprintf("Auditor: %s/%s", p.Auditor, p.AuditorModel))
		} else if p.Critic != "" {
			roles = append(roles, fmt.Sprintf("Critic: %s/%s", p.Critic, p.CriticModel))
		}
		if len(roles) > 0 {
			fmt.Fprintln(b, strings.Join(roles, " | "))
		}
		if len(p.Claims) > 0 || (p.Stats != nil && p.Stats.TotalClaims > 0) {
			st := researchStatView{TotalClaims: len(p.Claims), SourcesCount: len(p.Sources)}
			if p.Stats != nil {
				st = *p.Stats
			}
			if p.Stats == nil || (p.Stats.TotalClaims == 0 && len(p.Claims) > 0) {
				st = researchStatView{TotalClaims: len(p.Claims), SourcesCount: len(p.Sources)}
				for _, c := range p.Claims {
					switch c.Status {
					case "verified":
						st.VerifiedClaims++
					case "corrected":
						st.CorrectedClaims++
					case "disputed":
						st.DisputedClaims++
					case "unverified":
						st.UnverifiedClaims++
					case "unchecked":
						st.UncheckedClaims++
					}
				}
			}
			fmt.Fprintf(b, "Claims: %d (verified=%d, corrected=%d, disputed=%d, unverified=%d, unchecked=%d) | Sources: %d\n",
				st.TotalClaims, st.VerifiedClaims, st.CorrectedClaims, st.DisputedClaims, st.UnverifiedClaims, st.UncheckedClaims, st.SourcesCount)
		} else {
			fmt.Fprintf(b, "Sources: %d\n", len(p.Sources))
		}
	case "refine":
		fmt.Fprintf(b, "Builder: %s/%s | Critic: %s/%s\n", p.Builder, p.BuilderModel, p.Critic, p.CriticModel)
		if p.MaxRounds > 0 {
			fmt.Fprintf(b, "Rounds: %d/%d | Actionable: %d\n", p.RoundsCompleted, p.MaxRounds, p.ActionableCount)
		} else {
			fmt.Fprintf(b, "Rounds: %d | Actionable: %d\n", p.RoundsCompleted, p.ActionableCount)
		}
		if len(p.TestFilesModified) > 0 {
			fmt.Fprintf(b, "Test Files Modified: %s\n", strings.Join(p.TestFilesModified, ", "))
		}
	default:
		if p.Provider != "" || p.Model != "" {
			line := fmt.Sprintf("Provider: %s/%s", p.Provider, p.Model)
			if p.FallbackUsed {
				line += " (fallback used)"
			}
			fmt.Fprintln(b, line)
		}
	}

	if p.Degraded {
		fmt.Fprintln(b, "Degraded: true")
	}
	if p.RollbackFailed {
		fmt.Fprintln(b, "Rollback Failed: true")
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(b, "Warning: %s\n", strings.Join(strings.Fields(w), " "))
	}
}

func writeAllBody(b *strings.Builder, command, runID string, p payloadView) {
	switch command {
	case "dual":
		if p.Synthesis != nil && strings.TrimSpace(p.Synthesis.Response) != "" {
			writeSynthesis(b, p, false, false)
			if len(p.Results) > 0 && runID != "" {
				fmt.Fprintf(b, "\n(Individual branch responses saved in %s; inspect with: omni runs show %s --section results)\n", runID, runID)
			}
		} else {
			writeDualBranches(b, p)
		}
	case "review":
		writeReviewerNotes(b, p)
		writeFindingsSection(b, p)
	case "refine":
		if len(p.Reports) > 0 {
			writeReportNotes(b, p.Reports[len(p.Reports)-1], "")
		}
		writeFindingsSection(b, p)
		writeVerificationSection(b, p, false)
	case "research":
		writeRunResponse(b, p)
		if runID != "" {
			if p.Synthesizer == "" && len(p.Claims) == 0 && (p.Stats == nil || p.Stats.TotalClaims == 0) {
				if strings.TrimSpace(p.AuditErrata) != "" {
					fmt.Fprintf(b, "\n(Primary report and audit errata saved in %s; inspect with: omni runs show %s --section results)\n", runID, runID)
				} else {
					fmt.Fprintf(b, "\n(Primary report saved in %s; inspect with: omni runs show %s --section results)\n", runID, runID)
				}
			} else if len(p.Claims) > 0 || (p.Stats != nil && p.Stats.TotalClaims > 0) {
				fmt.Fprintf(b, "\n(Claim ledger and discovery briefs saved in %s; inspect with: omni runs show %s --section claims, --section results, or --section synthesis)\n", runID, runID)
			} else {
				fmt.Fprintf(b, "\n(Discovery briefs and audit notes saved in %s; inspect with: omni runs show %s --section results or --section synthesis)\n", runID, runID)
			}
		}
		if !p.OK && len(p.Attempts) > 0 {
			writeAttemptsSection(b, p)
		}
	default:
		writeRunResponse(b, p)
		if !p.OK && len(p.Attempts) > 0 {
			writeAttemptsSection(b, p)
		}
	}
	if p.Error != "" {
		fmt.Fprintf(b, "\nError: %s\n", p.Error)
	}
}

func writeRunResponse(b *strings.Builder, p payloadView) {
	if strings.TrimSpace(p.Response) != "" {
		fmt.Fprintf(b, "\n%s\n", strings.TrimRight(p.Response, "\n"))
		return
	}
	if p.StructuredOutput != nil {
		encoded, err := json.MarshalIndent(p.StructuredOutput, "", "  ")
		if err == nil {
			fmt.Fprintf(b, "\n%s\n", string(encoded))
		}
	}
}

func writeSynthesis(b *strings.Builder, p payloadView, explicit, researchFallback bool) {
	if p.Synthesis == nil {
		if p.Synthesizer != "" && strings.TrimSpace(p.Response) != "" {
			fmt.Fprintf(b, "\n## Synthesis (%s/%s)\n\n%s\n", p.Synthesizer, p.SynthesizerModel, strings.TrimRight(p.Response, "\n"))
			return
		}
		if explicit && researchFallback && p.Synthesizer == "" && strings.TrimSpace(p.Response) != "" {
			writeRunResponse(b, p)
			return
		}
		if explicit {
			fmt.Fprintln(b, "\n(no synthesis result)")
		}
		return
	}
	fmt.Fprintf(b, "\n## Synthesis (%s/%s)\n\n%s\n", p.Synthesis.Provider, p.Synthesis.Model, strings.TrimRight(p.Synthesis.Response, "\n"))
}

func writeDualBranches(b *strings.Builder, p payloadView) {
	if len(p.Results) == 0 && (len(p.Briefs) > 0 || strings.TrimSpace(p.AuditErrata) != "") {
		for i, br := range p.Briefs {
			fmt.Fprintf(b, "\n## Branch %d: %s/%s (%s)\n", i+1, br.Family, br.Model, br.Lens)
			if strings.TrimSpace(br.Brief) != "" {
				fmt.Fprintf(b, "\n%s\n", strings.TrimRight(br.Brief, "\n"))
			}
			if len(br.OpenQuestions) > 0 {
				fmt.Fprintln(b, "\nOpen questions:")
				for _, q := range br.OpenQuestions {
					fmt.Fprintf(b, "- %s\n", q)
				}
			}
		}
		if strings.TrimSpace(p.AuditErrata) != "" {
			fmt.Fprint(b, "\n## Audit Errata")
			if p.Auditor != "" {
				fmt.Fprintf(b, " (%s/%s)", p.Auditor, p.AuditorModel)
			}
			fmt.Fprintf(b, "\n\n%s\n", strings.TrimRight(p.AuditErrata, "\n"))
		}
		return
	}
	if len(p.Results) == 0 {
		fmt.Fprintln(b, "\n(no branch results)")
		return
	}
	for i, r := range p.Results {
		fmt.Fprintf(b, "\n## Branch %d: %s/%s (ok=%t)\n", i+1, r.Provider, r.Model, r.OK)
		if strings.TrimSpace(r.Response) != "" {
			fmt.Fprintf(b, "\n%s\n", strings.TrimRight(r.Response, "\n"))
		} else if r.StructuredOutput != nil {
			if encoded, err := json.MarshalIndent(r.StructuredOutput, "", "  "); err == nil {
				fmt.Fprintf(b, "\n%s\n", string(encoded))
			}
		}
		if r.Error != "" {
			fmt.Fprintf(b, "\nError: %s\n", r.Error)
		}
	}
}

func writeFindingsSection(b *strings.Builder, p payloadView) {
	findings := p.UnresolvedFindings
	heading := "Unresolved Findings"
	if len(findings) == 0 {
		findings = p.Findings
		heading = "Findings"
	}
	if len(findings) == 0 && (len(p.CritiqueIssues) > 0 || len(p.OpenQuestions) > 0) {
		if len(p.CritiqueIssues) > 0 {
			fmt.Fprintf(b, "\n## Critique Issues (%d)\n", len(p.CritiqueIssues))
			for _, c := range p.CritiqueIssues {
				fmt.Fprintf(b, "\n- [%s] %s — %s\n", c.Severity, c.Location, c.Problem)
				if c.Fix != "" {
					fmt.Fprintf(b, "  Fix: %s\n", c.Fix)
				}
			}
		}
		if len(p.OpenQuestions) > 0 {
			fmt.Fprintf(b, "\n## Open Questions (%d)\n\n", len(p.OpenQuestions))
			for _, q := range p.OpenQuestions {
				fmt.Fprintf(b, "- %s\n", q)
			}
		}
		return
	}
	if len(findings) == 0 {
		fmt.Fprintln(b, "\nNo findings.")
		return
	}
	fmt.Fprintf(b, "\n## %s (%d)\n", heading, len(findings))
	for _, f := range findings {
		loc := f.File
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.File, f.Line)
		}
		fmt.Fprintf(b, "\n- [%s] (%s) %s — %s\n", f.Severity, f.Category, loc, f.Title)
		if f.Trigger != "" {
			fmt.Fprintf(b, "  Trigger: %s\n", f.Trigger)
		}
		if f.Remediation != "" {
			fmt.Fprintf(b, "  Remediation: %s\n", f.Remediation)
		}
	}
}

func writeClaimsSection(b *strings.Builder, p payloadView) {
	if len(p.Claims) == 0 {
		fmt.Fprintln(b, "\n(no claims)")
		return
	}
	urls := make(map[string]string, len(p.Sources))
	for _, s := range p.Sources {
		urls[s.ID] = s.URL
	}
	fmt.Fprintf(b, "\n## Claims (%d)\n", len(p.Claims))
	for _, c := range p.Claims {
		fmt.Fprintf(b, "\n- [%s] (%s) %s\n", c.ID, c.Status, c.Claim)
		if c.CorrectedClaim != "" {
			fmt.Fprintf(b, "  Corrected: %s\n", c.CorrectedClaim)
		}
		if c.OriginFamily != "" || c.OriginModel != "" {
			fmt.Fprintf(b, "  Origin: %s/%s\n", c.OriginFamily, c.OriginModel)
		}
		for _, id := range c.SourceIDs {
			if u := urls[id]; u != "" {
				fmt.Fprintf(b, "  Source: %s\n", u)
			}
		}
		for _, v := range c.Verdicts {
			line := fmt.Sprintf("  Verifier %s/%s: %s", v.VerifierFamily, v.VerifierModel, v.Status)
			if v.Note != "" {
				line += " — " + v.Note
			}
			fmt.Fprintln(b, line)
			if v.CorrectedClaim != "" {
				fmt.Fprintf(b, "    Corrected: %s\n", v.CorrectedClaim)
			}
		}
	}
}

func writeReviewerNotes(b *strings.Builder, p payloadView) {
	multi := len(p.Reports) > 1
	for _, r := range p.Reports {
		prefix := ""
		if multi {
			prefix = fmt.Sprintf("[%s/%s] ", r.Provider, r.Model)
		}
		writeReportNotes(b, r, prefix)
	}
}

func writeReportNotes(b *strings.Builder, r reportView, prefix string) {
	summary := strings.TrimSpace(r.Summary)
	var areas []string
	for _, a := range r.UnverifiedAreas {
		if a = strings.TrimSpace(a); a != "" {
			areas = append(areas, a)
		}
	}
	if summary == "" && len(areas) == 0 {
		return
	}
	if summary != "" {
		fmt.Fprintf(b, "\n%sSummary: %s\n", prefix, summary)
	}
	if len(areas) > 0 {
		fmt.Fprintf(b, "\n%sUnverified Areas: %s\n", prefix, strings.Join(areas, ", "))
	}
}

func failedChecks(list []verifyView) []verifyView {
	var failed []verifyView
	for _, v := range list {
		if v.ReturnCode != 0 {
			failed = append(failed, v)
		}
	}
	return failed
}

func writeVerificationSection(b *strings.Builder, p payloadView, includePassing bool) {
	if len(p.Verification) == 0 && len(p.LatestVerification) == 0 {
		if includePassing {
			fmt.Fprintln(b, "\n(no verification commands)")
		}
		return
	}
	failed := failedChecks(p.Verification)
	list := p.Verification
	heading := "Verification"
	if !includePassing {
		heading = "Failed Verification"
		if latest := p.LatestVerification; len(latest) > 0 {
			latestFailed := failedChecks(latest)
			if len(latestFailed) == 0 {
				earlier := len(failed)
				if earlier > 0 {
					fmt.Fprintf(b, "\nVerification: %d command(s) passed (%d earlier check(s) failed and were repaired)\n", len(latest), earlier)
				} else {
					fmt.Fprintf(b, "\nVerification: %d command(s) passed\n", len(latest))
				}
				return
			}
			list = latestFailed
		} else {
			if len(failed) == 0 {
				fmt.Fprintf(b, "\nVerification: %d command(s) passed\n", len(p.Verification))
				return
			}
			if p.OK {
				fmt.Fprintf(b, "\nVerification: %d check(s) passed (%d earlier check(s) failed and were repaired)\n", len(p.Verification)-len(failed), len(failed))
				return
			}
			list = failed
		}
	}
	fmt.Fprintf(b, "\n## %s\n", heading)
	for _, v := range list {
		fmt.Fprintf(b, "\n- `%s` (exit=%d, %.2fs)\n", v.Command, v.ReturnCode, v.DurationSeconds)
		if strings.TrimSpace(v.Stderr) != "" {
			fmt.Fprintf(b, "  stderr: %s\n", strings.TrimSpace(v.Stderr))
		}
		if strings.TrimSpace(v.Stdout) != "" && v.ReturnCode != 0 {
			fmt.Fprintf(b, "  stdout: %s\n", strings.TrimSpace(v.Stdout))
		}
	}
}

func writeAttemptsSection(b *strings.Builder, p payloadView) {
	if len(p.Attempts) == 0 {
		wrote := false
		for i, r := range p.Results {
			if len(r.Attempts) == 0 {
				continue
			}
			wrote = true
			fmt.Fprintf(b, "\n## Branch %d Attempts (%s/%s)\n", i+1, r.Provider, r.Model)
			writeAttemptLines(b, r.Attempts)
		}
		if !wrote {
			fmt.Fprintln(b, "\n(no attempts recorded)")
		}
		return
	}
	fmt.Fprintln(b, "\n## Attempts")
	writeAttemptLines(b, p.Attempts)
}

func writeAttemptLines(b *strings.Builder, attempts []attemptView) {
	for i, a := range attempts {
		line := fmt.Sprintf("- #%d %s/%s: ok=%t stop=%s", i+1, a.Provider, a.Model, a.OK, a.StopReason)
		if a.ProviderRC != nil {
			line += fmt.Sprintf(" rc=%d", *a.ProviderRC)
		}
		line += fmt.Sprintf(" (%.2fs)", a.DurationSeconds)
		if a.Error != "" {
			line += " — " + a.Error
		}
		fmt.Fprintln(b, line)
	}
}

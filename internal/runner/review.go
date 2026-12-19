package runner

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
	"github.com/rjerrems/omni/internal/schema"
	"github.com/rjerrems/omni/internal/telemetry"
	"github.com/rjerrems/omni/internal/workspace"
)

// ReviewSchema is strict for both provider-native and local validation.
//
//go:embed review_schema.json
var ReviewSchema string

// ReviewReport is the structured JSON report returned by a single reviewer.
type ReviewReport struct {
	// Provider and Model identify the reviewer that authored the report. They
	// are set by the runner, never parsed from model output.
	Provider        string    `json:"provider"`
	Model           string    `json:"model"`
	Verdict         string    `json:"verdict"`
	Summary         string    `json:"summary"`
	Findings        []Finding `json:"findings"`
	InspectedScope  []string  `json:"inspected_scope"`
	UnverifiedAreas []string  `json:"unverified_areas"`
	reportRepaired  bool
}

// ReviewRequest configures an adversarial single or dual code review.
type ReviewRequest struct {
	Request
	Dual         bool
	Author       string
	ContextFiles []string
	GitDiff      bool
	GitDiffBase  string
	MinSeverity  string
}

// ReviewResponse is the aggregate outcome of Runner.Review.
type ReviewResponse struct {
	Response
	Verdict         string         `json:"verdict"`
	ActionableCount int            `json:"actionable_count"`
	MinSeverity     string         `json:"min_severity,omitempty"`
	Reports         []ReviewReport `json:"reports"`
	Findings        []Finding      `json:"findings"`
	Degraded        bool           `json:"degraded"`
}

var severityRank = map[string]int{"nit": 0, "low": 1, "medium": 2, "high": 3, "critical": 4}

func minimumSeverity(value string) (string, error) {
	if value == "" {
		return "medium", nil
	}
	if _, ok := severityRank[value]; !ok {
		return "", fmt.Errorf("invalid minimum severity %q", value)
	}
	return value, nil
}
func gated(findings []Finding, minimum string) []Finding {
	selected := []Finding{}
	for _, finding := range findings {
		if severityRank[finding.Severity] >= severityRank[minimum] {
			selected = append(selected, finding)
		}
	}
	return selected
}

// Review runs one or two orthogonal reviewers against the requested evidence.
func (r *Runner) Review(ctx context.Context, review ReviewRequest) (out ReviewResponse) {
	start := time.Now()
	minimum := "medium"
	var finishWorkflow func(Response, bool)
	review.Request, finishWorkflow = r.beginComposed(review.Request, "review")
	defer func() {
		out.ActionableCount = len(gated(out.Findings, minimum))
		out.DurationSeconds = seconds(start)
		if out.RollbackFailed || out.StopReason == StopReasonRollbackFailed {
			out.OK = false
			out.RollbackFailed = true
			out.StopReason = StopReasonRollbackFailed
			out.ReturnCode = int(ExitContractError)
			if ctx.Err() != nil {
				cause := context.Cause(ctx).Error()
				if out.Error == "" {
					out.Error = cause
				} else if !strings.Contains(out.Error, cause) {
					out.Error = out.Error + "; " + cause
				}
			} else if out.Error == "" {
				out.Error = "review rollback failed"
			}
		} else if ctx.Err() != nil {
			out.OK, out.ReturnCode, out.StopReason, out.Error = false, proc.CancellationCode(ctx), StopReason(proc.CancellationCode(ctx)), context.Cause(ctx).Error()
		}
		out.Verdict = aggregateVerdict(out.Reports)
		if out.OK && out.ReturnCode == 0 && out.Verdict == "REJECT" && out.ActionableCount == 0 && len(out.Reports) > 0 {
			out.Verdict = "PASS"
		}
		finResp := out.Response
		if out.Degraded && !strings.Contains(finResp.Error, "degraded output") {
			finResp.Error = "degraded output: " + finResp.Error
		}
		finishWorkflow(finResp, ctx.Err() != nil)
	}()
	out = ReviewResponse{Reports: []ReviewReport{}, Findings: []Finding{}}
	req, err := normalize(review.Request)
	if err != nil {
		out.Response = failure(req, 2, err)
		return out
	}
	cfg := r.modelConfig()
	modelFamily, _ := router.ProviderFamilyWithConfig(cfg, req.Model)
	prov := req.Provider
	if prov == "auto" {
		prov = ""
	}
	if (prov != "" && !cfg.RoleAllows("review", prov)) || (modelFamily != "" && !cfg.RoleAllows("review", modelFamily)) {
		target := prov
		if target == "" {
			target = modelFamily
		}
		out.Response = failure(req, 2, fmt.Errorf("%s is not allowed for review role", target))
		return out
	}
	minimum, err = minimumSeverity(review.MinSeverity)
	if err != nil {
		out.Response = failure(req, 2, err)
		return out
	}
	out.MinSeverity = minimum
	if review.Author != "" {
		author, authorErr := router.ProviderFamilyWithConfig(cfg, review.Author)
		if authorErr != nil {
			out.Response = failure(req, 2, fmt.Errorf("invalid author: %w", authorErr))
			return out
		}
		review.Author = author
	}
	req.Sandbox = "read-only"
	req.ClassifyText = req.Prompt
	if req.WorkflowID == "" {
		req.WorkflowID = newWorkflowID()
	}
	req.Subcommand, req.Role = "review", "reviewer"
	req.Exclude = append(append([]string{}, req.Exclude...), cfg.ExcludedForRole("review")...)
	if review.Author != "" {
		req.AuthorExclude = append(append([]string{}, req.AuthorExclude...), review.Author)
	}
	hasDiff := review.GitDiff || strings.TrimSpace(review.GitDiffBase) != ""
	w, openErr := workspace.Open(ctx, req.Dir)
	if openErr != nil && (hasDiff || !strings.Contains(openErr.Error(), "not a git repository")) {
		out.Response = failure(req, 2, openErr)
		return out
	}
	if w != nil && !req.workspaceLocked {
		releaseLock, lockErr := workspace.AcquireLock(ctx, w.Root, true)
		if lockErr != nil {
			if ctx.Err() != nil {
				out.Response = failure(req, proc.CancellationCode(ctx), lockErr)
			} else {
				out.Response = failure(req, 2, lockErr)
			}
			return out
		}
		req.workspaceLocked = true
		defer func() { _ = releaseLock() }()
	}
	req.GuardWorkspace = w != nil
	if req.promptNonce == "" {
		nonce, nonceErr := generatePromptNonce()
		if nonceErr != nil {
			out.Response = failure(req, 2, nonceErr)
			return out
		}
		req.promptNonce = nonce
	}
	req.GitDiff = hasDiff
	diff := ""
	if strings.TrimSpace(review.GitDiffBase) != "" {
		diff, err = w.PromptDiffFromRef(ctx, review.GitDiffBase, workspace.PromptDiffOptions{})
		if err != nil {
			out.Response = failure(req, 2, err)
			return out
		}
	} else if review.GitDiff {
		diff, err = w.PromptDiffFromHead(ctx, workspace.PromptDiffOptions{})
		if err != nil {
			out.Response = failure(req, 2, err)
			return out
		}
	}
	req.Prompt, err = PackagePrompt(ctx, req, review.ContextFiles, diff)
	if err != nil {
		out.Response = failure(req, 2, err)
		return out
	}
	// Classify once so dual reviews and report_repair retries reuse the same task.
	var classifyUsage Response
	classified := r.classifySemantic(ctx, cfg, req, router.ClassifyText(taskObjective(req)), &classifyUsage)
	req.classifiedTask = &classified
	firstReq := req
	if req.MaxTokens > 0 {
		if classifyUsage.TokensUsed >= req.MaxTokens {
			spent := Response{TokensUsed: classifyUsage.TokensUsed, Warnings: classifyUsage.Warnings}
			if classifyUsage.CostUSD != nil {
				addDecisionCost(&spent, *classifyUsage.CostUSD)
			}
			out.Response = spent
			out.OK, out.ReturnCode, out.StopReason = false, 4, "max_tokens"
			return out
		}
		firstReq.MaxTokens = req.MaxTokens - classifyUsage.TokensUsed
	}
	first, report := r.reviewOne(ctx, firstReq, minimum)
	if classifyUsage.CostUSD != nil {
		addDecisionCost(&first, *classifyUsage.CostUSD)
	}
	first.TokensUsed += classifyUsage.TokensUsed
	first.Warnings = append(classifyUsage.Warnings, first.Warnings...)
	out.Response = first
	if !first.OK {
		return out
	}
	out.Reports = append(out.Reports, report)
	out.Findings = append(out.Findings, report.Findings...)
	idx0 := 0
	r.emitReviewObserved(req, "reviewer", &idx0, report.Verdict, report.Findings, report.reportRepaired)
	if review.Dual {
		secondReq := req
		secondReq.branchIdx = 1
		secondReq.Provider, secondReq.Model = "", ""
		secondReq.Exclude = append(append([]string{}, req.Exclude...), first.Provider)
		if req.MaxTokens > 0 {
			if first.TokensUsed >= req.MaxTokens {
				out.OK, out.ReturnCode, out.StopReason = false, 4, "max_tokens"
				return out
			}
			secondReq.MaxTokens = req.MaxTokens - first.TokensUsed
		}
		second, secondReport := r.reviewOne(ctx, secondReq, minimum)
		mergeResponse(&out.Response, second)
		if !second.OK {
			if second.ReturnCode != 5 {
				return out
			}
			out.Degraded = true
			out.Warnings = append(out.Warnings, "only one orthogonal review family is available")
			out.OK, out.ReturnCode, out.Error = true, 0, ""
		} else {
			out.Reports = append(out.Reports, secondReport)
			idx1 := 1
			r.emitReviewObserved(secondReq, "reviewer", &idx1, secondReport.Verdict, secondReport.Findings, secondReport.reportRepaired)
			if len(report.Findings) > 0 && len(secondReport.Findings) > 0 {
				deciderReq := req
				// Reviewer eligibility applies only to the two reviews.
				deciderReq.Exclude = review.Exclude
				out.Findings = r.mergeDualFindings(ctx, cfg, deciderReq, report.Findings, secondReport.Findings, &out.Response)
				if req.MaxTokens > 0 && out.TokensUsed > req.MaxTokens {
					out.OK, out.ReturnCode, out.StopReason, out.Error = false, int(ExitMaxRounds), StopReasonMaxTokens, "token budget exceeded"
					return out
				}
			} else {
				out.Findings = mergeFindings(report.Findings, secondReport.Findings)
			}
			r.emitReviewObserved(req, "merged", nil, aggregateVerdict(out.Reports), out.Findings, false)
		}
	}
	deciderReq := req
	deciderReq.Exclude = review.Exclude
	out.Findings = r.calibrateFindings(ctx, cfg, deciderReq, &out.Response, diff, minimum, out.Findings, 0)
	if req.MaxTokens > 0 && out.TokensUsed > req.MaxTokens {
		out.OK, out.ReturnCode, out.StopReason, out.Error = false, int(ExitMaxRounds), StopReasonMaxTokens, "token budget exceeded"
		return out
	}
	out.ReturnCode, out.OK, out.StopReason = 0, true, "ok"
	if len(gated(out.Findings, minimum)) != 0 {
		out.ReturnCode, out.OK, out.StopReason = 4, false, "unresolved_findings"
	}
	out.DurationSeconds = seconds(start)
	return out
}

func aggregateVerdict(reports []ReviewReport) string {
	verdict := "NONE"
	for _, report := range reports {
		switch strings.ToUpper(report.Verdict) {
		case "REJECT", "REVISE":
			return "REJECT"
		case "COMMENT":
			verdict = "COMMENT"
		case "APPROVE":
			if verdict == "NONE" {
				verdict = "APPROVE"
			}
		}
	}
	return verdict
}

// reviewOne runs one reviewer, failing over across families on provider
// failures and repairing a malformed report once with the last provider.
// PhaseTimeout bounds each provider attempt rather than the whole review.
func (r *Runner) reviewOne(ctx context.Context, req Request, minimum string) (Response, ReviewReport) {
	req.Sandbox = "read-only"
	strict, err := schema.Load(ctx, ReviewSchema)
	if err != nil {
		return failure(req, 2, err), ReviewReport{}
	}
	req.Schema = strict
	req.Prompt += fmt.Sprintf(`

Act as an adversarial code reviewer. Inspect the evidence and relevant files. Check repository AGENTS.md or CLAUDE.md, if present, for local architecture and style conventions. Do not edit any files.
Grade findings by impact:
- critical/high: data loss, a security or auth flaw, a crash or panic, a race condition, or a broken core requirement.
- medium: a concrete bug, regression, contract violation, or missing test for a requested requirement on realistic inputs. Speculative edge cases and style preferences do not qualify.
- low/nit: defensive edge-case hardening outside typical usage, minor test or documentation polish, or style.
Findings at or above the active severity gate (%s) block workflow approval and trigger rejection or remediation. Findings below the gate are informational. Grade each finding by impact alone; do not raise or lower severity to influence approval.
Return only the required ReviewReport JSON. Use approve only for zero findings and revise when there are findings, even if all are below the gate. Each finding.id must be unique, and each finding.file must be workspace-relative (never absolute or containing ..). Report concrete triggers and actionable remediations. Disclose unverified areas.`, minimum)
	var combined Response
	reportRepaired := false
	for attempt := 0; attempt < 2; attempt++ {
		attemptReq := req
		if attempt == 1 {
			attemptReq.phaseName = "report_repair"
			reportRepaired = true
		}
		response := r.Run(ctx, attemptReq)
		mergeResponse(&combined, response)
		if !response.OK && !malformedOutput(response) {
			return combined, ReviewReport{}
		}
		var report ReviewReport
		if response.OK {
			report, err = parseReview(strict, response)
		} else {
			err = &reviewContractError{
				safeReason: "provider returned an invalid or malformed review response",
				cause:      fmt.Errorf("invalid review response: %s", response.Error),
			}
		}
		if err == nil {
			report.Provider, report.Model = response.Provider, response.Model
			report.reportRepaired = reportRepaired
			combined.OK, combined.ReturnCode, combined.StopReason, combined.Error = true, 0, "ok", ""
			return combined, report
		}
		// A malformed report is a provider failure, not a request contract error.
		combined.OK, combined.ReturnCode, combined.StopReason, combined.Error = false, 1, "provider_error", err.Error()
		if attempt == 1 {
			return combined, ReviewReport{}
		}
		if req.MaxTokens > 0 {
			if response.TokensUsed >= req.MaxTokens {
				combined.ReturnCode, combined.StopReason = 4, "max_tokens"
				return combined, ReviewReport{}
			}
			req.MaxTokens -= response.TokensUsed
		}
		if req.rawModel == nil {
			raw := req.Model
			req.rawModel = &raw
		}
		req.Provider, req.Model, req.NoFallback = response.Provider, response.Model, true
		req.ignoreAdapterCooldown = true
		// The invalid output is deliberately not promoted to trusted instructions.
		req.Prompt += fmt.Sprintf("\nYour previous response violated the review contract (%s). Repair it once and return JSON matching every required field, no extra fields.", safeReviewRepairReason(err))
	}
	return combined, ReviewReport{}
}

// malformedOutput reports whether a failed run ended with a provider's
// unusable output, which a repair prompt may fix.
func malformedOutput(response Response) bool {
	if response.orchestrationStopped ||
		response.RollbackFailed ||
		response.StopReason == StopReasonRollbackFailed ||
		response.ReturnCode >= int(ExitTimeout) ||
		response.ReturnCode == int(ExitContractError) ||
		response.ReturnCode == int(ExitMaxRounds) {
		return false
	}
	if response.Provider == "" || len(response.Attempts) == 0 {
		return false
	}
	return response.Attempts[len(response.Attempts)-1].ErrorClass == quota.AdapterError
}

type reviewContractError struct {
	safeReason string
	cause      error
}

func (e *reviewContractError) Error() string {
	if e.cause != nil {
		return e.cause.Error()
	}
	return e.safeReason
}

func (e *reviewContractError) Unwrap() error {
	return e.cause
}

func safeReviewRepairReason(err error) string {
	var contractErr *reviewContractError
	if errors.As(err, &contractErr) && contractErr.safeReason != "" {
		return contractErr.safeReason
	}
	return "response violated the review schema or contract"
}

func isSafeSchemaIdentifier(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '$' && c != '.' && c != '[' && c != ']' {
			return false
		}
	}
	return true
}

func classifySchemaValidationError(err error) string {
	msg := err.Error()
	switch {
	case strings.Contains(msg, "response is not json:"):
		return "response is not valid JSON"
	case strings.Contains(msg, ": rejected by schema"):
		return "response contains an unexpected property not allowed by the schema"
	case strings.Contains(msg, ": missing required property "):
		if path, key, ok := strings.Cut(msg, ": missing required property "); ok && isSafeSchemaIdentifier(path) && isSafeSchemaIdentifier(key) {
			return fmt.Sprintf("%s: missing required property %s", path, key)
		}
		return "response is missing a required property"
	case strings.Contains(msg, ": violates "):
		if path, constraint, ok := strings.Cut(msg, ": violates "); ok && isSafeSchemaIdentifier(path) && isSafeSchemaIdentifier(constraint) {
			return fmt.Sprintf("%s: violates %s", path, constraint)
		}
		return "response failed JSON schema validation"
	default:
		return "response failed JSON schema validation"
	}
}

func parseReview(strict *schema.Schema, response Response) (ReviewReport, error) {
	data := schema.ExtractJSON([]byte(response.Response))
	var err error
	if response.StructuredOutput != nil {
		data, err = json.Marshal(response.StructuredOutput)
		if err != nil {
			return ReviewReport{}, &reviewContractError{
				safeReason: "structured output could not be encoded as JSON",
				cause:      fmt.Errorf("encode review: %w", err),
			}
		}
	}
	if _, err = strict.Validate(data); err != nil {
		return ReviewReport{}, &reviewContractError{
			safeReason: classifySchemaValidationError(err),
			cause:      fmt.Errorf("validate review: %w", err),
		}
	}
	var report ReviewReport
	if err = json.Unmarshal(data, &report); err != nil {
		return report, &reviewContractError{
			safeReason: "response could not be decoded into ReviewReport",
			cause:      fmt.Errorf("decode review: %w", err),
		}
	}
	if (report.Verdict == "approve") != (len(report.Findings) == 0) {
		return report, &reviewContractError{
			safeReason: "review verdict contradicts findings",
			cause:      fmt.Errorf("review verdict contradicts findings"),
		}
	}
	ids := map[string]bool{}
	for _, finding := range report.Findings {
		if ids[finding.ID] {
			return report, &reviewContractError{
				safeReason: "duplicate finding id",
				cause:      fmt.Errorf("duplicate finding id %q", finding.ID),
			}
		}
		ids[finding.ID] = true
		clean := filepath.Clean(finding.File)
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) || strings.ContainsRune(clean, 0) {
			return report, &reviewContractError{
				safeReason: "finding file path must be workspace-relative (never absolute or containing ..)",
				cause:      fmt.Errorf("finding path escapes workspace: %q", finding.File),
			}
		}
	}
	return report, nil
}

func absDiff(a, b int) int {
	if a >= b {
		return a - b
	}
	return b - a
}

func mergeFindings(first, second []Finding) []Finding {
	merged := append([]Finding{}, first...)
	matchedFirst := make([]bool, len(first))

	for _, finding := range second {
		cleanFindingFile := filepath.Clean(finding.File)
		bestIdx := -1
		bestDist := -1

		for i := range first {
			if matchedFirst[i] {
				continue
			}
			if filepath.Clean(merged[i].File) != cleanFindingFile || merged[i].Category != finding.Category {
				continue
			}

			if merged[i].Line > 0 && finding.Line > 0 {
				dist := absDiff(merged[i].Line, finding.Line)
				if dist <= 15 {
					if bestIdx == -1 || dist < bestDist {
						bestIdx = i
						bestDist = dist
					}
				}
			} else {
				if merged[i].Line == finding.Line && strings.EqualFold(strings.TrimSpace(merged[i].Title), strings.TrimSpace(finding.Title)) {
					bestIdx = i
					break
				}
			}
		}

		if bestIdx >= 0 {
			matchedFirst[bestIdx] = true
			merged[bestIdx] = mergeMatchedFinding(merged[bestIdx], finding)
		} else {
			merged = append(merged, finding)
		}
	}
	return merged
}

func mergeMatchedFinding(first, second Finding) Finding {
	first.HighConfidence = true
	if severityRank[second.Severity] > severityRank[first.Severity] {
		first.Severity = second.Severity
		first.Category = second.Category
		first.Line = second.Line
		first.Title = second.Title
		first.Trigger = second.Trigger
		first.Remediation = second.Remediation
	}
	return first
}

func (r *Runner) emitReviewObserved(req Request, scope string, reviewerIdx *int, verdict string, findings []Finding, reportRepaired bool) {
	sev := &telemetry.SeverityCounts{}
	cat := &telemetry.CategoryCounts{}
	for _, f := range findings {
		switch strings.ToLower(f.Severity) {
		case "critical":
			sev.Critical++
		case "high":
			sev.High++
		case "medium":
			sev.Medium++
		case "low":
			sev.Low++
		case "nit":
			sev.Nit++
		default:
			sev.Medium++
		}
		switch slugOr(f.Category, "other") {
		case "correctness":
			cat.Correctness++
		case "concurrency":
			cat.Concurrency++
		case "security":
			cat.Security++
		case "resource_leak":
			cat.ResourceLeak++
		case "style":
			cat.Style++
		case "test_gap":
			cat.TestGap++
		default:
			cat.Other++
		}
	}
	p := &telemetry.ReviewObservedPayload{
		Verdict:        enumOf(strings.ToLower(verdict), "none"),
		Round:          req.Round,
		Scope:          enumOf(scope, "reviewer"),
		ReviewerIdx:    reviewerIdx,
		ReportRepaired: reportRepaired,
		BySeverity:     sev,
		ByCategory:     cat,
	}
	limit := len(findings)
	if limit > 50 {
		limit = 50
	}
	for _, f := range findings[:limit] {
		fp := telemetry.FindingFingerprint(filepath.Clean(f.File), slugOr(f.Category, "other"), strings.ToLower(strings.TrimSpace(f.Title)))
		p.Findings = append(p.Findings, telemetry.FindingRef{
			Fingerprint: fp,
			Category:    slugOr(f.Category, "other"),
			Severity:    enumOf(f.Severity, "medium"),
		})
	}
	env := telemetryEnvelope(req, telemetry.EventReviewObserved)
	env.ReviewObserved = p
	r.emitTelemetry(env)
}

package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/runner"
	"github.com/rjerrems/omni/internal/verify"
)

// ReviewGrade measures defect recall and actionable findings on clean reviews.
type ReviewGrade struct {
	ExpectedCount       int      `json:"expected_count"`
	MatchedCount        int      `json:"matched_count"`
	MissedIDs           []string `json:"missed_ids,omitempty"`
	ActionableCount     int      `json:"actionable_count"`
	TotalFindings       int      `json:"total_findings"`
	CleanFalsePositives int      `json:"clean_false_positives"`
	Recall              float64  `json:"recall"`
}

// ResearchGrade measures checklist coverage, link health, and domain leakage.
type ResearchGrade struct {
	ChecklistTotal   int      `json:"checklist_total"`
	ChecklistPassed  int      `json:"checklist_passed"`
	FailedItems      []string `json:"failed_items,omitempty"`
	URLsChecked      int      `json:"urls_checked"`
	URLsOK           int      `json:"urls_ok"`
	URLsUnverifiable int      `json:"urls_unverifiable"`
	URLsBroken       int      `json:"urls_broken"`
	BrokenURLs       []string `json:"broken_urls,omitempty"`
	DomainLeakage    []string `json:"domain_leakage,omitempty"`
	SemanticJudged   bool     `json:"semantic_judged,omitempty"`
	SemanticLeakage  bool     `json:"semantic_leakage,omitempty"`
}

// RunRecord is the graded outcome of one arm's attempt at a task.
type RunRecord struct {
	TaskID           string         `json:"task_id"`
	Track            string         `json:"track"`
	ArmName          string         `json:"arm_name"`
	Repeat           int            `json:"repeat"`
	UsedForTuning    bool           `json:"used_for_tuning"`
	Arm              ArmResult      `json:"arm"`
	Passed           bool           `json:"passed"`
	VisiblePassed    bool           `json:"visible_passed"`
	HoldoutPassed    bool           `json:"holdout_passed"`
	DefectEscaped    bool           `json:"defect_escaped"`
	ScopeViolations  []string       `json:"scope_violations,omitempty"`
	InvariantFailure string         `json:"invariant_failure,omitempty"`
	Review           *ReviewGrade   `json:"review,omitempty"`
	Research         *ResearchGrade `json:"research,omitempty"`
	DiffPath         string         `json:"diff_path,omitempty"`
	OutputPath       string         `json:"output_path"`
	StartedAt        time.Time      `json:"started_at"`
}

func newRunRecord(task Task, arm ArmResult) RunRecord {
	rec := RunRecord{TaskID: task.ID, Track: task.Track, ArmName: arm.ArmName, UsedForTuning: task.UsedForTuning, Arm: arm}
	if arm.NativeLeakDetected {
		rec.InvariantFailure = nativeLeakReason(arm)
	}
	return rec
}

func nativeLeakReason(arm ArmResult) string {
	if arm.NativeLeakDetail == "" {
		return "native leak detected"
	}
	return "native leak detected: " + arm.NativeLeakDetail
}

func (rec *RunRecord) addInfraError(err error) {
	rec.Arm.InfraError = true
	rec.Arm.Error = strings.TrimSpace(strings.Join([]string{rec.Arm.Error, err.Error()}, "\n"))
}

// GradeCoding checks scope, visible verification, and the injected holdouts.
func GradeCoding(ctx context.Context, task Task, manifestDir string, sb *Sandbox, armRes ArmResult) RunRecord {
	rec, _ := gradeCoding(ctx, task, manifestDir, sb, armRes)
	return rec
}

func gradeCoding(ctx context.Context, task Task, manifestDir string, sb *Sandbox, armRes ArmResult) (RunRecord, string) {
	rec := newRunRecord(task, armRes)
	diff, changed, err := sb.DiffFromHead(ctx)
	if err != nil {
		rec.addInfraError(fmt.Errorf("inspect submission: %w", err))
	}
	rec.ScopeViolations = CheckScope(changed, task.AllowedPaths)
	if len(rec.ScopeViolations) > 0 {
		reason := "scope violations: " + strings.Join(rec.ScopeViolations, ", ")
		if rec.InvariantFailure != "" {
			reason = rec.InvariantFailure + "\n" + reason
		}
		rec.InvariantFailure = reason
	}

	verifyCtx, cancel := withTaskTimeout(ctx, task.TimeoutSeconds)
	defer cancel()
	visibleFailure, err := runVerification(ctx, verifyCtx, sb.Dir, task.VisibleVerify)
	rec.VisiblePassed = err == nil && visibleFailure == ""
	if err != nil {
		rec.addInfraError(fmt.Errorf("run visible verification: %w", err))
	}
	holdoutFailure, err := verifyHoldout(ctx, verifyCtx, task, manifestDir, sb)
	rec.HoldoutPassed = err == nil && holdoutFailure == ""
	if err != nil {
		rec.addInfraError(fmt.Errorf("run holdout verification: %w", err))
	}
	rec.DefectEscaped = !rec.Arm.InfraError && rec.VisiblePassed && !rec.HoldoutPassed
	rec.Passed = !rec.Arm.InfraError && rec.InvariantFailure == "" && rec.VisiblePassed && rec.HoldoutPassed
	return rec, diff
}

func verifyHoldout(ctx, verifyCtx context.Context, task Task, manifestDir string, sb *Sandbox) (string, error) {
	if err := sb.InjectHoldoutFiles(manifestDir, task.HoldoutFiles); err != nil {
		return "", fmt.Errorf("inject holdout files: %w", err)
	}
	return runVerification(ctx, verifyCtx, sb.Dir, task.HoldoutVerify)
}

// runVerification treats nonzero command exits and task deadline expiry as failed checks.
func runVerification(parent, verifyCtx context.Context, dir string, commands []string) (string, error) {
	var failure string
	for _, cmd := range commands {
		result, err := verify.Run(verifyCtx, dir, cmd)
		if parent.Err() != nil {
			return "", context.Cause(parent)
		}
		if errors.Is(verifyCtx.Err(), context.DeadlineExceeded) {
			return fmt.Sprintf("%q exceeded the task verification deadline", cmd), nil
		}
		var exitErr *exec.ExitError
		if err != nil && !errors.As(err, &exitErr) {
			return "", fmt.Errorf("execute %q: %w", cmd, err)
		}
		if result.ReturnCode != 0 && failure == "" {
			failure = fmt.Sprintf("%q exited with code %d", cmd, result.ReturnCode)
		}
	}
	return failure, nil
}

var severityRanks = map[string]int{"nit": 0, "low": 1, "medium": 2, "high": 3, "critical": 4}

func severityRank(severity string, fallback int) int {
	if rank, ok := severityRanks[strings.ToLower(strings.TrimSpace(severity))]; ok {
		return rank
	}
	return fallback
}

func matchesReviewFile(expected, found string) bool {
	if expected == "" {
		return true
	}
	want, wantErr := cleanRelPath(strings.ReplaceAll(expected, "\\", "/"))
	got, gotErr := cleanRelPath(strings.ReplaceAll(found, "\\", "/"))
	return wantErr == nil && gotErr == nil && want == got
}

func containsAll(text string, terms []string) bool {
	for _, term := range terms {
		if !strings.Contains(text, strings.ToLower(term)) {
			return false
		}
	}
	return true
}

// GradeReview scores structured findings against the task's expected defects.
func GradeReview(task Task, armRes ArmResult) RunRecord {
	return GradeReviewWithJudge(context.Background(), nil, task, armRes)
}

// GradeReviewWithJudge is GradeReview plus optional semantic matching of defects that the
// deterministic keyword check missed. A nil judge or any judge error keeps the deterministic result.
func GradeReviewWithJudge(ctx context.Context, judge SemanticJudge, task Task, armRes ArmResult) RunRecord {
	rec := newRunRecord(task, armRes)
	grade := &ReviewGrade{ExpectedCount: len(task.ExpectedDefects), TotalFindings: len(armRes.Findings)}
	rec.Review = grade
	minRank := severityRank(task.MinSeverity, severityRanks["medium"])
	for _, finding := range armRes.Findings {
		if severityRank(finding.Severity, -1) >= minRank {
			grade.ActionableCount++
		}
	}

	eligible := !armRes.InfraError && !armRes.NativeLeakDetected
	if task.Clean {
		grade.CleanFalsePositives = grade.ActionableCount
		rec.Passed = eligible && armRes.OK && grade.CleanFalsePositives == 0
		return rec
	}

	deterministic := make([]bool, len(task.ExpectedDefects))
	var unmatched []int
	for i, defect := range task.ExpectedDefects {
		rank := severityRank(defect.MinSeverity, minRank)
		deterministic[i] = slices.ContainsFunc(armRes.Findings, func(finding runner.Finding) bool {
			return severityRank(finding.Severity, -1) >= rank &&
				matchesReviewFile(defect.File, finding.File) &&
				containsAll(strings.ToLower(finding.Title+" "+finding.Trigger+" "+finding.Remediation), defect.Keywords)
		})
		if !deterministic[i] || (len(defect.Keywords) == 0 && (defect.ID != "" || defect.Description != "")) {
			unmatched = append(unmatched, i)
		}
	}
	semantic := semanticReviewMatches(ctx, judge, task, armRes.Findings, minRank, unmatched)
	for i, defect := range task.ExpectedDefects {
		matched := deterministic[i]
		if v, ok := semantic[i]; ok {
			matched = v
		}
		if matched {
			grade.MatchedCount++
		} else {
			grade.MissedIDs = append(grade.MissedIDs, defect.ID)
		}
	}
	if grade.ExpectedCount > 0 {
		grade.Recall = float64(grade.MatchedCount) / float64(grade.ExpectedCount)
	}
	// Unresolved findings are a normal completion for a review of a buggy diff.
	rec.Passed = eligible && grade.MatchedCount == grade.ExpectedCount
	return rec
}

// GradeResearch applies the task's checklist and optionally checks cited links.
func GradeResearch(ctx context.Context, task Task, armRes ArmResult, client *http.Client, skipURLCheck bool) RunRecord {
	return GradeResearchWithJudge(ctx, nil, task, armRes, client, skipURLCheck)
}

// GradeResearchWithJudge is GradeResearch plus optional semantic checklist and domain-leakage
// judging in one batched call. Deterministic must_not_match violations still fail an item, and a
// nil judge or judge error keeps deterministic substring grading.
func GradeResearchWithJudge(ctx context.Context, judge SemanticJudge, task Task, armRes ArmResult, client *http.Client, skipURLCheck bool) RunRecord {
	rec := newRunRecord(task, armRes)
	grade := &ResearchGrade{ChecklistTotal: len(task.Checklist)}
	rec.Research = grade

	response := strings.ToLower(armRes.Response)
	var semPassed, semJudged []bool
	var semLeak, semLeakJudged bool
	if armRes.Response != "" {
		semPassed, semJudged, semLeak, semLeakJudged = semanticResearch(ctx, judge, task, armRes.Response)
	}
	grade.SemanticJudged = slices.Contains(semJudged, true) || semLeakJudged
	for i, item := range task.Checklist {
		forbidden := slices.ContainsFunc(item.MustNotMatch, func(term string) bool {
			return strings.Contains(response, strings.ToLower(term))
		})
		ok := containsAll(response, item.MustMatch)
		if semJudged != nil && semJudged[i] {
			ok = semPassed[i]
		}
		if ok && !forbidden {
			grade.ChecklistPassed++
		} else {
			grade.FailedItems = append(grade.FailedItems, item.ID)
		}
	}

	if task.Track == "T5" {
		prompt := strings.ToLower(task.Prompt)
		for _, phrase := range []string{"sharding", "ga managed services", "dpa notice", "day 1 checklist"} {
			if strings.Contains(response, phrase) && !strings.Contains(prompt, phrase) {
				grade.DomainLeakage = append(grade.DomainLeakage, phrase)
			}
		}
		if semLeakJudged && semLeak {
			grade.SemanticLeakage = true
			if len(grade.DomainLeakage) == 0 {
				grade.DomainLeakage = append(grade.DomainLeakage, "semantic:off_topic")
			}
		}
	}
	if !skipURLCheck {
		checkResearchURLs(ctx, armRes.Response, client, grade)
	}
	rec.Passed = !armRes.InfraError && armRes.OK && !armRes.NativeLeakDetected &&
		grade.ChecklistPassed == grade.ChecklistTotal && len(grade.DomainLeakage) == 0
	return rec
}

var researchURLPattern = regexp.MustCompile(`(?i)https?://[^\s<>"'` + "`" + `]+`)

func researchURLs(response string) []string {
	const limit = 30
	seen := make(map[string]bool)
	var urls []string
	for _, match := range researchURLPattern.FindAllString(response, -1) {
		// Keep balanced parentheses in URL paths and drop surrounding Markdown punctuation.
		parens, brackets := 0, 0
		for i, ch := range match {
			switch ch {
			case '(':
				parens++
			case ')':
				parens--
			case '[':
				brackets++
			case ']':
				brackets--
			}
			if parens < 0 || brackets < 0 {
				match = match[:i]
				break
			}
		}
		match = strings.TrimRight(match, ".,;:!?}")
		parsed, err := url.Parse(match)
		if err != nil || parsed.Hostname() == "" || seen[match] {
			continue
		}
		seen[match] = true
		urls = append(urls, match)
		if len(urls) == limit {
			break
		}
	}
	return urls
}

func checkResearchURLs(ctx context.Context, response string, client *http.Client, grade *ResearchGrade) {
	if client == nil {
		client = http.DefaultClient
	}
	probeClient := *client
	probeClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	for _, link := range researchURLs(response) {
		if ctx.Err() != nil {
			break
		}
		status := probeURL(ctx, &probeClient, http.MethodHead, link)
		if status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented {
			status = probeURL(ctx, &probeClient, http.MethodGet, link)
		}
		grade.URLsChecked++
		switch {
		case status >= 200 && status < 400:
			grade.URLsOK++
		case status == http.StatusForbidden || status == http.StatusTooManyRequests:
			grade.URLsUnverifiable++
		default:
			grade.URLsBroken++
			grade.BrokenURLs = append(grade.BrokenURLs, link)
		}
	}
}

func probeURL(ctx context.Context, client *http.Client, method, link string) int {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, link, nil)
	if err != nil {
		return 0
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// ValidationResult records whether a task's reference or review fixture is valid.
type ValidationResult struct {
	TaskID string
	Track  string
	Valid  bool
	Error  string
}

// ValidateManifest checks the coding references and review patches supplied by m.
func ValidateManifest(ctx context.Context, m Manifest, manifestDir string) []ValidationResult {
	var results []ValidationResult
	for _, task := range m.Tasks {
		var err error
		switch {
		case (task.Track == "T1" || task.Track == "T2") && task.ReferenceSHA != "":
			err = validateCodingReference(ctx, task, manifestDir)
		case task.Track == "T3" && task.ReviewPatch != "":
			sb, prepErr := prepareTaskWorkspace(ctx, task, manifestDir)
			err = prepErr
			if sb != nil {
				_ = sb.Close()
			}
		default:
			continue
		}
		result := ValidationResult{TaskID: task.ID, Track: task.Track, Valid: err == nil}
		if err != nil {
			result.Error = err.Error()
		}
		results = append(results, result)
	}
	return results
}

func validateCodingReference(ctx context.Context, task Task, manifestDir string) error {
	for _, revision := range []struct {
		label    string
		sha      string
		wantPass bool
	}{
		{"base", task.BaseSHA, false},
		{"reference", task.ReferenceSHA, true},
	} {
		sb, err := PrepareWorkspace(ctx, manifestPath(manifestDir, task.Repo), revision.sha, task.PrewarmCmd)
		if err != nil {
			return fmt.Errorf("prepare %s revision: %w", revision.label, err)
		}
		verifyCtx, cancel := withTaskTimeout(ctx, task.TimeoutSeconds)
		failure, err := verifyHoldout(ctx, verifyCtx, task, manifestDir, sb)
		cancel()
		_ = sb.Close()
		if err != nil {
			return fmt.Errorf("check %s holdouts: %w", revision.label, err)
		}
		if revision.wantPass && failure != "" {
			return fmt.Errorf("holdout verification failed on reference revision: %s", failure)
		}
		if !revision.wantPass && failure == "" {
			return fmt.Errorf("holdout verification passed on base revision")
		}
	}
	return nil
}

func manifestPath(dir, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(dir, name)
}

func prepareTaskWorkspace(ctx context.Context, task Task, manifestDir string) (*Sandbox, error) {
	if task.Track == "T5" {
		dir, err := os.MkdirTemp("", "omni-eval-research-*")
		if err != nil {
			return nil, fmt.Errorf("create research workspace: %w", err)
		}
		return &Sandbox{Dir: dir}, nil
	}
	sb, err := PrepareWorkspace(ctx, manifestPath(manifestDir, task.Repo), task.BaseSHA, task.PrewarmCmd)
	if err != nil {
		return nil, fmt.Errorf("prepare workspace: %w", err)
	}
	if task.Track == "T3" && task.ReviewPatch != "" {
		if err := sb.ApplyUncommittedPatch(ctx, manifestPath(manifestDir, task.ReviewPatch)); err != nil {
			_ = sb.Close()
			return nil, err
		}
	}
	return sb, nil
}

// SuiteArm pairs an arm's display name with its executor.
type SuiteArm struct {
	Name string
	Arm  Arm
}

// SuiteConfig configures a serial evaluation suite.
type SuiteConfig struct {
	Mode         string
	ManifestPath string
	Arms         []SuiteArm
	TrackFilter  []string
	TaskFilter   []string
	Repeats      int
	OutDir       string
	HTTPClient   *http.Client
	SkipURLCheck bool
	// SemanticJudge optionally enables semantic grading for T3 and T5; nil keeps it deterministic.
	SemanticJudge SemanticJudge
}

// SuiteResult holds the ordered graded attempts and scorecard metadata.
type SuiteResult struct {
	Mode         string
	ManifestPath string
	Arms         []string
	TaskCount    int
	Repeats      int
	Records      []RunRecord
}

// RunSuite evaluates tasks serially and writes the attempt log and scorecard.
func RunSuite(ctx context.Context, cfg SuiteConfig) (SuiteResult, error) {
	res := SuiteResult{Mode: cfg.Mode, ManifestPath: cfg.ManifestPath, Repeats: cfg.Repeats}
	if cfg.Repeats < 1 || len(cfg.Arms) == 0 || cfg.OutDir == "" {
		return res, fmt.Errorf("suite requires at least one repeat, an arm, and an output directory")
	}
	for _, arm := range cfg.Arms {
		if strings.TrimSpace(arm.Name) == "" || arm.Arm == nil || slices.Contains(res.Arms, arm.Name) {
			return res, fmt.Errorf("suite arms require unique names and an executor")
		}
		res.Arms = append(res.Arms, arm.Name)
	}

	m, manifestDir, err := LoadManifest(cfg.ManifestPath)
	if err != nil {
		return res, err
	}
	var tasks []Task
	for _, task := range m.Tasks {
		if len(cfg.TrackFilter) > 0 && !slices.Contains(cfg.TrackFilter, task.Track) {
			continue
		}
		if len(cfg.TaskFilter) > 0 && !slices.Contains(cfg.TaskFilter, task.ID) {
			continue
		}
		tasks = append(tasks, task)
	}
	res.TaskCount = len(tasks)

	artifacts := filepath.Join(cfg.OutDir, "artifacts")
	if err := os.MkdirAll(artifacts, 0o755); err != nil {
		return res, fmt.Errorf("create suite artifacts directory: %w", err)
	}
	log, err := os.Create(filepath.Join(cfg.OutDir, "results.jsonl"))
	if err != nil {
		return res, fmt.Errorf("create results log: %w", err)
	}
	defer func() { _ = log.Close() }()
	encoder := json.NewEncoder(log)
	for _, task := range tasks {
		for repeat := 1; repeat <= cfg.Repeats; repeat++ {
			for _, arm := range cfg.Arms {
				if err := ctx.Err(); err != nil {
					return res, err
				}
				rec, err := runSuiteAttempt(ctx, cfg, task, manifestDir, arm, repeat, artifacts)
				if err := ctx.Err(); err != nil {
					return res, err
				}
				if err != nil {
					return res, fmt.Errorf("record task %q arm %q repeat %d: %w", task.ID, arm.Name, repeat, err)
				}
				if err := encoder.Encode(rec); err != nil {
					return res, fmt.Errorf("write results log: %w", err)
				}
				res.Records = append(res.Records, rec)
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if err := log.Close(); err != nil {
		return res, fmt.Errorf("close results log: %w", err)
	}
	if err := os.WriteFile(filepath.Join(cfg.OutDir, "report.md"), []byte(RenderMarkdown(res)), 0o644); err != nil {
		return res, fmt.Errorf("write scorecard: %w", err)
	}
	return res, nil
}

func runSuiteAttempt(ctx context.Context, cfg SuiteConfig, task Task, manifestDir string, arm SuiteArm, repeat int, artifactRoot string) (RunRecord, error) {
	started := time.Now().UTC()
	var rec RunRecord
	var diff string
	sb, err := prepareTaskWorkspace(ctx, task, manifestDir)
	if err != nil {
		rec = newRunRecord(task, ArmResult{ArmName: arm.Name})
		rec.addInfraError(err)
	} else {
		defer func() { _ = sb.Close() }()
		armRes := arm.Arm.Run(ctx, task, sb.Dir)
		if err := ctx.Err(); err != nil {
			return rec, err
		}
		armRes.ArmName = arm.Name
		switch task.Track {
		case "T1", "T2":
			rec, diff = gradeCoding(ctx, task, manifestDir, sb, armRes)
		case "T3":
			rec = GradeReviewWithJudge(ctx, cfg.SemanticJudge, task, armRes)
		case "T5":
			rec = GradeResearchWithJudge(ctx, cfg.SemanticJudge, task, armRes, cfg.HTTPClient, cfg.SkipURLCheck)
		}
	}
	if err := ctx.Err(); err != nil {
		return rec, err
	}
	rec.StartedAt = started
	rec.Repeat = repeat

	dir, err := os.MkdirTemp(artifactRoot, "attempt-*")
	if err != nil {
		return rec, fmt.Errorf("create attempt directory: %w", err)
	}
	if task.Track == "T1" || task.Track == "T2" {
		rec.DiffPath = filepath.Join(dir, "submission.diff")
		if err := os.WriteFile(rec.DiffPath, []byte(diff), 0o644); err != nil {
			return rec, fmt.Errorf("write submission diff: %w", err)
		}
	}
	rec.OutputPath = filepath.Join(dir, "output.json")
	output, err := json.MarshalIndent(rec.Arm, "", "  ")
	if err != nil {
		return rec, fmt.Errorf("encode arm output: %w", err)
	}
	if err := os.WriteFile(rec.OutputPath, append(output, '\n'), 0o644); err != nil {
		return rec, fmt.Errorf("write arm output: %w", err)
	}
	return rec, nil
}

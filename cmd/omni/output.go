package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/rjerrems/omni/internal/paths"
	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/runner"
	"github.com/rjerrems/omni/internal/runs"
)

// Output is deliberately written even if ctx has been canceled.
func writeJSON(ctx context.Context, stdout, stderr io.Writer, value any, code int) int {
	value, code = normalizeCancelledValue(ctx, value, code)
	if err := json.NewEncoder(stdout).Encode(value); err != nil {
		return reportPublicationError(ctx, stderr, code, responseRollbackFailed(value), fmt.Errorf("write json: %w", err))
	}
	return code
}

func emitError(ctx context.Context, stdout, stderr io.Writer, jsonOutput bool, code int, err error) int {
	if ctx.Err() != nil {
		code, err = proc.CancellationCode(ctx), context.Cause(ctx)
	}
	if jsonOutput {
		return writeJSON(ctx, stdout, stderr, runner.Response{StopReason: runner.StopReason(code), ReturnCode: code, Error: err.Error(), Attempts: []runner.Attempt{}}, code)
	}
	if _, writeErr := fmt.Fprintln(stderr, err); writeErr != nil {
		return publicationExitCode(ctx, code, false)
	}
	return code
}

func publicationExitCode(ctx context.Context, priorExit int, rollbackFailed bool) int {
	if rollbackFailed {
		if priorExit != 0 {
			return priorExit
		}
		return int(runner.ExitContractError)
	}
	if ctx.Err() != nil {
		return proc.CancellationCode(ctx)
	}
	if priorExit >= int(runner.ExitTimeout) || priorExit == int(runner.ExitContractError) {
		return priorExit
	}
	return 1
}

func responseRollbackFailed(value any) bool {
	switch response := value.(type) {
	case runner.Response:
		return response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed
	case runner.ReviewResponse:
		return response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed
	case runner.RefineResponse:
		return response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed
	case runner.DualResponse:
		return response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed
	case runner.ResearchResponse:
		return response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed
	default:
		return false
	}
}

func reportPublicationError(ctx context.Context, stderr io.Writer, priorExit int, rollbackFailed bool, pubErr error) int {
	msg := pubErr.Error()
	if ctx.Err() != nil {
		if cause := context.Cause(ctx); cause != nil && !strings.Contains(msg, cause.Error()) {
			msg = fmt.Sprintf("%s (after %v)", msg, cause)
		}
	}
	_, _ = fmt.Fprintln(stderr, msg)
	return publicationExitCode(ctx, priorExit, rollbackFailed)
}

// canonicalPath returns an absolute, cleaned path with the parent directory's
// symlinks resolved when possible.
func canonicalPath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return filepath.Clean(path)
	}
	if dir, evalErr := filepath.EvalSymlinks(filepath.Dir(abs)); evalErr == nil {
		return filepath.Join(dir, filepath.Base(abs))
	}
	return abs
}

// findOverlappingInputPath returns the first input or config path that refers
// to the same file as outputFile, or "" when none does.
func findOverlappingInputPath(outputFile, dir, promptFile, schemaSource, modelsFile, quotaPath, experimentsFile string, contextFiles []string) string {
	if outputFile == "" {
		return ""
	}
	outCanon := canonicalPath(outputFile)
	outInfo, outErr := os.Stat(outputFile)
	overlaps := func(path string) bool {
		if canonicalPath(path) == outCanon {
			return true
		}
		if outErr != nil {
			return false
		}
		info, err := os.Stat(path)
		return err == nil && os.SameFile(outInfo, info)
	}
	var candidates []string
	if promptFile != "" && promptFile != "-" {
		candidates = append(candidates, promptFile)
	}
	if schemaSource != "" {
		if info, err := os.Stat(schemaSource); err == nil && !info.IsDir() {
			candidates = append(candidates, schemaSource)
		}
	}
	for _, p := range []string{modelsFile, quotaPath, experimentsFile} {
		if p != "" {
			candidates = append(candidates, p)
		}
	}
	for _, p := range contextFiles {
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) && dir != "" {
			p = filepath.Join(dir, p)
		}
		candidates = append(candidates, p)
	}
	for _, c := range candidates {
		if overlaps(c) {
			return c
		}
	}
	return ""
}

func removeStaleOutput(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove stale output: %w", err)
	}
	return nil
}

type compactBranchSummary struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

type compactReportSummary struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Verdict  string `json:"verdict,omitempty"`
}

type compactSummary struct {
	OK               bool                   `json:"ok"`
	ReturnCode       int                    `json:"returncode"`
	StopReason       string                 `json:"stop_reason"`
	OutputFile       string                 `json:"output_file,omitempty"`
	RunID            string                 `json:"run_id,omitempty"`
	RunFile          string                 `json:"run_file,omitempty"`
	Provider         string                 `json:"provider,omitempty"`
	Model            string                 `json:"model,omitempty"`
	Builder          string                 `json:"builder,omitempty"`
	BuilderModel     string                 `json:"builder_model,omitempty"`
	Critic           string                 `json:"critic,omitempty"`
	CriticModel      string                 `json:"critic_model,omitempty"`
	Auditor          string                 `json:"auditor,omitempty"`
	AuditorModel     string                 `json:"auditor_model,omitempty"`
	Families         []string               `json:"families,omitempty"`
	Synthesizer      string                 `json:"synthesizer,omitempty"`
	SynthesizerModel string                 `json:"synthesizer_model,omitempty"`
	Verdict          string                 `json:"verdict,omitempty"`
	Rounds           *int                   `json:"rounds,omitempty"`
	RoundsCompleted  *int                   `json:"rounds_completed,omitempty"`
	ActionableCount  *int                   `json:"actionable_count,omitempty"`
	MinSeverity      string                 `json:"min_severity,omitempty"`
	Converged        *bool                  `json:"converged,omitempty"`
	FallbackUsed     *bool                  `json:"fallback_used,omitempty"`
	DurationSeconds  float64                `json:"duration_s"`
	TokensUsed       *int                   `json:"tokens_used,omitempty"`
	TotalTokens      *int                   `json:"total_tokens,omitempty"`
	Degraded         bool                   `json:"degraded,omitempty"`
	RollbackFailed   bool                   `json:"rollback_failed,omitempty"`
	Results          []compactBranchSummary `json:"results,omitempty"`
	Synthesis        *compactBranchSummary  `json:"synthesis,omitempty"`
	Reports          []compactReportSummary `json:"reports,omitempty"`
	Warnings         []string               `json:"warnings,omitempty"`
	Error            string                 `json:"error,omitempty"`
}

func compactJSONSummary(fullJSON []byte, outputFile string) ([]byte, error) {
	return compactJSONSummaryWithRun(fullJSON, outputFile, "", "")
}

func compactJSONSummaryWithRun(fullJSON []byte, outputFile, runID, runFile string) ([]byte, error) {
	var parsed struct {
		OK               *bool                  `json:"ok"`
		ReturnCode       *int                   `json:"returncode"`
		StopReason       string                 `json:"stop_reason"`
		Provider         string                 `json:"provider"`
		Model            string                 `json:"model"`
		Builder          string                 `json:"builder"`
		BuilderModel     string                 `json:"builder_model"`
		Critic           string                 `json:"critic"`
		CriticModel      string                 `json:"critic_model"`
		Auditor          string                 `json:"auditor"`
		AuditorModel     string                 `json:"auditor_model"`
		Families         []string               `json:"families"`
		Synthesizer      string                 `json:"synthesizer"`
		SynthesizerModel string                 `json:"synthesizer_model"`
		Verdict          string                 `json:"verdict"`
		Rounds           *int                   `json:"rounds"`
		RoundsCompleted  *int                   `json:"rounds_completed"`
		ActionableCount  *int                   `json:"actionable_count"`
		MinSeverity      string                 `json:"min_severity"`
		Converged        *bool                  `json:"converged"`
		FallbackUsed     *bool                  `json:"fallback_used"`
		DurationSeconds  float64                `json:"duration_s"`
		TokensUsed       int                    `json:"tokens_used"`
		TotalTokens      *int                   `json:"total_tokens"`
		Degraded         bool                   `json:"degraded"`
		RollbackFailed   bool                   `json:"rollback_failed"`
		Results          []compactBranchSummary `json:"results"`
		Synthesis        *compactBranchSummary  `json:"synthesis"`
		Reports          []compactReportSummary `json:"reports"`
		Warnings         []string               `json:"warnings"`
		Error            string                 `json:"error"`
	}
	if err := json.Unmarshal(fullJSON, &parsed); err != nil {
		return nil, fmt.Errorf("decode output summary fields: %w", err)
	}
	var okVal bool
	if parsed.OK != nil {
		okVal = *parsed.OK
	} else if parsed.ReturnCode == nil && parsed.Error == "" {
		okVal = true
	}
	var rcVal int
	if parsed.ReturnCode != nil {
		rcVal = *parsed.ReturnCode
	}
	stopReason := parsed.StopReason
	if stopReason == "" {
		stopReason = runner.StopReason(rcVal)
	}
	summary := compactSummary{
		OK:               okVal,
		ReturnCode:       rcVal,
		StopReason:       stopReason,
		OutputFile:       outputFile,
		RunID:            runID,
		RunFile:          runFile,
		Provider:         parsed.Provider,
		Model:            parsed.Model,
		Builder:          parsed.Builder,
		BuilderModel:     parsed.BuilderModel,
		Critic:           parsed.Critic,
		CriticModel:      parsed.CriticModel,
		Auditor:          parsed.Auditor,
		AuditorModel:     parsed.AuditorModel,
		Families:         parsed.Families,
		Synthesizer:      parsed.Synthesizer,
		SynthesizerModel: parsed.SynthesizerModel,
		Verdict:          parsed.Verdict,
		Rounds:           parsed.Rounds,
		RoundsCompleted:  parsed.RoundsCompleted,
		ActionableCount:  parsed.ActionableCount,
		MinSeverity:      parsed.MinSeverity,
		Converged:        parsed.Converged,
		FallbackUsed:     parsed.FallbackUsed,
		DurationSeconds:  parsed.DurationSeconds,
		Degraded:         parsed.Degraded,
		RollbackFailed:   parsed.RollbackFailed,
		Results:          parsed.Results,
		Synthesis:        parsed.Synthesis,
		Reports:          parsed.Reports,
	}
	if parsed.TotalTokens != nil {
		summary.TotalTokens = parsed.TotalTokens
	} else {
		tokensUsed := parsed.TokensUsed
		summary.TokensUsed = &tokensUsed
	}
	for _, w := range parsed.Warnings {
		if len(w) > 160 {
			w = w[:160] + "..."
		}
		summary.Warnings = append(summary.Warnings, w)
		if len(summary.Warnings) >= 3 {
			break
		}
	}
	if len(parsed.Error) > 240 {
		summary.Error = parsed.Error[:240] + "..."
	} else {
		summary.Error = parsed.Error
	}
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(summary); err != nil {
		return nil, fmt.Errorf("encode compact summary: %w", err)
	}
	return buf.Bytes(), nil
}

func atomicOutput(path string, data []byte) (err error) {
	file, err := os.CreateTemp(filepath.Dir(path), ".omni-output-*")
	if err != nil {
		return fmt.Errorf("create output: %w", err)
	}
	temp := file.Name()
	defer func() {
		removeErr := os.Remove(temp)
		if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove output temporary file: %w", removeErr))
		}
	}()
	if _, err = file.Write(data); err != nil {
		return errors.Join(fmt.Errorf("write output: %w", err), file.Close())
	}
	if err = file.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync output: %w", err), file.Close())
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("close output: %w", err)
	}
	if err = os.Rename(temp, path); err != nil {
		return fmt.Errorf("replace output: %w", err)
	}
	return nil
}

func normalizeCancelledValue(ctx context.Context, value any, code int) (any, int) {
	if ctx.Err() == nil {
		return value, code
	}
	code = proc.CancellationCode(ctx)
	switch response := value.(type) {
	case runner.Response:
		if response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed {
			code = response.ReturnCode
		} else {
			response.OK, response.ReturnCode, response.StopReason, response.Error = false, code, runner.StopReason(code), context.Cause(ctx).Error()
		}
		return response, code
	case runner.ReviewResponse:
		if response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed {
			code = response.ReturnCode
		} else {
			response.OK, response.ReturnCode, response.StopReason, response.Error = false, code, runner.StopReason(code), context.Cause(ctx).Error()
		}
		return response, code
	case runner.RefineResponse:
		if response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed {
			code = response.ReturnCode
		} else {
			response.OK, response.ReturnCode, response.StopReason, response.Error = false, code, runner.StopReason(code), context.Cause(ctx).Error()
		}
		return response, code
	case runner.ResearchResponse:
		if response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed {
			code = response.ReturnCode
		} else {
			response.OK, response.ReturnCode, response.StopReason, response.Error = false, code, runner.StopReason(code), context.Cause(ctx).Error()
		}
		return response, code
	case runner.DualResponse:
		if response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed {
			code = response.ReturnCode
		} else {
			response.OK, response.ReturnCode, response.StopReason, response.Error = false, code, runner.StopReason(code), context.Cause(ctx).Error()
		}
		return response, code
	default:
		return runner.Response{StopReason: runner.StopReason(code), ReturnCode: code, Error: context.Cause(ctx).Error(), Attempts: []runner.Attempt{}}, code
	}
}

// persistRunRecord saves an already-normalized value; nil store means persistence is off.
func persistRunRecord(stderr io.Writer, store *runs.Store, command string, req runner.Request, value any, ndjson bool) (runs.Record, string) {
	payload, err := json.Marshal(value)
	if err != nil {
		if store != nil {
			warnRunRecord(stderr, ndjson, fmt.Sprintf("marshal run record: %v", err))
		}
		return runs.Record{}, ""
	}
	record := runs.Record{Command: command, WorkflowID: req.WorkflowID, Payload: payload}
	if store == nil {
		return record, ""
	}
	cwd := req.Dir
	if cwd == "" {
		if wd, wdErr := os.Getwd(); wdErr == nil {
			cwd = wd
		}
	}
	rec, runFile, err := store.SaveWithWorkflowID(context.Background(), command, cwd, req.WorkflowID, payload)
	if err != nil {
		warnRunRecord(stderr, ndjson, fmt.Sprintf("save run record: %v", err))
		return record, ""
	}
	return rec, runFile
}

func warnRunRecord(stderr io.Writer, ndjson bool, msg string) {
	if ndjson {
		_ = json.NewEncoder(stderr).Encode(map[string]string{"type": "warning", "event": "run_record", "message": msg})
		return
	}
	_, _ = fmt.Fprintf(stderr, "warning: %s\n", msg)
}

// runsPersistenceDisabled reports whether OMNI_RUNS_DIR or AGENT_RUNNER_RUNS_DIR opts out of run records.
func runsPersistenceDisabled() bool {
	switch strings.ToLower(paths.FirstEnv("OMNI_RUNS_DIR", "AGENT_RUNNER_RUNS_DIR")) {
	case "off", "none":
		return true
	}
	return false
}

func normalizeTyped[T any](ctx context.Context, value T, code int) (T, int) {
	n, c := normalizeCancelledValue(ctx, value, code)
	return n.(T), c
}

func publishFormattedOrJSON(ctx context.Context, stdout, origStdout, stderr io.Writer, outputFile, format string, rec runs.Record, runFile string, value any, code int) int {
	// value and code were normalized before persistence; publish them verbatim
	// so cancellation arriving later cannot make outputs disagree with the saved record.
	normalized, finalCode := value, code
	if format == "auto" || format == "json" {
		if err := json.NewEncoder(stdout).Encode(normalized); err != nil {
			return reportPublicationError(ctx, stderr, finalCode, responseRollbackFailed(normalized), fmt.Errorf("write json: %w", err))
		}
		return finalCode
	}
	if outputFile != "" {
		if err := json.NewEncoder(stdout).Encode(normalized); err != nil {
			return reportPublicationError(ctx, stderr, finalCode, responseRollbackFailed(normalized), fmt.Errorf("write json: %w", err))
		}
	}
	switch format {
	case "report":
		report, err := runs.FormatReport(rec, runFile, "all")
		if err != nil {
			return reportPublicationError(ctx, stderr, finalCode, responseRollbackFailed(normalized), err)
		}
		if _, err := io.WriteString(origStdout, report); err != nil {
			return reportPublicationError(ctx, stderr, finalCode, responseRollbackFailed(normalized), err)
		}
	case "summary":
		summary, err := compactJSONSummaryWithRun(rec.Payload, outputFile, rec.RunID, runFile)
		if err != nil {
			return reportPublicationError(ctx, stderr, finalCode, responseRollbackFailed(normalized), err)
		}
		if _, err := origStdout.Write(summary); err != nil {
			return reportPublicationError(ctx, stderr, finalCode, responseRollbackFailed(normalized), err)
		}
	}
	return finalCode
}

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/runs"
	"github.com/rjerrems/omni/internal/telemetry"
)

const runsTagUsage = "Usage: omni runs tag <run_id|last|wf-<hex16>> --outcome <value> [--json] [--quota-file PATH]"
const runsTagOutcomes = "shipped, reverted, checked_clean, silent_bug, critic_ok, critic_noise"

var workflowIDPattern = regexp.MustCompile(`^wf-[0-9a-f]{16}$`)

func runRuns(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	jsonOutput := wantsJSON(append([]string{"runs"}, args...))
	action := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
	}
	if action == "tag" {
		return runRunsTag(ctx, args, stdout, stderr, jsonOutput)
	}
	fs := flag.NewFlagSet("runs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var quotaPath, section, format string
	limit := 20
	fs.StringVar(&quotaPath, "quota-file", "", "override quota ledger path (used to locate runs dir)")
	fs.IntVar(&limit, "limit", 20, "maximum number of runs to list")
	fs.StringVar(&section, "section", "all", "report section: all, summary, response, synthesis, results, findings, verification, claims, attempts")
	fs.StringVar(&format, "format", "report", "output format for show: report or json")
	fs.BoolVar(&jsonOutput, "json", jsonOutput, "emit JSON output")
	showHelp := func() error {
		_, writeErr := fmt.Fprintln(stdout, "Usage: omni runs [list|show [run_id|last]] [--limit N] [--section all|summary|response|synthesis|results|findings|verification|claims|attempts] [--format report|json] [--json] [--quota-file PATH]\n"+runsTagUsage)
		return writeErr
	}
	fs.Usage = func() {}
	jsonOnParseError := jsonOutput
	if err := fs.Parse(interspersed(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if helpErr := showHelp(); helpErr != nil {
				return 1
			}
			return 0
		}
		return emitError(ctx, stdout, stderr, jsonOnParseError, 2, err)
	}

	if format == "json" {
		jsonOutput = true
	}

	if quotaPath == "" {
		var err error
		quotaPath, err = quota.DefaultPath(ctx)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
		}
	}
	store := &runs.Store{Dir: runs.ResolveDir(quotaPath)}

	switch action {
	case "list":
		if fs.NArg() > 0 {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unexpected runs list arguments"))
		}
		records, err := store.List(ctx, limit)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 1, err)
		}
		if jsonOutput || format == "json" {
			return writeJSON(ctx, stdout, stderr, map[string]any{"runs": records}, 0)
		}
		if len(records) == 0 {
			if _, writeErr := fmt.Fprintln(stdout, "No saved runs."); writeErr != nil {
				return reportPublicationError(ctx, stderr, 0, false, writeErr)
			}
			return 0
		}
		for _, rec := range records {
			if _, writeErr := fmt.Fprintf(stdout, "%s  %-8s  ok=%-5t  exit=%-3d  stop=%-20s  %.2fs  %s\n",
				rec.RunID, rec.Command, rec.OK, rec.ReturnCode, rec.StopReason, rec.DurationS, rec.CreatedAt.Local().Format(time.RFC3339)); writeErr != nil {
				return reportPublicationError(ctx, stderr, 0, false, writeErr)
			}
		}
		return 0
	case "show":
		if fs.NArg() > 1 {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("runs show accepts at most one run_id"))
		}
		target := "last"
		if fs.NArg() == 1 {
			target = fs.Arg(0)
		}
		if jsonOutput {
			format = "json"
		}
		if format != "report" && format != "json" {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("invalid format %q (expected report or json)", format))
		}
		rec, runFile, err := store.Load(ctx, target)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 1, err)
		}
		if format == "json" {
			if !json.Valid(rec.Payload) {
				return emitError(ctx, stdout, stderr, jsonOutput, 1, fmt.Errorf("run %s has an invalid JSON payload", rec.RunID))
			}
			return writeJSON(ctx, stdout, stderr, json.RawMessage(rec.Payload), 0)
		}
		report, err := runs.FormatReport(rec, runFile, section)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
		}
		if _, err := io.WriteString(stdout, report); err != nil {
			return 1
		}
		return 0
	default:
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unknown runs action %q (expected list, show, or tag)", action))
	}
}

func runRunsTag(ctx context.Context, args []string, stdout, stderr io.Writer, jsonOutput bool) int {
	fs := flag.NewFlagSet("runs tag", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	quotaPath := fs.String("quota-file", "", "override quota ledger path (used to locate runs dir)")
	outcome := fs.String("outcome", "", "human outcome")
	fs.BoolVar(&jsonOutput, "json", jsonOutput, "emit JSON output")
	if err := fs.Parse(interspersed(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if _, err := fmt.Fprintln(stdout, runsTagUsage+"\n--outcome accepts "+runsTagOutcomes); err != nil {
				return 1
			}
			return 0
		}
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	target := fs.Arg(0)
	if fs.NArg() != 1 || target == "" || strings.TrimSpace(target) != target || target == "latest" {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, errors.New("runs tag requires one explicit run_id, last, or workflow_id"))
	}
	if !telemetry.IsValidHumanOutcome(*outcome) {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("--outcome must be one of %s", runsTagOutcomes))
	}
	result := struct {
		RunID      string `json:"run_id,omitempty"`
		WorkflowID string `json:"workflow_id"`
		Outcome    string `json:"outcome"`
	}{WorkflowID: target, Outcome: *outcome}
	if !workflowIDPattern.MatchString(target) {
		path := *quotaPath
		if path == "" {
			var err error
			path, err = quota.DefaultPath(ctx)
			if err != nil {
				return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
			}
		}
		store := &runs.Store{Dir: runs.ResolveDir(path)}
		rec, _, err := store.Load(ctx, target)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 1, err)
		}
		if rec.WorkflowID == "" {
			return emitError(ctx, stdout, stderr, jsonOutput, 1, errors.New("saved run has no workflow_id"))
		}
		if !workflowIDPattern.MatchString(rec.WorkflowID) {
			return emitError(ctx, stdout, stderr, jsonOutput, 1, errors.New("saved run has invalid workflow_id"))
		}
		result.RunID, result.WorkflowID = rec.RunID, rec.WorkflowID
	}
	if err := ctx.Err(); err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 1, err)
	}
	if err := telemetry.EmitRequired(telemetry.Envelope{
		Type:         telemetry.EventHumanOutcome,
		WorkflowID:   result.WorkflowID,
		HumanOutcome: &telemetry.HumanOutcomePayload{Outcome: result.Outcome},
	}); err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 1, err)
	}
	if jsonOutput {
		if err := json.NewEncoder(stdout).Encode(result); err != nil {
			return reportPublicationError(ctx, stderr, 0, false, fmt.Errorf("write json: %w", err))
		}
		return 0
	}
	var output strings.Builder
	if result.RunID != "" {
		fmt.Fprintf(&output, "run_id: %s\n", result.RunID)
	}
	fmt.Fprintf(&output, "workflow_id: %s\noutcome: %s\n", result.WorkflowID, result.Outcome)
	if _, err := io.WriteString(stdout, output.String()); err != nil {
		return reportPublicationError(ctx, stderr, 0, false, err)
	}
	return 0
}

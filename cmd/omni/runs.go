package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/runs"
)

func runRuns(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	jsonOutput := wantsJSON(append([]string{"runs"}, args...))
	action := "list"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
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
		_, writeErr := fmt.Fprintln(stdout, "Usage: omni runs [list|show [run_id|last]] [--limit N] [--section all|summary|response|synthesis|results|findings|verification|claims|attempts] [--format report|json] [--json] [--quota-file PATH]")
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
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unknown runs action %q (expected list or show)", action))
	}
}

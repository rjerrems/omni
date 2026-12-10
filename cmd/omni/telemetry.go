package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/telemetry"
)

const telemetryUsage = "Usage: omni telemetry report [--telemetry-file PATH] [--experiments-dir PATH] [--quota-file PATH] [--since DURATION] [--json]"

func printTelemetryUsage(stdout io.Writer) int {
	if _, err := fmt.Fprintln(stdout, telemetryUsage); err != nil {
		return 1
	}
	return 0
}

func runTelemetry(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	jsonOutput := wantsJSON(args)
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		return printTelemetryUsage(stdout)
	}
	if len(args) == 0 || args[0] != "report" {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("usage: omni telemetry report [--telemetry-file PATH] [--experiments-dir PATH] [--quota-file PATH] [--since DURATION] [--json]"))
	}
	fs := flag.NewFlagSet("telemetry report", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var path, expDir, quotaPath string
	var since time.Duration
	fs.StringVar(&expDir, "experiments-dir", "", "experiment ledger directory (default: next to the experiments config)")
	fs.StringVar(&quotaPath, "quota-file", "", "override quota ledger path (used to locate experiments)")
	fs.StringVar(&path, "telemetry-file", "", "telemetry events file (default: standard location)")
	fs.DurationVar(&since, "since", 0, "only include workflows started within this duration (e.g. 24h)")
	fs.BoolVar(&jsonOutput, "json", false, "emit JSON")
	fs.Usage = func() {}
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return printTelemetryUsage(stdout)
		}
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	if fs.NArg() > 0 {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	if since < 0 {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("--since must not be negative"))
	}
	explicitTelemetryFile := path != ""
	if path == "" {
		path = telemetry.DefaultPath()
	}
	if expDir == "" && !explicitTelemetryFile {
		qp := quotaPath
		if qp == "" {
			qp, _ = quota.DefaultPath(ctx)
		}
		if qp != "" {
			expCfgPath, _ := experiment.DefaultPath(qp)
			expDir = experiment.DefaultStoreDir(expCfgPath)
		}
	}
	if path == "" {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("telemetry is disabled or has no default path; pass --telemetry-file"))
	}
	rep, err := telemetry.GenerateReportWithExperiments([]string{path}, expDir, since, time.Now())
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 1, err)
	}
	if jsonOutput {
		data, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return 1
		}
		if _, err := fmt.Fprintf(stdout, "%s\n", data); err != nil {
			return 1
		}
		return 0
	}
	if _, err := io.WriteString(stdout, telemetry.FormatReportText(rep)); err != nil {
		return 1
	}
	return 0
}

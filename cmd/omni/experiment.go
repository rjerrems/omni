package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
)

const experimentUsage = "Usage: omni experiment [status|start <id>|stop] [--experiments-file PATH] [--quota-file PATH] [--models-file PATH] [--target N] [--days N] [--salt S] [--json]"

func runExperiment(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	jsonOutput := wantsJSON(append([]string{"experiment"}, args...))
	action := "status"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("experiment", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var experimentsFile, quotaPath, modelsFile, salt string
	target, days := 150, 28
	fs.StringVar(&experimentsFile, "experiments-file", "", "override experiments configuration path")
	fs.StringVar(&quotaPath, "quota-file", "", "override quota ledger path")
	fs.StringVar(&modelsFile, "models-file", "", "override model configuration path")
	fs.BoolVar(&jsonOutput, "json", true, "emit JSON errors (experiment output is always JSON)")
	if action == "start" {
		fs.IntVar(&target, "target", 150, "unique tasks per arm before the experiment is capped")
		fs.IntVar(&days, "days", 28, "days until expiry (0 = no expiry)")
		fs.StringVar(&salt, "salt", "", "assignment salt (default: current UTC timestamp)")
	}
	fs.Usage = func() {}
	if err := fs.Parse(interspersed(fs, args)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if _, werr := fmt.Fprintln(stdout, experimentUsage); werr != nil {
				return 1
			}
			return 0
		}
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	positional := fs.Args()
	if len(positional) > 0 && positional[0] == "--" {
		positional = positional[1:]
	}
	switch action {
	case "status", "stop":
		if len(positional) > 0 {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unexpected experiment arguments"))
		}
	case "start":
		if len(positional) != 1 {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("usage: omni experiment start <id> [--target N] [--days N] [--salt S]"))
		}
	default:
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unknown experiment action %q", action))
	}

	var err error
	if quotaPath == "" {
		quotaPath, err = quota.DefaultPath(ctx)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
		}
	}
	experimentsPath := experimentsFile
	if experimentsPath == "" {
		experimentsPath, _ = experiment.DefaultPath(quotaPath)
	}
	modelsPath, explicitModels, err := resolveModelsPath(ctx, modelsFile, quotaPath)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	if explicitModels {
		if _, statErr := os.Stat(modelsPath); statErr != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("models configuration file: %w", statErr))
		}
	}
	modelCfg, err := provider.LoadModelConfig(modelsPath)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	cfgHash := router.ConfigHash(modelCfg)
	now := time.Now().UTC()

	switch action {
	case "start":
		spec, ok := experiment.Lookup(positional[0])
		if !ok {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unknown experiment %q", positional[0]))
		}
		if target < 0 {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("--target must not be negative"))
		}
		if days < 0 {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("--days must not be negative"))
		}
		if salt == "" {
			salt = now.Format("20060102t150405z")
		}
		var expires time.Time
		if days > 0 {
			expires = now.Add(time.Duration(days) * 24 * time.Hour)
		}
		cfg := experiment.Config{Active: &experiment.ActiveExperiment{
			ID: spec.ID, Version: spec.Version, Subcommands: spec.Subcommands, Salt: salt,
			StartedAt: now, ExpiresAt: expires, TargetPerArm: target, ConfigHash: cfgHash, Owner: "local",
		}}
		if err := experiment.SaveConfig(ctx, experimentsPath, cfg); err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 1, err)
		}
	case "stop":
		if err := experiment.SaveConfig(ctx, experimentsPath, experiment.Config{Active: nil}); err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 1, err)
		}
	}
	report, err := buildExperimentStatus(experimentsPath, cfgHash, experiment.Store{Dir: experiment.DefaultStoreDir(experimentsPath)}, now)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	return writeJSON(ctx, stdout, stderr, report, 0)
}

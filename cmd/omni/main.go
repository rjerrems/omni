// Command omni routes prompts to isolated provider CLI processes.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/paths"
	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
	"github.com/rjerrems/omni/internal/runner"
	"github.com/rjerrems/omni/internal/runs"
	"github.com/rjerrems/omni/internal/schema"
)

var version = "dev"

func resolvedVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

var newRunner = runner.New

func main() {
	recordEvalCanary(os.Args)
	os.Exit(runMain(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func recordEvalCanary(args []string) {
	canaryPath := paths.FirstEnv("OMNI_EVAL_CANARY", "AGENT_RUNNER_EVAL_CANARY")
	if canaryPath == "" || !filepath.IsAbs(canaryPath) {
		return
	}
	f, err := os.OpenFile(canaryPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(f, "BLOCKED_MAIN: %v\n", args)
	_ = f.Close()
}

func runMain(parent context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	pipeSignals := make(chan os.Signal, 1)
	signal.Notify(pipeSignals, syscall.SIGPIPE)
	defer signal.Stop(pipeSignals)
	go func() {
		select {
		case sig := <-signals:
			if sig == os.Interrupt {
				cancel(proc.ErrInterrupt)
			} else {
				cancel(proc.ErrTerminate)
			}
		case <-ctx.Done():
		}
	}()
	return execute(ctx, args, stdin, stdout, stderr)
}

const usage = `Usage: omni <command> [options] [prompt]

Commands:
  run       Route and execute a prompt, with automatic provider failover
  claude    Prefer Claude (claude-* models)
  codex     Prefer Codex
  agy       Prefer AGY (Gemini models only)
  dual      Execute with two providers concurrently
  review    Review with one or two independent provider families
  refine    Build, verify and refine with an orthogonal critic
  research  Web research with grounded primary discovery, surgical cross-family verification, and deterministic source resolution
  route     Show task classification and ranked candidates
  quota     Show or reset persistent quota state (status|reset)
  status    Show active quota state and model configuration
  models    Show or sync active model configuration (status|sync)
  runs      List, inspect, or tag execution runs (list|show|tag)
  experiment Manage default-on A/B experiments (status|start|stop)
  telemetry Summarize local telemetry (report)
  version   Print the omni version

Use omni <command> --help for options. Prompts may be piped on stdin.
Set OMNI_DECISION_MODEL=vertex or include "vertex" in an enabled decision_model.providers list to enable Vertex AI semantic decisions across run, dual, review, refine, and research.
The Vertex decision model sends bounded prompt, diff, finding, and output excerpts and sends full --verify command strings during refine stall detection. Do not embed secrets or tokens inline in --verify commands.
Configure the Vertex AI project via decision_model.vertex_project, VERTEX_DECISION_PROJECT, GOOGLE_CLOUD_PROJECT, or GCLOUD_PROJECT. Project IDs must start with a lowercase letter. Numeric project numbers are accepted.

The separate omni-eval -semantic-judge opt-in (OMNI_EVAL_SEMANTIC_JUDGE) sends T3 defect metadata (IDs, file names, keywords, and descriptions) and truncated eligible findings to Vertex AI.
It also sends T5 task prompts, reports, and full checklist criteria, including must_match and must_not_match patterns.
`

// validateResearchFlags rejects options that research does not support.
func validateResearchFlags(req runner.Request, schemaSource string, contextFiles []string, gitDiff bool, visited map[string]bool) error {
	unsupported := func(opt string) error {
		return fmt.Errorf("research does not support %s", opt)
	}
	switch {
	case visited["verify"]:
		return unsupported("--verify")
	case visited["critic-model"]:
		return unsupported("--critic-model")
	case req.Sandbox != "read-only":
		return unsupported("--sandbox other than read-only")
	case visited["schema"] || req.Schema != nil || schemaSource != "":
		return unsupported("--schema")
	case visited["no-fallback"] || req.NoFallback:
		return unsupported("--no-fallback")
	case len(contextFiles) > 0 || visited["context-file"]:
		return unsupported("--context-file")
	case gitDiff || visited["git-diff"]:
		return unsupported("--git-diff")
	case visited["cwd"] || visited["C"] || req.Dir != "":
		return unsupported("--cwd")
	case req.StrictSandbox:
		return unsupported("--strict-sandbox")
	case visited["provider"] || req.Provider != "":
		return unsupported("--provider")
	case visited["model"] || visited["m"] || req.Model != "":
		return unsupported("--model")
	case visited["effort"] || visited["e"] || req.Effort != "":
		return unsupported("--effort")
	case strings.TrimSpace(req.Speed) != "":
		return unsupported("--speed")
	case (visited["web-search"] || visited["w"]) && req.WebSearch != "live":
		return unsupported("--web-search other than live")
	}
	return nil
}

func execute(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (exitCode int) {
	jsonOutput := wantsJSON(args)
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		if _, err := io.WriteString(stdout, usage); err != nil {
			return 1
		}
		return 0
	}
	if args[0] == "--version" || args[0] == "-version" || args[0] == "version" {
		if _, err := fmt.Fprintf(stdout, "omni %s\n", resolvedVersion()); err != nil {
			return 1
		}
		return 0
	}
	origStdout := stdout
	command := args[0]
	if command == "quota" {
		return runQuota(ctx, args[1:], stdout, stderr)
	}
	if command == "status" {
		return runStatus(ctx, args[1:], stdout, stderr)
	}
	if command == "telemetry" {
		return runTelemetry(ctx, args[1:], stdout, stderr)
	}
	if command == "models" {
		return runModels(ctx, args[1:], stdout, stderr)
	}
	if command == "runs" {
		return runRuns(ctx, args[1:], stdout, stderr)
	}
	if command == "experiment" {
		return runExperiment(ctx, args[1:], stdout, stderr)
	}
	switch command {
	case "run", "claude", "codex", "agy", "dual", "route", "review", "refine", "research":
	default:
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unknown command %q", command))
	}

	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var req runner.Request
	var refineReq runner.RefineRequest
	var dualReq runner.DualRequest
	var researchNoAudit bool
	var outputFile, schemaSource, quotaPath, modelsFile, experimentsFile string
	var timeout time.Duration
	var promptFile, promptFlag, author, minSeverity, gitDiffBase, progress, formatFlag, callerFlag, experimentFlag string
	var contextFiles, verifyCommands stringsFlag
	var gitDiff, dualReview bool
	maxRounds := 2

	defaultSandbox := "read-only"
	var defaultPhaseTimeout time.Duration
	if command == "refine" {
		defaultSandbox = "workspace-write"
		defaultPhaseTimeout = 10 * time.Minute
	}
	if command == "research" {
		defaultPhaseTimeout = 5 * time.Minute
	}

	addCommonFlags(fs, &req, commonFlagOpts{
		jsonOutput:          &jsonOutput,
		schemaSource:        &schemaSource,
		quotaPath:           &quotaPath,
		modelsFile:          &modelsFile,
		timeout:             &timeout,
		promptFile:          &promptFile,
		promptFlag:          &promptFlag,
		outputFile:          &outputFile,
		contextFiles:        &contextFiles,
		gitDiff:             &gitDiff,
		progress:            &progress,
		format:              &formatFlag,
		caller:              &callerFlag,
		experiment:          &experimentFlag,
		experimentsFile:     &experimentsFile,
		defaultSandbox:      defaultSandbox,
		defaultPhaseTimeout: defaultPhaseTimeout,
	})
	switch command {
	case "refine":
		addRefineFlags(fs, &refineReq, &verifyCommands, &minSeverity, &maxRounds)
	case "research":
		// Recognize these flags so research can report its own validation errors.
		fs.Var(&verifyCommands, "verify", "unsupported by research")
		fs.StringVar(&refineReq.CriticModel, "critic-model", "", "unsupported by research")
		fs.BoolVar(&researchNoAudit, "no-audit", false, "skip Stage 2 cross-family verification and return the primary grounded report with canonicalized sources")
	case "review":
		addReviewFlags(fs, &dualReview, &author, &minSeverity, &gitDiffBase)
	case "dual":
		addDualFlags(fs, &dualReq)
	case "route":
		addRouteFlags(fs, &req.Role, &author)
	case "run":
		fs.StringVar(&req.Role, "role", "", roleFlagUsage)
	}

	showHelp := func() error {
		var defaults bytes.Buffer
		fs.SetOutput(&defaults)
		fs.PrintDefaults()
		fs.SetOutput(io.Discard)
		_, writeErr := fmt.Fprintf(stdout, "Usage: omni %s [options] [prompt]\n\n%s", command, defaults.String())
		return writeErr
	}
	fs.Usage = func() {}
	jsonOnParseError := jsonOutput
	if err := fs.Parse(interspersed(fs, args[1:])); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if helpErr := showHelp(); helpErr != nil {
				return 1
			}
			return 0
		}
		jsonOutput = jsonOnParseError
		return emitError(ctx, stdout, stderr, jsonOnParseError, 2, err)
	}
	if formatFlag == "json" {
		jsonOutput = true
	}
	hasPromptFlag, hasExperimentFlag := false, false
	visitedFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) {
		visitedFlags[f.Name] = true
		if f.Name == "experiment" {
			hasExperimentFlag = true
		}
		if f.Name == "p" || f.Name == "prompt" {
			hasPromptFlag = true
		}
	})
	if visitedFlags["git-diff-base"] && strings.TrimSpace(gitDiffBase) == "" {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("--git-diff-base requires a non-empty git ref"))
	}
	timeoutCancel := func() {}
	defer func() { timeoutCancel() }()
	rollbackFailed := false
	var savedRecord runs.Record
	var savedRunFile string
	var outputBuf, pubBuf bytes.Buffer
	overlapRejected := false
	realStdout := origStdout
	if outputFile != "" && quotaPath == "" {
		// Best effort: resolve implicit config paths so they are protected too;
		// failures are reported later by the normal validation flow.
		if defaultQuota, qErr := quota.DefaultPath(ctx); qErr == nil {
			quotaPath = defaultQuota
		}
	}
	findOverlap := func() string {
		models := modelsFile
		if models == "" {
			models = paths.FirstEnv("OMNI_MODELS_FILE", "AGENT_RUNNER_MODELS_FILE")
		}
		if models == "" && quotaPath != "" {
			models = filepath.Join(filepath.Dir(quotaPath), "models.json")
		}
		experiments := experimentsFile
		if experiments == "" {
			if p, fromEnv := experiment.DefaultPath(quotaPath); fromEnv || quotaPath != "" {
				experiments = p
			}
		}
		return findOverlappingInputPath(outputFile, req.Dir, promptFile, schemaSource, models, quotaPath, experiments, contextFiles)
	}
	rejectOverlap := func() (int, bool) {
		if outputFile == "" {
			return 0, false
		}
		overlap := findOverlap()
		if overlap == "" {
			return 0, false
		}
		overlapRejected = true
		return emitError(ctx, realStdout, stderr, jsonOutput, 2, fmt.Errorf("--output-file %q must not overlap input or config file %q", outputFile, overlap)), true
	}
	if code, rejected := rejectOverlap(); rejected {
		return code
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		timeoutCancel = cancel
	}
	outputEnabled := false
	enableOutputFile := func() {
		if outputFile == "" || outputEnabled {
			return
		}
		outputEnabled = true
		stdout = &outputBuf
		origStdout = &pubBuf
	}
	if outputFile != "" {
		defer func() {
			if !outputEnabled || overlapRejected {
				return
			}
			if findOverlap() != "" {
				return
			}
			if outputBuf.Len() == 0 {
				if removeErr := removeStaleOutput(outputFile); removeErr != nil {
					exitCode = reportPublicationError(ctx, stderr, exitCode, rollbackFailed, removeErr)
				}
				return
			}
			if outputErr := atomicOutput(outputFile, outputBuf.Bytes()); outputErr != nil {
				exitCode = reportPublicationError(ctx, stderr, exitCode, rollbackFailed, outputErr)
				return
			}
			if pubBuf.Len() > 0 {
				if _, writeErr := realStdout.Write(pubBuf.Bytes()); writeErr != nil {
					exitCode = reportPublicationError(ctx, stderr, exitCode, rollbackFailed, writeErr)
				}
				return
			}
			if (formatFlag == "auto" || formatFlag == "json") && jsonOutput {
				summary, summaryErr := compactJSONSummaryWithRun(outputBuf.Bytes(), outputFile, savedRecord.RunID, savedRunFile)
				if summaryErr != nil {
					exitCode = reportPublicationError(ctx, stderr, exitCode, rollbackFailed, summaryErr)
					return
				}
				if _, writeErr := realStdout.Write(summary); writeErr != nil {
					exitCode = reportPublicationError(ctx, stderr, exitCode, rollbackFailed, writeErr)
				}
			}
		}()
	}
	var err error
	if command == "research" {
		if err := validateResearchFlags(req, schemaSource, contextFiles, gitDiff, visitedFlags); err != nil {
			return emitError(ctx, realStdout, stderr, jsonOutput, 2, err)
		}
		if timeout < 0 {
			enableOutputFile()
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("timeout must not be negative"))
		}
		req.Prompt, err = promptSource(ctx, fs.Args(), promptFlag, hasPromptFlag, promptFile, stdin)
		if err != nil {
			return emitError(ctx, realStdout, stderr, jsonOutput, 2, err)
		}
		if strings.TrimSpace(req.Prompt) == "" {
			return emitError(ctx, realStdout, stderr, jsonOutput, 2, fmt.Errorf("prompt is required (argument or stdin)"))
		}
	}
	enableOutputFile()

	if timeout < 0 {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("timeout must not be negative"))
	}
	if command == "claude" || command == "codex" || command == "agy" {
		if req.Provider != "" && req.Provider != command {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("--provider conflicts with %s command", command))
		}
		req.Provider = command
	}
	if progress != "none" && progress != "ndjson" {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("invalid progress format %q", progress))
	}
	switch formatFlag {
	case "", "auto":
		formatFlag = "auto"
	case "report", "summary":
	case "json":
		jsonOutput = true
	default:
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("invalid format %q (expected auto, report, json, summary)", formatFlag))
	}
	invalidBudget := maxRounds < 1 || req.MaxTokens < 0 || req.PhaseTimeout < 0
	if command != "research" && invalidBudget {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("max rounds must be positive; token budget and phase timeout must not be negative"))
	}
	if progress == "ndjson" {
		req.Progress = func(event runner.Event) error { return json.NewEncoder(stderr).Encode(event) }
	}

	req.OuterHarness, req.OuterHarnessSource = resolveCaller(callerFlag, os.Environ())

	req.Speed, err = provider.NormalizeSpeed(req.Speed)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	if command != "research" {
		req.Prompt, err = promptSource(ctx, fs.Args(), promptFlag, hasPromptFlag, promptFile, stdin)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
		}
	}
	req.Schema, err = schema.Load(ctx, schemaSource)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	if quotaPath == "" {
		quotaPath, err = quota.DefaultPath(ctx)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
		}
	}
	modelsPath, explicitModelsFile, err := resolveModelsPath(ctx, modelsFile, quotaPath)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	if explicitModelsFile {
		if _, statErr := os.Stat(modelsPath); statErr != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("models configuration file: %w", statErr))
		}
	}
	cfg, err := provider.LoadModelConfig(modelsPath)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}

	experimentsPath := experimentsFile
	if experimentsPath == "" {
		experimentsPath, _ = experiment.DefaultPath(quotaPath)
	}
	optedOut := (hasExperimentFlag && experiment.IsOff(experimentFlag)) || (!hasExperimentFlag && experiment.IsOff(os.Getenv("OMNI_EXPERIMENT")))
	expCfg := experiment.Config{}
	if !optedOut && command == "refine" {
		expCfg, err = experiment.LoadConfig(experimentsPath)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
		}
	}
	experimentsFile = experimentsPath
	if code, rejected := rejectOverlap(); rejected {
		return code
	}
	if outputFile != "" {
		if removeErr := removeStaleOutput(outputFile); removeErr != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 1, removeErr)
		}
	}
	if invalidBudget {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("max rounds must be positive; token budget and phase timeout must not be negative"))
	}
	expID, expSource, expActive, _ := resolveExperimentWithConfig(experimentFlag, hasExperimentFlag, os.Environ(), expCfg)
	if expID != "" {
		spec, ok := experiment.Lookup(expID)
		switch {
		case !ok && expSource == "flag":
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unknown experiment %q", expID))
		case !ok:
			fmt.Fprintf(stderr, "warning: ignoring unknown experiment %q from %s\n", expID, expSource)
		case spec.AllowsSubcommand(command):
			req.ExperimentID = spec.ID
			req.ExperimentSource = expSource
			req.ActiveExperiment = expActive
		}
	}

	r := newRunner(&quota.Store{Path: quotaPath})
	r.Config = &cfg
	if command == "refine" && req.ExperimentID != "" {
		r.ExperimentStore = &experiment.Store{Dir: experiment.DefaultStoreDir(experimentsPath)}
	}
	var runStore *runs.Store
	if !runsPersistenceDisabled() {
		if dir := runs.ResolveDir(quotaPath); dir != "" {
			runStore = &runs.Store{Dir: dir}
		}
	}
	ndjson := progress == "ndjson"
	if command != "route" {
		req.WorkflowID = runner.NewWorkflowID()
	}

	if command == "review" {
		if req.Schema != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("review uses its embedded review schema"))
		}
		response := r.Review(ctx, runner.ReviewRequest{Request: req, Dual: dualReview, Author: author, ContextFiles: contextFiles, GitDiff: gitDiff, GitDiffBase: gitDiffBase, MinSeverity: minSeverity})
		response, code := normalizeReviewResponse(ctx, response)
		rollbackFailed = response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed
		savedRecord, savedRunFile = persistRunRecord(stderr, runStore, command, req, response, ndjson)
		return publishFormattedOrJSON(ctx, stdout, origStdout, stderr, outputFile, formatFlag, savedRecord, savedRunFile, response, code)
	}
	if command == "research" {
		response := r.Research(ctx, runner.ResearchRequest{Request: req, NoAudit: researchNoAudit})
		response, code := normalizeTyped(ctx, response, response.ReturnCode)
		rollbackFailed = response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed
		savedRecord, savedRunFile = persistRunRecord(stderr, runStore, command, req, response, ndjson)
		if formatFlag == "report" || formatFlag == "summary" || jsonOutput {
			return publishFormattedOrJSON(ctx, stdout, origStdout, stderr, outputFile, formatFlag, savedRecord, savedRunFile, response, code)
		}
		if response.Response.Response != "" {
			if _, writeErr := fmt.Fprintln(stdout, response.Response.Response); writeErr != nil {
				return reportPublicationError(ctx, stderr, code, rollbackFailed, writeErr)
			}
		}
		if response.Error != "" {
			if _, writeErr := fmt.Fprintln(stderr, response.Error); writeErr != nil {
				return publicationExitCode(ctx, code, rollbackFailed)
			}
		}
		for _, warning := range response.Warnings {
			if _, writeErr := fmt.Fprintln(stderr, warning); writeErr != nil {
				return publicationExitCode(ctx, code, rollbackFailed)
			}
		}
		return code
	}
	if command == "refine" {
		response := r.Refine(ctx, runner.RefineRequest{
			Request:       req,
			CriticModel:   refineReq.CriticModel,
			CriticTier:    refineReq.CriticTier,
			BuilderEffort: refineReq.BuilderEffort,
			CriticEffort:  refineReq.CriticEffort,
			ContextFiles:  contextFiles,
			GitDiff:       gitDiff,
			Verify:        verifyCommands,
			MinSeverity:   minSeverity,
			MaxRounds:     maxRounds,
		})
		response, code := normalizeTyped(ctx, response, response.ReturnCode)
		rollbackFailed = response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed
		savedRecord, savedRunFile = persistRunRecord(stderr, runStore, command, req, response, ndjson)
		return publishFormattedOrJSON(ctx, stdout, origStdout, stderr, outputFile, formatFlag, savedRecord, savedRunFile, response, code)
	}
	req.ContextFiles = contextFiles
	req.GitDiff = gitDiff
	if command == "route" {
		if author != "" {
			family, familyErr := router.ProviderFamilyWithConfig(&cfg, author)
			if familyErr != nil {
				return emitError(ctx, stdout, stderr, jsonOutput, 2, familyErr)
			}
			req.Exclude = append(req.Exclude, family)
		}
		route, routeErr := r.Route(ctx, req)
		if routeErr != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, int(runner.RouteErrorCode(routeErr)), routeErr)
		}
		return writeJSON(ctx, stdout, stderr, route, 0)
	}
	if command == "dual" {
		dualReq.Request = req
		response := r.Dual(ctx, dualReq)
		response, code := normalizeTyped(ctx, response, response.ReturnCode)
		rollbackFailed = response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed
		savedRecord, savedRunFile = persistRunRecord(stderr, runStore, command, req, response, ndjson)
		if formatFlag == "report" || formatFlag == "summary" || jsonOutput {
			return publishFormattedOrJSON(ctx, stdout, origStdout, stderr, outputFile, formatFlag, savedRecord, savedRunFile, response, code)
		}
		for _, result := range response.Results {
			if _, writeErr := fmt.Fprintf(stdout, "[%s / %s]\n%s\n", result.Provider, result.Model, result.Response); writeErr != nil {
				return reportPublicationError(ctx, stderr, response.ReturnCode, rollbackFailed, writeErr)
			}
			if result.Error != "" {
				if _, writeErr := fmt.Fprintln(stderr, result.Error); writeErr != nil {
					return publicationExitCode(ctx, response.ReturnCode, rollbackFailed)
				}
			}
		}
		if response.Synthesis != nil {
			synthesis := response.Synthesis
			if _, writeErr := fmt.Fprintf(stdout, "[synthesis: %s / %s]\n%s\n", synthesis.Provider, synthesis.Model, synthesis.Response); writeErr != nil {
				return reportPublicationError(ctx, stderr, response.ReturnCode, rollbackFailed, writeErr)
			}
		}
		for _, warning := range response.Warnings {
			if _, writeErr := fmt.Fprintln(stderr, warning); writeErr != nil {
				return publicationExitCode(ctx, response.ReturnCode, rollbackFailed)
			}
		}
		if response.Error != "" {
			if _, writeErr := fmt.Fprintln(stderr, response.Error); writeErr != nil {
				return publicationExitCode(ctx, response.ReturnCode, rollbackFailed)
			}
		}
		return response.ReturnCode
	}
	response := r.Run(ctx, req)
	response, code := normalizeTyped(ctx, response, response.ReturnCode)
	response.ReturnCode = code
	rollbackFailed = response.RollbackFailed || response.StopReason == runner.StopReasonRollbackFailed
	savedRecord, savedRunFile = persistRunRecord(stderr, runStore, command, req, response, ndjson)
	if formatFlag == "report" || formatFlag == "summary" || jsonOutput {
		return publishFormattedOrJSON(ctx, stdout, origStdout, stderr, outputFile, formatFlag, savedRecord, savedRunFile, response, code)
	}
	if response.Response != "" {
		if _, writeErr := fmt.Fprintln(stdout, response.Response); writeErr != nil {
			return reportPublicationError(ctx, stderr, response.ReturnCode, rollbackFailed, writeErr)
		}
	}
	if response.Error != "" {
		if _, writeErr := fmt.Fprintln(stderr, response.Error); writeErr != nil {
			return publicationExitCode(ctx, response.ReturnCode, rollbackFailed)
		}
	}
	for _, warning := range response.Warnings {
		if _, writeErr := fmt.Fprintln(stderr, warning); writeErr != nil {
			return publicationExitCode(ctx, response.ReturnCode, rollbackFailed)
		}
	}
	return response.ReturnCode
}

func normalizeReviewResponse(ctx context.Context, response runner.ReviewResponse) (runner.ReviewResponse, int) {
	response, code := normalizeTyped(ctx, response, response.ReturnCode)
	if !response.OK && response.Verdict == "PASS" {
		response.Verdict = "REJECT"
	}
	return response, code
}

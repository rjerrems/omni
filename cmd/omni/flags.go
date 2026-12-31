package main

import (
	"flag"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/runner"
)

type stringsFlag []string

func (s *stringsFlag) String() string         { return strings.Join(*s, ", ") }
func (s *stringsFlag) Set(value string) error { *s = append(*s, value); return nil }

type commonFlagOpts struct {
	jsonOutput          *bool
	schemaSource        *string
	quotaPath           *string
	modelsFile          *string
	timeout             *time.Duration
	promptFile          *string
	promptFlag          *string
	outputFile          *string
	contextFiles        *stringsFlag
	gitDiff             *bool
	progress            *string
	format              *string
	caller              *string
	experiment          *string
	experimentsFile     *string
	defaultSandbox      string
	defaultPhaseTimeout time.Duration
}

func addCommonFlags(fs *flag.FlagSet, req *runner.Request, opts commonFlagOpts) {
	fs.BoolVar(opts.jsonOutput, "json", *opts.jsonOutput, "emit a structured JSON response envelope")
	fs.StringVar(&req.Provider, "provider", "", "preferred provider: claude, codex, agy, auto")
	fs.StringVar(&req.Model, "model", "", "preferred model (provider defaults apply when omitted)")
	fs.StringVar(&req.Model, "m", "", "alias for --model")
	fs.StringVar(&req.Tier, "tier", "auto", "routing tier: auto, fast, balanced, deep")
	fs.StringVar(&req.Effort, "effort", "", "reasoning effort: low, medium, high, xhigh, max")
	fs.StringVar(&req.Effort, "e", "", "alias for --effort")
	if fs.Name() != "route" {
		fs.StringVar(&req.Speed, "speed", "", "service tier: standard, fast, ultrafast (Codex gpt-6.2-sol and gpt-6.3-astra default to ultrafast)")
	}
	fs.StringVar(&req.Sandbox, "sandbox", opts.defaultSandbox, "read-only, workspace-write, danger-full-access")
	fs.StringVar(&req.Sandbox, "s", opts.defaultSandbox, "alias for --sandbox")
	fs.BoolVar(&req.StrictSandbox, "strict-sandbox", false, "require Codex's OS sandbox capability")
	fs.BoolVar(&req.NoFallback, "no-fallback", false, "disable automatic cross-provider failover")
	fs.StringVar(&req.Dir, "cwd", "", "child working directory")
	fs.StringVar(&req.Dir, "C", "", "alias for --cwd")
	fs.StringVar(opts.schemaSource, "schema", "", "inline JSON schema or schema file path")
	fs.StringVar(opts.quotaPath, "quota-file", "", "override quota ledger path")
	fs.StringVar(opts.modelsFile, "models-file", "", "override model configuration path")
	fs.DurationVar(opts.timeout, "timeout", 30*time.Minute, "overall timeout including failover (0 disables)")
	fs.DurationVar(opts.timeout, "t", 30*time.Minute, "alias for --timeout")
	fs.StringVar(opts.promptFile, "prompt-file", "", "read the prompt from a file (- for stdin)")
	fs.StringVar(opts.promptFile, "f", "", "alias for --prompt-file")
	fs.StringVar(opts.promptFlag, "prompt", "", "inline prompt text")
	fs.StringVar(opts.promptFlag, "p", "", "alias for --prompt")
	fs.StringVar(opts.outputFile, "output-file", *opts.outputFile, "atomically write the result to a file")
	fs.StringVar(opts.outputFile, "o", *opts.outputFile, "alias for --output-file")
	fs.Var(opts.contextFiles, "context-file", "include a context file (repeatable, relative to --cwd)")
	fs.BoolVar(opts.gitDiff, "git-diff", false, "include tracked and untracked working tree changes")
	fs.StringVar(&req.WebSearch, "web-search", "", "web search mode: live or cached")
	fs.StringVar(&req.WebSearch, "w", "", "alias for --web-search")
	fs.IntVar(&req.MaxTokens, "max-tokens", 0, "aggregate reported-token budget (0 disables)")
	fs.DurationVar(&req.PhaseTimeout, "phase-timeout", opts.defaultPhaseTimeout, "timeout per phase (0 uses overall timeout)")
	fs.StringVar(opts.progress, "progress", "none", "progress events on stderr: ndjson or none")
	if opts.format != nil {
		fs.StringVar(opts.format, "format", "auto", "stdout format: auto, report, json, summary")
	}
	if opts.caller == nil {
		opts.caller = new(string)
	}
	if opts.experiment == nil {
		opts.experiment = new(string)
	}
	if opts.experimentsFile == nil {
		opts.experimentsFile = new(string)
	}
	fs.StringVar(opts.experimentsFile, "experiments-file", "", "override experiments configuration path")
	fs.StringVar(opts.caller, "caller", "", "outer harness name (env OMNI_CALLER; inferred when omitted)")
	fs.StringVar(opts.experiment, "experiment", "", "experiment identifier (env OMNI_EXPERIMENT)")
}

// resolveCaller returns the outer harness name and how it was determined.
func resolveCaller(flagValue string, environ []string) (name, source string) {
	if v := strings.TrimSpace(flagValue); v != "" {
		return v, "flag"
	}
	if v := strings.TrimSpace(envValue(environ, "OMNI_CALLER")); v != "" {
		return v, "env"
	}
	for _, item := range environ {
		key, _, _ := strings.Cut(item, "=")
		switch {
		case strings.HasPrefix(key, "ANTIGRAVITY_"), strings.HasPrefix(key, "AGY_"):
			return "agy", "inferred"
		case strings.HasPrefix(key, "CLAUDE"):
			return "claude", "inferred"
		case strings.HasPrefix(key, "CODEX"):
			return "codex", "inferred"
		}
	}
	return "unknown", "unknown"
}

func envValue(environ []string, name string) string {
	for _, item := range environ {
		if k, v, ok := strings.Cut(item, "="); ok && k == name {
			return v
		}
	}
	return ""
}

// resolveExperiment returns the flag value, else OMNI_EXPERIMENT.
func resolveExperiment(flagValue string, environ []string) string {
	id, _, _, _ := resolveExperimentWithConfig(flagValue, strings.TrimSpace(flagValue) != "", environ, experiment.Config{})
	return id
}

// resolveExperimentWithConfig applies precedence: explicit flag, OMNI_EXPERIMENT,
// then the durable config. explicitOff reports an explicit opt-out.
func resolveExperimentWithConfig(flagValue string, flagExplicit bool, environ []string, cfg experiment.Config) (id, source string, active *experiment.ActiveExperiment, explicitOff bool) {
	match := func(v string) *experiment.ActiveExperiment {
		if cfg.Active != nil && strings.EqualFold(cfg.Active.ID, v) {
			cp := *cfg.Active
			return &cp
		}
		return nil
	}
	if flagExplicit {
		v := strings.TrimSpace(flagValue)
		if v == "" || experiment.IsOff(v) {
			return "", "flag", nil, true
		}
		return v, "flag", match(v), false
	}
	if raw := envValue(environ, "OMNI_EXPERIMENT"); strings.TrimSpace(raw) != "" {
		v := strings.TrimSpace(raw)
		if experiment.IsOff(v) {
			return "", "env", nil, true
		}
		return v, "env", match(v), false
	}
	if cfg.Active != nil {
		cp := *cfg.Active
		return cfg.Active.ID, "config", &cp, false
	}
	return "", "", nil, false
}

func addRefineFlags(fs *flag.FlagSet, req *runner.RefineRequest, verify *stringsFlag, minSeverity *string, maxRounds *int) {
	fs.StringVar(&req.CriticModel, "critic-model", "", "critic model from an orthogonal provider family")
	fs.StringVar(&req.CriticTier, "critic-tier", "auto", "critic routing tier: auto, fast, balanced, deep (auto uses deep for non-simple high-risk tasks when Vertex decisions are enabled and no critic model is pinned; unpinned auto critics may also escalate to deep after diff assessment, assess_diff)")
	fs.StringVar(&req.BuilderEffort, "builder-effort", "", "builder reasoning effort override: low, medium, high, xhigh, max")
	fs.StringVar(&req.CriticEffort, "critic-effort", "", "critic reasoning effort override: low, medium, high, xhigh, max")
	fs.Var(verify, "verify", "verification shell command (repeatable, refine only)")
	fs.StringVar(minSeverity, "min-severity", "medium", "severity gate: critical, high, medium, low, nit")
	fs.IntVar(maxRounds, "max-rounds", 2, "maximum remediation rounds")
	fs.IntVar(maxRounds, "max-iterations", 2, "alias for --max-rounds")
	fs.IntVar(maxRounds, "r", 2, "alias for --max-rounds")
}

func addReviewFlags(fs *flag.FlagSet, dualReview *bool, author, minSeverity, gitDiffBase *string) {
	fs.BoolVar(dualReview, "dual", false, "use two orthogonal review families")
	fs.StringVar(author, "author", "", "exclude the author's provider family (provider name, model ID, or alias)")
	fs.StringVar(minSeverity, "min-severity", "medium", "severity gate: critical, high, medium, low, nit")
	fs.StringVar(gitDiffBase, "git-diff-base", "", "include git diff from base ref to current working tree (review only)")
}

func addDualFlags(fs *flag.FlagSet, req *runner.DualRequest) {
	fs.BoolVar(&req.Synthesize, "synthesize", false, "synthesize both perspectives with a third provider family")
}

const roleFlagUsage = "task role hint for routing (builder, critic, review, dual, research)"

func addRouteFlags(fs *flag.FlagSet, role, author *string) {
	fs.StringVar(role, "role", "", roleFlagUsage)
	fs.StringVar(author, "author", "", "exclude the author's provider family (provider name, model ID, or alias)")
}

// interspersed moves known flags and their values before positional arguments.
// Everything following -- is always positional, including flag-looking text.
func interspersed(fs *flag.FlagSet, args []string) []string {
	flags, positional := []string{}, []string{}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			positional = append(positional, arg)
			continue
		}
		flags = append(flags, arg)
		name, _, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		entry := fs.Lookup(name)
		if entry == nil || hasValue {
			continue
		}
		boolValue, isBool := entry.Value.(interface{ IsBoolFlag() bool })
		if isBool && boolValue.IsBoolFlag() {
			continue
		}
		if i+1 == len(args) {
			// Leave a missing flag value for flag.Parse to reject.
			return flags
		}
		i++
		flags = append(flags, args[i])
	}
	return append(append(flags, "--"), positional...)
}

func wantsJSON(args []string) bool {
	jsonOutput := false
	if len(args) > 0 {
		switch args[0] {
		case "review", "refine", "dual", "research", "route", "quota", "status", "models", "experiment":
			jsonOutput = true
		}
	}
	formatJSON := false
	scanFlags(args, func(name, value string, hasValue bool) {
		if name == "format" {
			if hasValue && strings.EqualFold(value, "json") {
				formatJSON = true
			}
			return
		}
		if name != "json" {
			return
		}
		if !hasValue {
			jsonOutput = true
			return
		}
		if enabled, err := strconvParseBool(value); err == nil {
			jsonOutput = enabled
		}
	})
	return jsonOutput || formatJSON
}

func strconvParseBool(s string) (bool, error) {
	switch strings.ToLower(s) {
	case "1", "t", "true":
		return true, nil
	case "0", "f", "false":
		return false, nil
	default:
		return false, flag.ErrHelp
	}
}

var valueTakingFlags = map[string]bool{
	"o": true, "output-file": true,
	"p": true, "prompt": true,
	"f": true, "prompt-file": true,
	"m": true, "model": true,
	"e": true, "effort": true, "speed": true,
	"s": true, "sandbox": true,
	"C": true, "cwd": true,
	"t": true, "timeout": true,
	"w": true, "web-search": true,
	"r": true, "max-rounds": true, "max-iterations": true,
	"provider": true, "tier": true, "schema": true,
	"quota-file": true, "models-file": true, "experiments-file": true,
	"context-file": true, "author": true, "verify": true, "git-diff-base": true,
	"min-severity": true, "max-tokens": true, "phase-timeout": true,
	"progress": true, "critic-model": true, "critic-tier": true,
	"builder-effort": true, "critic-effort": true, "role": true,
	"caller": true, "experiment": true, "format": true, "outcome": true,
}

// scanFlags iterates over flag arguments in args[1:] before "--",
// skipping value arguments consumed by known value-taking flags.
func scanFlags(args []string, visit func(name, value string, hasValue bool)) {
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if !hasValue && valueTakingFlags[name] && i+1 < len(args) {
			i++
			visit(name, args[i], true)
			continue
		}
		visit(name, value, hasValue)
	}
}

// scanOutputFile extracts any -o / --output-file target from args before "--",
// skipping value arguments to other known flags.
func scanOutputFile(args []string) string {
	var out string
	scanFlags(args, func(name, value string, hasValue bool) {
		if (name == "o" || name == "output-file") && hasValue {
			out = value
		}
	})
	return out
}

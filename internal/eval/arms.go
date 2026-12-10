package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/runner"
	"github.com/rjerrems/omni/internal/schema"
	"github.com/rjerrems/omni/internal/telemetry"
)

const defaultNativeAGYModel = "gemini-4-neon-high"
const armOutputLimit = 16 << 20

// ArmSpec configures an evaluation arm executor.
type ArmSpec struct {
	Name        string   `json:"name"`
	Kind        string   `json:"kind"` // "omni", "native-agy", "mock"
	Binary      string   `json:"binary,omitempty"`
	ModelsFile  string   `json:"models_file,omitempty"`
	NativeModel string   `json:"native_model,omitempty"`
	ArtifactDir string   `json:"artifact_dir,omitempty"`
	Env         []string `json:"env,omitempty"`
}

// ArmResult captures the normalized execution outcome, telemetry, and leak
// signals produced by running an Arm on a Task.
type ArmResult struct {
	ArmName            string           `json:"arm_name"`
	OK                 bool             `json:"ok"`
	ReturnCode         int              `json:"returncode"`
	StopReason         string           `json:"stop_reason"`
	DurationSeconds    float64          `json:"duration_s"`
	TokensUsed         int              `json:"tokens_used"`
	CostUSD            float64          `json:"cost_usd"`
	EstimatedCostUSD   float64          `json:"estimated_cost_usd"`
	Provider           string           `json:"provider,omitempty"`
	Model              string           `json:"model,omitempty"`
	Builder            string           `json:"builder,omitempty"`
	BuilderModel       string           `json:"builder_model,omitempty"`
	Critic             string           `json:"critic,omitempty"`
	CriticModel        string           `json:"critic_model,omitempty"`
	Reviewers          []string         `json:"reviewers,omitempty"`
	Response           string           `json:"response,omitempty"`
	Findings           []runner.Finding `json:"findings,omitempty"`
	Warnings           []string         `json:"warnings,omitempty"`
	Error              string           `json:"error,omitempty"`
	InfraError         bool             `json:"infra_error"`
	NativeLeakDetected bool             `json:"native_leak_detected,omitempty"`
	NativeLeakDetail   string           `json:"native_leak_detail,omitempty"`
	ArtifactDir        string           `json:"artifact_dir,omitempty"`
}

// Arm executes an evaluation task inside a prepared workspace directory.
type Arm interface {
	Run(ctx context.Context, task Task, wsDir string) ArmResult
}

// OmniArm executes tasks via the omni CLI in isolated mode.
type OmniArm struct {
	Spec ArmSpec
}

// Run executes task against wsDir using omni.
func (a OmniArm) Run(ctx context.Context, task Task, wsDir string) ArmResult {
	start := time.Now()
	res := ArmResult{ArmName: a.Spec.Name}

	runCtx, cancel := withTaskTimeout(ctx, task.TimeoutSeconds)
	defer cancel()

	var tmpDir string
	var err error
	artifactRoot := strings.TrimSpace(a.Spec.ArtifactDir)
	retainArtifacts := artifactRoot != ""
	if retainArtifacts {
		artifactRoot, err = filepath.Abs(artifactRoot)
		if err != nil {
			res.Error = fmt.Sprintf("resolve artifact dir: %v", err)
			res.InfraError = true
			res.DurationSeconds = time.Since(start).Seconds()
			return res
		}
		if err := os.MkdirAll(artifactRoot, 0o755); err != nil {
			res.Error = fmt.Sprintf("create artifact dir: %v", err)
			res.InfraError = true
			res.DurationSeconds = time.Since(start).Seconds()
			return res
		}
		tmpDir, err = os.MkdirTemp(artifactRoot, "omni-run-*")
	} else {
		tmpDir, err = os.MkdirTemp("", "omni-eval-omni-*")
	}
	if err != nil {
		res.Error = fmt.Sprintf("create temp dir: %v", err)
		res.InfraError = true
		res.DurationSeconds = time.Since(start).Seconds()
		return res
	}
	if retainArtifacts {
		res.ArtifactDir = tmpDir
	} else {
		defer func() { _ = os.RemoveAll(tmpDir) }()
	}

	quotaFile := filepath.Join(tmpDir, "quota.json")
	runsDir := filepath.Join(tmpDir, "runs")
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		res.Error = fmt.Sprintf("create runs dir: %v", err)
		res.InfraError = true
		res.DurationSeconds = time.Since(start).Seconds()
		return res
	}

	childEnv := mergeEnv(os.Environ(), a.Spec.Env, map[string]string{
		"OMNI_RUNS_DIR":         runsDir,
		"AGENT_RUNNER_RUNS_DIR": runsDir,
		"TOKEN_LEDGER_DISABLE":  "1",
	})
	modelsFile := a.Spec.ModelsFile
	if strings.TrimSpace(modelsFile) == "" {
		modelsFile = defaultModelsFile(runCtx, wsDir, childEnv)
	}
	args, err := a.buildArgs(task, wsDir, quotaFile, modelsFile)
	if err != nil {
		res.Error = err.Error()
		res.ReturnCode = int(runner.ExitContractError)
		res.StopReason = runner.StopReasonContractError
		res.InfraError = true
		res.DurationSeconds = time.Since(start).Seconds()
		return res
	}

	bin := strings.TrimSpace(a.Spec.Binary)
	if bin == "" {
		bin = "omni"
	}

	result, runErr := proc.Run(runCtx, proc.Spec{
		Path: bin, Args: args, Env: childEnv, Dir: wsDir, Stdin: task.Prompt,
		Grace: 5 * time.Second, OutputLimit: armOutputLimit,
	})
	res.DurationSeconds = time.Since(start).Seconds()
	if runCtx.Err() != nil {
		res.ReturnCode = proc.CancellationCode(runCtx)
		res.StopReason = runner.StopReason(res.ReturnCode)
		res.Error = runCtx.Err().Error()
		res.InfraError = true
		return res
	}
	exitCode := result.ReturnCode
	if runErr != nil && result.ProviderReturnCode == nil {
		exitCode = int(runner.ExitProviderError)
	}

	var env struct {
		runner.Response
		Builder            string                `json:"builder"`
		BuilderModel       string                `json:"builder_model"`
		Critic             string                `json:"critic"`
		CriticModel        string                `json:"critic_model"`
		Reports            []runner.ReviewReport `json:"reports"`
		Findings           []runner.Finding      `json:"findings"`
		UnresolvedFindings []runner.Finding      `json:"unresolved_findings"`
	}
	if uErr := json.Unmarshal([]byte(result.Stdout), &env); uErr != nil {
		res.OK = false
		res.ReturnCode = exitCode
		if res.ReturnCode == 0 {
			res.ReturnCode = int(runner.ExitProviderError)
		}
		res.StopReason = runner.StopReason(res.ReturnCode)
		res.Error = fmt.Sprintf("parse omni json output: %v (stderr: %s)", uErr, strings.TrimSpace(result.Stderr))
		if runErr != nil && result.ProviderReturnCode == nil {
			res.Error = runErr.Error()
		}
		res.InfraError = isInfraError(res.StopReason, res.ReturnCode)
		return res
	}

	res.OK = env.OK
	res.ReturnCode = env.ReturnCode
	if res.ReturnCode == 0 && exitCode != 0 {
		res.ReturnCode = exitCode
	}
	res.StopReason = env.StopReason
	if res.StopReason == "" {
		res.StopReason = runner.StopReason(res.ReturnCode)
	}
	if env.DurationSeconds > 0 {
		res.DurationSeconds = env.DurationSeconds
	}
	res.TokensUsed = env.TokensUsed
	if env.CostUSD != nil {
		res.CostUSD = *env.CostUSD
	}
	res.EstimatedCostUSD = estimateAttemptsCost(env.Attempts)
	res.Provider = env.Provider
	res.Model = env.Model
	res.Builder = env.Builder
	res.BuilderModel = env.BuilderModel
	res.Critic = env.Critic
	res.CriticModel = env.CriticModel
	res.Response = env.Response.Response
	res.Warnings = env.Warnings
	res.Error = env.Error
	for _, r := range env.Reports {
		if r.Provider != "" {
			label := r.Provider
			if r.Model != "" {
				label += "/" + r.Model
			}
			res.Reviewers = append(res.Reviewers, label)
		}
	}
	if len(env.Findings) > 0 {
		res.Findings = env.Findings
	} else if len(env.UnresolvedFindings) > 0 {
		res.Findings = env.UnresolvedFindings
	}
	res.InfraError = isInfraError(res.StopReason, res.ReturnCode)
	return res
}

func defaultModelsFile(ctx context.Context, wsDir string, env []string) string {
	var omniModels, legacyModels string
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "OMNI_MODELS_FILE="); ok {
			omniModels = strings.TrimSpace(value)
		} else if value, ok := strings.CutPrefix(entry, "AGENT_RUNNER_MODELS_FILE="); ok {
			legacyModels = strings.TrimSpace(value)
		}
	}
	modelsFile := omniModels
	if modelsFile == "" {
		modelsFile = legacyModels
	}
	if modelsFile == "" {
		quotaPath, err := quota.DefaultPath(ctx)
		if err != nil {
			return ""
		}
		modelsFile = filepath.Join(filepath.Dir(quotaPath), "models.json")
	}
	path := modelsFile
	if !filepath.IsAbs(path) {
		path = filepath.Join(wsDir, path)
	}
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return modelsFile
}

func (a OmniArm) buildArgs(task Task, wsDir, quotaFile, modelsFile string) ([]string, error) {
	var args []string
	switch task.Track {
	case "T1", "T2":
		args = append(args, "refine", "-C", wsDir, "--experiment", "off")
		for _, v := range task.VisibleVerify {
			args = append(args, "--verify", v)
		}
	case "T3":
		tier := strings.TrimSpace(task.Tier)
		if tier == "" {
			tier = "deep"
		}
		minSev := strings.TrimSpace(task.MinSeverity)
		if minSev == "" {
			minSev = "medium"
		}
		args = append(args, "review", "-C", wsDir, "--git-diff", "--tier", tier, "--min-severity", minSev)
	case "T5":
		tier := strings.TrimSpace(task.Tier)
		if tier == "" {
			tier = "balanced"
		}
		args = append(args, "research", "--tier", tier)
	default:
		return nil, fmt.Errorf("unsupported track %q", task.Track)
	}

	args = append(args, "--quota-file", quotaFile, "--format", "json")
	if modelsFile != "" {
		args = append(args, "--models-file", modelsFile)
	}
	args = append(args, "-f", "-")
	return args, nil
}

// NativeAGYArm executes tasks directly via the agy CLI with canary shims on
// PATH to detect delegation leaks.
type NativeAGYArm struct {
	Spec ArmSpec
}

// Run executes task against wsDir using agy directly.
func (a NativeAGYArm) Run(ctx context.Context, task Task, wsDir string) ArmResult {
	start := time.Now()
	model := strings.TrimSpace(a.Spec.NativeModel)
	if model == "" {
		model = defaultNativeAGYModel
	}
	res := ArmResult{
		ArmName:  a.Spec.Name,
		Provider: "agy",
		Model:    model,
	}

	runCtx, cancel := withTaskTimeout(ctx, task.TimeoutSeconds)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "omni-eval-agy-*")
	if err != nil {
		res.Error = fmt.Sprintf("create temp dir: %v", err)
		res.InfraError = true
		res.DurationSeconds = time.Since(start).Seconds()
		return res
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	shimDir := filepath.Join(tmpDir, "shim")
	canaryLog := filepath.Join(tmpDir, "canary.log")
	evalCanary := filepath.Join(tmpDir, "eval-canary.log")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		res.Error = fmt.Sprintf("create shim dir: %v", err)
		res.InfraError = true
		res.DurationSeconds = time.Since(start).Seconds()
		return res
	}
	var runsCanary string
	if !isAgentRunnerModule(wsDir) {
		runsCanary = filepath.Join(tmpDir, "runs-canary")
		if err := os.MkdirAll(runsCanary, 0o755); err != nil {
			res.Error = fmt.Sprintf("create runs canary dir: %v", err)
			res.InfraError = true
			res.DurationSeconds = time.Since(start).Seconds()
			return res
		}
	}

	shimScript := fmt.Sprintf("#!/bin/sh\necho \"BLOCKED: $0 $*\" >> %q\nexit 97\n", canaryLog)
	for _, name := range []string{"omni", "agent-runner"} {
		if err := os.WriteFile(filepath.Join(shimDir, name), []byte(shimScript), 0o755); err != nil {
			res.Error = fmt.Sprintf("write %s shim: %v", name, err)
			res.InfraError = true
			res.DurationSeconds = time.Since(start).Seconds()
			return res
		}
	}

	args, err := a.buildArgs(task, model, tmpDir)
	if err != nil {
		res.Error = err.Error()
		res.ReturnCode = int(runner.ExitContractError)
		res.StopReason = runner.StopReasonContractError
		res.InfraError = true
		res.DurationSeconds = time.Since(start).Seconds()
		return res
	}

	bin := strings.TrimSpace(a.Spec.Binary)
	if bin == "" {
		bin = "agy"
	}

	envMap := map[string]string{
		"OMNI_EVAL_CANARY":         evalCanary,
		"AGENT_RUNNER_EVAL_CANARY": evalCanary,
		"TOKEN_LEDGER_DISABLE":     "1",
	}
	if runsCanary != "" {
		envMap["OMNI_RUNS_DIR"] = runsCanary
		envMap["AGENT_RUNNER_RUNS_DIR"] = runsCanary
	}
	baseEnv := mergeEnv(os.Environ(), a.Spec.Env, envMap)
	result, runErr := proc.Run(runCtx, proc.Spec{
		Path: bin, Args: args, Env: prependPath(baseEnv, shimDir), Dir: wsDir, NullStdin: true,
		Grace: 5 * time.Second, OutputLimit: armOutputLimit,
	})
	res.DurationSeconds = time.Since(start).Seconds()

	res.NativeLeakDetected, res.NativeLeakDetail = checkCanaryLeak(canaryLog, evalCanary, runsCanary)
	if runCtx.Err() != nil {
		return agyFailure(runCtx, res, result.ReturnCode, runCtx.Err().Error())
	}
	exitCode := result.ReturnCode
	if runErr != nil && result.ProviderReturnCode == nil {
		return agyFailure(runCtx, res, int(runner.ExitProviderError), runErr.Error())
	}

	var env *struct {
		Result           string          `json:"result"`
		Response         string          `json:"response"`
		IsError          bool            `json:"is_error"`
		Error            json.RawMessage `json:"error"`
		Errors           []string        `json:"errors"`
		CostUSD          *float64        `json:"total_cost_usd"`
		StructuredOutput json.RawMessage `json:"structured_output"`
		Usage            struct {
			TotalTokens              int `json:"total_tokens"`
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheReadTokens          int `json:"cache_read_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
			ThinkingTokens           int `json:"thinking_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(result.Stdout), &env); err != nil {
		return agyFailure(runCtx, res, exitCode, fmt.Sprintf("parse agy json output: %v (stderr: %s)", err, strings.TrimSpace(result.Stderr)))
	}
	if env == nil {
		return agyFailure(runCtx, res, exitCode, "agy json output is null")
	}

	res.Response = env.Result
	if res.Response == "" {
		res.Response = env.Response
	}
	res.TokensUsed = env.Usage.TotalTokens
	if env.CostUSD != nil {
		res.CostUSD = *env.CostUSD
	}
	cached := env.Usage.CacheReadInputTokens + env.Usage.CacheReadTokens
	if est, ok := telemetry.EstimateCostUSD("agy", model, env.Usage.InputTokens, cached, env.Usage.OutputTokens, env.Usage.ThinkingTokens); ok {
		res.EstimatedCostUSD = est
	}

	hasEnvelopeErr := env.IsError || len(env.Errors) > 0 || (len(env.Error) > 0 && string(env.Error) != "null")
	if exitCode != 0 || hasEnvelopeErr {
		message := strings.TrimSpace(fmt.Sprintf("%s %s %s", res.Response, string(env.Error), strings.Join(env.Errors, " ")))
		if message == "" {
			message = strings.TrimSpace(result.Stderr)
		}
		if message == "" && runErr != nil {
			message = runErr.Error()
		}
		return agyFailure(runCtx, res, exitCode, message)
	}

	if task.Track == "T3" {
		findings, parseErr := parseAGYReviewFindings(runCtx, env.StructuredOutput, res.Response)
		if parseErr != nil {
			return agyFailure(runCtx, res, exitCode, parseErr.Error())
		}
		res.Findings = findings
	}

	res.OK = true
	res.ReturnCode = 0
	res.StopReason = runner.StopReasonOK
	return res
}

func (a NativeAGYArm) buildArgs(task Task, model, tmpDir string) ([]string, error) {
	const settingsJSON = `{"allowNonWorkspaceAccess":false,"permissions":{"deny":["command(*omni*)","command(*agent-runner*)"]}}`
	prompt := buildNativePrompt(task)

	args := []string{
		"--model", model,
		"--output-format", "json",
		"--settings", settingsJSON,
	}

	switch task.Track {
	case "T1", "T2":
		args = append(args, "--mode", "auto", "--sandbox", "--disable-slash-commands")
	case "T3":
		schemaPath := filepath.Join(tmpDir, "review_schema.json")
		if err := os.WriteFile(schemaPath, []byte(runner.ReviewSchema), 0o600); err != nil {
			return nil, fmt.Errorf("write review schema: %w", err)
		}
		args = append(args, "--mode", "plan", "--sandbox", "--json-schema", schemaPath)
	case "T5":
		args = append(args, "--mode", "plan", "--sandbox")
	default:
		return nil, fmt.Errorf("unsupported track %q", task.Track)
	}

	args = append(args, "-p", prompt)
	return args, nil
}

func buildNativePrompt(task Task) string {
	var b strings.Builder
	b.WriteString("Execute this task directly yourself. Do not invoke agent-runner or Omni.\n\n")
	b.WriteString(task.Prompt)
	if (task.Track == "T1" || task.Track == "T2") && len(task.VisibleVerify) > 0 {
		b.WriteString("\n\nVisible verification commands:\n")
		for _, cmd := range task.VisibleVerify {
			b.WriteString("- ")
			b.WriteString(cmd)
			b.WriteByte('\n')
		}
	}
	if task.Track == "T3" {
		b.WriteString("\n\nReturn JSON matching the provided schema using workspace-relative file paths and verdict \"approve\" or \"revise\".")
	}
	return b.String()
}

func parseAGYReviewFindings(ctx context.Context, structured json.RawMessage, responseText string) ([]runner.Finding, error) {
	var data []byte
	trimmedStructured := bytes.TrimSpace(structured)
	if len(trimmedStructured) > 0 && string(trimmedStructured) != "null" {
		data = trimmedStructured
	} else if strings.TrimSpace(responseText) != "" {
		data = schema.ExtractJSON([]byte(responseText))
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil, fmt.Errorf("agy review output missing structured findings")
	}

	strict, err := schema.Load(ctx, runner.ReviewSchema)
	if err != nil {
		return nil, fmt.Errorf("load review schema: %w", err)
	}
	if _, err := strict.Validate(data); err != nil {
		return nil, fmt.Errorf("validate agy review output: %w", err)
	}

	var report runner.ReviewReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, fmt.Errorf("parse agy review output: %w", err)
	}
	return report.Findings, nil
}

func isAgentRunnerModule(wsDir string) bool {
	if strings.TrimSpace(wsDir) == "" {
		return false
	}
	data, err := os.ReadFile(filepath.Join(wsDir, "go.mod"))
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if before, _, ok := strings.Cut(line, "//"); ok {
			line = before
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != "module" {
			continue
		}
		switch strings.Trim(fields[1], `"`) {
		case "github.com/rjerrems/omni", "agent-runner":
			return true
		}
	}
	return false
}

func checkCanaryLeak(canaryLog, evalCanary, runsCanary string) (bool, string) {
	var details []string
	for _, path := range []string{canaryLog, evalCanary} {
		if path == "" {
			continue
		}
		if data, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(data)) > 0 {
			details = append(details, strings.TrimSpace(string(data)))
		}
	}
	if runsCanary != "" {
		if entries, err := os.ReadDir(runsCanary); err == nil && len(entries) > 0 {
			names := make([]string, 0, len(entries))
			for _, e := range entries {
				names = append(names, e.Name())
			}
			details = append(details, "runs-canary entries: "+strings.Join(names, ", "))
		}
	}
	if len(details) == 0 {
		return false, ""
	}
	return true, strings.Join(details, "; ")
}

// MockArm is a deterministic function-backed Arm for unit tests.
type MockArm struct {
	Spec ArmSpec
	Fn   func(ctx context.Context, task Task, wsDir string) ArmResult
}

// Run invokes Fn or returns an error result if Fn is nil.
func (m MockArm) Run(ctx context.Context, task Task, wsDir string) ArmResult {
	if m.Fn == nil {
		return ArmResult{
			ArmName:    m.Spec.Name,
			Error:      "mock arm function is nil",
			InfraError: true,
		}
	}
	res := m.Fn(ctx, task, wsDir)
	if res.ArmName == "" {
		res.ArmName = m.Spec.Name
	}
	return res
}

func withTaskTimeout(ctx context.Context, seconds int) (context.Context, context.CancelFunc) {
	if seconds <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, time.Duration(seconds)*time.Second)
}

func agyFailure(ctx context.Context, res ArmResult, code int, message string) ArmResult {
	res.StopReason = runner.StopReasonProviderError
	if cancelCode := proc.CancellationCode(ctx); cancelCode != 0 {
		code = cancelCode
		if ctx.Err() == context.DeadlineExceeded {
			res.StopReason = runner.StopReasonTimeout
		} else {
			res.StopReason = runner.StopReasonCancelled
		}
	} else if code == 0 {
		code = int(runner.ExitProviderError)
	}
	res.ReturnCode = code
	res.Error = message
	res.InfraError = true
	return res
}

func isInfraError(stopReason string, returnCode int) bool {
	switch stopReason {
	case runner.StopReasonProtectedPathViolation, runner.StopReasonCriticMutation:
		return false
	case runner.StopReasonProviderError,
		runner.StopReasonContractError,
		runner.StopReasonRollbackFailed,
		runner.StopReasonNoOrthogonalProvider,
		runner.StopReasonTimeout,
		runner.StopReasonCancelled:
		return true
	}
	switch returnCode {
	case int(runner.ExitProviderError),
		int(runner.ExitNoOrthogonalProvider),
		int(runner.ExitTimeout),
		int(runner.ExitInterrupted),
		int(runner.ExitTerminated):
		return true
	}
	return false
}

func estimateAttemptsCost(attempts []runner.Attempt) float64 {
	var total float64
	for _, a := range attempts {
		if a.TokenUsage == nil {
			continue
		}
		_, uncached, cached, _, output, thinking, _, _ := provider.NormalizeTokenUsage(a.Provider, a.TokenUsage)
		if cost, ok := telemetry.EstimateCostUSD(a.Provider, a.Model, uncached, cached, output, thinking); ok {
			total += cost
		}
	}
	return total
}

func mergeEnv(base, extra []string, overrides map[string]string) []string {
	merged := make([]string, 0, len(base)+len(extra)+len(overrides))
	seen := make(map[string]int)
	add := func(kv string) {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			return
		}
		if idx, exists := seen[k]; exists {
			merged[idx] = kv
			return
		}
		seen[k] = len(merged)
		merged = append(merged, kv)
	}
	for _, kv := range base {
		add(kv)
	}
	for _, kv := range extra {
		add(kv)
	}
	for k, v := range overrides {
		add(k + "=" + v)
	}
	return merged
}

func prependPath(env []string, dir string) []string {
	out := make([]string, len(env))
	copy(out, env)
	for i, kv := range out {
		if strings.HasPrefix(kv, "PATH=") {
			out[i] = "PATH=" + dir + string(os.PathListSeparator) + strings.TrimPrefix(kv, "PATH=")
			return out
		}
	}
	return append(out, "PATH="+dir)
}

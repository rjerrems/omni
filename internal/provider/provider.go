// Package provider adapts provider CLIs to a common execution contract.
package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/schema"
)

// Request describes a single provider CLI invocation.
type Request struct {
	// Prompt is the user or task prompt delivered to the provider CLI.
	Prompt string
	// SystemPrompt optionally overrides the default system prompt. Adapters
	// that support this override, such as Claude, pass it when non-empty.
	SystemPrompt string
	// Model is the target model or alias requested for execution.
	Model string
	// RawModel records the caller's unrouted model input before tier/role routing.
	// Providers such as AGY inspect it when Routed is true to preserve explicit effort pins.
	RawModel string
	// Routed reports whether Model was selected by the router rather than passed literally.
	Routed bool
	// WebSearch selects the provider's web search mode when supported: "live",
	// "cached", or "disabled" (explicitly off); empty leaves the provider default.
	WebSearch string
	// Effort specifies the requested reasoning effort level (e.g., "low", "medium", "high", "xhigh").
	Effort string
	// Speed selects the service tier: standard, fast, or ultrafast.
	Speed string
	// Sandbox selects the execution sandbox policy (e.g., "read-only", "workspace-write", "danger-full-access").
	Sandbox string
	// Dir sets the working directory for the provider subprocess.
	Dir string
	// Schema optionally constrains the response to a validated JSON schema.
	Schema *schema.Schema
	// Trace carries workflow lineage propagated to the child process environment.
	Trace TraceEnv
	// NoFileTools disables local filesystem and shell tools for web-research and
	// offline-synthesis isolation.
	NoFileTools bool
}

// WebSearchEnabled reports whether mode turns web search on ("live" or "cached").
func WebSearchEnabled(mode string) bool {
	return mode == "live" || mode == "cached"
}

// ScrubResearchEnv returns a copy of env without repository or cloud secrets and
// without credentials of providers other than keepProvider ("claude", "codex",
// or "agy"). It never mutates env.
func ScrubResearchEnv(env []string, keepProvider string) []string {
	exact := []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TERM", "TZ", "TMPDIR", "TEMP", "TMP",
		"LANG", "SSL_CERT_FILE", "SSL_CERT_DIR", "NODE_EXTRA_CA_CERTS", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY"}
	prefixes := []string{"LC_", "XDG_", "OMNI_"}
	switch keepProvider {
	case "claude":
		prefixes = append(prefixes, "ANTHROPIC_", "CLAUDE_")
		if !claudeSubscriptionOnly(env) {
			if parseEnvBool(envValue(env, "CLAUDE_CODE_USE_BEDROCK")) {
				prefixes = append(prefixes, "AWS_")
			}
			if parseEnvBool(envValue(env, "CLAUDE_CODE_USE_VERTEX")) {
				prefixes = append(prefixes, "GOOGLE_", "GCLOUD_", "CLOUD_ML_")
			}
			if parseEnvBool(envValue(env, "CLAUDE_CODE_USE_FOUNDRY")) {
				prefixes = append(prefixes, "AZURE_")
			}
		}
	case "codex":
		prefixes = append(prefixes, "OPENAI_", "CODEX_")
	case "agy":
		prefixes = append(prefixes, "GOOGLE_", "GEMINI_", "AGY_", "ANTIGRAVITY_")
	}
	clean := make([]string, 0, len(env))
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		upper := strings.ToUpper(key)
		if slices.Contains(exact, upper) || slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(upper, prefix) }) {
			clean = append(clean, item)
		}
	}
	return clean
}

// TraceEnv identifies the workflow lineage exported to provider subprocesses.
type TraceEnv struct {
	RootWorkflowID   string
	ParentWorkflowID string
}

// MergeChildEnv returns a copy of base (or os.Environ when base is nil) with
// the trace variables set or replaced. The caller's slice is never mutated.
func MergeChildEnv(base []string, trace TraceEnv) []string {
	if base == nil {
		base = os.Environ()
	}
	env := make([]string, len(base), len(base)+2)
	copy(env, base)
	set := func(key, value string) {
		if value == "" {
			return
		}
		prefix := key + "="
		out := env[:0]
		for _, item := range env {
			if !strings.HasPrefix(item, prefix) {
				out = append(out, item)
			}
		}
		env = append(out, prefix+value)
	}
	stripped := env[:0]
	for _, item := range env {
		if !strings.HasPrefix(item, "OMNI_EXPERIMENT=") {
			stripped = append(stripped, item)
		}
	}
	env = stripped
	set("OMNI_ROOT_WORKFLOW_ID", trace.RootWorkflowID)
	set("OMNI_PARENT_WORKFLOW_ID", trace.ParentWorkflowID)
	return env
}

type versionKey struct {
	execPath   string // invoked path; multicall launchers dispatch on it
	targetPath string
	mtime      int64
	size       int64

	// claudeSubscriptionOnly changes the environment of a claude probe.
	claudeSubscriptionOnly bool
}

var versionCache sync.Map // versionKey -> string (failures cached as "")

// versionLocks serializes probes per binary key (versionKey -> *sync.Mutex).
var versionLocks sync.Map

// versionRuns counts uncached --version subprocess launches (for tests).
var versionRuns atomic.Int64

const (
	maxVersionSlug  = 64
	versionTimeout  = 2 * time.Second
	versionGrace    = 100 * time.Millisecond
	versionOutLimit = 4096
)

// AdapterVersion returns a bounded version slug for the CLI at binaryPath, or
// "" on error. Results, including completed failures, are cached by invoked
// path, symlink target, target mtime and size, and Claude scrubbing mode; probes
// for one key are serialized. A probe cut short by the caller's context is not
// cached so it can be retried.
func AdapterVersion(ctx context.Context, binaryPath string) string {
	execPath, err := exec.LookPath(binaryPath)
	if err != nil {
		return ""
	}
	targetPath := execPath
	if real, evalErr := filepath.EvalSymlinks(execPath); evalErr == nil {
		targetPath = real
	}
	info, err := os.Stat(targetPath)
	if err != nil {
		return ""
	}
	key := versionKey{execPath: execPath, targetPath: targetPath, mtime: info.ModTime().UnixNano(), size: info.Size()}
	var env []string // nil inherits the parent environment
	if strings.EqualFold(filepath.Base(execPath), "claude") {
		parent := os.Environ()
		key.claudeSubscriptionOnly = claudeSubscriptionOnly(parent)
		env = ScrubClaudeEnv(parent)
	}
	if cached, ok := versionCache.Load(key); ok {
		return cached.(string)
	}
	mu, _ := versionLocks.LoadOrStore(key, &sync.Mutex{})
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	if cached, ok := versionCache.Load(key); ok {
		return cached.(string)
	}
	if ctx.Err() != nil {
		return ""
	}
	probeCtx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	versionRuns.Add(1)
	// proc.Run kills the whole process group and bounds Wait, so children that
	// inherit stdout cannot outlive the timeout.
	res, err := proc.Run(probeCtx, proc.Spec{
		Path: execPath, Args: []string{"--version"}, Env: env, NullStdin: true,
		Grace: versionGrace, OutputLimit: versionOutLimit,
	})
	if ctx.Err() != nil {
		return ""
	}
	slug := ""
	if err == nil && res.ReturnCode == 0 {
		slug = strings.TrimSpace(res.Stdout)
		if i := strings.IndexAny(slug, "\r\n"); i >= 0 {
			slug = slug[:i]
		}
		slug = strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return -1
			}
			return r
		}, slug)
		if len(slug) > maxVersionSlug {
			slug = slug[:maxVersionSlug]
		}
	}
	versionCache.Store(key, slug)
	return slug
}

// NormalizeTokenUsage decomposes usage into non-overlapping components. Codex
// reports cache-inclusive InputTokens, so cache reads are subtracted for it.
func NormalizeTokenUsage(providerName string, u *TokenUsage) (inputRaw, inputUncached, cacheRead, cacheWrite, output, thinking, total int, componentComplete bool) {
	if u == nil {
		return
	}
	inputRaw, cacheRead, cacheWrite = u.InputTokens, u.CacheReadTokens, u.CacheCreationTokens
	output, thinking, total = u.OutputTokens, u.ThinkingTokens, u.TotalTokens
	inputUncached = max(0, u.InputTokens)
	if providerName == "codex" {
		inputUncached = max(0, u.InputTokens-u.CacheReadTokens)
	}
	componentComplete = u.InputTokens > 0 || u.OutputTokens > 0 || u.CacheReadTokens > 0 || u.CacheCreationTokens > 0
	return
}

// TokenUsage breaks a provider's token consumption into billable components.
// Zero components are omitted because not every provider reports each one.
type TokenUsage struct {
	// InputTokens is the provider-reported prompt token count (whether cached tokens are included depends on the provider adapter).
	InputTokens int `json:"input_tokens,omitempty"`
	// CacheCreationTokens is the number of prompt tokens written to the provider's prompt cache.
	CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
	// CacheReadTokens is the number of prompt tokens served from an existing prompt cache.
	CacheReadTokens int `json:"cache_read_tokens,omitempty"`
	// OutputTokens is the number of completion tokens generated by the model.
	OutputTokens int `json:"output_tokens,omitempty"`
	// ThinkingTokens is the number of reasoning/thinking tokens billed separately when reported.
	ThinkingTokens int `json:"thinking_tokens,omitempty"`
	// TotalTokens is the aggregate token count reported by the provider (or summed from components when omitted).
	TotalTokens int `json:"total_tokens,omitempty"`
	// CostUSD is the billed USD cost for this usage record; nil indicates the provider did not report cost, whereas 0 represents a reported zero cost.
	CostUSD *float64 `json:"cost_usd,omitempty"`
}

// Result captures the normalized output, usage accounting, and failure status of a provider run.
type Result struct {
	// Response is the text output returned by the provider.
	Response string
	// StructuredOutput holds the decoded JSON value when structured output or Schema validation is used.
	StructuredOutput any
	// SessionID is the provider-reported session or conversation identifier, if any.
	SessionID string
	// TokensUsed is the aggregate token count reported for the run.
	TokensUsed int
	// TokenUsage breaks down aggregate token and cost accounting when available.
	TokenUsage *TokenUsage
	// ModelUsage maps each canonical model touched during the run to its token usage.
	ModelUsage map[string]TokenUsage
	// RateLimitWindows contains rate-limit observations reported during the run.
	RateLimitWindows map[string]quota.Window
	// CostUSD is the total USD cost reported by the provider, if available.
	CostUSD *float64
	// ProviderReturnCode preserves the raw exit code of the provider subprocess before classification.
	ProviderReturnCode *int
	// ReturnCode is the normalized execution return code (0 on success, 2 on contract error, non-zero on failure).
	ReturnCode int
	// Duration is the wall-clock duration of the subprocess execution.
	Duration time.Duration
	// Error describes the classified failure when the run did not succeed.
	Error *Error
}

// Error classifies a provider failure while preserving its underlying cause.
type Error struct {
	// Class is the normalized quota/failure classification used for failover and retry decisions.
	Class quota.ErrorClass
	// Err is the underlying cause wrapped by this classified error and returned by Unwrap.
	Err error
}

// Error returns the underlying failure message.
func (e *Error) Error() string { return e.Err.Error() }

// Unwrap returns the underlying error for errors.Is and errors.As inspection.
func (e *Error) Unwrap() error { return e.Err }

// Command configures the subprocess executable, environment, and shutdown grace period for a provider CLI.
type Command struct {
	// Path is the executable path or command name invoked for the provider CLI.
	Path string
	// Env overrides the subprocess environment when non-nil.
	Env []string
	// Grace is the shutdown grace period between SIGTERM and SIGKILL on cancellation.
	Grace time.Duration
}

func (c Command) run(ctx context.Context, req Request, args []string, env []string) (proc.Result, Result) {
	return c.runEcho(ctx, req, req.Prompt, nil, args, env)
}

// runEcho is run with an explicit raw prompt to strip from stderr, for callers
// whose stdin differs from the prompt text (argv or stream-json encoding).
// extra lists context-qualified encodings of the prompt (an argv fragment or
// serialized stream message) removed verbatim from stderr.
func (c Command) runEcho(ctx context.Context, req Request, echo string, extra []string, args []string, env []string) (proc.Result, Result) {
	output, err := proc.Run(ctx, proc.Spec{Path: c.Path, Args: args, Env: env, Dir: req.Dir, Stdin: req.Prompt, Grace: c.Grace})
	rawCode := output.ReturnCode
	if output.ProviderReturnCode != nil {
		rawCode = *output.ProviderReturnCode
	}
	result := Result{ReturnCode: output.ReturnCode, ProviderReturnCode: &rawCode, Duration: output.Duration}
	if err != nil {
		stderr := output.Stderr
		for _, e := range extra {
			if e = strings.TrimSpace(e); e != "" {
				stderr = strings.ReplaceAll(stderr, e, "")
			}
		}
		message := quota.DiagnosticTail(stripEchoedPrompt(stderr, echo))
		if message == "" {
			message = err.Error()
		}
		result = fail(result, quota.Classify(message, result.ReturnCode), fmt.Errorf("provider execution failed: %s: %w", message, err))
	}
	return output, result
}

// inlineEchoMinimum is the shortest prompt removed wherever it appears on
// stderr. A shorter prompt could coincide with real diagnostic text, such as
// "limit" within "rate limit exceeded", so it must occupy whole lines.
const inlineEchoMinimum = 64

// An unterminated block extends to the end of stderr: a truncated echo gives no
// boundary, and losing a diagnostic is safer than classifying generated text.
var echoedBlock = regexp.MustCompile(`(?s)<git_diff\b[^>]*>.*?(?:</git_diff>|\z)|<context_file\b[^>]*>.*?(?:</context_file>|\z)|<untrusted_evidence\b[^>]*>.*?(?:</untrusted_evidence(?:\s+[^>]*)?>|\z)`)

// stripEchoedPrompt removes prompt text some CLIs echo to stderr, leaving only
// provider diagnostics to report and classify.
func stripEchoedPrompt(stderr, prompt string) string {
	prompt = strings.TrimSpace(prompt)
	switch {
	case prompt == "":
	case len(prompt) >= inlineEchoMinimum:
		stderr = strings.ReplaceAll(stderr, prompt, "")
	default:
		stderr = strings.ReplaceAll("\n"+stderr+"\n", "\n"+prompt+"\n", "\n")
	}
	return strings.TrimSpace(echoedBlock.ReplaceAllString(stderr, ""))
}

// NormalizeSpeed canonicalizes a requested speed and validates the common vocabulary.
func NormalizeSpeed(speed string) (string, error) {
	switch normalized := strings.ToLower(strings.TrimSpace(speed)); normalized {
	case "", "standard", "fast", "ultrafast":
		return normalized, nil
	default:
		return "", fmt.Errorf("invalid speed %q (use standard, fast, or ultrafast)", speed)
	}
}

func validateStandardSpeed(provider, speed string) error {
	normalized, err := NormalizeSpeed(speed)
	if err != nil {
		return err
	}
	if normalized != "" && normalized != "standard" {
		return fmt.Errorf("%s does not support speed tier %q", provider, normalized)
	}
	return nil
}

func contract(message string) Result {
	return fail(Result{ReturnCode: 2}, quota.ContractError, fmt.Errorf("%s", message))
}

func fail(result Result, class quota.ErrorClass, err error) Result {
	if result.ReturnCode == 0 {
		result.ReturnCode = 1
	}
	result.Error = &Error{Class: class, Err: err}
	return result
}

// JSON envelope errors are trusted provider metadata, not generated response text.
type jsonEnvelope struct {
	Result           string          `json:"result"`
	Response         string          `json:"response"`
	SessionID        string          `json:"session_id"`
	ConversationID   string          `json:"conversation_id"`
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
	ModelUsage map[string]struct {
		InputTokens              int      `json:"inputTokens"`
		OutputTokens             int      `json:"outputTokens"`
		CacheReadInputTokens     int      `json:"cacheReadInputTokens"`
		CacheCreationInputTokens int      `json:"cacheCreationInputTokens"`
		ThinkingTokens           int      `json:"thinkingTokens"`
		CostUSD                  *float64 `json:"costUSD"`
	} `json:"modelUsage"`
}

func decodeEnvelope(output proc.Result, result Result) (jsonEnvelope, Result) {
	var envelope jsonEnvelope
	if err := json.Unmarshal([]byte(output.Stdout), &envelope); err != nil {
		if result.Error != nil {
			return envelope, result
		}
		return envelope, fail(result, quota.AdapterError, fmt.Errorf("invalid provider json: %w", err))
	}
	result.Response = envelope.Result
	if result.Response == "" {
		result.Response = envelope.Response
	}
	result.SessionID, result.CostUSD = envelope.SessionID, envelope.CostUSD
	if result.SessionID == "" {
		result.SessionID = envelope.ConversationID
	}
	if result.TokensUsed == 0 && envelope.Usage.TotalTokens > 0 {
		result.TokensUsed = envelope.Usage.TotalTokens
	}
	if result.TokenUsage == nil && envelope.Usage.TotalTokens > 0 {
		result.TokenUsage = &TokenUsage{
			InputTokens:         envelope.Usage.InputTokens,
			CacheCreationTokens: envelope.Usage.CacheCreationInputTokens,
			CacheReadTokens:     envelope.Usage.CacheReadInputTokens + envelope.Usage.CacheReadTokens,
			OutputTokens:        envelope.Usage.OutputTokens,
			ThinkingTokens:      envelope.Usage.ThinkingTokens,
			TotalTokens:         envelope.Usage.TotalTokens,
			CostUSD:             envelope.CostUSD,
		}
	}
	if len(envelope.StructuredOutput) > 0 && string(envelope.StructuredOutput) != "null" {
		if err := json.Unmarshal(envelope.StructuredOutput, &result.StructuredOutput); err != nil {
			return envelope, fail(result, quota.AdapterError, fmt.Errorf("invalid structured output: %w", err))
		}
	}
	if envelope.IsError || len(envelope.Errors) > 0 || len(envelope.Error) > 0 && string(envelope.Error) != "null" {
		message := strings.TrimSpace(fmt.Sprintf("%s %s %s", result.Response, envelope.Error, strings.Join(envelope.Errors, " ")))
		class, err := envelopeErrorClass(envelope, result.ReturnCode)
		if err != nil {
			return envelope, fail(result, quota.AdapterError, err)
		}
		cause := fmt.Errorf("provider error: %s", message)
		if result.Error != nil {
			cause = errors.Join(cause, result.Error)
		}
		result = fail(result, class, cause)
	}
	if result.Error == nil && result.Response == "" && result.StructuredOutput == nil {
		return envelope, fail(result, quota.AdapterError, fmt.Errorf("provider json contains no response"))
	}
	return envelope, result
}

// validateResult checks the response against the requested schema. A response
// that fails validation is a provider failure rather than a request error, so
// the runner may fail over to another provider family.
func validateResult(req Request, result Result) Result {
	if result.Error != nil || req.Schema == nil {
		return result
	}
	data := []byte(result.Response)
	if result.StructuredOutput != nil {
		var err error
		data, err = json.Marshal(result.StructuredOutput)
		if err != nil {
			return fail(result, quota.AdapterError, fmt.Errorf("encode structured output: %w", err))
		}
	}
	value, err := req.Schema.Validate(data)
	if err != nil {
		return fail(result, quota.AdapterError, err)
	}
	result.StructuredOutput = value
	return result
}

// Structured status and type fields outrank free-form messages and stderr.
func envelopeErrorClass(envelope jsonEnvelope, code int) (quota.ErrorClass, error) {
	var detail any
	if len(envelope.Error) > 0 {
		if err := json.Unmarshal(envelope.Error, &detail); err != nil {
			return "", fmt.Errorf("invalid provider error: %w", err)
		}
	}
	if fields, ok := detail.(map[string]any); ok {
		for _, key := range []string{"code", "type", "status", "status_code"} {
			value := fmt.Sprint(fields[key])
			switch strings.ToLower(value) {
			case "429", "rate_limit_error", "rate_limit_exceeded":
				return quota.RateLimited, nil
			case "401", "403", "authentication_error", "permission_error":
				return quota.AuthOrBinaryError, nil
			case "invalid_request_error":
				return quota.ContractError, nil
			}
			class := quota.Classify(value, 0)
			if class != quota.TransientExecError {
				return class, nil
			}
		}
		if message, isString := fields["message"].(string); isString {
			return quota.Classify(message, code), nil
		}
	}
	if message, ok := detail.(string); ok {
		return quota.Classify(message, code), nil
	}
	if len(envelope.Errors) > 0 {
		return quota.Classify(strings.Join(envelope.Errors, " "), code), nil
	}
	return quota.Classify(envelope.Result+" "+envelope.Response, code), nil
}

func removeTemp(path string, result *Result) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		cause := fmt.Errorf("remove temporary file: %w", err)
		class := quota.TransientExecError
		if result.Error != nil {
			cause = errors.Join(result.Error, cause)
			class = result.Error.Class
		}
		*result = fail(*result, class, cause)
	}
}

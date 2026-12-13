package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/rjerrems/omni/internal/quota"
)

// Codex implements Provider using the codex CLI.
type Codex struct {
	Command
	// Config overrides ActiveModelConfig() when non-nil.
	Config *ModelConfig
}

// CodexModel resolves moving aliases and validates against the active configuration.
func CodexModel(model string) (string, error) {
	return codexModelWithConfig(nil, model)
}

// ResolveCodexModelWithConfig resolves and validates a Codex model against cfg
// (or ActiveModelConfig() when cfg is nil).
func ResolveCodexModelWithConfig(cfg *ModelConfig, model string) (string, error) {
	resolved, pm, ok := cfg.ResolveProviderModel("codex", model, "gpt-6.2-sol")
	if len(pm.AllowedModels) == 0 && len(pm.AllowedPrefixes) == 0 {
		if resolved == "" {
			return "", fmt.Errorf("unsupported codex model %q", model)
		}
		return resolved, nil
	}
	if ok {
		return resolved, nil
	}
	return "", fmt.Errorf("unsupported codex model %q", model)
}

func codexModelWithConfig(cfg *ModelConfig, model string) (string, error) {
	return ResolveCodexModelWithConfig(cfg, model)
}

var (
	sessionPattern = regexp.MustCompile(`(?m)^session[_ ]id:\s*([a-zA-Z0-9][a-zA-Z0-9-]*)\s*$`)
	tokensPattern  = regexp.MustCompile(`(?m)(?:^|\n)tokens[_ ]used\s*(?::\s*|\r?\n\s*)([0-9][0-9,]*)\s*\z`)
)

// ParseCodexStderr only accepts provider diagnostic lines and the final token
// trailer. It has no stdout argument, preventing generated stdout from spoofing
// session or usage metadata. Codex emits session id in its diagnostic header.
func ParseCodexStderr(stderr string) (string, int) {
	var session string
	// The header is the first match; later matches may be echoed content.
	if match := sessionPattern.FindStringSubmatch(stderr); match != nil {
		session = match[1]
	}
	tokens := 0
	if match := tokensPattern.FindStringSubmatch(stderr); match != nil {
		var err error
		tokens, err = strconv.Atoi(strings.ReplaceAll(match[1], ",", ""))
		if err != nil {
			return session, 0
		}
	}
	return session, tokens
}

type codexUsage struct {
	InputTokens           int `json:"input_tokens"`
	CachedInputTokens     int `json:"cached_input_tokens"`
	OutputTokens          int `json:"output_tokens"`
	ReasoningOutputTokens int `json:"reasoning_output_tokens"`
	TotalTokens           int `json:"total_tokens"`
}

// codexEvent covers the token_count shapes codex emits: the event may be
// wrapped in "msg" or "payload", or appear at the top level.
type codexEvent struct {
	Type string `json:"type"`
	Info *struct {
		Total *codexUsage `json:"total_token_usage"`
	} `json:"info"`
	Msg     *codexEvent `json:"msg"`
	Payload *codexEvent `json:"payload"`
}

func (e codexEvent) total() *codexUsage {
	if e.Type == "token_count" && e.Info != nil && e.Info.Total != nil {
		return e.Info.Total
	}
	for _, inner := range []*codexEvent{e.Msg, e.Payload} {
		if inner != nil {
			if total := inner.total(); total != nil {
				return total
			}
		}
	}
	return nil
}

// ParseCodexTokenUsage returns the last cumulative token_count JSONL event in
// text, or nil when there is none. Like ParseCodexStderr, callers must pass
// stderr only so generated stdout cannot spoof usage.
func ParseCodexTokenUsage(text string) *TokenUsage {
	var last *codexUsage
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") || !strings.Contains(line, "token_count") {
			continue
		}
		var event codexEvent
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		if total := event.total(); total != nil {
			last = total
		}
	}
	if last == nil {
		return nil
	}
	usage := &TokenUsage{
		InputTokens:     last.InputTokens,
		CacheReadTokens: last.CachedInputTokens,
		OutputTokens:    last.OutputTokens,
		ThinkingTokens:  last.ReasoningOutputTokens,
		TotalTokens:     last.TotalTokens,
	}
	if usage.TotalTokens == 0 {
		usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	return usage
}

// codexStdout is the metadata extracted from `codex exec --json` stdout.
type codexStdout struct {
	found     bool // any recognized lifecycle event was seen
	session   string
	usage     *TokenUsage
	errorText string
	failed    bool // terminal turn.failed seen; never superseded
}

type codexJSONLine struct {
	Type      string `json:"type"`
	ThreadID  string `json:"thread_id"`
	SessionID string `json:"session_id"`
	Message   string `json:"message"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error"`
	Usage *codexUsage `json:"usage"`
}

// parseCodexStdout reads only top-level lifecycle events. Item events carry
// generated text and are never inspected, so they cannot forge metadata.
// Malformed or truncated lines are skipped.
func parseCodexStdout(stdout string) codexStdout {
	var out codexStdout
	for _, line := range strings.Split(stdout, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var ev codexJSONLine
		if json.Unmarshal([]byte(line), &ev) != nil {
			continue
		}
		switch ev.Type {
		case "thread.started":
			out.found = true
			if out.session == "" {
				out.session = ev.ThreadID
				if out.session == "" {
					out.session = ev.SessionID
				}
			}
		case "turn.completed":
			out.found = true
			if !out.failed {
				// A completed turn supersedes earlier recoverable error events.
				out.errorText = ""
			}
			if ev.Usage != nil {
				// Codex input_tokens already includes cached input and
				// output_tokens already includes reasoning, so the total is
				// input+output; the components are informational.
				u := ev.Usage
				total := u.TotalTokens
				if total == 0 {
					total = u.InputTokens + u.OutputTokens
				}
				out.usage = &TokenUsage{
					InputTokens:     u.InputTokens,
					CacheReadTokens: u.CachedInputTokens,
					OutputTokens:    u.OutputTokens,
					ThinkingTokens:  u.ReasoningOutputTokens,
					TotalTokens:     total,
				}
			}
		case "turn.failed", "error":
			out.found = true
			msg := ev.Message
			if ev.Error != nil && ev.Error.Message != "" {
				msg = ev.Error.Message
			}
			if msg == "" {
				msg = ev.Type
			}
			out.errorText = msg
			if ev.Type == "turn.failed" {
				out.failed = true
			}
		}
	}
	return out
}

var codexEfforts = map[string]bool{"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true}

// normalizeCodexEffort maps "max" to "xhigh" and rejects unsupported values.
func normalizeCodexEffort(effort string) (string, error) {
	e := strings.ToLower(strings.TrimSpace(effort))
	if e == "max" {
		e = "xhigh"
	}
	if e != "" && !codexEfforts[e] {
		return "", fmt.Errorf("unsupported codex reasoning effort %q", effort)
	}
	return e, nil
}

// Execute runs the codex CLI for req using c.Config (or ActiveModelConfig() when nil).
func (c Codex) Execute(ctx context.Context, req Request) (result Result) {
	if err := ctx.Err(); err != nil {
		return fail(Result{}, quota.TransientExecError, err)
	}
	model, err := codexModelWithConfig(c.Config, req.Model)
	if err != nil {
		return contract(err.Error())
	}
	serviceTier, err := NormalizeSpeed(req.Speed)
	if err != nil {
		return contract(err.Error())
	}
	switch serviceTier {
	case "":
		if model == "gpt-6.2-sol" || model == "gpt-6.3-astra" || model == "gpt-6.2-astra" {
			serviceTier = "ultrafast"
		}
	case "standard":
		serviceTier = "default"
	case "ultrafast":
		switch {
		case model == "gpt-6.1-terra", model == "gpt-6-luna", model == "gpt-6-sol", strings.HasPrefix(model, "gpt-5.6-"):
			return contract(fmt.Sprintf("codex model %q does not support speed tier %q", model, serviceTier))
		}
	}
	effort, err := normalizeCodexEffort(req.Effort)
	if err != nil {
		return contract(err.Error())
	}
	if req.NoFileTools && req.Sandbox != "" && req.Sandbox != "read-only" {
		return contract(fmt.Sprintf("codex NoFileTools requires a read-only sandbox, got %q", req.Sandbox))
	}
	f, err := os.CreateTemp("", "omni-response-*.txt")
	if err != nil {
		return fail(Result{}, quota.TransientExecError, err)
	}
	path := f.Name()
	defer removeTemp(path, &result)
	if err = f.Close(); err != nil {
		return fail(Result{}, quota.TransientExecError, err)
	}
	args := []string{"exec", "--ephemeral", "--skip-git-repo-check", "--ignore-user-config", "--ignore-rules", "--json", "--color", "never", "-o", path, "--model", model}
	if req.Dir != "" {
		// The subprocess already starts in req.Dir; an absolute path keeps -C
		// from being resolved a second time relative to that directory.
		dir, absErr := filepath.Abs(req.Dir)
		if absErr != nil {
			return fail(Result{}, quota.ContractError, absErr)
		}
		args = append(args, "-C", dir)
	}
	if req.WebSearch != "" {
		// codex exec has no --web-search flag; the web_search config key accepts
		// the live, cached, and disabled modes.
		args = append(args, "-c", "web_search="+strconv.Quote(req.WebSearch))
	}
	env := MergeChildEnv(c.Env, req.Trace)
	if req.NoFileTools {
		env = ScrubResearchEnv(env, "codex")
		for _, feature := range []string{"shell_tool", "unified_exec", "apps", "browser_use", "computer_use", "view_image", "plugins", "remote_plugin", "hooks"} {
			args = append(args, "--disable", feature)
		}
		// codex exec needs code_mode_host for live/cached web_search calls.
		if !WebSearchEnabled(req.WebSearch) {
			args = append(args, "--disable", "code_mode_host")
		}
	}
	if serviceTier != "" {
		args = append(args, "-c", "service_tier="+strconv.Quote(serviceTier))
	}
	if effort != "" {
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(effort))
	}
	if req.Sandbox != "" {
		args = append(args, "--sandbox", req.Sandbox)
	} else if req.NoFileTools {
		args = append(args, "--sandbox", "read-only")
	}
	if req.Schema != nil {
		schemaPath, schemaErr := req.Schema.WriteTemp(ctx)
		if schemaErr != nil {
			return fail(Result{}, quota.ContractError, schemaErr)
		}
		defer removeTemp(schemaPath, &result)
		args = append(args, "--output-schema", schemaPath)
	}
	args = append(args, "-")
	output, result := c.run(ctx, req, args, env)
	if events := parseCodexStdout(output.Stdout); events.found {
		result.SessionID = events.session
		result.TokenUsage = events.usage
		if events.usage != nil {
			result.TokensUsed = events.usage.TotalTokens
		}
		if events.errorText != "" {
			msg := quota.DiagnosticTail(events.errorText)
			if msg == "" {
				msg = events.errorText
			}
			cause := fmt.Errorf("codex reported failure: %s", msg)
			if result.Error != nil {
				cause = fmt.Errorf("provider execution failed: %s: %w", msg, result.Error.Err)
			}
			result = fail(result, quota.Classify(msg, result.ReturnCode), cause)
		}
	} else {
		// Fallback for CLIs that emit no JSONL events on stdout.
		result.SessionID, result.TokensUsed = ParseCodexStderr(output.Stderr)
		result.TokenUsage = ParseCodexTokenUsage(output.Stderr)
		if result.TokenUsage == nil && result.TokensUsed > 0 {
			result.TokenUsage = &TokenUsage{TotalTokens: result.TokensUsed}
		}
		// The textual trailer keeps precedence; token_count totals only fill in
		// when it is absent so budget enforcement still sees known consumption.
		if result.TokensUsed == 0 && result.TokenUsage != nil && result.TokenUsage.TotalTokens > 0 {
			result.TokensUsed = result.TokenUsage.TotalTokens
		}
	}
	data, err := os.ReadFile(path)
	if err != nil && result.Error == nil {
		return fail(result, quota.AdapterError, fmt.Errorf("read codex response: %w", err))
	}
	result.Response = string(data)
	if len(data) == 0 && result.Error == nil {
		return fail(result, quota.AdapterError, fmt.Errorf("codex produced no response file content"))
	}
	return validateResult(req, result)
}

package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/quota"
)

// Claude implements Provider using the claude CLI.
type Claude struct {
	Command
	// Config overrides ActiveModelConfig() when non-nil.
	Config *ModelConfig
}

// ClaudeModel pins moving aliases and validates against the active configuration.
func ClaudeModel(model string) (string, error) {
	return claudeModelWithConfig(nil, model)
}

// ResolveClaudeModelWithConfig resolves and validates a Claude model against cfg
// (or ActiveModelConfig() when cfg is nil).
func ResolveClaudeModelWithConfig(cfg *ModelConfig, model string) (string, error) {
	resolved, pm, ok := cfg.ResolveProviderModel("claude", model, "claude-sonnet-5-5")
	if ok {
		return resolved, nil
	}
	return "", fmt.Errorf("unsupported claude model %q: %s", model, formatAllowlist(pm))
}

func claudeModelWithConfig(cfg *ModelConfig, model string) (string, error) {
	return ResolveClaudeModelWithConfig(cfg, model)
}

func envValue(env []string, keys ...string) string {
	vals := make(map[string]string, len(keys))
	for _, item := range env {
		k, v, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		for _, target := range keys {
			if k == target {
				vals[target] = strings.TrimSpace(v)
			}
		}
	}
	for _, target := range keys {
		if v := vals[target]; v != "" {
			return v
		}
	}
	return ""
}

func parseEnvBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	case "0", "false", "no":
		return false
	default:
		return false
	}
}

func claudeSubscriptionOnly(env []string) bool {
	return parseEnvBool(envValue(env, "OMNI_CLAUDE_SUBSCRIPTION_ONLY", "AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY"))
}

// ScrubClaudeEnv returns a copy without model overrides. It also strips alternate
// backend and endpoint settings when subscription-only mode is enabled in env.
func ScrubClaudeEnv(env []string) []string {
	subscriptionOnly := claudeSubscriptionOnly(env)
	clean := make([]string, 0, len(env))
	for _, item := range env {
		key, _, _ := strings.Cut(item, "=")
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "ANTHROPIC_DEFAULT_") || upper == "ANTHROPIC_MODEL" ||
			upper == "ANTHROPIC_SMALL_FAST_MODEL" || upper == "CLAUDE_CODE_SUBAGENT_MODEL" {
			continue
		}
		if subscriptionOnly && (strings.Contains(upper, "VERTEX") || strings.Contains(upper, "BEDROCK") || strings.Contains(upper, "FOUNDRY") ||
			strings.HasPrefix(upper, "AWS_") || strings.HasPrefix(upper, "GOOGLE_") || strings.HasPrefix(upper, "GCLOUD_") ||
			strings.HasPrefix(upper, "AZURE_") || strings.HasPrefix(upper, "CLOUD_ML_") ||
			upper == "ANTHROPIC_BASE_URL" || upper == "ANTHROPIC_AUTH_TOKEN") {
			continue
		}
		clean = append(clean, item)
	}
	return clean
}

var dateSuffix = regexp.MustCompile(`^(.+)-[0-9]{8}$`)

// approvedUsageModel reports whether a modelUsage key is an approved model,
// accepting one trailing -YYYYMMDD date suffix on an otherwise approved model.
func (c Claude) approvedUsageModel(used string) bool {
	if approved, err := claudeModelWithConfig(c.Config, used); err == nil && approved == used {
		return true
	}
	match := dateSuffix.FindStringSubmatch(used)
	if match == nil {
		return false
	}
	approved, err := claudeModelWithConfig(c.Config, match[1])
	return err == nil && approved == match[1]
}

// parseClaudeStdout extracts the last result envelope and latest rate-limit observations.
func parseClaudeStdout(stdout string) (envelope string, windows map[string]quota.Window) {
	envelope = stdout
	record := func(name string, data []byte) {
		if strings.TrimSpace(name) == "" {
			return
		}
		var w struct {
			Utilization *float64 `json:"utilization"`
			ResetsAt    int64    `json:"resetsAt"`
			Status      string   `json:"status"`
		}
		if json.Unmarshal(data, &w) != nil || w.Utilization == nil || w.ResetsAt <= 0 {
			return
		}
		utilization := *w.Utilization
		if utilization < 0 || math.IsNaN(utilization) || math.IsInf(utilization, 0) {
			return
		}
		if windows == nil {
			windows = make(map[string]quota.Window)
		}
		windows[name] = quota.Window{Utilization: utilization, ResetsAt: time.Unix(w.ResetsAt, 0).UTC(), Status: w.Status}
	}
	for line := range strings.SplitSeq(stdout, "\n") {
		if !strings.Contains(line, `"rate_limit_event"`) && !strings.Contains(line, `"result"`) {
			continue
		}
		data := []byte(line)
		var event struct {
			Type          string          `json:"type"`
			RateLimitType string          `json:"rateLimitType"`
			RateLimitInfo json.RawMessage `json:"rate_limit_info"`
		}
		if json.Unmarshal(data, &event) != nil {
			continue
		}
		switch event.Type {
		case "result":
			envelope = line
		case "rate_limit_event":
			if event.RateLimitType != "" {
				record(event.RateLimitType, data)
			}
			var info struct {
				RateLimitType  string                     `json:"rateLimitType"`
				UnifiedWindows map[string]json.RawMessage `json:"unifiedWindows"`
			}
			if json.Unmarshal(event.RateLimitInfo, &info) != nil {
				continue
			}
			if info.RateLimitType != "" {
				record(info.RateLimitType, event.RateLimitInfo)
			}
			// Valid unified windows take precedence over the single-window fallback.
			for name, window := range info.UnifiedWindows {
				record(name, window)
			}
		}
	}
	return envelope, windows
}

// Execute runs the claude CLI for req using c.Config (or ActiveModelConfig() when nil).
func (c Claude) Execute(ctx context.Context, req Request) Result {
	if err := validateStandardSpeed("claude", req.Speed); err != nil {
		return contract(err.Error())
	}
	model, err := claudeModelWithConfig(c.Config, req.Model)
	if err != nil {
		return contract(err.Error())
	}
	if req.NoFileTools && req.Sandbox != "" && req.Sandbox != "read-only" {
		return contract(fmt.Sprintf("claude NoFileTools requires a read-only sandbox, got %q", req.Sandbox))
	}
	env := ScrubClaudeEnv(MergeChildEnv(c.Env, req.Trace))
	if req.NoFileTools {
		env = ScrubResearchEnv(env, "claude")
	}
	args := []string{"-p", "--output-format", "stream-json", "--model", model, "--disable-slash-commands", "--setting-sources", "", "--no-session-persistence", "--strict-mcp-config", "--verbose"}
	if req.Effort != "" {
		args = append(args, "--effort", req.Effort)
	}
	if strings.TrimSpace(req.SystemPrompt) != "" {
		args = append(args, "--system-prompt", req.SystemPrompt)
	}
	webSearch := WebSearchEnabled(req.WebSearch)
	switch {
	case req.NoFileTools && webSearch:
		args = append(args, "--permission-prompts", "none", "--permission-mode", "plan", "--tools", "WebSearch,WebFetch", "--allowedTools", "WebSearch,WebFetch")
	case req.NoFileTools:
		args = append(args, "--permission-prompts", "none", "--permission-mode", "plan", "--tools", "")
	case req.Sandbox == "workspace-write":
		tools := "Read,Glob,Grep,Edit,MultiEdit,Write,Bash(go test *),Bash(go build *),Bash(go vet *),Bash(git status*),Bash(git diff*)"
		if webSearch {
			tools += ",WebSearch,WebFetch"
		}
		args = append(args, "--permission-prompts", "none", "--permission-mode", "acceptEdits", "--allowedTools", tools)
	case req.Sandbox == "danger-full-access":
		args = append(args, "--dangerously-skip-permissions")
	case req.Sandbox == "read-only" && webSearch:
		const tools = "Read,Glob,Grep,WebSearch,WebFetch"
		args = append(args, "--permission-prompts", "none", "--permission-mode", "plan", "--tools", tools, "--allowedTools", tools)
	case req.Sandbox == "read-only":
		args = append(args, "--permission-mode", "plan", "--tools", "Read,Glob,Grep")
	default:
		args = append(args, "--permission-prompts", "none", "--permission-mode", "plan", "--tools", "Read,Glob,Grep")
	}
	// Claude consumes piped stdin directly; '-' is Codex's explicit stdin sentinel.
	// Stream the schema with the prompt as well, so large schemas never enter argv.
	// The returned JSON is independently validated before reporting success.
	if req.Schema != nil {
		if len(req.Schema.Raw) <= agyArgumentLimit {
			args = append(args, "--json-schema", string(req.Schema.Raw))
		} else {
			req.Prompt += "\n\nReturn only JSON conforming to this JSON schema:\n" + string(req.Schema.Raw)
		}
	}
	output, result := c.run(ctx, req, args, env)
	output.Stdout, result.RateLimitWindows = parseClaudeStdout(output.Stdout)
	envelope, result := decodeEnvelope(output, result)
	if result.Error != nil && result.Error.Class == quota.AuthOrBinaryError && result.ReturnCode != 127 {
		result = fail(result, quota.AuthOrBinaryError, fmt.Errorf("%w; hint: run \"claude auth login\" or export CLAUDE_CODE_OAUTH_TOKEN / ANTHROPIC_API_KEY in non-interactive environments", result.Error))
	}
	if len(envelope.ModelUsage) == 0 && result.Error == nil {
		return fail(result, quota.AdapterError, fmt.Errorf("claude response missing model usage audit"))
	}
	useModelTokens := result.TokensUsed == 0
	var total TokenUsage
	var modelCost float64
	hasModelCost := false
	if len(envelope.ModelUsage) > 0 {
		result.ModelUsage = make(map[string]TokenUsage, len(envelope.ModelUsage))
	}
	for used, usage := range envelope.ModelUsage {
		if !c.approvedUsageModel(used) {
			return fail(result, quota.AdapterError, fmt.Errorf("claude model usage audit rejected model %q", used))
		}
		modelTokens := usage.InputTokens + usage.OutputTokens + usage.CacheReadInputTokens + usage.CacheCreationInputTokens
		if useModelTokens {
			result.TokensUsed += modelTokens
		}
		result.ModelUsage[used] = TokenUsage{
			InputTokens:         usage.InputTokens,
			CacheCreationTokens: usage.CacheCreationInputTokens,
			CacheReadTokens:     usage.CacheReadInputTokens,
			OutputTokens:        usage.OutputTokens,
			ThinkingTokens:      usage.ThinkingTokens,
			TotalTokens:         modelTokens,
			CostUSD:             usage.CostUSD,
		}
		total.InputTokens += usage.InputTokens
		total.CacheCreationTokens += usage.CacheCreationInputTokens
		total.CacheReadTokens += usage.CacheReadInputTokens
		total.OutputTokens += usage.OutputTokens
		total.ThinkingTokens += usage.ThinkingTokens
		if usage.CostUSD != nil {
			modelCost += *usage.CostUSD
			hasModelCost = true
		}
	}
	if len(envelope.ModelUsage) > 0 {
		// Model usage covers every model the run touched, so it supplies the
		// components; the aggregate total keeps its existing precedence.
		total.TotalTokens = result.TokensUsed
		// Per-model costs only stand in when no aggregate cost was supplied; the
		// sum is promoted to Result.CostUSD so attempts, runner totals and ledger
		// events all see the same figure.
		if result.CostUSD == nil && hasModelCost {
			result.CostUSD = &modelCost
		}
		if result.CostUSD != nil {
			cost := *result.CostUSD
			total.CostUSD = &cost
		}
		result.TokenUsage = &total
	}
	return validateResult(req, result)
}

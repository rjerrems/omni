package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/rjerrems/omni/internal/quota"
)

// AGY implements Provider using the agy CLI.
type AGY struct {
	Command
	// Config overrides ActiveModelConfig() when non-nil.
	Config *ModelConfig
}

// AGYModel resolves moving aliases and validates model against the active configuration.
func AGYModel(model string) (string, error) {
	return agyModelWithConfig(nil, model)
}

func agyModelWithConfig(cfg *ModelConfig, model string) (string, error) {
	resolved, pm, ok := cfg.ResolveProviderModel("agy", model, "gemini-helium-medium")
	if ok {
		return resolved, nil
	}
	return "", fmt.Errorf("unsupported agy model %q: %s", model, formatAllowlist(pm))
}

func formatAllowlist(cfg ProviderModelConfig) string {
	var items []string
	for _, prefix := range cfg.AllowedPrefixes {
		p := strings.ToLower(strings.TrimSpace(prefix))
		if p == "" {
			continue
		}
		if !strings.HasSuffix(p, "*") {
			p += "*"
		}
		items = append(items, p)
	}
	for _, allowed := range cfg.AllowedModels {
		m := strings.ToLower(strings.TrimSpace(allowed))
		if m != "" {
			items = append(items, m)
		}
	}
	switch len(items) {
	case 0:
		return "no models are allowed"
	case 1:
		return fmt.Sprintf("only %s models are allowed", items[0])
	case 2:
		return fmt.Sprintf("only %s and %s models are allowed", items[0], items[1])
	default:
		return fmt.Sprintf("only %s, and %s models are allowed", strings.Join(items[:len(items)-1], ", "), items[len(items)-1])
	}
}

func hasEffortSuffix(s string) bool {
	norm := strings.ToLower(strings.TrimSpace(s))
	return strings.HasSuffix(norm, "-low") || strings.HasSuffix(norm, "-medium") || strings.HasSuffix(norm, "-high") || strings.HasSuffix(norm, "-xhigh")
}

func replaceEffortSuffix(model, effort string) string {
	lower := strings.ToLower(model)
	for _, suffix := range []string{"-low", "-medium", "-xhigh", "-high"} {
		if strings.HasSuffix(lower, suffix) {
			return model[:len(model)-len(suffix)] + "-" + effort
		}
	}
	return model + "-" + effort
}

// ResolveAGYModel canonicalizes model, applying effort overrides unless rawModel
// explicitly pinned an effort suffix.
func ResolveAGYModel(model, rawModel, effort string, routed bool) (string, error) {
	return ResolveAGYModelWithConfig(nil, model, rawModel, effort, routed)
}

func effectiveConfig(cfg *ModelConfig) ModelConfig {
	if cfg != nil {
		return *cfg
	}
	return ActiveModelConfig()
}

// ResolveAGYModelWithConfig canonicalizes model using cfg (or ActiveModelConfig() if nil),
// applying effort overrides unless rawModel explicitly pinned an effort suffix.
func ResolveAGYModelWithConfig(cfg *ModelConfig, model, rawModel, effort string, routed bool) (string, error) {
	effective := effectiveConfig(cfg)
	resolved, err := agyModelWithConfig(&effective, model)
	if err != nil {
		return "", err
	}
	raw := model
	if routed {
		raw = rawModel
	}
	normEffort := strings.ToLower(strings.TrimSpace(effort))
	if normEffort == "max" && hasEffortSuffix(raw) {
		// A pinned suffix other than xhigh conflicts with max; never run silently at lower effort.
		if !strings.HasSuffix(strings.ToLower(strings.TrimSpace(resolved)), "-xhigh") || !agyAllowsXHigh(&effective, resolved) {
			return "", fmt.Errorf("agy model %q pins an effort that conflicts with effort %q", resolved, effort)
		}
		return resolved, nil
	}
	if normEffort == "max" && !hasEffortSuffix(raw) {
		// "max" is only expressible as xhigh, and only on helium, hydrogen, neon, or allowlisted models.
		candidate := resolved + "-xhigh"
		if hasEffortSuffix(resolved) {
			candidate = replaceEffortSuffix(resolved, "xhigh")
		}
		if v, vErr := agyModelWithConfig(&effective, candidate); vErr == nil && agyAllowsXHigh(&effective, v) {
			return v, nil
		}
		return "", fmt.Errorf("agy model %q does not support effort %q", resolved, effort)
	}
	if !hasEffortSuffix(raw) && (normEffort == "low" || normEffort == "medium" || normEffort == "high" || normEffort == "xhigh") {
		targetEffort := normEffort
		if normEffort == "xhigh" {
			var candCheck string
			if hasEffortSuffix(resolved) {
				candCheck = replaceEffortSuffix(resolved, "xhigh")
			} else {
				candCheck = resolved + "-xhigh"
			}
			if !agyAllowsXHigh(&effective, candCheck) {
				targetEffort = "high"
			}
		}

		var candidate string
		if hasEffortSuffix(resolved) {
			candidate = replaceEffortSuffix(resolved, targetEffort)
		} else {
			candidate = resolved + "-" + targetEffort
		}
		if validated, vErr := agyModelWithConfig(&effective, candidate); vErr == nil {
			resolved = validated
		}
	}
	return resolved, nil
}

// agyArgumentLimit keeps prompts well below Linux's 128 KiB limit for a single
// argument. Larger prompts are streamed on stdin as one stream-json message.
const agyArgumentLimit = 64 << 10

const (
	agyNoFileToolsLiveSettings  = `{"allowNonWorkspaceAccess":false,"permissions":{"deny":["read_file(*)","write_file(*)","command(*)","unsandboxed(*)","mcp(*)","execute_url(*)","download_url(*)"]}}`
	agyNoFileToolsQuietSettings = `{"allowNonWorkspaceAccess":false,"permissions":{"deny":["read_file(*)","write_file(*)","command(*)","unsandboxed(*)","mcp(*)","execute_url(*)","download_url(*)","read_url(*)"]}}`
)

// Execute runs the agy CLI for req using a.Config (or ActiveModelConfig() when nil).
func (a AGY) Execute(ctx context.Context, req Request) (result Result) {
	if err := validateStandardSpeed("agy", req.Speed); err != nil {
		return contract(err.Error())
	}
	model, err := ResolveAGYModelWithConfig(a.Config, req.Model, req.RawModel, req.Effort, req.Routed)
	if err != nil {
		return contract(err.Error())
	}
	if req.WebSearch == "disabled" {
		return contract("agy does not support disabling web search")
	}
	if req.NoFileTools && req.Sandbox != "" && req.Sandbox != "read-only" {
		return contract(fmt.Sprintf("agy NoFileTools requires a read-only sandbox, got %q", req.Sandbox))
	}
	env := MergeChildEnv(a.Env, req.Trace)
	if req.NoFileTools {
		env = ScrubResearchEnv(env, "agy")
	}
	streaming := len(req.Prompt) > agyArgumentLimit
	format := "json"
	if streaming {
		format = "stream-json"
	}
	args := []string{"--output-format", format, "--model", model}
	if streaming {
		args = append(args, "--input-format", "stream-json")
	}
	if req.Effort != "" && !hasEffortSuffix(model) {
		if strings.EqualFold(strings.TrimSpace(req.Effort), "max") {
			return contract(fmt.Sprintf("agy model %q does not support effort %q", model, req.Effort))
		}
		args = append(args, "--effort", req.Effort)
	}
	prompt := req.Prompt
	switch {
	case req.NoFileTools || req.Sandbox == "read-only":
		// agy ignores --mode plan while slash commands are disabled, so these
		// runs keep expansion enabled and instead ensure the prompt cannot begin
		// with a slash command.
		args = append(args, "--mode", "plan", "--sandbox")
		if req.NoFileTools {
			settingsJSON := agyNoFileToolsQuietSettings
			if WebSearchEnabled(req.WebSearch) {
				settingsJSON = agyNoFileToolsLiveSettings
			}
			args = append(args, "--settings", settingsJSON)
		}
		if strings.HasPrefix(strings.TrimSpace(prompt), "/") {
			prompt = "Task:\n" + prompt
		}
	case req.Sandbox == "workspace-write":
		args = append(args, "--disable-slash-commands", "--sandbox", "--mode", "auto")
	case req.Sandbox == "danger-full-access":
		args = append(args, "--disable-slash-commands", "--dangerously-skip-permissions")
	default:
		args = append(args, "--disable-slash-commands")
	}
	if req.Schema != nil {
		path, schemaErr := req.Schema.WriteTemp(ctx)
		if schemaErr != nil {
			return fail(Result{}, quota.ContractError, schemaErr)
		}
		defer removeTemp(path, &result)
		args = append(args, "--json-schema", path)
	}
	// agy reads "-p -" as a literal prompt rather than as a stdin sentinel.
	stdin := Request{Dir: req.Dir}
	var echoes []string
	if streaming {
		message, marshalErr := agyStreamMessage(prompt)
		if marshalErr != nil {
			return fail(Result{}, quota.TransientExecError, marshalErr)
		}
		stdin.Prompt = message
		args = append(args, "-p", "")
		echoes = append(echoes, message)
		if quoted, qErr := json.Marshal(prompt); qErr == nil {
			echoes = append(echoes, `"text":`+string(quoted))
		}
	} else {
		args = append(args, "-p", prompt)
		// Argv echoes put the prompt after "-p" on one line, which line-based
		// stripping misses for short prompts.
		echoes = append(echoes, "-p "+prompt)
	}
	output, result := a.runEcho(ctx, stdin, req.Prompt, echoes, args, env)
	if streaming {
		output.Stdout = agyStreamResult(output.Stdout)
	}
	_, result = decodeEnvelope(output, result)
	return validateResult(req, result)
}

// agyStreamMessage encodes prompt as a single stream-json user turn.
func agyStreamMessage(prompt string) (string, error) {
	type block struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	type message struct {
		Content []block `json:"content"`
	}
	data, err := json.Marshal(struct {
		Event   string  `json:"event"`
		Message message `json:"message"`
	}{Event: "user", Message: message{Content: []block{{Type: "text", Text: prompt}}}})
	if err != nil {
		return "", fmt.Errorf("encode agy stream input: %w", err)
	}
	return string(data) + "\n", nil
}

// agyStreamResult returns the final result envelope from stream-json output,
// or an empty string when the stream has no result event.
func agyStreamResult(stdout string) string {
	lines := strings.Split(stdout, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		var event struct {
			Event  string          `json:"event"`
			Result json.RawMessage `json:"result"`
		}
		if json.Unmarshal([]byte(lines[i]), &event) == nil && event.Event == "result" && len(event.Result) > 0 {
			return string(event.Result)
		}
	}
	return ""
}

// agyAllowsXHigh reports whether model is helium, hydrogen, neon, or explicitly allowlisted.
func agyAllowsXHigh(cfg *ModelConfig, model string) bool {
	lower := strings.ToLower(model)
	if strings.Contains(lower, "helium") || strings.Contains(lower, "hydrogen") || strings.Contains(lower, "neon") {
		return true
	}
	pm, _ := LookupProviderModel(cfg.ProviderModels, "agy")
	for _, allowed := range pm.AllowedModels {
		if strings.EqualFold(allowed, model) {
			return true
		}
	}
	return false
}

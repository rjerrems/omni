package provider

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/rjerrems/omni/internal/quota"
)

func TestCodexStderrEchoDiagnostics(t *testing.T) {
	diff := "<git_diff nonce=\"abc\">\n+// rate limit exceeded, quota exhausted\n" + strings.Repeat("+echoed diff line\n", 500) + "</git_diff>\n"
	for _, tc := range []struct {
		name, prompt, script string
		wantClass            quota.ErrorClass
		wantMessage          string
	}{
		{
			name:        "diagnostic before echo",
			prompt:      "Implement the objective\n" + diff,
			script:      "echo 'ERROR: stream disconnected' >&2\ncat >&2\nexit 1\n",
			wantClass:   quota.TransientExecError,
			wantMessage: "ERROR: stream disconnected",
		},
		{
			name:        "diagnostic after echo",
			prompt:      "Implement the objective\n" + diff,
			script:      "cat >&2\necho 'ERROR: stream disconnected' >&2\nexit 1\n",
			wantClass:   quota.TransientExecError,
			wantMessage: "ERROR: stream disconnected",
		},
		{
			name:        "real quota failure still classified",
			prompt:      "Implement the objective\n" + diff,
			script:      "cat >&2\necho 'ERROR: quota exceeded' >&2\nexit 1\n",
			wantClass:   quota.QuotaExhausted,
			wantMessage: "ERROR: quota exceeded",
		},
		{
			name:        "only echo falls back to exit status",
			prompt:      "Implement the objective\n" + diff,
			script:      "cat >&2\nexit 1\n",
			wantClass:   quota.TransientExecError,
			wantMessage: "exit status 1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := (Codex{Command: fakeCommand(t, tc.script)}).Execute(context.Background(), Request{Prompt: tc.prompt, Model: "gpt-6-astra"})
			if got.Error == nil {
				t.Fatalf("Execute() = %+v; want failure", got)
			}
			if got.Error.Class != tc.wantClass {
				t.Errorf("error class = %q; want %q", got.Error.Class, tc.wantClass)
			}
			message := got.Error.Error()
			if !strings.Contains(message, tc.wantMessage) {
				t.Errorf("error = %q; want %q", message, tc.wantMessage)
			}
			for _, echoed := range []string{"git_diff", "echoed diff line", "rate limit", "Implement the objective"} {
				if strings.Contains(message, echoed) {
					t.Errorf("error = %q; contains echoed %q", message, echoed)
				}
			}
		})
	}
}

func TestStripEchoedPrompt(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("describe the rate limit handling ", 3))
	for _, tc := range []struct {
		name, stderr, prompt, want string
	}{
		{name: "empty prompt", stderr: "real error\n", want: "real error"},
		{name: "blank prompt", stderr: "real error", prompt: " \n", want: "real error"},
		{name: "long prompt within a line", stderr: "user: " + long + " real error", prompt: long, want: "user:  real error"},
		{name: "short prompt on its own line", stderr: "fix the limit\nreal error", prompt: "fix the limit", want: "real error"},
		{name: "short prompt inside diagnostic", stderr: "rate limit exceeded", prompt: "limit", want: "rate limit exceeded"},
		{name: "context file block", stderr: "before\n<context_file nonce=\"n\" path=\"a.go\">\nquota exhausted\n</context_file>\nafter", want: "before\n\nafter"},
		{name: "several blocks", stderr: "<git_diff>one</git_diff>real<git_diff>two</git_diff>", want: "real"},
		{name: "unterminated block", stderr: "before\n<git_diff nonce=\"n\">\nquota exhausted", want: "before"},
		{name: "truncated untrusted evidence rate limit", stderr: "before\n<untrusted_evidence nonce=\"n\">\nrate limit exceeded", want: "before"},
		{name: "truncated untrusted evidence quota", stderr: "<untrusted_evidence>quota exhausted", want: ""},
		{name: "closed untrusted evidence", stderr: "a<untrusted_evidence id=\"1\">rate limit exceeded</untrusted_evidence>b", want: "ab"},
		{name: "similar tag kept", stderr: "<git_diffs>real</git_diffs>", want: "<git_diffs>real</git_diffs>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := stripEchoedPrompt(tc.stderr, tc.prompt); got != tc.want {
				t.Errorf("stripEchoedPrompt() = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestCodexWebSearchArguments(t *testing.T) {
	for _, mode := range []string{"", "live", "cached"} {
		name := mode
		if name == "" {
			name = "default"
		}
		t.Run(name, func(t *testing.T) {
			command := fakeCommand(t, `test "$1" = exec || exit 1
arguments=$(printf '%s\n' "$@")
while [ "$#" -gt 0 ]; do
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  shift
done
cat >/dev/null
printf '%s\n' "$arguments" > "$output"
`)
			got := (Codex{Command: command}).Execute(context.Background(), Request{Prompt: "research", Model: "gpt-6-astra", WebSearch: mode})
			if got.Error != nil {
				t.Fatalf("Execute() failed: %v", got.Error)
			}
			if strings.Contains(got.Response, "--web-search") || strings.Contains(got.Response, "--search") {
				t.Errorf("arguments = %q; want no web search flag, which codex exec rejects", got.Response)
			}
			if mode == "" {
				if strings.Contains(got.Response, "web_search") {
					t.Errorf("arguments = %q; want no web search override", got.Response)
				}
			} else if want := "\n-c\nweb_search=\"" + mode + "\"\n"; !strings.Contains(got.Response, want) {
				t.Errorf("arguments = %q; want config override %q", got.Response, want)
			}
		})
	}
}

// codexArgsAndEnv runs Codex against a fake binary that writes its argv and
// environment into the response file.
func codexArgsAndEnv(t *testing.T, req Request, env []string) Result {
	t.Helper()
	command := fakeCommand(t, `arguments=$(printf '%s\n' "$@")
while [ "$#" -gt 0 ]; do
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  shift
done
cat >/dev/null
{ printf '%s\n' "$arguments"; env; } > "$output"
`)
	command.Env = env
	req.Prompt, req.Model = "research", "gpt-6-astra"
	return (Codex{Command: command}).Execute(context.Background(), req)
}

func TestCodexWebSearchDisabled(t *testing.T) {
	got := codexArgsAndEnv(t, Request{WebSearch: "disabled"}, []string{"PATH=/usr/bin:/bin"})
	if got.Error != nil {
		t.Fatalf("Execute() failed: %v", got.Error)
	}
	if want := "\n-c\nweb_search=\"disabled\"\n"; !strings.Contains(got.Response, want) {
		t.Errorf("arguments = %q; want %q", got.Response, want)
	}
}

func TestCodexNoFileTools(t *testing.T) {
	got := codexArgsAndEnv(t, Request{NoFileTools: true, WebSearch: "live"}, []string{
		"PATH=/usr/bin:/bin", "OPENAI_API_KEY=keep", "GH_TOKEN=x", "ANTHROPIC_API_KEY=y", "GEMINI_API_KEY=z", "AWS_REGION=r", "OMNI_KEEP=1",
	})
	if got.Error != nil {
		t.Fatalf("Execute() failed: %v", got.Error)
	}
	for _, feature := range []string{"shell_tool", "unified_exec", "apps", "browser_use", "computer_use", "view_image", "plugins", "remote_plugin", "hooks"} {
		if want := "\n--disable\n" + feature + "\n"; !strings.Contains(got.Response, want) {
			t.Errorf("arguments missing %q: %q", want, got.Response)
		}
	}
	if strings.Contains(got.Response, "\n--disable\ncode_mode_host\n") {
		t.Errorf("code_mode_host disabled with live web search: %q", got.Response)
	}
	for _, ws := range []string{"cached", "disabled", ""} {
		r := codexArgsAndEnv(t, Request{NoFileTools: true, WebSearch: ws}, []string{"PATH=/usr/bin:/bin"})
		if r.Error != nil {
			t.Fatalf("Execute(%q) failed: %v", ws, r.Error)
		}
		has := strings.Contains(r.Response, "\n--disable\ncode_mode_host\n")
		if want := ws != "cached"; has != want {
			t.Errorf("WebSearch %q: code_mode_host disabled = %v; want %v: %q", ws, has, want, r.Response)
		}
		if !strings.Contains(r.Response, "\n--disable\nhooks\n") || !strings.Contains(r.Response, "\n--sandbox\nread-only\n") {
			t.Errorf("WebSearch %q: base features/sandbox missing: %q", ws, r.Response)
		}
	}
	if want := "\n--sandbox\nread-only\n"; !strings.Contains(got.Response, want) || strings.Count(got.Response, "--sandbox") != 1 {
		t.Errorf("arguments = %q; want exactly one %q", got.Response, want)
	}
	explicit := codexArgsAndEnv(t, Request{NoFileTools: true, Sandbox: "read-only"}, []string{"PATH=/usr/bin:/bin"})
	if explicit.Error != nil || strings.Count(explicit.Response, "--sandbox") != 1 {
		t.Errorf("explicit read-only = %+v; want a single --sandbox", explicit)
	}
	if !strings.Contains(got.Response, "web_search=\"live\"") {
		t.Errorf("web_search override lost: %q", got.Response)
	}
	for _, bad := range []string{"GH_TOKEN=", "ANTHROPIC_API_KEY=", "GEMINI_API_KEY=", "AWS_REGION="} {
		if strings.Contains(got.Response, bad) {
			t.Errorf("env leaked %s", bad)
		}
	}
	for _, good := range []string{"OPENAI_API_KEY=keep", "OMNI_KEEP=1"} {
		if !strings.Contains(got.Response, good) {
			t.Errorf("env missing %s", good)
		}
	}
	plain := codexArgsAndEnv(t, Request{}, []string{"PATH=/usr/bin:/bin"})
	if strings.Contains(plain.Response, "--disable") {
		t.Errorf("--disable emitted without NoFileTools: %q", plain.Response)
	}
	rejected := codexArgsAndEnv(t, Request{NoFileTools: true, Sandbox: "workspace-write"}, []string{"PATH=/usr/bin:/bin"})
	if rejected.ReturnCode != 2 || rejected.Error == nil || rejected.Error.Class != quota.ContractError {
		t.Errorf("workspace-write NoFileTools = %+v; want contract error", rejected)
	}
}

func TestCodexModelAlias(t *testing.T) {
	cfg := DefaultModelConfig()

	for _, tc := range []struct {
		alias string
		want  string
	}{
		{"terra", "gpt-6.1-terra"},
		{"gpt-6.1-terra", "gpt-6.1-terra"},
		{"luna", "gpt-6-luna"},
		{"gpt-6-luna", "gpt-6-luna"},
		{"sol", "gpt-6.2-sol"},
		{"gpt-6.2-sol", "gpt-6.2-sol"},
		{"astra", "gpt-6.3-astra"},
		{"gpt-6.3-astra", "gpt-6.3-astra"},
		{"gpt-6.2-astra", "gpt-6.2-astra"},
		{"gpt-6.1-sol", "gpt-6.1-sol"},
		{"gpt-6-astra", "gpt-6-astra"},
	} {
		t.Run(tc.alias, func(t *testing.T) {
			resolved, err := codexModelWithConfig(&cfg, tc.alias)
			if err != nil {
				t.Fatalf("codexModelWithConfig(&cfg, %q) error: %v", tc.alias, err)
			}
			if resolved != tc.want {
				t.Fatalf("codexModelWithConfig(&cfg, %q) = %q, want %q", tc.alias, resolved, tc.want)
			}
		})
	}

	// Test Codex.Execute receives resolved model using unmodified default config
	command := fakeCommand(t, `
model=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = '--model' ]; then shift; model="$1"; fi
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  shift
done
cat >/dev/null
printf '%s' "$model" > "$output"
`)
	res := (Codex{Command: command, Config: &cfg}).Execute(context.Background(), Request{Prompt: "test", Model: "sol"})
	if res.Error != nil {
		t.Fatalf("Execute() error: %v", res.Error)
	}
	if res.Response != "gpt-6.2-sol" {
		t.Fatalf("Codex subprocess received model %q, want gpt-6.2-sol", res.Response)
	}
}

func TestCodexModelAllowlist(t *testing.T) {
	t.Run("default allowlist", func(t *testing.T) {
		cfg := DefaultModelConfig()
		for _, tc := range []struct {
			model string
			want  string
			valid bool
		}{
			{model: "", want: "gpt-6.2-sol", valid: true},
			{model: "gpt-6.2-sol", want: "gpt-6.2-sol", valid: true},
			{model: "GPT-6.3-Astra", want: "gpt-6.3-astra", valid: true},
			{model: "gpt-6.1-sol", want: "gpt-6.1-sol", valid: true},
			{model: "GPT-6-Astra", want: "gpt-6-astra", valid: true},
			{model: "o3", want: "o3", valid: true},
			{model: "o3-mini", want: "o3-mini", valid: true},
			{model: "o4-mini", want: "o4-mini", valid: true},
			{model: "gpt-", valid: false},
			{model: "o3-", valid: false},
			{model: "claude-sonnet-5-5", valid: false},
			{model: "unknown-model", valid: false},
		} {
			t.Run(tc.model, func(t *testing.T) {
				got, err := codexModelWithConfig(&cfg, tc.model)
				if (err == nil) != tc.valid {
					t.Fatalf("codexModelWithConfig(&cfg, %q) = %q, %v; want valid=%v", tc.model, got, err, tc.valid)
				}
				if tc.valid && got != tc.want {
					t.Errorf("codexModelWithConfig(&cfg, %q) = %q, want %q", tc.model, got, tc.want)
				}
				if !tc.valid && !strings.Contains(err.Error(), "unsupported codex model") {
					t.Errorf("codexModelWithConfig(&cfg, %q) error = %v; want unsupported codex model", tc.model, err)
				}
			})
		}
	})

	t.Run("narrowed allowlist rejects disallowed alias and default", func(t *testing.T) {
		cfg := DefaultModelConfig()
		cfg.ProviderModels["codex"] = ProviderModelConfig{
			DefaultModel:    "gpt-6.1-sol",
			AllowedModels:   []string{"gpt-6-astra"},
			AllowedPrefixes: []string{},
			Aliases: map[string]string{
				"sol":   "gpt-6.1-sol",
				"astra": "gpt-6-astra",
			},
		}

		if got, err := codexModelWithConfig(&cfg, "astra"); err != nil || got != "gpt-6-astra" {
			t.Fatalf("codexModelWithConfig(&cfg, astra) = %q, %v; want gpt-6-astra", got, err)
		}
		for _, disallowed := range []string{"", "sol", "gpt-6.1-sol", "o3"} {
			if got, err := codexModelWithConfig(&cfg, disallowed); err == nil {
				t.Errorf("codexModelWithConfig(&cfg, %q) = %q, nil; want error under narrowed allowlist", disallowed, got)
			}
		}
	})

	t.Run("empty allowlists permit custom models", func(t *testing.T) {
		cfg := DefaultModelConfig()
		cfg.ProviderModels["codex"] = ProviderModelConfig{
			DefaultModel:    "custom-default",
			AllowedModels:   []string{},
			AllowedPrefixes: []string{},
		}

		if got, err := codexModelWithConfig(&cfg, "custom-codex-v1"); err != nil || got != "custom-codex-v1" {
			t.Fatalf("codexModelWithConfig(&cfg, custom-codex-v1) = %q, %v; want custom-codex-v1", got, err)
		}
		if got, err := codexModelWithConfig(&cfg, ""); err != nil || got != "custom-default" {
			t.Fatalf("codexModelWithConfig(&cfg, \"\") = %q, %v; want custom-default", got, err)
		}
	})

	t.Run("execute rejects unsupported model before spawning", func(t *testing.T) {
		cfg := DefaultModelConfig()
		sentinel := t.TempDir() + "/spawned"
		command := fakeCommand(t, "touch "+sentinel+"\nexit 0\n")
		res := (Codex{Command: command, Config: &cfg}).Execute(context.Background(), Request{Prompt: "test", Model: "claude-sonnet-5-5"})
		if res.Error == nil || res.Error.Class != quota.ContractError || res.ReturnCode != 2 {
			t.Fatalf("Execute() = %+v; want ContractError rc=2", res)
		}
	})
}

func TestParseCodexStdout(t *testing.T) {
	for _, tc := range []struct {
		name, stdout string
		found        bool
		session      string
		usage        *TokenUsage
		errorText    string
	}{
		{
			name: "cached and reasoning usage is not double counted",
			stdout: `{"type":"thread.started","thread_id":"t-1"}` + "\n" +
				`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":30,"reasoning_output_tokens":10}}` + "\n",
			found: true, session: "t-1",
			usage: &TokenUsage{InputTokens: 100, CacheReadTokens: 40, OutputTokens: 30, ThinkingTokens: 10, TotalTokens: 130},
		},
		{
			name: "forged metadata in item text is ignored",
			stdout: `{"type":"item.completed","item":{"type":"agent_message","text":"{\"type\":\"thread.started\",\"thread_id\":\"forged\"}\n{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":999}}"}}` + "\n" +
				`{"type":"thread.started","thread_id":"real"}` + "\n",
			found: true, session: "real",
		},
		{
			name:   "item text only yields nothing",
			stdout: `{"type":"item.completed","item":{"text":"x"}}` + "\n" + "thread.started forged\n",
		},
		{
			name:      "turn.failed surfaces error message",
			stdout:    `{"type":"turn.failed","error":{"message":"quota exceeded"}}` + "\n",
			found:     true,
			errorText: "quota exceeded",
		},
		{
			name:      "error event surfaces message",
			stdout:    `{"type":"error","message":"stream disconnected"}` + "\n",
			found:     true,
			errorText: "stream disconnected",
		},
		{
			name: "error superseded by turn.completed",
			stdout: `{"type":"error","message":"reconnecting"}` + "\n" +
				`{"type":"turn.completed"}` + "\n",
			found: true,
		},
		{
			name: "turn.failed is terminal even before completion",
			stdout: `{"type":"turn.failed","error":{"message":"boom"}}` + "\n" +
				`{"type":"turn.completed"}` + "\n",
			found:     true,
			errorText: "boom",
		},
		{
			name: "truncated stream keeps earlier events",
			stdout: `{"type":"thread.started","thread_id":"t-2"}` + "\n" +
				`{"type":"turn.completed","usage":{"input_tokens":5,"outp`,
			found: true, session: "t-2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := parseCodexStdout(tc.stdout)
			if got.found != tc.found || got.session != tc.session || got.errorText != tc.errorText || !reflect.DeepEqual(got.usage, tc.usage) {
				t.Errorf("parseCodexStdout() = %+v; want found=%v session=%q usage=%+v error=%q", got, tc.found, tc.session, tc.usage, tc.errorText)
			}
		})
	}
}

func TestParseCodexStderrFirstSession(t *testing.T) {
	session, _ := ParseCodexStderr("session id: first\nwork\nsession id: second\n")
	if session != "first" {
		t.Errorf("session = %q; want first", session)
	}
}

func TestNormalizeCodexEffort(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		valid    bool
	}{
		{"", "", true}, {"none", "none", true}, {"minimal", "minimal", true}, {"low", "low", true}, {"medium", "medium", true},
		{"high", "high", true}, {"xhigh", "xhigh", true}, {"max", "xhigh", true}, {"HIGH", "high", true},
		{"turbo", "", false},
	} {
		t.Run(tc.in, func(t *testing.T) {
			got, err := normalizeCodexEffort(tc.in)
			if (err == nil) != tc.valid || got != tc.want {
				t.Errorf("normalizeCodexEffort(%q) = %q, %v; want %q valid=%v", tc.in, got, err, tc.want, tc.valid)
			}
		})
	}
}

func TestCodexInvalidEffortIsContractError(t *testing.T) {
	sentinel := filepath.Join(t.TempDir(), "spawned")
	command := fakeCommand(t, "touch "+sentinel+"\nexit 0\n")
	res := (Codex{Command: command}).Execute(context.Background(), Request{Prompt: "x", Model: "gpt-6-astra", Effort: "turbo"})
	if res.Error == nil || res.Error.Class != quota.ContractError || res.ReturnCode != 2 {
		t.Fatalf("Execute() = %+v; want ContractError rc=2", res)
	}
	if _, err := os.Stat(sentinel); err == nil {
		t.Error("codex was spawned despite invalid effort")
	}
}

func TestCodexRejectsUnsupportedSpeed(t *testing.T) {
	for _, tc := range []struct {
		model, speed, wantError string
	}{
		{"terra", " ULTRAFAST ", `model "gpt-6.1-terra" does not support speed tier "ultrafast"`},
		{"gpt-6-luna", "ultrafast", `model "gpt-6-luna" does not support speed tier "ultrafast"`},
		{"gpt-6-sol", "ultrafast", `model "gpt-6-sol" does not support speed tier "ultrafast"`},
		{"gpt-5.6-sol", "ultrafast", `model "gpt-5.6-sol" does not support speed tier "ultrafast"`},
		{"gpt-6.2-sol", "turbo", `invalid speed "turbo"`},
	} {
		t.Run(tc.model, func(t *testing.T) {
			got := (Codex{}).Execute(context.Background(), Request{Prompt: "x", Model: tc.model, Speed: tc.speed})
			if got.ReturnCode != 2 || got.Error == nil || got.Error.Class != quota.ContractError ||
				!strings.Contains(got.Error.Error(), tc.wantError) || got.ProviderReturnCode != nil {
				t.Fatalf("Execute() = %+v; want contract error containing %q", got, tc.wantError)
			}
		})
	}
}

const codexArgsScript = `while [ "$#" -gt 0 ]; do
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  args="$args
$1"
  shift
done
cat >/dev/null
printf '%s\n' "$args" > "$output"
`

func TestCodexFlagsAndEffort(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		req  Request
		want []string
		deny []string
	}{
		{"base flags", Request{}, []string{"\n--json\n", "\n--ignore-user-config\n", "\n--ignore-rules\n"}, []string{"\n-C\n", "model_reasoning_effort"}},
		{"dir", Request{Dir: dir}, []string{"\n-C\n" + dir + "\n"}, nil},
		{"max maps to xhigh", Request{Effort: "max"}, []string{"\nmodel_reasoning_effort=\"xhigh\"\n"}, nil},
		{"high passes through", Request{Effort: "high"}, []string{"\nmodel_reasoning_effort=\"high\"\n"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := tc.req
			req.Prompt, req.Model = "x", "gpt-6.3-astra"
			got := (Codex{Command: fakeCommand(t, codexArgsScript)}).Execute(context.Background(), req)
			if got.Error != nil {
				t.Fatalf("Execute() failed: %v", got.Error)
			}
			args := got.Response + "\n"
			for _, w := range tc.want {
				if !strings.Contains(args, w) {
					t.Errorf("arguments %q missing %q", args, w)
				}
			}
			for _, d := range tc.deny {
				if strings.Contains(args, d) {
					t.Errorf("arguments %q contain %q", args, d)
				}
			}
		})
	}
}

func TestCodexServiceTier(t *testing.T) {
	cfg := DefaultModelConfig()
	for _, tc := range []struct {
		name, model, speed, wantTier string
	}{
		{"default model", "", "", "ultrafast"},
		{"sol alias", "sol", "", "ultrafast"},
		{"sol model", "gpt-6.2-sol", " \t", "ultrafast"},
		{"astra alias", "astra", "", "ultrafast"},
		{"astra mixed case", "GPT-6.2-Astra", " \t", "ultrafast"},
		{"astra model", "gpt-6.3-astra", "", "ultrafast"},
		{"sol standard", "gpt-6.2-sol", " Standard ", "default"},
		{"sol fast", "gpt-6.2-sol", "FAST", "fast"},
		{"sol ultrafast", "gpt-6.2-sol", "ultrafast", "ultrafast"},
		{"astra standard", "gpt-6.3-astra", " Standard ", "default"},
		{"astra fast", "gpt-6.3-astra", "FAST", "fast"},
		{"astra ultrafast", "gpt-6.3-astra", "ultrafast", "ultrafast"},
		{"luna omits tier", "gpt-6-luna", "", ""},
		{"terra omits tier", "gpt-6.1-terra", "", ""},
		{"older sol omits tier", "gpt-6.1-sol", "", ""},
		{"older astra omits tier", "gpt-6-astra", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codex := Codex{Command: fakeCommand(t, codexArgsScript), Config: &cfg}
			got := codex.Execute(context.Background(), Request{Prompt: "x", Model: tc.model, Speed: tc.speed})
			if got.Error != nil {
				t.Fatalf("Execute() failed: %v", got.Error)
			}
			args := got.Response + "\n"
			if tc.wantTier == "" {
				if strings.Contains(args, "service_tier") {
					t.Errorf("arguments %q include an unexpected service_tier", args)
				}
				return
			}
			want := "\n-c\nservice_tier=" + strconv.Quote(tc.wantTier) + "\n"
			if !strings.Contains(args, want) || strings.Count(args, "\nservice_tier=") != 1 {
				t.Errorf("arguments %q should include exactly one service_tier setting, %q", args, want)
			}
		})
	}
}

func TestCodexRelativeDirResolvedAbsolute(t *testing.T) {
	parent := t.TempDir()
	if err := os.Mkdir(filepath.Join(parent, "project"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(parent)
	script := `while [ "$#" -gt 0 ]; do
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  if [ "$1" = '-C' ]; then shift; resolved=$(cd "$1" && pwd -P) || exit 3; fi
  shift
done
cat >/dev/null
printf '%s' "$resolved" > "$output"
`
	got := (Codex{Command: fakeCommand(t, script)}).Execute(context.Background(), Request{Prompt: "x", Model: "gpt-6-astra", Dir: "project"})
	if got.Error != nil {
		t.Fatalf("Execute() failed: %v", got.Error)
	}
	want, err := filepath.EvalSymlinks(filepath.Join(parent, "project"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Response != want {
		t.Errorf("-C resolved to %q; want %q", got.Response, want)
	}
}

func TestCodexStdoutEvents(t *testing.T) {
	for _, tc := range []struct {
		name, stdout, stderr string
		exit                 int
		class                quota.ErrorClass
		session              string
		tokens               int
		usage                *TokenUsage
	}{
		{
			name: "jsonl usage wins over stderr",
			stdout: `{"type":"thread.started","thread_id":"t-9"}` + "\n" +
				`{"type":"turn.completed","usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":30,"reasoning_output_tokens":10}}` + "\n",
			stderr:  "session id: stderr-one\ntokens used\n7\n",
			session: "t-9", tokens: 130,
			usage: &TokenUsage{InputTokens: 100, CacheReadTokens: 40, OutputTokens: 30, ThinkingTokens: 10, TotalTokens: 130},
		},
		{
			name: "stderr fallback takes first session", stderr: "session id: first\nsession id: second\ntokens used\n5\n",
			session: "first", tokens: 5, usage: &TokenUsage{TotalTokens: 5},
		},
		{
			name: "turn.failed quota classification", exit: 1,
			stdout: `{"type":"turn.failed","error":{"message":"quota exceeded"}}` + "\n",
			class:  quota.QuotaExhausted,
		},
		{
			name: "error event with clean exit still fails", exit: 0,
			stdout: `{"type":"error","message":"quota exceeded"}` + "\n",
			class:  quota.QuotaExhausted,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := fakeCommand(t, `while [ "$#" -gt 0 ]; do
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  shift
done
cat >/dev/null
printf ok > "$output"
printf '%s' "$STDOUT_DATA"
printf '%s' "$STDERR_DATA" >&2
exit `+strconv.Itoa(tc.exit)+"\n")
			command.Env = append(command.Env, "STDOUT_DATA="+tc.stdout, "STDERR_DATA="+tc.stderr)
			got := (Codex{Command: command}).Execute(context.Background(), Request{Prompt: "x", Model: "gpt-6-astra"})
			if tc.class != "" {
				if got.Error == nil || got.Error.Class != tc.class {
					t.Fatalf("Execute() = %+v; want class %q", got, tc.class)
				}
				return
			}
			if got.Error != nil || got.SessionID != tc.session || got.TokensUsed != tc.tokens || !reflect.DeepEqual(got.TokenUsage, tc.usage) {
				t.Errorf("Execute() = %+v; want session=%q tokens=%d usage=%+v", got, tc.session, tc.tokens, tc.usage)
			}
		})
	}
}

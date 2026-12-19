package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/quota"
)

func TestWriteSandboxMappings(t *testing.T) {
	for _, tc := range []struct{ name, family, sandbox, flags string }{
		{"claude workspace", "claude", "workspace-write", "--permission-prompts none --permission-mode acceptEdits --allowedTools Read,Glob,Grep,Edit,MultiEdit,Write,Bash(go test *),Bash(go build *),Bash(go vet *),Bash(git status*),Bash(git diff*)"},
		{"claude full access", "claude", "danger-full-access", "--dangerously-skip-permissions"},
		{"agy workspace", "agy", "workspace-write", "--disable-slash-commands --sandbox --mode auto"},
		{"agy full access", "agy", "danger-full-access", "--disable-slash-commands --dangerously-skip-permissions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `case "$*" in *'` + tc.flags + `'*) ;; *) exit 23;; esac
cat >/dev/null
printf '%s' '{"result":"ok","modelUsage":{"claude-sonnet-5-5":{"inputTokens":1}}}'
`
			command := fakeCommand(t, body)
			request := Request{Prompt: "test", Sandbox: tc.sandbox}
			var got Result
			if tc.family == "claude" {
				got = (Claude{Command: command}).Execute(context.Background(), request)
			} else {
				got = (AGY{Command: command}).Execute(context.Background(), request)
			}
			if got.Error != nil || got.ReturnCode != 0 {
				t.Fatalf("got %+v, want mapped successful execution", got)
			}
		})
	}
}
func TestRawReturnCodeSurvivesContractFailure(t *testing.T) {
	for _, tc := range []struct{ name string }{{"invalid json after exit zero"}} {
		t.Run(tc.name, func(t *testing.T) {
			command := fakeCommand(t, "cat >/dev/null\nprintf invalid\n")
			got := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: "test"})
			if got.Error == nil || got.ProviderReturnCode == nil || *got.ProviderReturnCode != 0 {
				t.Fatalf("got %+v, want contract failure with raw zero", got)
			}
		})
	}
}

func TestAGYEchoedPromptNotClassified(t *testing.T) {
	prompt := "please explain why a rate limit exceeded message appears in the logs of my service today"
	for _, size := range []int{-1, 0, agyArgumentLimit, -agyArgumentLimit} {
		p := prompt
		switch {
		case size == -1:
			p = "rate limit exceeded"
		case size > 0:
			p += strings.Repeat(" x", size/2+1)
		case size < -1:
			p = "rate limit exceeded\n\"quoted\" line\n" + strings.Repeat("x ", -size/2+1)
		}
		size = max(size, 0)
		if len(p) > agyArgumentLimit {
			size = len(p)
		}
		command := fakeCommand(t, "cat >/dev/null\nprintf '%s\\n' \"$*\" >&2\nexit 1\n")
		// Streaming mode puts the prompt in stdin only; echo it via stderr too.
		if size > 0 {
			command = fakeCommand(t, "cat >&2\nexit 1\n")
		}
		got := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: p})
		if got.Error == nil {
			t.Fatalf("size %d: want error", size)
		}
		if got.Error.Class == quota.RateLimited {
			t.Fatalf("size %d: echoed prompt misclassified as rate limit: %v", size, got.Error)
		}
	}
}

func TestActiveModelConfigRoundTripDeepCopy(t *testing.T) {
	prev := ActiveModelConfig()
	t.Cleanup(func() { SetActiveModelConfig(prev) })

	cfg := DefaultModelConfig()
	cfg.RoutingPriors = map[string]map[string]map[string]int{"build": {"high": {"claude": 3}}}
	cfg.PairingPreference = map[string][]string{"claude": {"codex", "agy"}}
	SetActiveModelConfig(cfg)

	cfg.RoutingPriors["build"]["high"]["claude"] = 99
	cfg.PairingPreference["claude"][0] = "mutated"

	got := ActiveModelConfig()
	if got.RoutingPriors["build"]["high"]["claude"] != 3 || got.PairingPreference["claude"][0] != "codex" {
		t.Fatalf("set did not copy: %+v %+v", got.RoutingPriors, got.PairingPreference)
	}
	got.RoutingPriors["build"]["high"]["claude"] = 7
	got.PairingPreference["claude"][1] = "x"
	again := ActiveModelConfig()
	if again.RoutingPriors["build"]["high"]["claude"] != 3 || again.PairingPreference["claude"][1] != "agy" {
		t.Fatalf("get did not copy: %+v %+v", again.RoutingPriors, again.PairingPreference)
	}
}

func TestDecodeEnvelopeAGYCacheReadTokens(t *testing.T) {
	out := proc.Result{Stdout: `{"response":"ok","usage":{"total_tokens":150,"input_tokens":100,"output_tokens":50,"cache_read_tokens":60}}`}
	_, res := decodeEnvelope(out, Result{})
	if res.TokenUsage == nil || res.TokenUsage.CacheReadTokens != 60 {
		t.Fatalf("usage = %+v", res.TokenUsage)
	}
	_, uncached, cacheRead, _, _, _, _, _ := NormalizeTokenUsage("agy", res.TokenUsage)
	if uncached != 100 || cacheRead != 60 {
		t.Fatalf("uncached=%d cacheRead=%d", uncached, cacheRead)
	}
	_, uncached, _, _, _, _, _, _ = NormalizeTokenUsage("claude", res.TokenUsage)
	if uncached != 100 {
		t.Fatalf("claude uncached=%d", uncached)
	}
}

func TestAGYMaxEffort(t *testing.T) {
	hydrogenCfg := DefaultModelConfig()
	hydrogenCfg.ProviderModels["agy"] = ProviderModelConfig{
		DefaultModel:    "gemini-4-hydrogen-medium",
		AllowedPrefixes: []string{"gemini-4-hydrogen-"},
		Aliases:         map[string]string{"gemini-4-hydrogen": "gemini-4-hydrogen-low"},
	}

	for _, tc := range []struct {
		name    string
		cfg     *ModelConfig
		model   string
		raw     string
		effort  string
		want    string
		wantErr bool
	}{
		{name: "helium max", model: "gemini-helium", raw: "gemini-helium", effort: "max", want: "gemini-helium-xhigh"},
		{name: "pinned low conflicts", model: "gemini-helium-low", raw: "gemini-helium-low", effort: "max", wantErr: true},
		{name: "pinned xhigh ok", model: "gemini-helium-xhigh", raw: "gemini-helium-xhigh", effort: "max", want: "gemini-helium-xhigh"},
		{name: "unsupported max", model: "gemini-3.5-pro", raw: "gemini-3.5-pro", effort: "max", wantErr: true},
		{name: "custom hydrogen prefix max", cfg: &hydrogenCfg, model: "gemini-4-hydrogen", raw: "gemini-4-hydrogen", effort: "max", want: "gemini-4-hydrogen-xhigh"},
		{name: "custom hydrogen prefix xhigh", cfg: &hydrogenCfg, model: "gemini-4-hydrogen", raw: "gemini-4-hydrogen", effort: "xhigh", want: "gemini-4-hydrogen-xhigh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveAGYModelWithConfig(tc.cfg, tc.model, tc.raw, tc.effort, false)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("got %q, want error", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestAGYWebSearchDisabledIsContractError(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "spawned")
	command := fakeCommand(t, "touch "+marker+"\ncat >/dev/null\n")
	for _, req := range []Request{
		{Prompt: "x", WebSearch: "disabled"},
		{Prompt: "x", NoFileTools: true, Sandbox: "read-only", WebSearch: "disabled"},
	} {
		got := (AGY{Command: command}).Execute(context.Background(), req)
		if got.ReturnCode != 2 || got.Error == nil || got.Error.Class != quota.ContractError {
			t.Fatalf("Execute(%+v) = %+v; want contract error rc=2", req, got)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("subprocess was spawned")
	}
}

func TestAGYNoFileTools(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out.txt")
	command := fakeCommand(t, `printf '%s\n' "$@" > `+out+"\nenv >> "+out+"\ncat >/dev/null\nprintf '%s' '"+`{"response":"ok"}`+"'\n")
	command.Env = []string{"PATH=/usr/bin:/bin", "GEMINI_API_KEY=keep", "GH_TOKEN=x", "OPENAI_API_KEY=y", "AWS_REGION=r", "OMNI_KEEP=1"}

	extractSettings := func(t *testing.T, text string) string {
		t.Helper()
		lines := strings.Split(text, "\n")
		for i := 0; i < len(lines)-1; i++ {
			if lines[i] == "--settings" {
				return lines[i+1]
			}
		}
		t.Fatalf("missing --settings in args:\n%s", text)
		return ""
	}
	assertSettings := func(t *testing.T, raw string, wantReadURL bool) {
		t.Helper()
		var parsed struct {
			AllowNonWorkspaceAccess *bool `json:"allowNonWorkspaceAccess"`
			Permissions             struct {
				Deny []string `json:"deny"`
			} `json:"permissions"`
		}
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatalf("unmarshal --settings %q: %v", raw, err)
		}
		if parsed.AllowNonWorkspaceAccess == nil || *parsed.AllowNonWorkspaceAccess {
			t.Fatalf("allowNonWorkspaceAccess = %v, want false", parsed.AllowNonWorkspaceAccess)
		}
		for _, rule := range []string{
			"read_file(*)",
			"write_file(*)",
			"command(*)",
			"unsandboxed(*)",
			"mcp(*)",
			"execute_url(*)",
			"download_url(*)",
		} {
			if !slices.Contains(parsed.Permissions.Deny, rule) {
				t.Errorf("deny rules %v missing %q", parsed.Permissions.Deny, rule)
			}
		}
		hasReadURL := slices.Contains(parsed.Permissions.Deny, "read_url(*)")
		if hasReadURL != wantReadURL {
			t.Errorf("read_url(*) present = %v, want %v (deny=%v)", hasReadURL, wantReadURL, parsed.Permissions.Deny)
		}
	}

	got := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: "research", NoFileTools: true, Sandbox: "read-only", WebSearch: "live"})
	if got.Error != nil {
		t.Fatalf("Execute() failed: %v", got.Error)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "--mode\nplan\n--sandbox\n") || strings.Contains(text, "--disable-slash-commands") {
		t.Errorf("args = %q; want --mode plan --sandbox without --disable-slash-commands", text)
	}
	assertSettings(t, extractSettings(t, text), false)

	quiet := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: "synthesize", NoFileTools: true, Sandbox: "read-only"})
	if quiet.Error != nil {
		t.Fatalf("Execute() quiet failed: %v", quiet.Error)
	}
	data, err = os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	assertSettings(t, extractSettings(t, string(data)), true)

	slashed := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: "/help", NoFileTools: true, WebSearch: "live"})
	if slashed.Error != nil {
		t.Fatalf("Execute() with empty sandbox failed: %v", slashed.Error)
	}
	data, err = os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(data); !strings.Contains(text, "--mode\nplan\n--sandbox\n") || !strings.Contains(text, "Task:\n/help") || strings.Contains(text, "--disable-slash-commands") {
		t.Errorf("args = %q; want plan sandbox with slash prompt guard", text)
	}
	for _, bad := range []string{"GH_TOKEN=", "OPENAI_API_KEY=", "AWS_REGION="} {
		if strings.Contains(text, bad) {
			t.Errorf("env leaked %s", bad)
		}
	}
	for _, good := range []string{"GEMINI_API_KEY=keep", "OMNI_KEEP=1"} {
		if !strings.Contains(text, good) {
			t.Errorf("env missing %s", good)
		}
	}
	rejected := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: "x", NoFileTools: true, Sandbox: "danger-full-access"})
	if rejected.ReturnCode != 2 || rejected.Error == nil {
		t.Errorf("danger-full-access NoFileTools = %+v; want contract error", rejected)
	}
}

func TestAGYReadOnlyFlags(t *testing.T) {
	// agy ignores --mode plan when slash commands are disabled, leaving writes
	// enabled, so read-only runs must not disable them.
	command := fakeCommand(t, `case "$*" in *'--mode plan --sandbox'*) ;; *) exit 23;; esac
case "$*" in *--disable-slash-commands*|*--dangerously-skip-permissions*|*accept-edits*|*--settings*) exit 24;; esac
cat >/dev/null
printf '%s' '{"response":"ok"}'
`)
	got := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: "review", Sandbox: "read-only"})
	if got.Error != nil || got.ReturnCode != 0 {
		t.Fatalf("Execute() = %+v; want plan-mode sandbox flags without slash-command disabling", got)
	}
}

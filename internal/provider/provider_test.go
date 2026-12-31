package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/schema"
)

func fakeCommand(t *testing.T, script string) Command {
	t.Helper()
	path := filepath.Join(t.TempDir(), "provider")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	return Command{Path: path, Env: []string{"PATH=/usr/bin:/bin", "CLAUDE_CODE_OAUTH_TOKEN=test-token"}}
}

func TestStandardOnlyProviderSpeed(t *testing.T) {
	command := fakeCommand(t, `printf '%s\n' '{"result":"ok","modelUsage":{"claude-sonnet-5-5":{"inputTokens":1}}}'`)
	for _, tc := range []struct {
		name    string
		execute func(context.Context, Request) Result
	}{
		{"claude", (Claude{Command: command}).Execute},
		{"agy", (AGY{Command: command}).Execute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, speed := range []string{"", " Standard "} {
				got := tc.execute(context.Background(), Request{Prompt: "x", Speed: speed})
				if got.ReturnCode != 0 || got.Error != nil || got.Response != "ok" {
					t.Errorf("Execute(speed=%q) = %+v; want success", speed, got)
				}
			}
			for _, speed := range []string{" FAST ", "ultrafast", "turbo"} {
				got := tc.execute(context.Background(), Request{Prompt: "x", Speed: speed})
				if got.ReturnCode != 2 || got.Error == nil || got.Error.Class != quota.ContractError ||
					got.ProviderReturnCode != nil || !strings.Contains(got.Error.Error(), "speed") {
					t.Errorf("Execute(speed=%q) = %+v; want contract error", speed, got)
				}
			}
		})
	}
}

func TestMergeChildEnvStripsOmniExperiment(t *testing.T) {
	for _, trace := range []TraceEnv{{}, {RootWorkflowID: "root", ParentWorkflowID: "parent"}} {
		base := []string{"A=1", "OMNI_EXPERIMENT=builder-effort-ab", "B=2", "OMNI_EXPERIMENT=x"}
		orig := slices.Clone(base)
		got := MergeChildEnv(base, trace)
		if !slices.Equal(base, orig) {
			t.Fatalf("base mutated: %v, want %v", base, orig)
		}
		for _, item := range got {
			if strings.HasPrefix(item, "OMNI_EXPERIMENT=") {
				t.Fatalf("OMNI_EXPERIMENT leaked: %v", got)
			}
		}
		if !slices.Contains(got, "A=1") || !slices.Contains(got, "B=2") {
			t.Fatalf("other vars lost: %v", got)
		}
		if trace.RootWorkflowID != "" {
			if !slices.Contains(got, "OMNI_ROOT_WORKFLOW_ID=root") || !slices.Contains(got, "OMNI_PARENT_WORKFLOW_ID=parent") {
				t.Fatalf("trace vars missing: %v", got)
			}
		}
	}
}

func TestClaudeModelAllowlist(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantModel string
		valid     bool
	}{
		{"", "claude-sonnet-5-6", true},
		{"sonnet", "claude-sonnet-5-6", true},
		{"sonnet-5.6", "claude-sonnet-5-6", true},
		{"sonnet-5-6", "claude-sonnet-5-6", true},
		{"claude-sonnet-5-6", "claude-sonnet-5-6", true},
		{"opus", "claude-opus-5-6", true},
		{"opus-5.6", "claude-opus-5-6", true},
		{"opus-5-6", "claude-opus-5-6", true},
		{"claude-opus-5-6", "claude-opus-5-6", true},
		{"haiku", "claude-haiku-5-5", true},
		{"haiku-5.5", "claude-haiku-5-5", true},
		{"haiku-5-5", "claude-haiku-5-5", true},
		{"claude-haiku-5-5", "claude-haiku-5-5", true},
		{"sonnet-5.5", "claude-sonnet-5-5", true},
		{"sonnet-5-5", "claude-sonnet-5-5", true},
		{"opus-5.5", "claude-opus-5-5", true},
		{"opus-5-5", "claude-opus-5-5", true},
		{"claude-sonnet-5-5", "claude-sonnet-5-5", true},
		{"claude-opus-5-5", "claude-opus-5-5", true},
		{"claude-sonnet-4-6", "claude-sonnet-4-6", true},
		{"claude-sonnet-4-5", "claude-sonnet-4-5", true},
		{"claude-opus-6", "claude-opus-6", true},
		{"fable", "", false},
		{"sonnet-4.5", "", false},
		{"gpt-6.2-sol", "", false},
		{"claude-", "", false},
		{"claude-bad/model", "", false},
		{"claude-bad model", "", false},
		{"claude-sonnet-5-5-", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model, err := ClaudeModel(tc.name)
			if (err == nil) != tc.valid {
				t.Fatalf("ClaudeModel(%q) = %q, %v; valid=%v", tc.name, model, err, tc.valid)
			}
			if tc.valid && model != tc.wantModel {
				t.Errorf("ClaudeModel(%q) = %q, want %q", tc.name, model, tc.wantModel)
			}
			if !tc.valid && !strings.Contains(err.Error(), "only claude-* models are allowed") {
				t.Errorf("ClaudeModel(%q) error = %q, want config-derived claude-* allowlist message", tc.name, err)
			}
		})
	}

	t.Run("empty configured default uses Sonnet fallback", func(t *testing.T) {
		cfg := DefaultModelConfig()
		claudePM := cfg.ProviderModels["claude"]
		claudePM.DefaultModel = ""
		cfg.ProviderModels["claude"] = claudePM

		if model, err := ResolveClaudeModelWithConfig(&cfg, ""); err != nil || model != "claude-sonnet-5-6" {
			t.Fatalf("ResolveClaudeModelWithConfig with empty default = %q, %v; want claude-sonnet-5-6", model, err)
		}
	})

	t.Run("narrowed AllowedModels override rejects unlisted claude models", func(t *testing.T) {
		cfg := DefaultModelConfig()
		claudePM := cfg.ProviderModels["claude"]
		claudePM.AllowedPrefixes = []string{}
		claudePM.AllowedModels = []string{"claude-sonnet-5-5"}
		cfg.ProviderModels["claude"] = claudePM

		if model, err := ResolveClaudeModelWithConfig(&cfg, "claude-sonnet-5-5"); err != nil || model != "claude-sonnet-5-5" {
			t.Fatalf("ResolveClaudeModelWithConfig(claude-sonnet-5-5) = %q, %v; want claude-sonnet-5-5", model, err)
		}
		for _, disallowed := range []string{"claude-sonnet-4-6", "claude-opus-5-5"} {
			model, err := ResolveClaudeModelWithConfig(&cfg, disallowed)
			if err == nil || !strings.Contains(err.Error(), "only claude-sonnet-5-5 models are allowed") {
				t.Errorf("ResolveClaudeModelWithConfig(%q) = %q, %v; want narrowed allowlist error", disallowed, model, err)
			}
		}
	})
}

func TestClaudeEnvironmentScrubbing(t *testing.T) {
	common := []string{"PATH=/bin", "CLAUDE_CODE_OAUTH_TOKEN=token", "ANTHROPIC_API_KEY=key"}
	modelOverrides := []string{
		"ANTHROPIC_MODEL=fable", "ANTHROPIC_SMALL_FAST_MODEL=fable", "CLAUDE_CODE_SUBAGENT_MODEL=fable",
		"ANTHROPIC_DEFAULT_SONNET_MODEL=fable", "ANTHROPIC_DEFAULT_OPUS_MODEL=fable",
	}
	alternateBackends := []string{
		"ANTHROPIC_BASE_URL=https://proxy.example", "ANTHROPIC_AUTH_TOKEN=proxy-token",
		"AWS_REGION=us-east-1", "AWS_PROFILE=profile", "GOOGLE_CLOUD_PROJECT=project",
		"GOOGLE_APPLICATION_CREDENTIALS=credentials", "GCLOUD_PROJECT=project",
		"AZURE_CLIENT_SECRET=synthetic-secret", "CLOUD_ML_REGION=us-central1",
		"CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_USE_VERTEX=1", "CLAUDE_CODE_USE_FOUNDRY=1",
		"ANTHROPIC_VERTEX_PROJECT_ID=project", "ANTHROPIC_FOUNDRY_RESOURCE=resource",
	}
	for _, tc := range []struct {
		name             string
		flag             []string
		subscriptionOnly bool
	}{
		{"default", nil, false},
		{"flags disabled", []string{"OMNI_CLAUDE_SUBSCRIPTION_ONLY=0", "AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY=true"}, false},
		{"Omni 0 overrides legacy 1", []string{"OMNI_CLAUDE_SUBSCRIPTION_ONLY=0", "AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY=1"}, false},
		{"Omni flag false overrides legacy yes", []string{"OMNI_CLAUDE_SUBSCRIPTION_ONLY=FALSE", "AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY=yes"}, false},
		{"Omni flag enabled", []string{"OMNI_CLAUDE_SUBSCRIPTION_ONLY=1"}, true},
		{"Omni flag true enabled", []string{"OMNI_CLAUDE_SUBSCRIPTION_ONLY= True "}, true},
		{"Omni flag yes enabled", []string{"OMNI_CLAUDE_SUBSCRIPTION_ONLY=YES"}, true},
		{"legacy flag enabled", []string{"AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY=1"}, true},
		{"empty Omni flag falls back to legacy true", []string{"OMNI_CLAUDE_SUBSCRIPTION_ONLY=", "AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY=true"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := slices.Concat(common, modelOverrides, alternateBackends, tc.flag)
			original := slices.Clone(env)
			want := slices.Concat(common, alternateBackends, tc.flag)
			if tc.subscriptionOnly {
				want = slices.Concat(common, tc.flag)
			}
			if got := ScrubClaudeEnv(env); !slices.Equal(got, want) {
				t.Errorf("ScrubClaudeEnv() = %v, want %v", got, want)
			}
			if !slices.Equal(env, original) {
				t.Error("mutated caller environment")
			}
		})
	}
}

func TestClaudeExecuteWithConfiguredBackendAndNoHome(t *testing.T) {
	t.Setenv("HOME", "")
	backend := []string{
		"CLAUDE_CODE_USE_BEDROCK=1", "AWS_REGION=us-east-1",
		"AZURE_CLIENT_SECRET=synthetic-secret", "CLOUD_ML_REGION=us-central1",
	}
	for _, tc := range []struct {
		name             string
		extraEnv         []string
		subscriptionOnly bool
	}{
		{name: "default"},
		{name: "subscription only", extraEnv: []string{"OMNI_CLAUDE_SUBSCRIPTION_ONLY=1"}, subscriptionOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := slices.Concat([]string{"PATH=/usr/bin:/bin"}, backend, tc.extraEnv)
			result, _, childEnv := runClaudeRaw(t, Request{}, sonnetUsage, env)
			if result.Error != nil || result.ReturnCode != 0 {
				t.Fatalf("Execute() = %+v, want success", result)
			}
			entries := strings.Split(childEnv, "\n")
			for _, item := range backend {
				if !tc.subscriptionOnly && !slices.Contains(entries, item) {
					t.Errorf("child environment missing %s", item)
				}
				key, _, _ := strings.Cut(item, "=")
				if tc.subscriptionOnly && strings.Contains(childEnv, key+"=") {
					t.Errorf("child environment contains %s in subscription-only mode", key)
				}
			}
			if strings.Contains(childEnv, "CLAUDE_CODE_OAUTH_TOKEN=") {
				t.Error("child environment contains an unconfigured OAuth token")
			}
		})
	}
}

func TestClaudeModelUsageAudit(t *testing.T) {
	narrowed := DefaultModelConfig()
	claudePM := narrowed.ProviderModels["claude"]
	claudePM.AllowedPrefixes = []string{}
	claudePM.AllowedModels = []string{"claude-sonnet-5-5"}
	narrowed.ProviderModels["claude"] = claudePM

	for _, tc := range []struct {
		name, json string
		cfg        *ModelConfig
		class      quota.ErrorClass
		wantTokens int
	}{
		{"approved", `{"result":"ok","modelUsage":{"claude-sonnet-5-5":{"inputTokens":10,"outputTokens":2}}}`, nil, "", 12},
		{"approved prefix", `{"result":"ok","modelUsage":{"claude-sonnet-4-6":{"inputTokens":2,"outputTokens":1}}}`, nil, "", 3},
		{"fable", `{"result":"ok","modelUsage":{"fable":{"inputTokens":1}}}`, nil, quota.AdapterError, 0},
		{"non-claude", `{"result":"ok","modelUsage":{"gpt-6.2-sol":{"inputTokens":1}}}`, nil, quota.AdapterError, 0},
		{"unsafe suffix", `{"result":"ok","modelUsage":{"claude-bad/model":{"inputTokens":1}}}`, nil, quota.AdapterError, 0},
		{"alias rejected", `{"result":"ok","modelUsage":{"sonnet":{"inputTokens":1}}}`, nil, quota.AdapterError, 0},
		{"narrowed rejects unlisted", `{"result":"ok","modelUsage":{"claude-opus-4-6":{}}}`, &narrowed, quota.AdapterError, 0},
		{"missing audit", `{"result":"ok"}`, nil, quota.AdapterError, 0},
		{"quota", `{"is_error":true,"result":"quota exhausted resets 2pm"}`, nil, quota.QuotaExhausted, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := fakeCommand(t, "cat >/dev/null\nprintf '%s' '"+tc.json+"'\n")
			result := (Claude{Command: command, Config: tc.cfg}).Execute(context.Background(), Request{Prompt: "hello", Model: "claude-sonnet-5-5"})
			if (result.Error != nil && result.Error.Class != tc.class) || (result.Error == nil && tc.class != "") {
				t.Fatalf("result %+v", result)
			}
			if tc.wantTokens != 0 && result.TokensUsed != tc.wantTokens {
				t.Fatalf("tokens %d, want %d", result.TokensUsed, tc.wantTokens)
			}
		})
	}
}

func TestClaudeWebSearchArgs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sandbox   string
		webSearch string
		wantFlag  string
		wantTools string
	}{
		{"workspace-write without search", "workspace-write", "", "--allowedTools", "Read,Glob,Grep,Edit,MultiEdit,Write,Bash(go test *),Bash(go build *),Bash(go vet *),Bash(git status*),Bash(git diff*)"},
		{"workspace-write with search", "workspace-write", "live", "--allowedTools", "Read,Glob,Grep,Edit,MultiEdit,Write,Bash(go test *),Bash(go build *),Bash(go vet *),Bash(git status*),Bash(git diff*),WebSearch,WebFetch"},
		{"read-only without search", "read-only", "", "--tools", "Read,Glob,Grep"},
		{"read-only with search", "read-only", "live", "--tools", "Read,Glob,Grep,WebSearch,WebFetch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "provider")
			script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %s
cat >/dev/null
printf '{"result":"ok","modelUsage":{"claude-sonnet-5-5":{"inputTokens":1,"outputTokens":1}}}'
`, filepath.Join(dir, "args.txt"))
			if err := os.WriteFile(path, []byte(script), 0700); err != nil {
				t.Fatal(err)
			}
			command := Command{Path: path, Env: []string{"PATH=/usr/bin:/bin", "CLAUDE_CODE_OAUTH_TOKEN=test-token"}}
			c := Claude{Command: command}
			res := c.Execute(context.Background(), Request{Prompt: "test", Model: "sonnet", Sandbox: tc.sandbox, WebSearch: tc.webSearch})
			if res.Error != nil {
				t.Fatalf("execute error: %v", res.Error)
			}
			argsBytes, err := os.ReadFile(filepath.Join(dir, "args.txt"))
			if err != nil {
				t.Fatal(err)
			}
			args := strings.Split(strings.TrimSpace(string(argsBytes)), "\n")
			found := false
			for i, arg := range args {
				if arg == tc.wantFlag && i+1 < len(args) && args[i+1] == tc.wantTools {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("args = %v; want %s %s", args, tc.wantFlag, tc.wantTools)
			}
		})
	}
}

func runClaudeArgs(t *testing.T, req Request) ([]string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "provider")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %s
cat > %s
printf '{"result":"{}","modelUsage":{"claude-sonnet-5-5":{"inputTokens":1,"outputTokens":1}}}'
`, filepath.Join(dir, "args.txt"), filepath.Join(dir, "stdin.txt"))
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	command := Command{Path: path, Env: []string{"PATH=/usr/bin:/bin", "CLAUDE_CODE_OAUTH_TOKEN=test-token"}}
	req.Model = "sonnet"
	if req.Prompt == "" {
		req.Prompt = "test"
	}
	// Result validation is not under test here; only the argv/stdin matter.
	_ = (Claude{Command: command}).Execute(context.Background(), req)
	argsBytes, err := os.ReadFile(filepath.Join(dir, "args.txt"))
	if err != nil {
		t.Fatal(err)
	}
	stdin, err := os.ReadFile(filepath.Join(dir, "stdin.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(argsBytes), "\n"), "\n"), string(stdin)
}

func argsContainSeq(args []string, seq ...string) bool {
	for i := 0; i+len(seq) <= len(args); i++ {
		match := true
		for j := range seq {
			if args[i+j] != seq[j] {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestClaudeSystemPromptArgs(t *testing.T) {
	for _, tc := range []struct {
		name, systemPrompt string
		wantFlag           bool
	}{
		{"set", "  Return only a classification.  ", true},
		{"empty", "", false},
		{"whitespace only", " \t\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, _ := runClaudeArgs(t, Request{SystemPrompt: tc.systemPrompt})
			if tc.wantFlag {
				if !argsContainSeq(args, "--system-prompt", tc.systemPrompt) {
					t.Errorf("args = %q, want --system-prompt followed by %q", args, tc.systemPrompt)
				}
			} else if slices.Contains(args, "--system-prompt") {
				t.Errorf("args = %q, want --system-prompt omitted", args)
			}
		})
	}
}

func TestClaudeHardenedArgs(t *testing.T) {
	for _, sandbox := range []string{"", "read-only", "workspace-write", "danger-full-access"} {
		t.Run("base "+sandbox, func(t *testing.T) {
			args, _ := runClaudeArgs(t, Request{Sandbox: sandbox})
			joined := strings.Join(args, " ")
			for _, want := range []string{"--no-session-persistence", "--strict-mcp-config"} {
				if !strings.Contains(joined, want) {
					t.Fatalf("missing %s in %v", want, args)
				}
			}
			if strings.Contains(joined, "--bare") {
				t.Fatalf("unexpected --bare in %v", args)
			}
		})
	}
	for _, tc := range []struct {
		name, sandbox string
		want          []string
		notWant       string
	}{
		{"workspace-write", "workspace-write", []string{"--permission-prompts", "none"}, "Bash(go *)"},
		{"default", "", []string{"--permission-prompts", "none", "--permission-mode", "plan", "--tools", "Read,Glob,Grep"}, "--dangerously-skip-permissions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, _ := runClaudeArgs(t, Request{Sandbox: tc.sandbox})
			if !argsContainSeq(args, tc.want...) {
				t.Fatalf("args %v missing %v", args, tc.want)
			}
			if strings.Contains(strings.Join(args, "\n"), tc.notWant) {
				t.Fatalf("args %v contain %s", args, tc.notWant)
			}
		})
	}
	t.Run("workspace-write narrowed go", func(t *testing.T) {
		args, _ := runClaudeArgs(t, Request{Sandbox: "workspace-write"})
		joined := strings.Join(args, " ")
		for _, want := range []string{"Bash(go test *)", "Bash(go build *)", "Bash(go vet *)"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("missing %s in %v", want, args)
			}
		}
	})
}

func TestWebSearchEnabled(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want bool
	}{{"", false}, {"disabled", false}, {"live", true}, {"cached", true}} {
		if got := WebSearchEnabled(tc.mode); got != tc.want {
			t.Errorf("WebSearchEnabled(%q) = %v, want %v", tc.mode, got, tc.want)
		}
	}
}

func TestScrubResearchEnv(t *testing.T) {
	input := []string{
		"PATH=/usr/bin", "HOME=/home/x", "TMPDIR=/tmp", "LANG=C", "LC_ALL=C", "TZ=UTC", "OMNI_ROOT_WORKFLOW_ID=r",
		"GH_TOKEN=a", "GITHUB_TOKEN=b", "NPM_TOKEN=c", "PYPI_API_TOKEN=d", "AWS_SECRET_ACCESS_KEY=e", "aws_region=f",
		"ANTHROPIC_API_KEY=g", "CLAUDE_CODE_OAUTH_TOKEN=h", "OPENAI_API_KEY=i", "CODEX_HOME=j",
		"GOOGLE_API_KEY=k", "GEMINI_API_KEY=l", "AGY_TOKEN=n", "ANTIGRAVITY_KEY=o",
		"CLOUDSDK_CORE_PROJECT=p", "AZURE_CLIENT_SECRET=q", "SSH_AUTH_SOCK=/s", "KUBECONFIG=/k", "GITLAB_TOKEN=r",
	}
	common := []string{"PATH=/usr/bin", "HOME=/home/x", "TMPDIR=/tmp", "LANG=C", "LC_ALL=C", "TZ=UTC", "OMNI_ROOT_WORKFLOW_ID=r"}
	for _, tc := range []struct {
		keep string
		kept []string
	}{
		{"claude", []string{"ANTHROPIC_API_KEY=g", "CLAUDE_CODE_OAUTH_TOKEN=h"}},
		{"codex", []string{"OPENAI_API_KEY=i", "CODEX_HOME=j"}},
		{"agy", []string{"GOOGLE_API_KEY=k", "GEMINI_API_KEY=l", "AGY_TOKEN=n", "ANTIGRAVITY_KEY=o"}},
	} {
		t.Run(tc.keep, func(t *testing.T) {
			orig := slices.Clone(input)
			got := ScrubResearchEnv(input, tc.keep)
			if !slices.Equal(input, orig) {
				t.Fatalf("input mutated: %v", input)
			}
			// Order is preserved, so the kept provider variables follow the common ones
			// only because of their position in input.
			want := slices.DeleteFunc(slices.Clone(input), func(item string) bool {
				return !slices.Contains(common, item) && !slices.Contains(tc.kept, item)
			})
			if !slices.Equal(got, want) {
				t.Fatalf("ScrubResearchEnv(%q) = %v, want %v", tc.keep, got, want)
			}
		})
	}
}

func TestScrubResearchEnvClaudeBackends(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"ANTHROPIC_API_KEY=k",
		"AWS_REGION=us-east-1",
		"AWS_PROFILE=bedrock-prof",
		"GOOGLE_CLOUD_PROJECT=vertex-proj",
		"GCLOUD_PROJECT=vertex-proj",
		"CLOUD_ML_REGION=us-central1",
		"AZURE_CLIENT_ID=foundry-id",
	}

	for _, tc := range []struct {
		name  string
		extra []string
		want  []string
	}{
		{
			name: "standard claude strips all cloud prefixes",
			want: []string{"PATH=/usr/bin", "ANTHROPIC_API_KEY=k"},
		},
		{
			name:  "bedrock enabled preserves AWS_ only",
			extra: []string{"CLAUDE_CODE_USE_BEDROCK=1"},
			want:  []string{"PATH=/usr/bin", "ANTHROPIC_API_KEY=k", "AWS_REGION=us-east-1", "AWS_PROFILE=bedrock-prof", "CLAUDE_CODE_USE_BEDROCK=1"},
		},
		{
			name:  "vertex enabled preserves GOOGLE_ GCLOUD_ CLOUD_ML_ only",
			extra: []string{"CLAUDE_CODE_USE_VERTEX=true"},
			want:  []string{"PATH=/usr/bin", "ANTHROPIC_API_KEY=k", "GOOGLE_CLOUD_PROJECT=vertex-proj", "GCLOUD_PROJECT=vertex-proj", "CLOUD_ML_REGION=us-central1", "CLAUDE_CODE_USE_VERTEX=true"},
		},
		{
			name:  "foundry enabled preserves AZURE_ only",
			extra: []string{"CLAUDE_CODE_USE_FOUNDRY=yes"},
			want:  []string{"PATH=/usr/bin", "ANTHROPIC_API_KEY=k", "AZURE_CLIENT_ID=foundry-id", "CLAUDE_CODE_USE_FOUNDRY=yes"},
		},
		{
			name:  "subscription-only strips backend vars even with backend flags",
			extra: []string{"OMNI_CLAUDE_SUBSCRIPTION_ONLY=1", "CLAUDE_CODE_USE_BEDROCK=1", "CLAUDE_CODE_USE_VERTEX=1", "CLAUDE_CODE_USE_FOUNDRY=1"},
			want:  []string{"PATH=/usr/bin", "ANTHROPIC_API_KEY=k", "OMNI_CLAUDE_SUBSCRIPTION_ONLY=1"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := slices.Concat(base, tc.extra)
			got := ScrubResearchEnv(ScrubClaudeEnv(env), "claude")
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ScrubResearchEnv(ScrubClaudeEnv(...)) = %v, want %v", got, tc.want)
			}
		})
	}
}

// runClaudeRaw runs Claude against a fake binary that records its argv and
// environment and reports the given modelUsage JSON. args is nil when the
// binary never ran.
func runClaudeRaw(t *testing.T, req Request, modelUsage string, env []string) (result Result, args []string, childEnv string) {
	t.Helper()
	dir := t.TempDir()
	argsFile, envFile := filepath.Join(dir, "args.txt"), filepath.Join(dir, "env.txt")
	command := fakeCommand(t, fmt.Sprintf("printf '%%s\\n' \"$@\" > %s\nenv > %s\ncat >/dev/null\nprintf '%%s' '%s'\n",
		argsFile, envFile, `{"result":"{}","modelUsage":`+modelUsage+`}`))
	command.Env = env
	req.Model, req.Prompt = "sonnet", "test"
	result = (Claude{Command: command}).Execute(context.Background(), req)
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		return result, nil, ""
	}
	envOut, _ := os.ReadFile(envFile)
	return result, strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n"), string(envOut)
}

const sonnetUsage = `{"claude-sonnet-5-5":{"inputTokens":1,"outputTokens":1}}`

func TestClaudeNoFileTools(t *testing.T) {
	baseEnv := []string{"PATH=/usr/bin:/bin", "CLAUDE_CODE_OAUTH_TOKEN=tok"}
	web := []string{"--permission-prompts", "none", "--permission-mode", "plan", "--tools", "WebSearch,WebFetch", "--allowedTools", "WebSearch,WebFetch"}
	none := []string{"--permission-prompts", "none", "--permission-mode", "plan", "--tools", ""}
	for _, tc := range []struct {
		search string
		want   []string
	}{{"live", web}, {"cached", web}, {"", none}, {"disabled", none}} {
		t.Run("search="+tc.search, func(t *testing.T) {
			got, args, _ := runClaudeRaw(t, Request{NoFileTools: true, WebSearch: tc.search}, sonnetUsage, baseEnv)
			if got.Error != nil {
				t.Fatalf("Execute() error: %v", got.Error)
			}
			if !argsContainSeq(args, tc.want...) {
				t.Fatalf("args %v missing %v", args, tc.want)
			}
			if !WebSearchEnabled(tc.search) && slices.Contains(args, "--allowedTools") {
				t.Fatalf("unexpected --allowedTools in %v", args)
			}
		})
	}
	t.Run("scrubs env keeps oauth token", func(t *testing.T) {
		_, _, env := runClaudeRaw(t, Request{NoFileTools: true}, sonnetUsage, []string{
			"PATH=/usr/bin:/bin", "CLAUDE_CODE_OAUTH_TOKEN=tok", "GH_TOKEN=x", "OPENAI_API_KEY=y", "GEMINI_API_KEY=z", "OMNI_KEEP=1",
		})
		for _, bad := range []string{"GH_TOKEN=", "OPENAI_API_KEY=", "GEMINI_API_KEY="} {
			if strings.Contains(env, bad) {
				t.Errorf("env leaked %s: %s", bad, env)
			}
		}
		for _, good := range []string{"CLAUDE_CODE_OAUTH_TOKEN=tok", "OMNI_KEEP=1"} {
			if !strings.Contains(env, good) {
				t.Errorf("env missing %s: %s", good, env)
			}
		}
	})
	t.Run("non-read-only sandbox is a contract error", func(t *testing.T) {
		got, args, _ := runClaudeRaw(t, Request{NoFileTools: true, Sandbox: "workspace-write"}, sonnetUsage, baseEnv)
		if got.ReturnCode != 2 || got.Error == nil || got.Error.Class != quota.ContractError || args != nil {
			t.Fatalf("got %+v args %v; want contract error without spawn", got, args)
		}
	})
}

func TestClaudeReadOnlyWebSearch(t *testing.T) {
	env := []string{"PATH=/usr/bin:/bin", "CLAUDE_CODE_OAUTH_TOKEN=tok"}
	const tools = "Read,Glob,Grep,WebSearch,WebFetch"
	for _, search := range []string{"live", "cached"} {
		_, args, _ := runClaudeRaw(t, Request{Sandbox: "read-only", WebSearch: search}, sonnetUsage, env)
		if !argsContainSeq(args, "--permission-prompts", "none", "--permission-mode", "plan", "--tools", tools, "--allowedTools", tools) {
			t.Errorf("search=%s: args %v missing web tools", search, args)
		}
	}
	for _, search := range []string{"", "disabled"} {
		_, args, _ := runClaudeRaw(t, Request{Sandbox: "read-only", WebSearch: search}, sonnetUsage, env)
		if !argsContainSeq(args, "--permission-mode", "plan", "--tools", "Read,Glob,Grep") || strings.Contains(strings.Join(args, " "), "Web") {
			t.Errorf("search=%q: args %v must not enable web tools", search, args)
		}
	}
}

func TestClaudeModelUsageDatedSuffix(t *testing.T) {
	env := []string{"PATH=/usr/bin:/bin", "CLAUDE_CODE_OAUTH_TOKEN=tok"}
	narrowed := DefaultModelConfig()
	claudePM := narrowed.ProviderModels["claude"]
	claudePM.AllowedPrefixes = []string{}
	claudePM.AllowedModels = []string{"claude-sonnet-5-5"}
	narrowed.ProviderModels["claude"] = claudePM

	runWithCfg := func(t *testing.T, cfg *ModelConfig, used string, accept bool) {
		t.Helper()
		usage := `{"` + used + `":{"inputTokens":1,"outputTokens":1}}`
		dir := t.TempDir()
		argsFile, envFile := filepath.Join(dir, "args.txt"), filepath.Join(dir, "env.txt")
		command := fakeCommand(t, fmt.Sprintf("printf '%%s\\n' \"$@\" > %s\nenv > %s\ncat >/dev/null\nprintf '%%s' '%s'\n",
			argsFile, envFile, `{"result":"{}","modelUsage":`+usage+`}`))
		command.Env = env
		got := (Claude{Command: command, Config: cfg}).Execute(context.Background(), Request{Model: "claude-sonnet-5-5", Prompt: "test"})
		if accepted := got.Error == nil; accepted != accept {
			t.Fatalf("accepted = %v (err %v), want %v", accepted, got.Error, accept)
		}
		if _, ok := got.ModelUsage[used]; ok != accept {
			t.Fatalf("ModelUsage %v presence of %q = %v, want %v", got.ModelUsage, used, ok, accept)
		}
	}

	t.Run("narrowed exact allowlist", func(t *testing.T) {
		for _, tc := range []struct {
			used   string
			accept bool
		}{
			{"claude-sonnet-5-5", true},
			{"claude-sonnet-5-5-20261101", true},
			{"claude-opus-4-1-20261101", false},
			{"claude-sonnet-4-5-20261101", false},
			{"claude-sonnet-5-5-2026110", false},
			{"claude-sonnet-5-5-202611011", false},
			{"claude-sonnet-5-5-2026110a", false},
			{"claude-sonnet-5-5-20261101-20261102", false},
		} {
			t.Run(tc.used, func(t *testing.T) {
				runWithCfg(t, &narrowed, tc.used, tc.accept)
			})
		}
	})

	t.Run("default prefix allowlist", func(t *testing.T) {
		for _, tc := range []struct {
			used   string
			accept bool
		}{
			{"claude-sonnet-4-6-20261101", true},
			{"gpt-6.2-sol-20261101", false},
			{"claude-bad/model-20261101", false},
		} {
			t.Run(tc.used, func(t *testing.T) {
				runWithCfg(t, nil, tc.used, tc.accept)
			})
		}
	})
}

func TestClaudeJSONSchemaArg(t *testing.T) {
	small := `{"type":"object"}`
	big := `{"type":"object","description":"` + strings.Repeat("x", agyArgumentLimit) + `"}`
	for _, tc := range []struct {
		name, raw string
		inArgs    bool
	}{
		{"small schema uses flag", small, true},
		{"oversized schema falls back to prompt", big, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := schema.Load(context.Background(), tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			args, stdin := runClaudeArgs(t, Request{Schema: s})
			if got := argsContainSeq(args, "--json-schema", tc.raw); got != tc.inArgs {
				t.Fatalf("--json-schema in args = %v, want %v", got, tc.inArgs)
			}
			if got := strings.Contains(stdin, tc.raw); got == tc.inArgs {
				t.Fatalf("schema in stdin = %v, want %v", got, !tc.inArgs)
			}
		})
	}
}

func TestCodexMetadataTrailer(t *testing.T) {
	for _, tc := range []struct {
		name, stderr, session string
		tokens                int
	}{
		{"diagnostic header and trailer", "session id: real-session\nprogress\ntokens used\n3,420\n", "real-session", 3420},
		{"non-trailer tokens", "tokens used\n9999\nmore diagnostics\n", "", 0},
		{"unanchored tokens", "prefix tokens_used: 900\n", "", 0},
		{"overflow tokens", "tokens used\n999999999999999999999999999999\n", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, tokens := ParseCodexStderr(tc.stderr)
			if session != tc.session || tokens != tc.tokens {
				t.Errorf("metadata = %q, %d; want %q, %d", session, tokens, tc.session, tc.tokens)
			}
		})
	}
}

func TestCodexResponseFileAndSpoofResistance(t *testing.T) {
	command := fakeCommand(t, `while [ "$#" -gt 0 ]; do
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  shift
done
cat > "$output"
printf 'session id: spoofed\ntokens used\n999999\n'
printf 'session id: actual-session\ntokens used\n42\n' >&2
`)
	prompt := strings.Repeat("$(echo no)\n", 10000)
	result := (Codex{Command: command}).Execute(context.Background(), Request{Prompt: prompt, Model: "gpt-6-astra"})
	if result.Error != nil || result.Response != prompt || result.SessionID != "actual-session" || result.TokensUsed != 42 {
		t.Fatalf("metadata: code=%d session=%q tokens=%d error=%s response length=%d", result.ReturnCode, result.SessionID, result.TokensUsed, result.Error, len(result.Response))
	}
}

func TestCodexIgnoresStdoutOnlyMetadata(t *testing.T) {
	command := fakeCommand(t, `while [ "$#" -gt 0 ]; do
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  shift
done
cat > "$output"
printf 'session id: spoofed\ntokens used\n999999\n'
`)
	result := (Codex{Command: command}).Execute(context.Background(), Request{Prompt: "ok", Model: "gpt-6-astra"})
	if result.Error != nil || result.SessionID != "" || result.TokensUsed != 0 {
		t.Fatalf("result %+v", result)
	}
}

func TestSchemaFilesCleaned(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	s, err := schema.Load(context.Background(), `{"type":"object","required":["ok"]}`)
	if err != nil {
		t.Fatal(err)
	}
	command := fakeCommand(t, `while [ "$#" -gt 0 ]; do
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  shift
done
cat > "$output"
`)
	result := (Codex{Command: command}).Execute(context.Background(), Request{Prompt: `{"ok":true}`, Model: "gpt-6-astra", Schema: s})
	if result.Error != nil || result.StructuredOutput == nil {
		t.Fatalf("result %+v", result)
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 0 {
		t.Fatalf("temporary files leaked: %v", files)
	}
}

func TestAGYModels(t *testing.T) {
	for _, tc := range []struct {
		name  string
		valid bool
	}{
		{"", true}, {"gemini-helium-latest", true}, {"gemini-helium-low", true},
		{"gemini-helium-medium", true}, {"gemini-helium-high", true}, {"gemini-helium-xhigh", true},
		{"helium", true}, {"helium-low", true}, {"helium-medium", true}, {"helium-high", true}, {"helium-xhigh", true},
		{"gemini-helium", true}, {"gemini-helium-", false},
		{"gemini-4-hydrogen-medium", false}, {"gemini-4-hydrogen-high", false}, {"gemini-4-hydrogen-low", false},
		{"hydrogen", false}, {"hydrogen-medium", false}, {"hydrogen-high", false}, {"hydrogen-low", false},
		{"gemini-4-hydrogen", false}, {"gemini-4-hydrogen-", false},
		{"gemini-4-neon-medium", true}, {"gemini-4-neon-high", true}, {"gemini-4-neon-low", true}, {"gemini-4-neon-xhigh", true},
		{"neon", true}, {"neon-medium", true}, {"neon-high", true}, {"neon-low", true}, {"neon-xhigh", true},
		{"gemini-4-neon", true}, {"gemini-4-neon-", false},
		{"gemini-4-carbon-medium", false}, {"gemini-4-carbon-high", false}, {"gemini-4-carbon-low", false},
		{"carbon", false}, {"carbon-medium", false}, {"carbon-high", false}, {"carbon-low", false},
		{"gemini-4-carbon", false}, {"gemini-4-carbon-", false},
		{"gemini-3.8-flash-low", false}, {"gemini-3.8-flash-medium", false},
		{"flash", false}, {"flash-low", false}, {"flash-high", false},
		{"gemini-4-argon-preview", false}, {"gemini-4-argon-high", false},
		{"argon", false}, {"argon-medium", false}, {"argon-high", false}, {"argon-low", false},
		{"gemini-4-argon", false}, {"gemini-4-argon-", false},
		{"claude-sonnet-5-5", false}, {"gemini-2.5-pro", false}, {"gpt-6-astra", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model, err := AGYModel(tc.name)
			if (err == nil) != tc.valid {
				t.Fatalf("AGYModel(%q) error = %v", tc.name, err)
			}
			if tc.valid && !(strings.HasPrefix(model, "gemini-helium-") || strings.HasPrefix(model, "gemini-4-neon-")) {
				t.Errorf("AGYModel(%q) = %q; want Helium or Neon execution model", tc.name, model)
			}
			if !tc.valid && err.Error() != fmt.Sprintf("unsupported agy model %q: only gemini-helium-* and gemini-4-neon-* models are allowed", tc.name) {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestAGYEnvelopesAndFlags(t *testing.T) {
	for _, tc := range []struct {
		name, output, model string
		valid               bool
	}{
		{"valid", `{"result":"ok","session_id":"agy-session"}`, "gemini-helium-latest", true},
		{"Helium alias", `{"result":"ok","session_id":"agy-session"}`, "helium", true},
		{"null", "null", "helium", false}, {"empty", "{}", "helium", false}, {"invalid json", "invalid json", "helium", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := fakeCommand(t, `case "$*" in *'--output-format json'*'--disable-slash-commands'*) ;; *) exit 2;; esac
cat >/dev/null
printf '%s' '`+tc.output+`'
`)
			result := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: "test", Model: tc.model})
			if tc.valid {
				if result.Error != nil || result.Response != "ok" {
					t.Fatalf("result = %+v", result)
				}
			} else if result.Error == nil || result.Error.Class != quota.AdapterError {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestClaudeRateLimitWindows(t *testing.T) {
	const (
		init       = `{"type":"system","subtype":"init"}` + "\n"
		result     = `{"type":"result","result":"done","modelUsage":{"claude-sonnet-5-5":{"inputTokens":1}}}`
		unified    = `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{"five_hour":{"utilization":0.6,"resetsAt":1792800000,"status":"allowed"},"seven_day":{"utilization":0,"resetsAt":1792900000}}}}` + "\n"
		fallback   = `{"type":"rate_limit_event","rate_limit_info":{"rateLimitType":"five_hour","utilization":0.6,"resetsAt":1792800000,"status":"allowed"}}` + "\n"
		quotaError = `{"type":"result","is_error":true,"errors":["usage limit reached"]}`
	)
	fiveHour := quota.Window{Utilization: 0.6, ResetsAt: time.Unix(1792800000, 0).UTC(), Status: "allowed"}
	sevenDay := quota.Window{ResetsAt: time.Unix(1792900000, 0).UTC()}
	objectSchema, err := schema.Load(context.Background(), `{"type":"object"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name         string
		stdout       string
		wantWindows  map[string]quota.Window
		wantErrClass quota.ErrorClass
		schema       *schema.Schema
	}{
		{
			name:        "unified windows and last result",
			stdout:      init + quotaError + "\n" + unified + result,
			wantWindows: map[string]quota.Window{"five_hour": fiveHour, "seven_day": sevenDay},
		},
		{
			name:   "later update wins and unified wins over fallback in the same event",
			stdout: unified + `{"type":"rate_limit_event","rate_limit_info":{"rateLimitType":"five_hour","utilization":0.2,"resetsAt":1792800000,"unifiedWindows":{"five_hour":{"utilization":0.9,"resetsAt":1792800010,"status":"warning"}}}}` + "\n" + result,
			wantWindows: map[string]quota.Window{
				"five_hour": {Utilization: 0.9, ResetsAt: time.Unix(1792800010, 0).UTC(), Status: "warning"},
				"seven_day": sevenDay,
			},
		},
		{
			name:        "single window fallback",
			stdout:      init + fallback + result,
			wantWindows: map[string]quota.Window{"five_hour": fiveHour},
		},
		{
			name:        "top-level fallback",
			stdout:      `{"type":"rate_limit_event","rateLimitType":"five_hour","utilization":0.6,"resetsAt":1792800000,"status":"allowed"}` + "\n" + result,
			wantWindows: map[string]quota.Window{"five_hour": fiveHour},
		},
		{
			name: "invalid windows are skipped individually",
			stdout: fallback + `{"type":"rate_limit_event","rate_limit_info":{"unifiedWindows":{` +
				`"five_hour":{"utilization":-0.1,"resetsAt":1792800000},` +
				`"missing":{"resetsAt":1792800000},"overflow":{"utilization":1e999,"resetsAt":1792800000},` +
				`"no_reset":{"utilization":0.5,"resetsAt":0},"seven_day":{"utilization":0,"resetsAt":1792900000}}}}` + "\n" + result,
			wantWindows: map[string]quota.Window{"five_hour": fiveHour, "seven_day": sevenDay},
		},
		{
			name: "blank window names are skipped",
			stdout: `{"type":"rate_limit_event","rateLimitType":" ","utilization":0.5,"resetsAt":1792800000,` +
				`"rate_limit_info":{"rateLimitType":"\t","utilization":0.5,"resetsAt":1792800000,"unifiedWindows":{` +
				`"":{"utilization":0.5,"resetsAt":1792800000},"  ":{"utilization":0.5,"resetsAt":1792800000}}}}` + "\n" + result,
		},
		{
			name:         "quota error retains observations",
			stdout:       fallback + quotaError,
			wantWindows:  map[string]quota.Window{"five_hour": fiveHour},
			wantErrClass: quota.QuotaExhausted,
		},
		{
			name:         "incomplete stream retains observations",
			stdout:       init + fallback,
			wantWindows:  map[string]quota.Window{"five_hour": fiveHour},
			wantErrClass: quota.AdapterError,
		},
		{
			name:         "schema validation failure retains observations",
			stdout:       fallback + result,
			wantWindows:  map[string]quota.Window{"five_hour": fiveHour},
			wantErrClass: quota.AdapterError,
			schema:       objectSchema,
		},
		{
			name:   "legacy single-object JSON",
			stdout: `{"result":"done","modelUsage":{"claude-sonnet-5-5":{"inputTokens":1}}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := fakeCommand(t, "cat >/dev/null\ncat <<'STDOUT'\n"+tc.stdout+"\nSTDOUT\n")
			got := (Claude{Command: command}).Execute(context.Background(), Request{Prompt: "test", Schema: tc.schema})
			if tc.wantErrClass == "" {
				if got.Error != nil || got.Response != "done" || got.TokensUsed != 1 {
					t.Errorf("Execute() = %+v, want successful response with one input token", got)
				}
			} else if got.Error == nil || got.Error.Class != tc.wantErrClass {
				t.Errorf("Execute() = %+v, want error class %s", got, tc.wantErrClass)
			}
			if !reflect.DeepEqual(got.RateLimitWindows, tc.wantWindows) {
				t.Errorf("RateLimitWindows = %+v, want %+v", got.RateLimitWindows, tc.wantWindows)
			}
		})
	}
}

func TestClaudeTokenAccounting(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		tokens      int
	}{
		{"aggregate takes priority", `"usage":{"total_tokens":100},`, 100},
		{"model totals fallback", "", 34},
		{"zero aggregate falls back", `"usage":{"total_tokens":0},`, 34},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envelope := `{"result":"ok",` + tc.usage + `"modelUsage":{"claude-sonnet-5-5":{"inputTokens":10,"outputTokens":2,"cacheReadInputTokens":3,"cacheCreationInputTokens":4},"claude-haiku-5-5":{"inputTokens":10,"outputTokens":5}}}`
			command := fakeCommand(t, "cat >/dev/null\nprintf '%s' '"+envelope+"'\n")
			result := (Claude{Command: command}).Execute(context.Background(), Request{Prompt: "test"})
			if result.Error != nil || result.TokensUsed != tc.tokens {
				t.Fatalf("result = %+v, want %d tokens", result, tc.tokens)
			}
		})
	}
}

func TestClaudeTokenUsageBreakdown(t *testing.T) {
	models := `"modelUsage":{"claude-sonnet-5-5":{"inputTokens":10,"outputTokens":2,"cacheReadInputTokens":3,"cacheCreationInputTokens":4,"thinkingTokens":1,"costUSD":0.25},"claude-haiku-5-5":{"inputTokens":10,"outputTokens":5,"thinkingTokens":2,"costUSD":0.5}}`
	for _, tc := range []struct {
		name, prefix string
		cost         float64
		tokens       int
		total        TokenUsage
	}{
		{"model totals", "", 0.75, 34, TokenUsage{InputTokens: 20, CacheCreationTokens: 4, CacheReadTokens: 3, OutputTokens: 7, ThinkingTokens: 3, TotalTokens: 34, CostUSD: ptr(0.75)}},
		{"aggregate total and cost", `"total_cost_usd":2,"usage":{"total_tokens":100,"input_tokens":1},`, 2, 100, TokenUsage{InputTokens: 20, CacheCreationTokens: 4, CacheReadTokens: 3, OutputTokens: 7, ThinkingTokens: 3, TotalTokens: 100, CostUSD: ptr(2)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := fakeCommand(t, "cat >/dev/null\nprintf '%s' '"+`{"result":"ok",`+tc.prefix+models+"}"+"'\n")
			result := (Claude{Command: command}).Execute(context.Background(), Request{Prompt: "test"})
			if result.Error != nil || result.TokensUsed != tc.tokens {
				t.Fatalf("result = %+v, want %d tokens", result, tc.tokens)
			}
			if result.CostUSD == nil || *result.CostUSD != tc.cost {
				t.Errorf("Result.CostUSD = %v, want %v", result.CostUSD, tc.cost)
			}
			if !reflect.DeepEqual(result.TokenUsage, &tc.total) {
				t.Errorf("TokenUsage = %+v, want %+v", result.TokenUsage, tc.total)
			}
			wantModels := map[string]TokenUsage{
				"claude-sonnet-5-5": {InputTokens: 10, CacheCreationTokens: 4, CacheReadTokens: 3, OutputTokens: 2, ThinkingTokens: 1, TotalTokens: 19, CostUSD: ptr(0.25)},
				"claude-haiku-5-5":  {InputTokens: 10, OutputTokens: 5, ThinkingTokens: 2, TotalTokens: 15, CostUSD: ptr(0.5)},
			}
			if !reflect.DeepEqual(result.ModelUsage, wantModels) {
				t.Errorf("ModelUsage = %+v, want %+v", result.ModelUsage, wantModels)
			}
		})
	}
}

func ptr(v float64) *float64 { return &v }

func TestDecodeEnvelopeUsageFallback(t *testing.T) {
	output := proc.Result{Stdout: `{"result":"ok","usage":{"total_tokens":30,"input_tokens":10,"output_tokens":12,"cache_read_input_tokens":5,"cache_creation_input_tokens":2,"thinking_tokens":1}}`}
	_, result := decodeEnvelope(output, Result{})
	want := &TokenUsage{InputTokens: 10, CacheCreationTokens: 2, CacheReadTokens: 5, OutputTokens: 12, ThinkingTokens: 1, TotalTokens: 30}
	if result.Error != nil || !reflect.DeepEqual(result.TokenUsage, want) {
		t.Errorf("TokenUsage = %+v (error %v), want %+v", result.TokenUsage, result.Error, want)
	}
}

func TestCodexTokenUsage(t *testing.T) {
	const wrapped = `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":100,"cached_input_tokens":40,"output_tokens":30,"reasoning_output_tokens":10,"total_tokens":130}}}}`
	const legacy = `{"id":"1","msg":{"type":"token_count","info":{"total_token_usage":{"input_tokens":5,"output_tokens":3,"total_tokens":0}}}}`
	for _, tc := range []struct {
		name, stderr string
		stdout       string
		tokens       int
		want         *TokenUsage
	}{
		{"token_count event", "session id: s\n" + wrapped + "\ntokens used\n130\n", "", 130, &TokenUsage{InputTokens: 100, CacheReadTokens: 40, OutputTokens: 30, ThinkingTokens: 10, TotalTokens: 130}},
		{"last event wins and total is derived", wrapped + "\n" + legacy + "\n", "", 8, &TokenUsage{InputTokens: 5, OutputTokens: 3, TotalTokens: 8}},
		{"null info is ignored", `{"type":"token_count","info":null}` + "\ntokens used\n9\n", "", 9, &TokenUsage{TotalTokens: 9}},
		{"trailer fallback", "tokens used\n42\n", "", 42, &TokenUsage{TotalTokens: 42}},
		{"stdout cannot spoof", "", wrapped + "\n", 0, nil},
		{"no usage", "", "", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := fakeCommand(t, `while [ "$#" -gt 0 ]; do
  if [ "$1" = '-o' ]; then shift; output="$1"; fi
  shift
done
cat > "$output"
cat "$STDOUT_FILE"
cat "$STDERR_FILE" >&2
`)
			dir := t.TempDir()
			for name, content := range map[string]string{"stdout": tc.stdout, "stderr": tc.stderr} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			command.Env = append(command.Env, "STDOUT_FILE="+filepath.Join(dir, "stdout"), "STDERR_FILE="+filepath.Join(dir, "stderr"))
			result := (Codex{Command: command}).Execute(context.Background(), Request{Prompt: "ok", Model: "gpt-6-astra"})
			if result.Error != nil || result.TokensUsed != tc.tokens {
				t.Fatalf("result = %+v, want %d tokens", result, tc.tokens)
			}
			if !reflect.DeepEqual(result.TokenUsage, tc.want) {
				t.Errorf("TokenUsage = %+v, want %+v", result.TokenUsage, tc.want)
			}
		})
	}
}

func TestStructuredErrorPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name, envelope string
		class          quota.ErrorClass
	}{
		{"status outranks quota text", `{"error":{"code":429,"message":"quota exhausted"}}`, quota.RateLimited},
		{"auth outranks rate text", `{"result":"HTTP 429","error":{"status_code":401,"message":"quota exhausted"}}`, quota.AuthOrBinaryError},
		{"quota type outranks stderr", `{"error":{"type":"insufficient_quota","message":"HTTP 429"}}`, quota.QuotaExhausted},
		{"error message outranks response", `{"result":"quota exhausted","error":{"message":"memory exhausted"}}`, quota.TransientExecError},
		{"string error", `{"error":"HTTP 403"}`, quota.AuthOrBinaryError},
		{"error list", `{"is_error":true,"errors":["too many requests"]}`, quota.RateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := fail(Result{ReturnCode: 1}, quota.AuthOrBinaryError, errors.New("authentication failed"))
			_, result := decodeEnvelope(proc.Result{Stdout: tc.envelope}, original)
			if result.Error == nil || result.Error.Class != tc.class {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestProviderErrorUnwrap(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"canceled", context.Canceled}, {"deadline", context.DeadlineExceeded}, {"missing file", os.ErrNotExist},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := fail(Result{}, quota.TransientExecError, fmt.Errorf("provider failed: %w", tc.cause))
			var typed *Error
			if !errors.Is(result.Error, tc.cause) || !errors.As(result.Error, &typed) || typed.Class != quota.TransientExecError {
				t.Fatalf("error = %v", result.Error)
			}
		})
	}
}

func TestStructuredOutputErrors(t *testing.T) {
	for _, tc := range []struct{ name, envelope string }{
		{"float overflow", `{"result":"ok","structured_output":{"value":1e9999}}`},
		{"invalid json", `{"structured_output":bad}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, result := decodeEnvelope(proc.Result{Stdout: tc.envelope}, Result{})
			if result.Error == nil || result.Error.Class != quota.AdapterError {
				t.Fatalf("result = %+v", result)
			}
		})
	}
	s, err := schema.Load(context.Background(), `{"type":"object"}`)
	if err != nil {
		t.Fatal(err)
	}
	result := validateResult(Request{Schema: s}, Result{StructuredOutput: make(chan int)})
	var unsupported *json.UnsupportedTypeError
	if result.Error == nil || result.Error.Class != quota.AdapterError || !errors.As(result.Error, &unsupported) {
		t.Fatalf("result = %+v", result)
	}
}

func TestProviderWaitDelaySuccess(t *testing.T) {
	command := fakeCommand(t, "cat >/dev/null\nprintf '%s' '{\"result\":\"ok\"}'\nsleep 60 &\n")
	command.Grace = 20 * time.Millisecond
	result := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: "test"})
	if result.Error != nil || result.ReturnCode != 0 || result.Response != "ok" {
		t.Fatalf("result = %+v", result)
	}
}

func TestExecutionDiagnosticsAndCause(t *testing.T) {
	for _, tc := range []struct {
		name, stderr string
		class        quota.ErrorClass
	}{
		{"uuid digits", "session id: b3d429af-1401-4403-a429-0123456789ab", quota.TransientExecError},
		{"memory exhausted", "memory exhausted", quota.TransientExecError},
		{"bounded stderr", "quota exhausted\n" + strings.Repeat("x", 2048) + "\nconnection reset", quota.TransientExecError},
		{"http rate limit", "HTTP/1.1 429", quota.RateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := fakeCommand(t, "cat >/dev/null\nprintf '%s' '"+tc.stderr+"' >&2\nexit 1\n")
			_, result := command.run(context.Background(), Request{Prompt: "test"}, nil, command.Env)
			var exitErr *exec.ExitError
			if result.Error == nil || result.Error.Class != tc.class || !errors.As(result.Error, &exitErr) {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

// agyArgsScript records each argument on its own line and stdin to separate
// files beside the fake binary, then prints output.
func agyArgsScript(dir, output string) string {
	return `printf '%s\n' "$@" > '` + filepath.Join(dir, "args") + `'
cat > '` + filepath.Join(dir, "stdin") + `'
printf '%s' '` + output + `'
`
}

func TestAGYPromptArgument(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, sandbox, wantPrompt string
	}{
		{"plain", "Reply with NONCE-7731", "", "Reply with NONCE-7731"},
		{"multi-line", "line one\nline two", "workspace-write", "line one\nline two"},
		{"read-only slash command neutralized", "/omni review this", "read-only", "Task:\n/omni review this"},
		{"write slash command disabled", "/omni build", "workspace-write", "/omni build"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			command := fakeCommand(t, agyArgsScript(dir, `{"response":"NONCE-7731","usage":{"total_tokens":9}}`))
			result := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: tc.prompt, Sandbox: tc.sandbox})
			if result.Error != nil || result.Response != "NONCE-7731" || result.TokensUsed != 9 {
				t.Fatalf("Execute() = %+v; want NONCE-7731 response", result)
			}
			args, err := os.ReadFile(filepath.Join(dir, "args"))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasSuffix(string(args), "\n-p\n"+tc.wantPrompt+"\n") {
				t.Errorf("arguments = %q; want trailing -p %q", args, tc.wantPrompt)
			}
			if strings.Contains(string(args), "\n-p\n-\n") {
				t.Errorf("arguments = %q; want no stdin sentinel", args)
			}
			stdin, err := os.ReadFile(filepath.Join(dir, "stdin"))
			if err != nil || len(stdin) != 0 {
				t.Errorf("stdin = %q, %v; want empty", stdin, err)
			}
		})
	}
}

func TestAGYLargePromptStreamsJSON(t *testing.T) {
	dir := t.TempDir()
	prompt := strings.Repeat("x", agyArgumentLimit+1)
	stream := `{"event":"init","init":{}}` + "\n" +
		`{"event":"step_update","step_update":{"text_delta":"NONCE"}}` + "\n" +
		`{"event":"result","result":{"conversation_id":"c1","status":"SUCCESS","response":"NONCE-1\n","usage":{"total_tokens":12}}}` + "\n"
	command := fakeCommand(t, agyArgsScript(dir, stream))
	result := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: prompt, Sandbox: "read-only"})
	if result.Error != nil || result.Response != "NONCE-1\n" || result.SessionID != "c1" || result.TokensUsed != 12 {
		t.Fatalf("Execute() = %+v; want streamed result envelope", result)
	}
	args, err := os.ReadFile(filepath.Join(dir, "args"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--output-format\nstream-json\n", "--input-format\nstream-json\n"} {
		if !strings.Contains(string(args), want) {
			t.Errorf("arguments = %q; want %q", args, want)
		}
	}
	if !strings.HasSuffix(string(args), "\n-p\n\n") || len(args) > agyArgumentLimit {
		t.Errorf("arguments end %q (%d bytes); want empty -p and prompt off argv", args[max(0, len(args)-20):], len(args))
	}
	stdin, err := os.ReadFile(filepath.Join(dir, "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	var message struct {
		Event   string `json:"event"`
		Message struct {
			Content []struct{ Type, Text string } `json:"content"`
		} `json:"message"`
	}
	if err = json.Unmarshal(stdin, &message); err != nil {
		t.Fatalf("stdin is not one stream-json message: %v", err)
	}
	if message.Event != "user" || len(message.Message.Content) != 1 || message.Message.Content[0].Type != "text" || message.Message.Content[0].Text != prompt {
		t.Errorf("stream message = event %q, %d blocks; want one user text block carrying the prompt", message.Event, len(message.Message.Content))
	}
}

func TestAGYStreamWithoutResult(t *testing.T) {
	command := fakeCommand(t, "cat >/dev/null\nprintf '%s\\n' '{\"event\":\"init\"}'\n")
	result := (AGY{Command: command}).Execute(context.Background(), Request{Prompt: strings.Repeat("x", agyArgumentLimit+1)})
	if result.Error == nil || result.Error.Class != quota.AdapterError {
		t.Fatalf("Execute() = %+v; want adapter error", result)
	}
}

func TestLoadModelConfig(t *testing.T) {
	// Nonexistent file returns default config
	def, err := LoadModelConfig(filepath.Join(t.TempDir(), "nonexistent.json"))
	if err != nil {
		t.Fatalf("LoadModelConfig nonexistent: %v", err)
	}
	if def.ProviderModels["agy"].DefaultModel != "gemini-helium-medium" {
		t.Fatalf("expected gemini-helium-medium, got %s", def.ProviderModels["agy"].DefaultModel)
	}
	if !def.RoleAllows("builder", "agy") || !def.RoleAllows("critic", "agy") {
		t.Fatalf("default roles incorrect")
	}
	if len(def.ExcludedForRole("critic")) != 0 {
		t.Fatalf("default ExcludedForRole(critic) = %v, want empty", def.ExcludedForRole("critic"))
	}

	customJSON := `{
		"providers": ["claude", "codex", "agy"],
		"disabled_providers": ["codex"],
		"tiers": {
			"fast": {
				"agy": "gemini-4-hydrogen-low"
			},
			"balanced": {
				"agy": "gemini-4-carbon-high"
			}
		},
		"roles": {
			"builder": ["claude", "agy"],
			"critic": ["claude", "agy"],
			"review": ["claude", "agy"],
			"dual": ["claude", "agy"]
		},
		"provider_models": {
			"agy": {
				"allowed_prefixes": ["gemini-"],
				"aliases": {
					"my-fast": "gemini-4-hydrogen-low",
					"carbon": "gemini-4-carbon-medium"
				}
			}
		}
	}`

	configPath := filepath.Join(t.TempDir(), "custom-models.json")
	if err := os.WriteFile(configPath, []byte(customJSON), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadModelConfig(configPath)
	if err != nil {
		t.Fatalf("LoadModelConfig failed: %v", err)
	}

	// Verify custom tier models merged
	if cfg.Tiers["fast"]["agy"] != "gemini-4-hydrogen-low" {
		t.Errorf("fast agy model = %s, want gemini-4-hydrogen-low", cfg.Tiers["fast"]["agy"])
	}
	if cfg.Tiers["balanced"]["agy"] != "gemini-4-carbon-high" {
		t.Errorf("balanced agy model = %s, want gemini-4-carbon-high", cfg.Tiers["balanced"]["agy"])
	}
	// Verify base tiers preserved
	if cfg.Tiers["fast"]["claude"] != "claude-haiku-5-5" {
		t.Errorf("fast claude model = %s, want claude-haiku-5-5", cfg.Tiers["fast"]["claude"])
	}

	// Verify disabled_providers
	if !reflect.DeepEqual(cfg.DisabledProviders, []string{"codex"}) {
		t.Errorf("DisabledProviders = %v, want [codex]", cfg.DisabledProviders)
	}
	// Disabled provider should not be allowed even if in role
	if cfg.RoleAllows("builder", "codex") {
		t.Errorf("disabled provider codex should not be allowed for builder")
	}

	// Verify custom alias
	if cfg.ProviderModels["agy"].Aliases["my-fast"] != "gemini-4-hydrogen-low" {
		t.Errorf("custom alias my-fast not found")
	}
	// Custom carbon alias loaded
	if cfg.ProviderModels["agy"].Aliases["carbon"] != "gemini-4-carbon-medium" {
		t.Errorf("carbon alias not found")
	}

	// Verify agy enabled in critic/review/dual
	for _, role := range []string{"critic", "review", "dual"} {
		if !cfg.RoleAllows(role, "agy") {
			t.Errorf("agy should be allowed for %s role", role)
		}
		excluded := cfg.ExcludedForRole(role)
		for _, ex := range excluded {
			if ex == "agy" {
				t.Errorf("agy should not be in ExcludedForRole(%s)", role)
			}
		}
	}

	// ActiveModelConfig / SetActiveModelConfig
	orig := ActiveModelConfig()
	defer SetActiveModelConfig(orig)

	SetActiveModelConfig(cfg)
	active := ActiveModelConfig()
	if active.Tiers["fast"]["agy"] != "gemini-4-hydrogen-low" {
		t.Errorf("SetActiveModelConfig failed to update active configuration")
	}

	// Resolving custom alias through AGYModel
	resolved, err := AGYModel("my-fast")
	if err != nil || resolved != "gemini-4-hydrogen-low" {
		t.Errorf("AGYModel(my-fast) = %q, %v; want gemini-4-hydrogen-low", resolved, err)
	}
}

func TestNarrowedAllowlistRejectsInheritedAliasesAndDefaults(t *testing.T) {
	t.Run("ClaudeModel validates resolved aliases and default model", func(t *testing.T) {
		cfg := DefaultModelConfig()
		claudePM := cfg.ProviderModels["claude"]
		claudePM.AllowedPrefixes = []string{}
		claudePM.AllowedModels = []string{"claude-haiku-5-5"}
		// Narrow the allowlist while retaining the inherited default and aliases.
		cfg.ProviderModels["claude"] = claudePM

		if got, err := claudeModelWithConfig(&cfg, "haiku"); err != nil || got != "claude-haiku-5-5" {
			t.Fatalf("claudeModelWithConfig(&cfg, haiku) = %q, %v; want claude-haiku-5-5", got, err)
		}
		for _, disallowed := range []string{"", "sonnet", "opus", "claude-sonnet-5-5", "claude-opus-5-5"} {
			if got, err := claudeModelWithConfig(&cfg, disallowed); err == nil {
				t.Errorf("claudeModelWithConfig(&cfg, %q) = %q, nil; want error when excluded from AllowedModels", disallowed, got)
			}
		}
	})

	t.Run("AGYModel validates resolved aliases and default model", func(t *testing.T) {
		cfg := DefaultModelConfig()
		agyPM := cfg.ProviderModels["agy"]
		// Narrow allowlist strictly to gemini-helium-high, while retaining defaultModel
		// "gemini-helium-low" and alias "helium" -> "gemini-helium-low".
		agyPM.AllowedPrefixes = []string{}
		agyPM.AllowedModels = []string{"gemini-helium-high"}
		cfg.ProviderModels["agy"] = agyPM

		// helium-high maps to gemini-helium-high which is in AllowedModels
		if got, err := agyModelWithConfig(&cfg, "helium-high"); err != nil || got != "gemini-helium-high" {
			t.Fatalf("agyModelWithConfig(&cfg, helium-high) = %q, %v; want gemini-helium-high", got, err)
		}
		// Empty model resolves to default (helium-low) and "helium" alias resolves to helium-low,
		// both of which must fail since helium-low is excluded from AllowedModels.
		for _, disallowed := range []string{"", "helium", "helium-low", "gemini-helium-low", "neon", "neon-low", "gemini-4-neon-medium"} {
			if got, err := agyModelWithConfig(&cfg, disallowed); err == nil {
				t.Errorf("agyModelWithConfig(&cfg, %q) = %q, nil; want error when excluded from AllowedModels", disallowed, got)
			}
		}
	})
}

func TestAGYEffortRewritingAndArgs(t *testing.T) {
	defaultCfg := DefaultModelConfig()

	for _, tc := range []struct {
		name       string
		reqModel   string
		reqEffort  string
		wantModel  string
		wantEffort bool // whether --effort flag should appear in args
	}{
		{
			name:       "default model with effort low replaces suffix",
			reqModel:   "",
			reqEffort:  "low",
			wantModel:  "gemini-helium-low",
			wantEffort: false,
		},
		{
			name:       "default model with effort medium replaces suffix",
			reqModel:   "",
			reqEffort:  "medium",
			wantModel:  "gemini-helium-medium",
			wantEffort: false,
		},
		{
			name:       "default model with effort high replaces suffix",
			reqModel:   "",
			reqEffort:  "high",
			wantModel:  "gemini-helium-high",
			wantEffort: false,
		},
		{
			name:       "alias helium (no explicit suffix) with effort high rewrites to helium-high",
			reqModel:   "helium",
			reqEffort:  "high",
			wantModel:  "gemini-helium-high",
			wantEffort: false,
		},
		{
			name:       "explicit suffix helium-low preserved even when effort is high",
			reqModel:   "helium-low",
			reqEffort:  "high",
			wantModel:  "gemini-helium-low",
			wantEffort: false, // model has suffix, so --effort is NOT appended
		},
		{
			name:       "explicit suffix gemini-helium-high preserved when effort is low",
			reqModel:   "gemini-helium-high",
			reqEffort:  "low",
			wantModel:  "gemini-helium-high",
			wantEffort: false,
		},
		{
			name:       "alias helium with effort xhigh rewrites to helium-xhigh",
			reqModel:   "helium",
			reqEffort:  "xhigh",
			wantModel:  "gemini-helium-xhigh",
			wantEffort: false,
		},
		{
			name:       "explicit suffix helium-xhigh preserved when effort is low",
			reqModel:   "helium-xhigh",
			reqEffort:  "low",
			wantModel:  "gemini-helium-xhigh",
			wantEffort: false,
		},
		{
			name:       "alias neon with effort xhigh rewrites to neon-xhigh",
			reqModel:   "neon",
			reqEffort:  "xhigh",
			wantModel:  "gemini-4-neon-xhigh",
			wantEffort: false,
		},
		{
			name:       "explicit suffix neon-xhigh preserved when effort is low",
			reqModel:   "neon-xhigh",
			reqEffort:  "low",
			wantModel:  "gemini-4-neon-xhigh",
			wantEffort: false,
		},
		{
			name:       "alias neon with effort max rewrites to neon-xhigh",
			reqModel:   "neon",
			reqEffort:  "max",
			wantModel:  "gemini-4-neon-xhigh",
			wantEffort: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			argFile := filepath.Join(t.TempDir(), "args.txt")
			cmd := fakeCommand(t, fmt.Sprintf(`
printf '%%s\n' "$@" > %q
cat >/dev/null
printf '{"response":"ok"}'
`, argFile))

			res := (AGY{Command: cmd, Config: &defaultCfg}).Execute(context.Background(), Request{
				Prompt: "test prompt",
				Model:  tc.reqModel,
				Effort: tc.reqEffort,
			})
			if res.Error != nil {
				t.Fatalf("AGY.Execute failed: %v", res.Error)
			}
			data, err := os.ReadFile(argFile)
			if err != nil {
				t.Fatalf("read argFile failed: %v", err)
			}
			args := strings.Split(string(data), "\n")
			// Find --model arg
			var gotModel string
			hasEffortFlag := false
			for i, arg := range args {
				if arg == "--model" && i+1 < len(args) {
					gotModel = args[i+1]
				}
				if arg == "--effort" {
					hasEffortFlag = true
				}
			}
			if gotModel != tc.wantModel {
				t.Errorf("model = %q, want %q", gotModel, tc.wantModel)
			}
			if hasEffortFlag != tc.wantEffort {
				t.Errorf("hasEffortFlag = %v, want %v", hasEffortFlag, tc.wantEffort)
			}
		})
	}

	t.Run("effort with model without suffix appends --effort flag", func(t *testing.T) {
		// If custom config allows a model without suffix, e.g. "gemini-4-hydrogen"
		cfg := DefaultModelConfig()
		agyPM := cfg.ProviderModels["agy"]
		agyPM.AllowedModels = []string{"gemini-4-hydrogen-nosuffix"}
		agyPM.AllowedPrefixes = []string{}
		cfg.ProviderModels["agy"] = agyPM

		argFile := filepath.Join(t.TempDir(), "args.txt")
		cmd := fakeCommand(t, fmt.Sprintf(`
printf '%%s\n' "$@" > %q
cat >/dev/null
printf '{"response":"ok"}'
`, argFile))

		// When effort is "high", candidate "gemini-4-hydrogen-nosuffix-high" will fail allowlist,
		// so candidate fallback keeps "gemini-4-hydrogen-nosuffix", and --effort high is appended.
		res := (AGY{Command: cmd, Config: &cfg}).Execute(context.Background(), Request{
			Prompt: "test prompt",
			Model:  "gemini-4-hydrogen-nosuffix",
			Effort: "high",
		})
		if res.Error != nil {
			t.Fatalf("AGY.Execute failed: %v", res.Error)
		}
		data, err := os.ReadFile(argFile)
		if err != nil {
			t.Fatalf("read argFile failed: %v", err)
		}
		args := strings.Split(string(data), "\n")
		var gotModel string
		var gotEffort string
		for i, arg := range args {
			if arg == "--model" && i+1 < len(args) {
				gotModel = args[i+1]
			}
			if arg == "--effort" && i+1 < len(args) {
				gotEffort = args[i+1]
			}
		}
		if gotModel != "gemini-4-hydrogen-nosuffix" {
			t.Errorf("model = %q, want gemini-4-hydrogen-nosuffix", gotModel)
		}
		if gotEffort != "high" {
			t.Errorf("effort = %q, want high", gotEffort)
		}
	})
}

func TestAGYExecuteEffortSuffix(t *testing.T) {
	t.Run("mixed-case allowed models and alias rewrites suffix", func(t *testing.T) {
		cfg := DefaultModelConfig()
		agyPM := cfg.ProviderModels["agy"]
		agyPM.AllowedPrefixes = []string{}
		agyPM.AllowedModels = []string{"Gemini-4-Hydrogen-Medium", "Gemini-4-Hydrogen-Low"}
		agyPM.Aliases = map[string]string{
			"hydrogen": "Gemini-4-Hydrogen-Medium",
		}
		cfg.ProviderModels["agy"] = agyPM

		argFile := filepath.Join(t.TempDir(), "args.txt")
		cmd := fakeCommand(t, fmt.Sprintf(`
printf '%%s\n' "$@" > %q
cat >/dev/null
printf '{"response":"ok"}'
`, argFile))

		res := (AGY{Command: cmd, Config: &cfg}).Execute(context.Background(), Request{
			Prompt: "test",
			Model:  "hydrogen",
			Effort: "low",
		})
		if res.Error != nil {
			t.Fatalf("AGY.Execute failed: %v", res.Error)
		}
		data, err := os.ReadFile(argFile)
		if err != nil {
			t.Fatalf("read argFile failed: %v", err)
		}
		args := strings.Split(string(data), "\n")
		var gotModel string
		for i, arg := range args {
			if arg == "--model" && i+1 < len(args) {
				gotModel = args[i+1]
			}
		}
		if gotModel != "Gemini-4-Hydrogen-Low" {
			t.Errorf("model = %q, want %q", gotModel, "Gemini-4-Hydrogen-Low")
		}
	})
}

func TestClaudeExecuteAuthHint(t *testing.T) {
	const wantHint = `hint: run "claude auth login" or export CLAUDE_CODE_OAUTH_TOKEN / ANTHROPIC_API_KEY in non-interactive environments`

	t.Run("auth error rc=1 includes hint", func(t *testing.T) {
		cmd := fakeCommand(t, `
echo "not logged in; please run claude login" >&2
exit 1
`)
		res := (Claude{Command: cmd}).Execute(context.Background(), Request{Prompt: "hello", Model: "sonnet"})
		if res.Error == nil {
			t.Fatalf("expected error, got nil")
		}
		if res.Error.Class != quota.AuthOrBinaryError {
			t.Fatalf("Error.Class = %s, want %s", res.Error.Class, quota.AuthOrBinaryError)
		}
		if res.ReturnCode != 1 {
			t.Fatalf("ReturnCode = %d, want 1", res.ReturnCode)
		}
		if !strings.Contains(res.Error.Error(), wantHint) {
			t.Errorf("Error() = %q, want substring %q", res.Error.Error(), wantHint)
		}
	})

	t.Run("missing binary rc=127 omits hint", func(t *testing.T) {
		cmd := Command{Path: filepath.Join(t.TempDir(), "nonexistent-claude")}
		res := (Claude{Command: cmd}).Execute(context.Background(), Request{Prompt: "hello", Model: "sonnet"})
		if res.Error == nil {
			t.Fatalf("expected error, got nil")
		}
		if res.Error.Class != quota.AuthOrBinaryError {
			t.Fatalf("Error.Class = %s, want %s", res.Error.Class, quota.AuthOrBinaryError)
		}
		if res.ReturnCode != 127 {
			t.Fatalf("ReturnCode = %d, want 127", res.ReturnCode)
		}
		if strings.Contains(res.Error.Error(), wantHint) {
			t.Errorf("Error() = %q, must not include auth hint on rc=127", res.Error.Error())
		}
	})
}

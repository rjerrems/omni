package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
)

func TestVersionCommands(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "double dash version", args: []string{"--version"}},
		{name: "single dash version", args: []string{"-version"}},
		{name: "version subcommand", args: []string{"version"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), tc.args, strings.NewReader(""), &stdout, &stderr)
			if code != 0 {
				t.Fatalf("runMain(%v) = %d, want 0; stderr=%s", tc.args, code, stderr.String())
			}
			want := "omni " + resolvedVersion() + "\n"
			if stdout.String() != want {
				t.Fatalf("stdout = %q, want %q", stdout.String(), want)
			}
		})
	}
}

func TestResolvedVersion(t *testing.T) {
	original := version
	t.Cleanup(func() { version = original })
	for _, tc := range []struct{ override, want string }{
		{"v1.2.3", "v1.2.3"},
		{"dev", "dev"},
		{"", "dev"},
	} {
		version = tc.override
		if got := resolvedVersion(); got != tc.want {
			t.Errorf("resolvedVersion() with version %q = %q, want %q", tc.override, got, tc.want)
		}
	}
}

func TestStatusEnrichedAndModelsSync(t *testing.T) {
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	modelsPath := filepath.Join(dir, "models.json")

	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"models", "sync", "--models-file", modelsPath, "--quota-file", quotaPath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("models sync = %d, want 0; stderr=%s", code, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runMain(context.Background(), []string{"status", "--models-file", modelsPath, "--quota-file", quotaPath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("status = %d, want 0; stderr=%s", code, stderr.String())
	}
	var report map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if report["models_file"] != modelsPath {
		t.Fatalf("models_file = %v, want %q", report["models_file"], modelsPath)
	}
	if _, ok := report["tiers"]; !ok {
		t.Fatalf("status missing tiers field: %v", report)
	}
	if _, ok := report["providers"]; !ok {
		t.Fatalf("status missing providers field: %v", report)
	}

	t.Run("custom config reports configured and disabled providers", func(t *testing.T) {
		customPath := filepath.Join(dir, "custom-models.json")
		cfg := provider.DefaultModelConfig()
		cfg.Providers = []string{"codex", "claude"}
		cfg.DisabledProviders = []string{"agy"}
		data, err := json.MarshalIndent(cfg, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(customPath, data, 0600); err != nil {
			t.Fatal(err)
		}

		stdout.Reset()
		stderr.Reset()
		code := runMain(context.Background(), []string{"status", "--models-file", customPath, "--quota-file", quotaPath}, strings.NewReader(""), &stdout, &stderr)
		if code != 0 {
			t.Fatalf("status = %d, want 0; stderr=%s", code, stderr.String())
		}
		var customReport struct {
			ModelsFile        string   `json:"models_file"`
			Providers         []string `json:"providers"`
			DisabledProviders []string `json:"disabled_providers"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &customReport); err != nil {
			t.Fatalf("unmarshal status: %v", err)
		}
		if customReport.ModelsFile != customPath {
			t.Fatalf("models_file = %q, want %q", customReport.ModelsFile, customPath)
		}
		if len(customReport.Providers) != 2 || customReport.Providers[0] != "codex" || customReport.Providers[1] != "claude" {
			t.Fatalf("providers = %v, want [codex claude]", customReport.Providers)
		}
		if len(customReport.DisabledProviders) != 1 || customReport.DisabledProviders[0] != "agy" {
			t.Fatalf("disabled_providers = %v, want [agy]", customReport.DisabledProviders)
		}
	})
}

func TestModelsSyncPreservesRoutingConfig(t *testing.T) {
	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "models.json")
	cfg := provider.DefaultModelConfig()
	cfg.DisabledProviders = []string{"agy"}
	cfg.BalanceRoles = []string{"builder", "review"}
	cfg.RoutingPriors = map[string]map[string]map[string]int{
		"coding": {
			"complex": {
				"codex":  40,
				"claude": 20,
			},
		},
	}
	cfg.PairingPreference = map[string][]string{
		"claude": {"codex", "agy"},
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsPath, data, 0600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"models", "sync", "--models-file", modelsPath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("models sync = %d, want 0; stderr=%s", code, stderr.String())
	}

	reloaded, err := provider.LoadModelConfig(modelsPath)
	if err != nil {
		t.Fatalf("LoadModelConfig: %v", err)
	}
	if len(reloaded.DisabledProviders) != 1 || reloaded.DisabledProviders[0] != "agy" {
		t.Fatalf("DisabledProviders = %v, want [agy]", reloaded.DisabledProviders)
	}
	if got := reloaded.RoutingPriors["coding"]["complex"]["codex"]; got != 40 {
		t.Fatalf("RoutingPriors[coding][complex][codex] = %d, want 40", got)
	}
	if got := reloaded.PairingPreference["claude"]; len(got) != 2 || got[0] != "codex" || got[1] != "agy" {
		t.Fatalf("PairingPreference[claude] = %v, want [codex agy]", got)
	}
	if !slices.Equal(reloaded.BalanceRoles, cfg.BalanceRoles) {
		t.Fatalf("BalanceRoles = %v, want %v", reloaded.BalanceRoles, cfg.BalanceRoles)
	}
}

func TestOutputFilePreservedOnParseFailureAndAdminCommands(t *testing.T) {
	const sentinel = `{"keep":"me"}`
	for _, tc := range []struct {
		name       string
		args       func(outFile string) []string
		wantCode   int
		wantStdout string
		wantStderr string
	}{
		{
			name:     "status with -o",
			args:     func(outFile string) []string { return []string{"status", "-o", outFile} },
			wantCode: 2,
		},
		{
			name:     "status with -o before --help",
			args:     func(outFile string) []string { return []string{"status", "-o", outFile, "--help"} },
			wantCode: 2,
		},
		{
			name:       "status with --help before -o",
			args:       func(outFile string) []string { return []string{"status", "--help", "-o", outFile} },
			wantCode:   0,
			wantStdout: "Usage: omni status",
		},
		{
			name:     "quota with -o",
			args:     func(outFile string) []string { return []string{"quota", "-o", outFile} },
			wantCode: 2,
		},
		{
			name:     "quota with -o before --help",
			args:     func(outFile string) []string { return []string{"quota", "-o", outFile, "--help"} },
			wantCode: 2,
		},
		{
			name:       "quota with --help before -o",
			args:       func(outFile string) []string { return []string{"quota", "--help", "-o", outFile} },
			wantCode:   0,
			wantStdout: "Usage: omni quota",
		},
		{
			name:     "models with -o",
			args:     func(outFile string) []string { return []string{"models", "-o", outFile} },
			wantCode: 2,
		},
		{
			name:     "models with -o before --help",
			args:     func(outFile string) []string { return []string{"models", "-o", outFile, "--help"} },
			wantCode: 2,
		},
		{
			name:       "models with --help before -o",
			args:       func(outFile string) []string { return []string{"models", "--help", "-o", outFile} },
			wantCode:   0,
			wantStdout: "Usage: omni models",
		},
		{
			name:       "unknown command with -o",
			args:       func(outFile string) []string { return []string{"bogus-cmd", "-o", outFile} },
			wantCode:   2,
			wantStderr: `unknown command "bogus-cmd"`,
		},
		{
			name:       "unknown command with --help and -o",
			args:       func(outFile string) []string { return []string{"bogus-cmd", "--help", "-o", outFile} },
			wantCode:   2,
			wantStderr: `unknown command "bogus-cmd"`,
		},
		{
			name:       "unknown command with invalid flag and -o",
			args:       func(outFile string) []string { return []string{"bogus-cmd", "-o", outFile, "--no-such-flag"} },
			wantCode:   2,
			wantStderr: `unknown command "bogus-cmd"`,
		},
		{
			name:     "run invalid flag with -o",
			args:     func(outFile string) []string { return []string{"run", "-o", outFile, "--no-such-flag"} },
			wantCode: 2,
		},
		{
			name:     "route invalid flag with --output-file",
			args:     func(outFile string) []string { return []string{"route", "--output-file=" + outFile, "--no-such-flag"} },
			wantCode: 2,
		},
		{
			name:       "review --help with -o",
			args:       func(outFile string) []string { return []string{"review", "-o", outFile, "--help"} },
			wantCode:   0,
			wantStdout: "Usage: omni review",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			outFile := filepath.Join(dir, "existing.json")
			if err := os.WriteFile(outFile, []byte(sentinel), 0600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), tc.args(outFile), strings.NewReader(""), &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("runMain() = %d, want %d; stdout=%q stderr=%q", code, tc.wantCode, stdout.String(), stderr.String())
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Fatalf("stdout = %q, want substring %q", stdout.String(), tc.wantStdout)
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Fatalf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
			}
			got, err := os.ReadFile(outFile)
			if err != nil {
				t.Fatalf("existing.json was deleted or unreadable: %v", err)
			}
			if string(got) != sentinel {
				t.Fatalf("existing.json = %q, want %q", string(got), sentinel)
			}
		})
	}
}

func TestModelsSyncHeldLockCancellation(t *testing.T) {
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	modelsPath := filepath.Join(dir, "models.json")
	const sentinel = "{\n  \"sentinel\": true\n}\n"
	if err := os.WriteFile(modelsPath, []byte(sentinel), 0600); err != nil {
		t.Fatal(err)
	}

	lockFile, err := os.OpenFile(modelsPath+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = lockFile.Close()
		t.Fatalf("acquire test lock: %v", err)
	}
	lockReleased := false
	defer func() {
		if !lockReleased {
			_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
			_ = lockFile.Close()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	type syncResult struct {
		code   int
		stdout string
		stderr string
	}
	resultCh := make(chan syncResult, 1)
	go func() {
		var stdout, stderr bytes.Buffer
		code := runMain(ctx, []string{"models", "sync", "--models-file", modelsPath, "--quota-file", quotaPath}, strings.NewReader(""), &stdout, &stderr)
		resultCh <- syncResult{
			code:   code,
			stdout: stdout.String(),
			stderr: stderr.String(),
		}
	}()

	var res syncResult
	select {
	case res = <-resultCh:
	case <-time.After(2 * time.Second):
		if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN); err != nil {
			t.Logf("unlock test lock after timeout: %v", err)
		}
		if err := lockFile.Close(); err != nil {
			t.Logf("close test lock after timeout: %v", err)
		}
		lockReleased = true
		res = <-resultCh
		t.Fatalf("runMain did not cancel promptly while lock was held (returned code=%d stdout=%q stderr=%q)", res.code, res.stdout, res.stderr)
	}

	wantCode := proc.CancellationCode(ctx)
	if res.code != wantCode {
		t.Fatalf("runMain() = %d, want %d; stdout=%q stderr=%q", res.code, wantCode, res.stdout, res.stderr)
	}

	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatalf("unlock test lock: %v", err)
	}
	if err := lockFile.Close(); err != nil {
		t.Fatalf("close test lock: %v", err)
	}
	lockReleased = true

	got, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatalf("read models.json: %v", err)
	}
	if string(got) != sentinel {
		t.Fatalf("models.json = %q, want %q", string(got), sentinel)
	}
}

func TestModelsSyncPolicyPreservationAndForce(t *testing.T) {
	defaults := provider.DefaultModelConfig()

	customConfig := func() provider.ModelConfig {
		cfg := provider.DefaultModelConfig()
		cfg.Providers = []string{"codex", "claude"}
		cfg.DisabledProviders = []string{"agy"}
		cfg.BalanceRoles = []string{"builder", "review"}
		cfg.RoutingPriors = map[string]map[string]map[string]int{
			"coding": {"complex": {"codex": 40, "claude": 20}},
		}
		cfg.PairingPreference = map[string][]string{
			"claude": {"codex", "agy"},
		}
		cfg.Roles.Builder = []string{"codex", "claude"}
		cfg.Roles.Critic = []string{"claude"}
		cfg.Tiers["balanced"]["claude"] = "claude-opus-5-5"
		cfg.Tiers["custom"] = map[string]string{"codex": "gpt-6.2-astra"}

		claudePM := cfg.ProviderModels["claude"]
		claudePM.DefaultModel = "claude-opus-5-5"
		claudePM.AllowedModels = []string{"claude-opus-5-5", "claude-sonnet-5-5"}
		claudePM.RoleTiers = map[string]map[string]string{
			"critic": {"balanced": "claude-opus-5-5"},
		}
		claudePM.Aliases = map[string]string{
			"my-custom-alias": "claude-opus-5-5",
		}
		cfg.ProviderModels["claude"] = claudePM
		// Remove agy from provider_models to verify sync re-adds missing default providers.
		delete(cfg.ProviderModels, "agy")
		return cfg
	}

	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
		check    func(t *testing.T, modelsPath, stdout, stderr string)
	}{
		{
			name:     "sync without force preserves live overrides and fills missing defaults",
			args:     []string{"models", "sync"},
			wantCode: 0,
			check: func(t *testing.T, modelsPath, _, _ string) {
				got, err := provider.LoadModelConfig(modelsPath)
				if err != nil {
					t.Fatalf("LoadModelConfig: %v", err)
				}
				if !slices.Equal(got.Providers, []string{"codex", "claude"}) {
					t.Fatalf("Providers = %v, want [codex claude]", got.Providers)
				}
				if !slices.Equal(got.Roles.Builder, []string{"codex", "claude"}) {
					t.Fatalf("Roles.Builder = %v, want [codex claude]", got.Roles.Builder)
				}
				if !slices.Equal(got.Roles.Critic, []string{"claude"}) {
					t.Fatalf("Roles.Critic = %v, want [claude]", got.Roles.Critic)
				}
				if got.Tiers["balanced"]["claude"] != "claude-opus-5-5" {
					t.Fatalf("Tiers[balanced][claude] = %q, want claude-opus-5-5", got.Tiers["balanced"]["claude"])
				}
				if got.Tiers["custom"]["codex"] != "gpt-6.2-astra" {
					t.Fatalf("Tiers[custom][codex] = %q, want gpt-6.2-astra", got.Tiers["custom"]["codex"])
				}
				if got.Tiers["fast"]["codex"] != defaults.Tiers["fast"]["codex"] {
					t.Fatalf("Tiers[fast][codex] = %q, want %q", got.Tiers["fast"]["codex"], defaults.Tiers["fast"]["codex"])
				}
				claudePM := got.ProviderModels["claude"]
				if claudePM.DefaultModel != "claude-opus-5-5" {
					t.Fatalf("claude.DefaultModel = %q, want claude-opus-5-5", claudePM.DefaultModel)
				}
				if !slices.Equal(claudePM.AllowedModels, []string{"claude-opus-5-5", "claude-sonnet-5-5"}) {
					t.Fatalf("claude.AllowedModels = %v, want [claude-opus-5-5 claude-sonnet-5-5]", claudePM.AllowedModels)
				}
				if claudePM.RoleTiers["critic"]["balanced"] != "claude-opus-5-5" {
					t.Fatalf("claude.RoleTiers[critic][balanced] = %q, want claude-opus-5-5", claudePM.RoleTiers["critic"]["balanced"])
				}
				if claudePM.Aliases["my-custom-alias"] != "claude-opus-5-5" {
					t.Fatalf("claude.Aliases[my-custom-alias] = %q, want claude-opus-5-5", claudePM.Aliases["my-custom-alias"])
				}
				if claudePM.Aliases["sonnet"] != defaults.ProviderModels["claude"].Aliases["sonnet"] {
					t.Fatalf("claude.Aliases[sonnet] = %q, want %q", claudePM.Aliases["sonnet"], defaults.ProviderModels["claude"].Aliases["sonnet"])
				}
				if _, ok := got.ProviderModels["agy"]; !ok {
					t.Fatalf("expected missing default provider agy to be restored in ProviderModels")
				}
				if !slices.Equal(got.DisabledProviders, []string{"agy"}) {
					t.Fatalf("DisabledProviders = %v, want [agy]", got.DisabledProviders)
				}
				if !slices.Equal(got.BalanceRoles, []string{"builder", "review"}) {
					t.Fatalf("BalanceRoles = %v, want [builder review]", got.BalanceRoles)
				}
				if got.RoutingPriors["coding"]["complex"]["codex"] != 40 {
					t.Fatalf("RoutingPriors[coding][complex][codex] = %d, want 40", got.RoutingPriors["coding"]["complex"]["codex"])
				}
				if !slices.Equal(got.PairingPreference["claude"], []string{"codex", "agy"}) {
					t.Fatalf("PairingPreference[claude] = %v, want [codex agy]", got.PairingPreference["claude"])
				}
			},
		},
		{
			name:     "sync with force resets roles tiers and provider_models while preserving routing",
			args:     []string{"models", "sync", "--force"},
			wantCode: 0,
			check: func(t *testing.T, modelsPath, _, _ string) {
				got, err := provider.LoadModelConfig(modelsPath)
				if err != nil {
					t.Fatalf("LoadModelConfig: %v", err)
				}
				if !slices.Equal(got.Providers, defaults.Providers) {
					t.Fatalf("Providers = %v, want %v", got.Providers, defaults.Providers)
				}
				if !slices.Equal(got.Roles.Builder, defaults.Roles.Builder) {
					t.Fatalf("Roles.Builder = %v, want %v", got.Roles.Builder, defaults.Roles.Builder)
				}
				if !slices.Equal(got.Roles.Critic, defaults.Roles.Critic) {
					t.Fatalf("Roles.Critic = %v, want %v", got.Roles.Critic, defaults.Roles.Critic)
				}
				if got.Tiers["balanced"]["claude"] != defaults.Tiers["balanced"]["claude"] {
					t.Fatalf("Tiers[balanced][claude] = %q, want %q", got.Tiers["balanced"]["claude"], defaults.Tiers["balanced"]["claude"])
				}
				if _, hasCustomTier := got.Tiers["custom"]; hasCustomTier {
					t.Fatalf("expected custom tier to be reset by --force, got %v", got.Tiers["custom"])
				}
				claudePM := got.ProviderModels["claude"]
				if claudePM.DefaultModel != defaults.ProviderModels["claude"].DefaultModel {
					t.Fatalf("claude.DefaultModel = %q, want %q", claudePM.DefaultModel, defaults.ProviderModels["claude"].DefaultModel)
				}
				if _, hasCustomAlias := claudePM.Aliases["my-custom-alias"]; hasCustomAlias {
					t.Fatalf("expected custom alias to be reset by --force")
				}
				if len(claudePM.RoleTiers) != 0 {
					t.Fatalf("expected RoleTiers to be reset by --force, got %v", claudePM.RoleTiers)
				}
				if !slices.Equal(got.DisabledProviders, []string{"agy"}) {
					t.Fatalf("DisabledProviders = %v, want [agy]", got.DisabledProviders)
				}
				if !slices.Equal(got.BalanceRoles, []string{"builder", "review"}) {
					t.Fatalf("BalanceRoles = %v, want [builder review]", got.BalanceRoles)
				}
				if got.RoutingPriors["coding"]["complex"]["codex"] != 40 {
					t.Fatalf("RoutingPriors[coding][complex][codex] = %d, want 40", got.RoutingPriors["coding"]["complex"]["codex"])
				}
				if !slices.Equal(got.PairingPreference["claude"], []string{"codex", "agy"}) {
					t.Fatalf("PairingPreference[claude] = %v, want [codex agy]", got.PairingPreference["claude"])
				}
			},
		},
		{
			name:     "status with force fails with exit 2",
			args:     []string{"models", "status", "--force"},
			wantCode: 2,
			check: func(t *testing.T, _, stdout, stderr string) {
				combined := stdout + stderr
				if !strings.Contains(combined, "--force") {
					t.Fatalf("output = %q, want error mentioning --force", combined)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			modelsPath := filepath.Join(dir, "models.json")
			data, err := json.MarshalIndent(customConfig(), "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(modelsPath, data, 0600); err != nil {
				t.Fatal(err)
			}

			args := append(append([]string{}, tc.args...), "--models-file", modelsPath)
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("runMain(%v) = %d, want %d; stdout=%q stderr=%q", args, code, tc.wantCode, stdout.String(), stderr.String())
			}
			tc.check(t, modelsPath, stdout.String(), stderr.String())
		})
	}
}

func TestPersistedModelConfigJSONTags(t *testing.T) {
	var compare func(reflect.Type, reflect.Type)
	compare = func(got, want reflect.Type) {
		for got.Kind() == reflect.Pointer || got.Kind() == reflect.Map {
			got = got.Elem()
		}
		for want.Kind() == reflect.Pointer || want.Kind() == reflect.Map {
			want = want.Elem()
		}
		if want.Kind() != reflect.Struct {
			return
		}
		if got.Kind() != reflect.Struct {
			t.Errorf("%v must be a struct to match %v", got, want)
			return
		}
		if got.NumField() != want.NumField() {
			t.Errorf("%v has %d fields, want %d", got, got.NumField(), want.NumField())
		}
		for i := 0; i < want.NumField(); i++ {
			field := want.Field(i)
			persisted, ok := got.FieldByName(field.Name)
			if !ok {
				t.Errorf("%v missing field %s", got, field.Name)
				continue
			}
			gotTag, _, _ := strings.Cut(persisted.Tag.Get("json"), ",")
			wantTag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
			if gotTag != wantTag {
				t.Errorf("%v.%s JSON name = %q, want %q", got, field.Name, gotTag, wantTag)
			}
			compare(persisted.Type, field.Type)
		}
	}
	compare(reflect.TypeFor[persistedModelConfig](), reflect.TypeFor[provider.ModelConfig]())
}

func TestModelsSyncWritesOnlyOverrides(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "disabled provider only",
			raw:  `{"disabled_providers":["agy"]}`,
			want: `{"disabled_providers":["agy"]}`,
		},
		{
			name: "custom overrides alongside built-in values",
			raw: `{
				"providers": [],
				"disabled_providers": ["agy"],
				"tiers": {
					"balanced": {"claude":"claude-opus-5-5","codex":"gpt-6.2-sol"},
					"custom": {"codex":"gpt-6.2-astra"}
				},
				"roles": {"builder":["codex"],"critic":[],"review":["claude","codex","agy"]},
				"provider_models": {
					"agy": {"role_allowed_prefixes":{"critic":null,"review":["gemini-4-neon-"],"dual":[]}},
					"claude": {
						"default_model":"claude-opus-5-5",
						"allowed_models":[],
						"allowed_prefixes":[],
						"role_tiers":{"critic":{"balanced":"claude-opus-5-5"}},
						"aliases":{"sonnet":"claude-sonnet-5-6","custom-opus":"claude-opus-5-5"}
					},
					"codex": {"default_model":"gpt-6.2-sol"}
				},
				"routing_priors":{"coding":{"complex":{"codex":40}}},
				"pairing_preference":{"claude":["codex"]},
				"balance_roles":["review"]
			}`,
			want: `{
				"providers": [],
				"disabled_providers": ["agy"],
				"tiers": {
					"balanced": {"claude":"claude-opus-5-5"},
					"custom": {"codex":"gpt-6.2-astra"}
				},
				"roles": {"builder":["codex"],"critic":[]},
				"provider_models": {
					"agy": {"role_allowed_prefixes":{"critic":null,"dual":[]}},
					"claude": {
						"default_model":"claude-opus-5-5",
						"allowed_models":[],
						"allowed_prefixes":[],
						"role_tiers":{"critic":{"balanced":"claude-opus-5-5"}},
						"aliases":{"custom-opus":"claude-opus-5-5"}
					}
				},
				"routing_priors":{"coding":{"complex":{"codex":40}}},
				"pairing_preference":{"claude":["codex"]},
				"balance_roles":["review"]
			}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modelsPath := filepath.Join(t.TempDir(), "models.json")
			if err := os.WriteFile(modelsPath, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			before, err := provider.LoadModelConfig(modelsPath)
			if err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr := cli(t, "models", "sync", "--models-file", modelsPath)
			if code != 0 {
				t.Fatalf("models sync exit = %d, want 0: %s%s", code, stdout, stderr)
			}
			written, err := os.ReadFile(modelsPath)
			if err != nil {
				t.Fatal(err)
			}
			var got, want map[string]any
			if err := json.Unmarshal(written, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("synced JSON = %s, want %s", written, tc.want)
			}
			reloaded, err := provider.LoadModelConfig(modelsPath)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(reloaded, before) {
				t.Errorf("reloaded config = %+v, want %+v", reloaded, before)
			}
			var effective provider.ModelConfig
			if err := json.Unmarshal([]byte(stdout), &effective); err != nil {
				t.Fatal(err)
			}
			defaults := provider.DefaultModelConfig()
			if effective.Tiers["fast"]["codex"] != defaults.Tiers["fast"]["codex"] ||
				!slices.Equal(effective.Roles.Research, defaults.Roles.Research) ||
				effective.ProviderModels["codex"].DefaultModel != defaults.ProviderModels["codex"].DefaultModel {
				t.Errorf("stdout missing effective defaults: %s", stdout)
			}
		})
	}
}

func TestModelsSyncForceRecoversAmbiguousAlias(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	data := []byte(`{
		"provider_models": {
			"claude": {"aliases": {"shared-alias": "claude-sonnet-5-5"}},
			"codex": {"aliases": {"shared-alias": "gpt-6.2-sol"}}
		},
		"disabled_providers": [" AGY ", "agy", ""],
		"routing_priors": {"coding": {"complex": {"codex": 40}}},
		"pairing_preference": {"claude": ["codex"]},
		"balance_roles": [" Reviewer ", "review", "runner", "invalid", "synthesis"]
	}`)
	if err := os.WriteFile(modelsPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"models", "sync", "--models-file", modelsPath}
	code, stdout, stderr := cli(t, args...)
	if code != 2 || !strings.Contains(stdout+stderr, "ambiguous exact match") {
		t.Fatalf("models sync exit = %d, want 2 for ambiguous alias: %s%s", code, stdout, stderr)
	}
	code, stdout, stderr = cli(t, append(args, "--force")...)
	if code != 0 {
		t.Fatalf("models sync --force exit = %d, want 0: %s%s", code, stdout, stderr)
	}
	got, err := provider.LoadModelConfig(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	want := provider.DefaultModelConfig()
	want.DisabledProviders = []string{"agy"}
	want.RoutingPriors = map[string]map[string]map[string]int{"coding": {"complex": {"codex": 40}}}
	want.PairingPreference = map[string][]string{"claude": {"codex"}}
	want.BalanceRoles = []string{"review", "dual"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("synced config = %+v, want %+v", got, want)
	}
	written, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{stdout, string(written)} {
		var raw provider.ModelConfig
		if err := json.Unmarshal([]byte(data), &raw); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(raw.DisabledProviders, want.DisabledProviders) || !slices.Equal(raw.BalanceRoles, want.BalanceRoles) {
			t.Errorf("force sync wrote disabled_providers = %v and balance_roles = %v, want %v and %v",
				raw.DisabledProviders, raw.BalanceRoles, want.DisabledProviders, want.BalanceRoles)
		}
	}
}

func TestModelsSyncPreservesEmptyOverridesAndNullDeletions(t *testing.T) {
	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "models.json")
	raw := `{
  "roles": {
    "critic": []
  },
  "provider_models": {
    "claude": {
      "allowed_models": []
    },
    "agy": {
      "role_allowed_prefixes": {
        "critic": null
      }
    }
  }
}
`
	if err := os.WriteFile(modelsPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"models", "sync", "--models-file", modelsPath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("models sync exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	written, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", modelsPath, err)
	}
	stdoutModelsPath := filepath.Join(dir, "stdout-models.json")
	if err := os.WriteFile(stdoutModelsPath, stdout.Bytes(), 0600); err != nil {
		t.Fatalf("WriteFile(%s): %v", stdoutModelsPath, err)
	}

	for _, tc := range []struct {
		name string
		raw  []byte
		path string
	}{
		{name: "disk", raw: written, path: modelsPath},
		{name: "stdout", raw: stdout.Bytes(), path: stdoutModelsPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal(tc.raw, &doc); err != nil {
				t.Fatalf("Unmarshal %s models.json: %v", tc.name, err)
			}
			rolesMap, ok := doc["roles"].(map[string]any)
			if !ok {
				t.Fatalf("%s roles = %T, want map", tc.name, doc["roles"])
			}
			criticRole, ok := rolesMap["critic"].([]any)
			if !ok || len(criticRole) != 0 {
				t.Fatalf("%s roles.critic = %#v, want empty array []", tc.name, rolesMap["critic"])
			}

			pmMap, ok := doc["provider_models"].(map[string]any)
			if !ok {
				t.Fatalf("%s provider_models = %T, want map", tc.name, doc["provider_models"])
			}
			claudeMap, ok := pmMap["claude"].(map[string]any)
			if !ok {
				t.Fatalf("%s provider_models.claude = %T, want map", tc.name, pmMap["claude"])
			}
			allowedModels, hasAllowedModels := claudeMap["allowed_models"]
			if !hasAllowedModels {
				t.Fatalf("%s provider_models.claude missing allowed_models: %#v", tc.name, claudeMap)
			}
			if amSlice, ok := allowedModels.([]any); !ok || len(amSlice) != 0 {
				t.Fatalf("%s provider_models.claude.allowed_models = %#v, want empty array []", tc.name, allowedModels)
			}

			agyMap, ok := pmMap["agy"].(map[string]any)
			if !ok {
				t.Fatalf("%s provider_models.agy = %T, want map", tc.name, pmMap["agy"])
			}
			rapMap, ok := agyMap["role_allowed_prefixes"].(map[string]any)
			if !ok {
				t.Fatalf("%s provider_models.agy.role_allowed_prefixes = %T, want map", tc.name, agyMap["role_allowed_prefixes"])
			}
			criticPrefix, hasCriticPrefix := rapMap["critic"]
			var reloaded provider.ModelConfig
			if tc.name == "disk" {
				if !hasCriticPrefix || criticPrefix != nil {
					t.Fatalf("%s provider_models.agy.role_allowed_prefixes.critic = %#v (present=%v), want explicit null", tc.name, criticPrefix, hasCriticPrefix)
				}
				var loadErr error
				reloaded, loadErr = provider.LoadModelConfig(tc.path)
				if loadErr != nil {
					t.Fatalf("LoadModelConfig(%s) after sync: %v", tc.name, loadErr)
				}
			} else {
				if hasCriticPrefix {
					t.Fatalf("%s provider_models.agy.role_allowed_prefixes.critic = %#v, want omitted in stdout", tc.name, criticPrefix)
				}
				if err := json.Unmarshal(tc.raw, &reloaded); err != nil {
					t.Fatalf("Unmarshal(%s) after sync: %v", tc.name, err)
				}
			}
			if reloaded.Roles.Critic == nil || len(reloaded.Roles.Critic) != 0 {
				t.Fatalf("reloaded %s Roles.Critic = %#v, want non-nil empty slice", tc.name, reloaded.Roles.Critic)
			}
			if reloaded.ProviderModels["claude"].AllowedModels == nil || len(reloaded.ProviderModels["claude"].AllowedModels) != 0 {
				t.Fatalf("reloaded %s claude.AllowedModels = %#v, want non-nil empty slice", tc.name, reloaded.ProviderModels["claude"].AllowedModels)
			}
			if _, hasCritic := reloaded.ProviderModels["agy"].RoleAllowedPrefixes["critic"]; hasCritic {
				t.Fatalf("reloaded %s agy.RoleAllowedPrefixes still has critic restriction: %#v", tc.name, reloaded.ProviderModels["agy"].RoleAllowedPrefixes)
			}
			if len(reloaded.ProviderModels["agy"].RoleAllowedPrefixes["review"]) == 0 {
				t.Fatalf("expected reloaded %s agy.RoleAllowedPrefixes[review] default to remain intact, got %#v", tc.name, reloaded.ProviderModels["agy"].RoleAllowedPrefixes)
			}
		})
	}
}

func TestModelsSyncMissingFileWritesEmptyOverridesAndOutputsDefaults(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	code, stdout, stderr := cli(t, "models", "sync", "--models-file", modelsPath)
	if code != 0 {
		t.Fatalf("models sync on missing file exit = %d, want 0: %s%s", code, stdout, stderr)
	}
	raw, err := os.ReadFile(modelsPath)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", modelsPath, err)
	}
	if strings.TrimSpace(string(raw)) != "{}" {
		t.Fatalf("disk content = %q, want {}", strings.TrimSpace(string(raw)))
	}

	var outCfg provider.ModelConfig
	if err := json.Unmarshal([]byte(stdout), &outCfg); err != nil {
		t.Fatalf("Unmarshal stdout: %v\nstdout=%s", err, stdout)
	}
	defaults := provider.DefaultModelConfig()
	if !slices.Equal(outCfg.Providers, defaults.Providers) {
		t.Fatalf("stdout Providers = %v, want %v", outCfg.Providers, defaults.Providers)
	}
	if outCfg.Tiers["balanced"]["agy"] != defaults.Tiers["balanced"]["agy"] {
		t.Fatalf("stdout Tiers[balanced][agy] = %q, want %q", outCfg.Tiers["balanced"]["agy"], defaults.Tiers["balanced"]["agy"])
	}
}

func TestModelsSyncStdoutOmitsDeletedRoleKeysForDirectUnmarshal(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	raw := `{"provider_models":{"agy":{"role_allowed_prefixes":{"critic":null,"dual":[]}}}}`
	if err := os.WriteFile(modelsPath, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := cli(t, "models", "sync", "--models-file", modelsPath)
	if code != 0 {
		t.Fatalf("models sync exit = %d, want 0: %s%s", code, stdout, stderr)
	}

	loaded, err := provider.LoadModelConfig(modelsPath)
	if err != nil {
		t.Fatalf("LoadModelConfig: %v", err)
	}
	var unmarshaled provider.ModelConfig
	if err := json.Unmarshal([]byte(stdout), &unmarshaled); err != nil {
		t.Fatalf("Unmarshal stdout: %v\nstdout=%s", err, stdout)
	}

	want := loaded.RoleAllowsModel("critic", "agy", "gemini-helium-medium")
	got := unmarshaled.RoleAllowsModel("critic", "agy", "gemini-helium-medium")
	if got != want {
		t.Fatalf("unmarshaled.RoleAllowsModel(critic, agy, gemini-helium-medium) = %v, want %v (loaded)", got, want)
	}
	if !got {
		t.Fatalf("expected unmarshaled config to allow agy critic after null deletion, got false")
	}
	if unmarshaled.RoleAllowsModel("dual", "agy", "gemini-helium-medium") {
		t.Fatalf("expected explicit empty slice dual: [] to remain restrictive in stdout")
	}
}

func TestModelsSyncPreservesRoleFallbackProviders(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "normal sync", args: []string{"models", "sync"}},
		{name: "force sync", args: []string{"models", "sync", "--force"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modelsPath := filepath.Join(t.TempDir(), "models.json")
			cfg := provider.DefaultModelConfig()
			cfg.RoleFallbackProviders = map[string][]string{
				"critic": {"claude"},
			}
			data, err := json.MarshalIndent(cfg, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(modelsPath, data, 0600); err != nil {
				t.Fatal(err)
			}

			args := append(tc.args, "--models-file", modelsPath)
			code, stdout, stderr := cli(t, args...)
			if code != 0 {
				t.Fatalf("models sync exit = %d, want 0: %s%s", code, stdout, stderr)
			}

			reloaded, err := provider.LoadModelConfig(modelsPath)
			if err != nil {
				t.Fatalf("LoadModelConfig: %v", err)
			}
			if got := reloaded.RoleFallbackProviders["critic"]; !slices.Equal(got, []string{"claude"}) {
				t.Fatalf("RoleFallbackProviders[critic] = %v, want [claude]", got)
			}
		})
	}
}

func TestModelsSyncForceRejectsCustomFallbackProvider(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := provider.DefaultModelConfig()
	cfg.Providers = append(cfg.Providers, "custom-prov")
	cfg.RoleFallbackProviders = map[string][]string{
		"critic": {"custom-prov"},
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsPath, data, 0600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := cli(t, "models", "sync", "--force", "--models-file", modelsPath)
	if code != 2 {
		t.Fatalf("models sync --force exit = %d, want 2: %s%s", code, stdout, stderr)
	}
	combined := stdout + stderr
	if !strings.Contains(combined, "custom-prov") {
		t.Fatalf("output = %q, want error mentioning custom-prov", combined)
	}

	reloaded, err := provider.LoadModelConfig(modelsPath)
	if err != nil {
		t.Fatalf("LoadModelConfig after rejected --force: %v", err)
	}
	if got := reloaded.RoleFallbackProviders["critic"]; !slices.Equal(got, []string{"custom-prov"}) {
		t.Fatalf("RoleFallbackProviders[critic] = %v, want [custom-prov]", got)
	}
}

func writeFakeCLI(t *testing.T, dir, name, body string) string {
	t.Helper()
	f, err := os.CreateTemp(dir, "."+name+"-tmp-*")
	if err != nil {
		t.Fatalf("CreateTemp(%s): %v", name, err)
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.WriteString("#!/bin/sh\n" + body + "\n"); err != nil {
		_ = f.Close()
		t.Fatalf("WriteString(%s): %v", name, err)
	}
	if err := f.Chmod(0o755); err != nil {
		_ = f.Close()
		t.Fatalf("Chmod(%s): %v", name, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		t.Fatalf("Sync(%s): %v", name, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close(%s): %v", name, err)
	}
	dst := filepath.Join(dir, name)
	if err := os.Rename(tmp, dst); err != nil {
		t.Fatalf("Rename(%s): %v", name, err)
	}
	cleanup = false
	return dst
}

func TestStatusCLIProbes(t *testing.T) {
	dir := t.TempDir()
	binDir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	modelsPath := filepath.Join(dir, "models.json")
	probeMarker := filepath.Join(dir, "disabled-probed")

	claudePath := writeFakeCLI(t, binDir, "claude", `echo "claude 2.1.0"`)
	codexPath := writeFakeCLI(t, binDir, "codex", `echo "version check failed" >&2
exit 1`)
	// Disabled provider binary exists on PATH and records if it is ever invoked.
	writeFakeCLI(t, binDir, "disabled-cli", `echo probed > "`+probeMarker+`"
echo "disabled-cli 0.0.1"`)
	// Note: "agy" is intentionally absent from binDir.

	cfg := provider.DefaultModelConfig()
	cfg.Providers = []string{"claude", "codex", "agy"}
	cfg.DisabledProviders = []string{"disabled-cli"}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsPath, data, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir)

	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"status", "--models-file", modelsPath, "--quota-file", quotaPath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("status exit = %d, want 0; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}

	var raw map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal status raw: %v\n%s", err, stdout.String())
	}
	for _, key := range []string{"models_file", "providers", "disabled_providers", "tiers", "clis"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("status JSON missing key %q: %s", key, stdout.String())
		}
	}

	var report struct {
		CLIs map[string]CLIStatus `json:"clis"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal status clis: %v", err)
	}

	gotClaude, ok := report.CLIs["claude"]
	if !ok {
		t.Fatalf("missing claude in clis: %+v", report.CLIs)
	}
	if !gotClaude.Available || gotClaude.Disabled || gotClaude.Path != claudePath || gotClaude.Version != "claude 2.1.0" || gotClaude.Hint != "" {
		t.Fatalf("claude status = %+v, want available path=%q version=%q", gotClaude, claudePath, "claude 2.1.0")
	}

	gotCodex, ok := report.CLIs["codex"]
	if !ok {
		t.Fatalf("missing codex in clis: %+v", report.CLIs)
	}
	if !gotCodex.Available || gotCodex.Disabled || gotCodex.Path != codexPath || gotCodex.Version != "" || gotCodex.Hint != "" {
		t.Fatalf("codex status = %+v, want available path=%q empty version", gotCodex, codexPath)
	}

	gotAGY, ok := report.CLIs["agy"]
	if !ok {
		t.Fatalf("missing agy in clis: %+v", report.CLIs)
	}
	if gotAGY.Available || gotAGY.Disabled || gotAGY.Path != "" || gotAGY.Version != "" || gotAGY.Hint == "" {
		t.Fatalf("agy status = %+v, want unavailable with non-empty hint", gotAGY)
	}

	gotDisabled, ok := report.CLIs["disabled-cli"]
	if !ok {
		t.Fatalf("missing disabled-cli in clis: %+v", report.CLIs)
	}
	if gotDisabled.Available || !gotDisabled.Disabled || gotDisabled.Path != "" || gotDisabled.Version != "" || gotDisabled.Hint != "" {
		t.Fatalf("disabled-cli status = %+v, want disabled=true available=false", gotDisabled)
	}
	if _, err := os.Stat(probeMarker); !os.IsNotExist(err) {
		t.Fatalf("disabled provider binary was probed (marker %s exists, err=%v)", probeMarker, err)
	}
}

func TestStatusDoesNotExecuteUnknownProvider(t *testing.T) {
	for _, tc := range []struct{ name, provider string }{
		{"relative path", "tools/helper"},
		{"bare name on PATH", "helper"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			toolsDir := filepath.Join(dir, "tools")
			if err := os.Mkdir(toolsDir, 0o700); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(dir, "probed")
			writeFakeCLI(t, toolsDir, "helper", `echo probed > "`+marker+`"`)
			modelsPath := filepath.Join(dir, "models.json")
			cfg := provider.DefaultModelConfig()
			cfg.Providers = []string{tc.provider}
			data, err := json.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(modelsPath, data, 0o600); err != nil {
				t.Fatal(err)
			}
			// A relative name survives provider-name lowercasing of temp paths.
			t.Chdir(dir)
			t.Setenv("PATH", toolsDir)

			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), []string{"status", "--models-file", modelsPath, "--quota-file", filepath.Join(dir, "quota.json")}, strings.NewReader(""), &stdout, &stderr)
			if code != 0 {
				t.Fatalf("status exit = %d; stdout=%s stderr=%s", code, stdout.String(), stderr.String())
			}
			var report struct {
				CLIs map[string]CLIStatus `json:"clis"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
				t.Fatal(err)
			}
			want := CLIStatus{Hint: `unknown provider CLI "` + tc.provider + `"`}
			if got := report.CLIs[tc.provider]; got != want {
				t.Errorf("status = %+v, want %+v", got, want)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Errorf("unknown provider was executed (stat err=%v)", err)
			}
		})
	}
}

func TestModelsSyncClaudeAllowedModelsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "models.json")
	initial := `{
  "provider_models": {
    "claude": {
      "allowed_models": ["claude-opus-5-5"]
    }
  }
}
`
	if err := os.WriteFile(modelsPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"models", "sync", "--models-file", modelsPath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("models sync exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	reloaded, err := provider.LoadModelConfig(modelsPath)
	if err != nil {
		t.Fatalf("LoadModelConfig(%s) after sync: %v", modelsPath, err)
	}
	claudePM := reloaded.ProviderModels["claude"]
	if !slices.Equal(claudePM.AllowedModels, []string{"claude-opus-5-5"}) {
		t.Fatalf("reloaded claude.AllowedModels = %#v, want [claude-opus-5-5]", claudePM.AllowedModels)
	}
	if claudePM.AllowedPrefixes != nil {
		t.Fatalf("reloaded claude.AllowedPrefixes = %#v, want nil", claudePM.AllowedPrefixes)
	}
	if _, err := provider.ResolveClaudeModelWithConfig(&reloaded, "claude-opus-5-5"); err != nil {
		t.Errorf("ResolveClaudeModelWithConfig(claude-opus-5-5) unexpected error: %v", err)
	}
	if _, err := provider.ResolveClaudeModelWithConfig(&reloaded, "claude-sonnet-5-5"); err == nil {
		t.Errorf("ResolveClaudeModelWithConfig(claude-sonnet-5-5) succeeded, want rejection")
	}
}

func TestModelsSyncClaudeAllowedModelsAndDefaultPrefixRoundTrip(t *testing.T) {
	dir := t.TempDir()
	modelsPath := filepath.Join(dir, "models.json")
	initial := `{
  "provider_models": {
    "claude": {
      "allowed_models": ["claude-opus-5-5"],
      "allowed_prefixes": ["claude-"]
    }
  }
}
`
	if err := os.WriteFile(modelsPath, []byte(initial), 0600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	code := runMain(context.Background(), []string{"models", "sync", "--models-file", modelsPath}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("models sync exit = %d, want 0; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	reloaded, err := provider.LoadModelConfig(modelsPath)
	if err != nil {
		t.Fatalf("LoadModelConfig(%s) after sync: %v", modelsPath, err)
	}
	claudePM := reloaded.ProviderModels["claude"]
	if !slices.Equal(claudePM.AllowedModels, []string{"claude-opus-5-5"}) {
		t.Fatalf("reloaded claude.AllowedModels = %#v, want [claude-opus-5-5]", claudePM.AllowedModels)
	}
	if !slices.Equal(claudePM.AllowedPrefixes, []string{"claude-"}) {
		t.Fatalf("reloaded claude.AllowedPrefixes = %#v, want [claude-]", claudePM.AllowedPrefixes)
	}
	if _, err := provider.ResolveClaudeModelWithConfig(&reloaded, "claude-opus-5-5"); err != nil {
		t.Errorf("ResolveClaudeModelWithConfig(claude-opus-5-5) unexpected error: %v", err)
	}
	if _, err := provider.ResolveClaudeModelWithConfig(&reloaded, "claude-sonnet-5-5"); err != nil {
		t.Errorf("ResolveClaudeModelWithConfig(claude-sonnet-5-5) unexpected error: %v", err)
	}
}

func TestModelsDecisionConfigStatusAndForceSync(t *testing.T) {
	path := filepath.Join(t.TempDir(), "models.json")
	contents := `{
		"decision_model":{"enabled":true,"providers":["agy","claude"],"models":{"agy":"gemini-helium-low"},"timeout_seconds":9}
	}`
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	want := &provider.DecisionModelConfig{
		Enabled: true, Providers: []string{"agy", "claude"},
		Models: map[string]string{"agy": "gemini-helium-low"}, TimeoutSeconds: 9,
	}
	for _, args := range [][]string{{"models", "status"}, {"models", "sync"}, {"models", "sync", "--force"}, {"models", "status"}} {
		code, stdout, stderr := cli(t, append(args, "--models-file", path)...)
		if code != 0 {
			t.Fatalf("%v exit = %d: %s%s", args, code, stdout, stderr)
		}
		var got provider.ModelConfig
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.DecisionModel, want) {
			t.Fatalf("%v decision config = %+v, want %+v", args, got.DecisionModel, want)
		}
	}
	reloaded, err := provider.LoadModelConfig(path)
	if err != nil || !reflect.DeepEqual(reloaded.DecisionModel, want) {
		t.Fatalf("reloaded decision config = %+v, err = %v", reloaded.DecisionModel, err)
	}
}

func TestModelsSyncPreservesRoleMinRemainingQuota(t *testing.T) {
	want := map[string]map[string]map[string]float64{
		"builder": {
			"claude": {"seven_day": 0.20},
		},
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "normal sync", args: []string{"models", "sync"}},
		{name: "force sync", args: []string{"models", "sync", "--force"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modelsPath := filepath.Join(t.TempDir(), "models.json")
			cfg := provider.DefaultModelConfig()
			cfg.RoleMinRemainingQuota = want
			data, err := json.MarshalIndent(cfg, "", "  ")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(modelsPath, data, 0600); err != nil {
				t.Fatal(err)
			}

			args := append(tc.args, "--models-file", modelsPath)
			code, stdout, stderr := cli(t, args...)
			if code != 0 {
				t.Fatalf("models sync exit = %d, want 0: %s%s", code, stdout, stderr)
			}

			reloaded, err := provider.LoadModelConfig(modelsPath)
			if err != nil {
				t.Fatalf("LoadModelConfig: %v", err)
			}
			if !reflect.DeepEqual(reloaded.RoleMinRemainingQuota, want) {
				t.Fatalf("RoleMinRemainingQuota = %#v, want %#v", reloaded.RoleMinRemainingQuota, want)
			}
		})
	}
}

func TestModelsSyncForceRejectsCustomRoleMinRemainingQuotaProvider(t *testing.T) {
	modelsPath := filepath.Join(t.TempDir(), "models.json")
	cfg := provider.DefaultModelConfig()
	cfg.Providers = append(cfg.Providers, "custom-prov")
	cfg.RoleMinRemainingQuota = map[string]map[string]map[string]float64{
		"builder": {"custom-prov": {"seven_day": 0.20}},
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modelsPath, data, 0600); err != nil {
		t.Fatal(err)
	}

	code, stdout, stderr := cli(t, "models", "sync", "--force", "--models-file", modelsPath)
	if code != 2 {
		t.Fatalf("models sync --force exit = %d, want 2: %s%s", code, stdout, stderr)
	}
	combined := stdout + stderr
	if !strings.Contains(combined, "custom-prov") {
		t.Fatalf("output = %q, want error mentioning custom-prov", combined)
	}

	reloaded, err := provider.LoadModelConfig(modelsPath)
	if err != nil {
		t.Fatalf("LoadModelConfig after rejected --force: %v", err)
	}
	if !reflect.DeepEqual(reloaded.RoleMinRemainingQuota, cfg.RoleMinRemainingQuota) {
		t.Fatalf("RoleMinRemainingQuota = %#v, want %#v", reloaded.RoleMinRemainingQuota, cfg.RoleMinRemainingQuota)
	}
}

func TestStatusAndQuotaStatusIncludePersistedWindows(t *testing.T) {
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	modelsPath := filepath.Join(dir, "models.json")
	if err := os.WriteFile(modelsPath, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	store := &quota.Store{Path: quotaPath}
	if err := store.RecordWindows(context.Background(), "claude", map[string]quota.Window{
		"seven_day": {Utilization: 0.72, ResetsAt: now.Add(24 * time.Hour)},
	}, now); err != nil {
		t.Fatalf("RecordWindows() error = %v", err)
	}

	code, stdout, stderr := cli(t, "quota", "status", "--quota-file", quotaPath)
	if code != 0 {
		t.Fatalf("quota status exit = %d: %s%s", code, stdout, stderr)
	}
	var quotaOut quota.State
	if err := json.Unmarshal([]byte(stdout), &quotaOut); err != nil {
		t.Fatalf("unmarshal quota status: %v\n%s", err, stdout)
	}
	if got := quotaOut.Windows["claude"]["seven_day"].Utilization; got != 0.72 {
		t.Fatalf("quota status claude/seven_day = %v, want 0.72", got)
	}

	code, stdout, stderr = cli(t, "status", "--quota-file", quotaPath, "--models-file", modelsPath)
	if code != 0 {
		t.Fatalf("status exit = %d: %s%s", code, stdout, stderr)
	}
	var statusOut quota.State
	if err := json.Unmarshal([]byte(stdout), &statusOut); err != nil {
		t.Fatalf("unmarshal status: %v\n%s", err, stdout)
	}
	if got := statusOut.Windows["claude"]["seven_day"].Utilization; got != 0.72 {
		t.Fatalf("status windows[claude][seven_day] = %v, want 0.72", got)
	}
}

func TestModelsSyncForceRejectsDuplicateRoleMinRemainingQuotaKeys(t *testing.T) {
	tests := []struct {
		name string
		raw  string
	}{
		{
			name: "repeated identical role key",
			raw:  `{"role_min_remaining_quota":{"builder":{"claude":{"seven_day":0.20}},"builder":{"codex":{"seven_day":0.10}}}}`,
		},
		{
			name: "normalized role collision",
			raw:  `{"role_min_remaining_quota":{"review":{"claude":{"seven_day":0.20}},"reviewer":{"codex":{"seven_day":0.10}}}}`,
		},
		{
			name: "repeated identical provider key",
			raw:  `{"role_min_remaining_quota":{"builder":{"claude":{"seven_day":0.20},"claude":{"five_hour":0.10}}}}`,
		},
		{
			name: "normalized provider collision",
			raw:  `{"role_min_remaining_quota":{"builder":{"claude":{"seven_day":0.20}," CLAUDE ":{"five_hour":0.10}}}}`,
		},
		{
			name: "repeated identical window key",
			raw:  `{"role_min_remaining_quota":{"builder":{"claude":{"seven_day":0.20,"seven_day":0.05}}}}`,
		},
		{
			name: "normalized window collision",
			raw:  `{"role_min_remaining_quota":{"builder":{"claude":{"seven_day":0.20," SEVEN_DAY ":0.05}}}}`,
		},
		{
			name: "repeated top-level quota field",
			raw:  `{"role_min_remaining_quota":{"builder":{"claude":{"seven_day":0.20}}},"role_min_remaining_quota":{"critic":{"codex":{"seven_day":0.10}}}}`,
		},
		{
			name: "repeated top-level quota field with normalized role collision",
			raw:  `{"role_min_remaining_quota":{"review":{"claude":{"seven_day":0.20}}},"role_min_remaining_quota":{"reviewer":{"codex":{"seven_day":0.10}}}}`,
		},
	}

	for _, mode := range []struct {
		name string
		args []string
	}{
		{name: "normal sync", args: []string{"models", "sync"}},
		{name: "force sync", args: []string{"models", "sync", "--force"}},
	} {
		for _, tc := range tests {
			t.Run(mode.name+"/"+tc.name, func(t *testing.T) {
				modelsPath := filepath.Join(t.TempDir(), "models.json")
				if err := os.WriteFile(modelsPath, []byte(tc.raw), 0600); err != nil {
					t.Fatal(err)
				}

				args := append(append([]string(nil), mode.args...), "--models-file", modelsPath)
				code, stdout, stderr := cli(t, args...)
				if code != 2 {
					t.Fatalf("%s exit = %d, want 2: %s%s", mode.name, code, stdout, stderr)
				}
				combined := stdout + stderr
				if !strings.Contains(combined, "duplicate") {
					t.Fatalf("output = %q, want duplicate key error", combined)
				}

				after, err := os.ReadFile(modelsPath)
				if err != nil {
					t.Fatalf("ReadFile after rejected %s: %v", mode.name, err)
				}
				if string(after) != tc.raw {
					t.Fatalf("models.json modified on rejected %s:\ngot:  %s\nwant: %s", mode.name, string(after), tc.raw)
				}
			})
		}
	}
}

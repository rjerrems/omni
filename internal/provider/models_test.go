package provider

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/rjerrems/omni/internal/quota"
)

func TestLoadModelConfigFile(t *testing.T) {
	dir := t.TempDir()

	// 1. Missing file returns DefaultModelConfig() and nil error
	missingPath := filepath.Join(dir, "missing.json")
	cfg, err := LoadModelConfig(missingPath)
	if err != nil {
		t.Fatalf("LoadModelConfig missing file error: %v", err)
	}
	if !slices.Equal(cfg.Providers, []string{"claude", "codex", "agy"}) {
		t.Fatalf("expected default providers, got: %v", cfg.Providers)
	}

	// 2. Custom tier models, disabled_providers, custom aliases, and enabling agy in roles
	customJSON := `{
		"disabled_providers": ["claude"],
		"tiers": {
			"fast": {
				"agy": "gemini-4-hydrogen-low"
			}
		},
		"roles": {
			"builder": ["agy", "codex"],
			"critic": ["codex", "agy"],
			"review": ["codex", "agy"],
			"dual": ["codex", "agy"]
		},
		"provider_models": {
			"agy": {
				"aliases": {
					"custom-hydrogen": "gemini-4-hydrogen-low"
				}
			}
		}
	}`
	validPath := filepath.Join(dir, "valid.json")
	if err := os.WriteFile(validPath, []byte(customJSON), 0644); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadModelConfig(validPath)
	if err != nil {
		t.Fatalf("LoadModelConfig valid error: %v", err)
	}

	// Verify disabled_providers
	if len(loaded.DisabledProviders) != 1 || loaded.DisabledProviders[0] != "claude" {
		t.Errorf("expected disabled_providers [claude], got %v", loaded.DisabledProviders)
	}
	// claude is disabled, so RoleAllows must return false
	if loaded.RoleAllows("builder", "claude") {
		t.Errorf("claude should be disabled for builder")
	}

	// Verify custom tier model
	if loaded.Tiers["fast"]["agy"] != "gemini-4-hydrogen-low" {
		t.Errorf("expected fast.agy gemini-4-hydrogen-low, got %s", loaded.Tiers["fast"]["agy"])
	}
	// Default balanced agy should still exist from merge
	if loaded.Tiers["balanced"]["agy"] != "gemini-helium-medium" {
		t.Errorf("expected balanced.agy gemini-helium-medium, got %s", loaded.Tiers["balanced"]["agy"])
	}

	// Verify custom alias
	if loaded.ProviderModels["agy"].Aliases["custom-hydrogen"] != "gemini-4-hydrogen-low" {
		t.Errorf("expected custom-hydrogen alias, got %v", loaded.ProviderModels["agy"].Aliases["custom-hydrogen"])
	}
	// Default helium alias should still exist
	if loaded.ProviderModels["agy"].Aliases["helium"] != "gemini-helium-low" {
		t.Errorf("expected default helium alias preserved, got %v", loaded.ProviderModels["agy"].Aliases["helium"])
	}

	// Verify roles enabling agy
	for _, role := range []string{"critic", "review", "dual"} {
		if !loaded.RoleAllows(role, "agy") {
			t.Errorf("expected agy allowed for %s role", role)
		}
	}
	excludedCritic := loaded.ExcludedForRole("critic")
	if slices.Contains(excludedCritic, "agy") {
		t.Errorf("agy should not be excluded from critic, got %v", excludedCritic)
	}
	if !slices.Contains(excludedCritic, "claude") {
		t.Errorf("claude should be excluded from critic (disabled), got %v", excludedCritic)
	}

	// 3. Ambiguous exact match between two providers is rejected
	ambiguousJSON := `{
		"provider_models": {
			"claude": {
				"aliases": {
					"shared-alias": "claude-sonnet-5-5"
				}
			},
			"codex": {
				"aliases": {
					"shared-alias": "gpt-6.1-sol"
				}
			}
		}
	}`
	ambiguousPath := filepath.Join(dir, "ambiguous.json")
	if err := os.WriteFile(ambiguousPath, []byte(ambiguousJSON), 0644); err != nil {
		t.Fatal(err)
	}
	_, err = LoadModelConfig(ambiguousPath)
	if err == nil {
		t.Fatalf("expected error loading config with ambiguous exact match, got nil")
	}
}

func TestLoadModelConfigExplicitEmptySlices(t *testing.T) {
	dir := t.TempDir()

	// Explicit [] clears inherited defaults while absent fields preserve defaults.
	configJSON := `{
		"roles": {
			"review": [],
			"dual": []
		},
		"provider_models": {
			"agy": {
				"default_model": "gemini-4-hydrogen-medium",
				"allowed_models": ["gemini-4-hydrogen-medium"],
				"allowed_prefixes": []
			}
		}
	}`
	path := filepath.Join(dir, "empty-slices.json")
	if err := os.WriteFile(path, []byte(configJSON), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadModelConfig(path)
	if err != nil {
		t.Fatalf("LoadModelConfig error: %v", err)
	}

	if len(cfg.Roles.Review) != 0 {
		t.Errorf("Roles.Review = %v, want empty slice", cfg.Roles.Review)
	}
	if len(cfg.Roles.Dual) != 0 {
		t.Errorf("Roles.Dual = %v, want empty slice", cfg.Roles.Dual)
	}
	if cfg.RoleAllows("review", "claude") || cfg.RoleAllows("review", "codex") {
		t.Errorf("expected review role cleared for all providers")
	}
	// Absent builder and critic roles must retain defaults.
	if !slices.Equal(cfg.Roles.Builder, []string{"claude", "codex", "agy"}) {
		t.Errorf("Roles.Builder = %v, want default [claude codex agy]", cfg.Roles.Builder)
	}
	if !slices.Equal(cfg.Roles.Critic, []string{"claude", "codex", "agy"}) {
		t.Errorf("Roles.Critic = %v, want default [claude codex agy]", cfg.Roles.Critic)
	}

	agyPM := cfg.ProviderModels["agy"]
	if len(agyPM.AllowedPrefixes) != 0 {
		t.Errorf("agy AllowedPrefixes = %v, want empty slice", agyPM.AllowedPrefixes)
	}
	if !slices.Equal(agyPM.AllowedModels, []string{"gemini-4-hydrogen-medium"}) {
		t.Errorf("agy AllowedModels = %v, want [gemini-4-hydrogen-medium]", agyPM.AllowedModels)
	}

	// Also verify explicit empty providers and disabled_providers.
	emptyProvidersJSON := `{
		"providers": [],
		"disabled_providers": []
	}`
	emptyProvPath := filepath.Join(dir, "empty-providers.json")
	if err := os.WriteFile(emptyProvPath, []byte(emptyProvidersJSON), 0644); err != nil {
		t.Fatal(err)
	}
	emptyProvCfg, err := LoadModelConfig(emptyProvPath)
	if err != nil {
		t.Fatalf("LoadModelConfig(empty-providers) error: %v", err)
	}
	if len(emptyProvCfg.Providers) != 0 {
		t.Errorf("Providers = %v, want empty slice", emptyProvCfg.Providers)
	}
	if len(emptyProvCfg.DisabledProviders) != 0 {
		t.Errorf("DisabledProviders = %v, want empty slice", emptyProvCfg.DisabledProviders)
	}
}

func TestResearchRole(t *testing.T) {
	def := DefaultModelConfig()
	if !slices.Equal(def.Roles.Research, []string{"claude", "codex", "agy"}) {
		t.Fatalf("default Roles.Research = %v", def.Roles.Research)
	}
	for _, tc := range []struct {
		name string
		json string
		want []string
	}{
		{"absent keeps default", `{"roles":{"review":["claude"]}}`, []string{"claude", "codex", "agy"}},
		{"custom override", `{"roles":{"research":["codex"]}}`, []string{"codex"}},
		{"explicit empty", `{"roles":{"research":[]}}`, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cfg.json")
			if err := os.WriteFile(path, []byte(tc.json), 0644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadModelConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cfg.Roles.Research, tc.want) {
				t.Fatalf("Roles.Research = %v, want %v", cfg.Roles.Research, tc.want)
			}
			for _, p := range []string{"claude", "codex", "agy"} {
				if got, want := cfg.RoleAllows("research", p), slices.Contains(tc.want, p); got != want {
					t.Errorf("RoleAllows(research, %s) = %v, want %v", p, got, want)
				}
			}
			cp := deepCopyConfig(cfg)
			if !slices.Equal(cp.Roles.Research, cfg.Roles.Research) {
				t.Fatalf("deepCopyConfig Research = %v, want %v", cp.Roles.Research, cfg.Roles.Research)
			}
			if len(cp.Roles.Research) > 0 {
				cp.Roles.Research[0] = "mutated"
				if cfg.Roles.Research[0] == "mutated" {
					t.Fatal("deepCopyConfig shares Research backing array")
				}
			}
		})
	}
}

func TestNormalizeRole(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"reviewer", "review"},
		{"Reviewer", "review"},
		{" REVIEWER ", "review"},
		{"synthesis", "dual"},
		{"Synthesis", "dual"},
		{" SYNTHESIS ", "dual"},
		{"runner", ""},
		{"Runner", ""},
		{" RUNNER ", ""},
		{"", ""},
		{"   ", ""},
		{"builder", "builder"},
		{"Builder", "builder"},
		{"critic", "critic"},
		{"Critic", "critic"},
		{"review", "review"},
		{"dual", "dual"},
		{"unknown", "unknown"},
		{"Custom-Role", "custom-role"},
	}

	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			if got := NormalizeRole(tc.input); got != tc.want {
				t.Errorf("NormalizeRole(%q) = %q, want %q", tc.input, got, tc.want)
			}
		})
	}
}

func TestRoleAllowsModel(t *testing.T) {
	cfg := DefaultModelConfig()

	tests := []struct {
		name     string
		role     string
		provider string
		model    string
		want     bool
	}{
		// Runner role allows any model for valid providers
		{"runner allows helium", "runner", "agy", "gemini-helium-low", true},
		{"runner allows neon", "runner", "agy", "gemini-4-neon-high", true},
		{"empty role allows helium", "", "agy", "gemini-helium-low", true},
		{"empty role allows neon", "", "agy", "gemini-4-neon-high", true},

		// Builder role allows both helium and neon
		{"builder allows helium-low", "builder", "agy", "gemini-helium-low", true},
		{"builder allows helium-high", "builder", "agy", "gemini-helium-high", true},
		{"builder allows helium-xhigh", "builder", "agy", "gemini-helium-xhigh", true},
		{"builder allows neon-high", "builder", "agy", "gemini-4-neon-high", true},
		{"builder allows neon-low", "builder", "agy", "gemini-4-neon-low", true},
		{"builder allows neon-xhigh", "builder", "agy", "gemini-4-neon-xhigh", true},

		// Critic role restricts to gemini-4-neon-
		{"critic allows neon-high", "critic", "agy", "gemini-4-neon-high", true},
		{"critic allows neon-low", "critic", "agy", "gemini-4-neon-low", true},
		{"critic allows neon-xhigh", "critic", "agy", "gemini-4-neon-xhigh", true},
		{"critic rejects carbon-high", "critic", "agy", "gemini-4-carbon-high", false},
		{"critic rejects helium-low", "critic", "agy", "gemini-helium-low", false},
		{"critic rejects helium-high", "critic", "agy", "gemini-helium-high", false},
		{"critic rejects helium-xhigh", "critic", "agy", "gemini-helium-xhigh", false},
		{"critic rejects hydrogen-low", "critic", "agy", "gemini-4-hydrogen-low", false},
		{"critic rejects argon", "critic", "agy", "gemini-4-argon-high", false},

		// Review role and reviewer alias restrict to gemini-4-neon-
		{"review allows neon-high", "review", "agy", "gemini-4-neon-high", true},
		{"review rejects carbon-high", "review", "agy", "gemini-4-carbon-high", false},
		{"review rejects helium-low", "review", "agy", "gemini-helium-low", false},
		{"reviewer alias allows neon-high", "reviewer", "agy", "gemini-4-neon-high", true},
		{"reviewer alias rejects helium-low", "reviewer", "agy", "gemini-helium-low", false},
		{"reviewer alias rejects helium-high", "reviewer", "agy", "gemini-helium-high", false},
		{"reviewer alias rejects helium-xhigh", "reviewer", "agy", "gemini-helium-xhigh", false},

		// Dual role and synthesis alias restrict to gemini-4-neon-
		{"dual allows neon-high", "dual", "agy", "gemini-4-neon-high", true},
		{"dual rejects carbon-high", "dual", "agy", "gemini-4-carbon-high", false},
		{"dual rejects helium-low", "dual", "agy", "gemini-helium-low", false},
		{"synthesis alias allows neon-high", "synthesis", "agy", "gemini-4-neon-high", true},
		{"synthesis alias rejects helium-low", "synthesis", "agy", "gemini-helium-low", false},
		{"synthesis alias rejects helium-high", "synthesis", "agy", "gemini-helium-high", false},
		{"synthesis alias rejects helium-xhigh", "synthesis", "agy", "gemini-helium-xhigh", false},

		// Claude and codex have no role-scoped prefixes so any model allowed for provider is allowed
		{"claude builder sonnet", "builder", "claude", "claude-sonnet-5-5", true},
		{"claude critic sonnet", "critic", "claude", "claude-sonnet-5-5", true},
		{"codex critic gpt", "critic", "codex", "gpt-6.1-sol", true},

		// Unknown role fails RoleAllows
		{"unknown role rejects", "nonexistent", "agy", "gemini-4-neon-high", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := cfg.RoleAllowsModel(tc.role, tc.provider, tc.model); got != tc.want {
				t.Errorf("RoleAllowsModel(%q, %q, %q) = %v, want %v", tc.role, tc.provider, tc.model, got, tc.want)
			}
		})
	}
}

func TestFormatRoleAllowlist(t *testing.T) {
	cfg := DefaultModelConfig()

	tests := []struct {
		name     string
		role     string
		provider string
		want     string
	}{
		{"agy critic", "critic", "agy", "only gemini-4-neon-* models are allowed"},
		{"agy reviewer", "reviewer", "agy", "only gemini-4-neon-* models are allowed"},
		{"agy synthesis", "synthesis", "agy", "only gemini-4-neon-* models are allowed"},
		{"agy builder without role prefixes", "builder", "agy", "provider is not allowed"},
		{"claude critic without role prefixes", "critic", "claude", "provider is not allowed"},
		{"unknown provider", "critic", "unknown", "provider is not allowed"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := cfg.FormatRoleAllowlist(tc.role, tc.provider); got != tc.want {
				t.Errorf("FormatRoleAllowlist(%q, %q) = %q, want %q", tc.role, tc.provider, got, tc.want)
			}
		})
	}
}

func TestLoadModelConfigRoleAllowedPrefixes(t *testing.T) {
	dir := t.TempDir()

	// 1. Override critic role prefixes and verify merging
	customJSON := `{
		"provider_models": {
			"agy": {
				"role_allowed_prefixes": {
					"critic": ["gemini-4-hydrogen-", "gemini-4-carbon-"],
					"review": []
				}
			}
		}
	}`
	path := filepath.Join(dir, "custom-roles.json")
	if err := os.WriteFile(path, []byte(customJSON), 0644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadModelConfig(path)
	if err != nil {
		t.Fatalf("LoadModelConfig failed: %v", err)
	}

	agyPM := cfg.ProviderModels["agy"]
	if !slices.Equal(agyPM.RoleAllowedPrefixes["critic"], []string{"gemini-4-hydrogen-", "gemini-4-carbon-"}) {
		t.Errorf("critic prefixes = %v, want [gemini-4-hydrogen- gemini-4-carbon-]", agyPM.RoleAllowedPrefixes["critic"])
	}
	if len(agyPM.RoleAllowedPrefixes["review"]) != 0 {
		t.Errorf("review prefixes = %v, want empty non-nil slice", agyPM.RoleAllowedPrefixes["review"])
	}
	// dual role prefixes preserved from default
	if !slices.Equal(agyPM.RoleAllowedPrefixes["dual"], []string{"gemini-4-neon-"}) {
		t.Errorf("dual prefixes = %v, want [gemini-4-neon-]", agyPM.RoleAllowedPrefixes["dual"])
	}

	// For critic: now allows hydrogen-low
	if !cfg.RoleAllowsModel("critic", "agy", "gemini-4-hydrogen-low") {
		t.Errorf("expected hydrogen-low allowed for critic after custom prefixes")
	}
	// For review: empty slice matches nothing
	if cfg.RoleAllowsModel("review", "agy", "gemini-4-carbon-high") {
		t.Errorf("expected carbon-high rejected for review when prefixes are empty")
	}
	if got := cfg.FormatRoleAllowlist("review", "agy"); got != "no models are allowed" {
		t.Errorf("FormatRoleAllowlist(review, agy) = %q, want %q", got, "no models are allowed")
	}

	// 2. Setting a role to null deletes that role prefix restriction completely
	nullRoleJSON := `{
		"provider_models": {
			"agy": {
				"role_allowed_prefixes": {
					"critic": null
				}
			}
		}
	}`
	nullPath := filepath.Join(dir, "null-role.json")
	if err := os.WriteFile(nullPath, []byte(nullRoleJSON), 0644); err != nil {
		t.Fatal(err)
	}

	nullCfg, err := LoadModelConfig(nullPath)
	if err != nil {
		t.Fatalf("LoadModelConfig null role failed: %v", err)
	}

	nullAgyPM := nullCfg.ProviderModels["agy"]
	if _, ok := nullAgyPM.RoleAllowedPrefixes["critic"]; ok {
		t.Errorf("expected critic role deleted from RoleAllowedPrefixes, got %v", nullAgyPM.RoleAllowedPrefixes)
	}
	// With no role restriction for critic, RoleAllowsModel falls back to true
	if !nullCfg.RoleAllowsModel("critic", "agy", "gemini-4-hydrogen-low") {
		t.Errorf("expected hydrogen-low allowed when role prefixes deleted")
	}
}

func TestLoadModelConfigRoleTiersAndBalanceRoles(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		roleTiers    map[string]map[string]string
		balanceRoles []string
	}{
		{name: "omitted", config: `{}`},
		{name: "empty balance roles", config: `{"balance_roles": []}`, balanceRoles: []string{}},
		{
			name: "normalized overrides merge",
			config: `{
				"balance_roles": [" Reviewer ", " BUILDER ", "review", "", "runner", " unknown ", "Synthesis", "dual"],
				"provider_models": {" AGY ": {"role_tiers": {
					" Reviewer ": {" Balanced ": " gemini-4-neon-medium ", "": "ignored"},
					"review": {" DEEP ": "gemini-4-neon-high"},
					"builder": {"balanced": "gemini-4-hydrogen-medium", "fast": " "},
					"runner": {"balanced": "ignored"}
				}}}
			}`,
			roleTiers: map[string]map[string]string{
				"review":  {"balanced": "gemini-4-neon-medium", "deep": "gemini-4-neon-high"},
				"builder": {"balanced": "gemini-4-hydrogen-medium"},
			},
			balanceRoles: []string{"review", "builder", "dual"},
		},
		{
			name: "role and tier deletion",
			config: `{
				"balance_roles": null,
				"provider_models": {
					"AGY": {"role_tiers": {
						"reviewer": {"balanced": "gemini-4-neon-medium"},
						"critic": {"balanced": "gemini-4-neon-medium", "deep": "gemini-4-neon-high"}
					}},
					"agy": {"role_tiers": {"review": null, "CRITIC": {" Balanced ": ""}}}
				}
			}`,
			roleTiers: map[string]map[string]string{"critic": {"deep": "gemini-4-neon-high"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "models.json")
			if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadModelConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.ProviderModels["agy"].RoleTiers; !reflect.DeepEqual(got, tc.roleTiers) {
				t.Errorf("RoleTiers = %v, want %v", got, tc.roleTiers)
			}
			if !reflect.DeepEqual(cfg.BalanceRoles, tc.balanceRoles) {
				t.Errorf("BalanceRoles = %#v, want %#v", cfg.BalanceRoles, tc.balanceRoles)
			}
		})
	}
}

func TestDeepCopyRoleTiersAndBalanceRoles(t *testing.T) {
	cfg := ModelConfig{
		BalanceRoles: []string{"review"},
		ProviderModels: map[string]ProviderModelConfig{
			"agy": {RoleTiers: map[string]map[string]string{
				"review": {"balanced": "gemini-4-neon-medium"},
				"critic": {"balanced": "gemini-4-neon-medium"},
			}},
		},
	}
	cloned := deepCopyConfig(cfg)
	cloned.BalanceRoles[0] = "builder"
	cloned.ProviderModels["agy"].RoleTiers["review"]["balanced"] = "gemini-4-neon-high"
	delete(cloned.ProviderModels["agy"].RoleTiers, "critic")
	if got := cfg.BalanceRoles[0]; got != "review" {
		t.Errorf("original BalanceRoles[0] = %q, want review", got)
	}
	for _, role := range []string{"review", "critic"} {
		if got := cfg.ProviderModels["agy"].RoleTiers[role]["balanced"]; got != "gemini-4-neon-medium" {
			t.Errorf("original RoleTiers[%s][balanced] = %q, want gemini-4-neon-medium", role, got)
		}
	}
}

func TestTierModel(t *testing.T) {
	cfg := ModelConfig{
		Tiers: map[string]map[string]string{"balanced": {" AGY ": "tier-model", "other": "other-tier-model"}},
		ProviderModels: map[string]ProviderModelConfig{
			" AGY ": {
				DefaultModel: "default-model",
				RoleTiers:    map[string]map[string]string{" Reviewer ": {" Balanced ": "role-tier-model"}},
			},
		},
	}
	for _, tc := range []struct {
		name, role, tier, provider, want string
	}{
		{"role tier", " ReVieW ", " BALANCED ", " AgY ", "role-tier-model"},
		{"global tier", "builder", "balanced", "agy", "tier-model"},
		{"global tier without provider config", "review", "balanced", "other", "other-tier-model"},
		{"default model", "reviewer", "deep", "agy", "default-model"},
		{"no model", "review", "balanced", "missing", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := cfg.TierModel(tc.role, tc.tier, tc.provider); got != tc.want || ok != (tc.want != "") {
				t.Errorf("TierModel(%q, %q, %q) = %q, %t, want %q, %t", tc.role, tc.tier, tc.provider, got, ok, tc.want, tc.want != "")
			}
		})
	}
}

func TestBalancesRole(t *testing.T) {
	cfg := ModelConfig{BalanceRoles: []string{" Reviewer ", "BUILDER", "runner"}}
	for _, tc := range []struct {
		role string
		want bool
	}{
		{"review", true}, {" REVIEWER ", true}, {" Builder ", true}, {"critic", false}, {"runner", false}, {"", false},
	} {
		t.Run(tc.role, func(t *testing.T) {
			if got := cfg.BalancesRole(tc.role); got != tc.want {
				t.Errorf("BalancesRole(%q) = %t, want %t", tc.role, got, tc.want)
			}
		})
	}
}

func TestLoadModelConfigDeduplicatesProviders(t *testing.T) {
	dir := t.TempDir()
	dupJSON := `{
		"providers": ["Codex", " claude ", "CODEX", "agy", "Claude", ""],
		"disabled_providers": ["AGY", " agy ", ""]
	}`
	path := filepath.Join(dir, "dups.json")
	if err := os.WriteFile(path, []byte(dupJSON), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadModelConfig(path)
	if err != nil {
		t.Fatalf("LoadModelConfig error: %v", err)
	}
	if !slices.Equal(cfg.Providers, []string{"codex", "claude", "agy"}) {
		t.Errorf("Providers = %v, want [codex claude agy]", cfg.Providers)
	}
	if !slices.Equal(cfg.DisabledProviders, []string{"agy"}) {
		t.Errorf("DisabledProviders = %v, want [agy]", cfg.DisabledProviders)
	}
}

func TestIsDisabled(t *testing.T) {
	cfg := DefaultModelConfig()
	cfg.DisabledProviders = []string{"AGY", " claude "}

	tests := []struct {
		name     string
		cfg      *ModelConfig
		provider string
		want     bool
	}{
		{name: "nil config uses active default", cfg: nil, provider: "codex", want: false},
		{name: "exact disabled", cfg: &cfg, provider: "agy", want: true},
		{name: "case and whitespace", cfg: &cfg, provider: " Claude ", want: true},
		{name: "enabled provider", cfg: &cfg, provider: "codex", want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.IsDisabled(tc.provider); got != tc.want {
				t.Errorf("IsDisabled(%q) = %v, want %v", tc.provider, got, tc.want)
			}
		})
	}
}

func TestFormatRoleAllowlistTable(t *testing.T) {
	cfg := DefaultModelConfig()
	tests := []struct {
		name     string
		role     string
		provider string
		want     string
	}{
		{name: "agy critic", role: "critic", provider: "agy", want: "only gemini-4-neon-* models are allowed"},
		{name: "unknown provider", role: "critic", provider: "unknown", want: "provider is not allowed"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := cfg.FormatRoleAllowlist(tc.role, tc.provider); got != tc.want {
				t.Errorf("FormatRoleAllowlist(%q, %q) = %q, want %q", tc.role, tc.provider, got, tc.want)
			}
		})
	}
}

func TestLoadModelConfigErrorWrapping(t *testing.T) {
	dir := t.TempDir()
	badJSON := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badJSON, []byte("{invalid"), 0644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name  string
		path  string
		check func(t *testing.T, err error)
	}{
		{
			name: "directory read error wraps PathError",
			path: dir,
			check: func(t *testing.T, err error) {
				if strings.Contains(err.Error(), "%q") || strings.Count(err.Error(), dir) != 1 {
					t.Errorf("LoadModelConfig(dir) error = %q, want path included once without redundant quoting", err.Error())
				}
				var pathErr *os.PathError
				if !errors.As(err, &pathErr) {
					t.Errorf("errors.As(err, *os.PathError) = false for %T (%v)", err, err)
				}
			},
		},
		{
			name: "malformed JSON wraps SyntaxError",
			path: badJSON,
			check: func(t *testing.T, err error) {
				if !strings.Contains(err.Error(), "decode model config") {
					t.Errorf("LoadModelConfig(badJSON) error = %q, want decode context", err.Error())
				}
				var syntaxErr *json.SyntaxError
				if !errors.As(err, &syntaxErr) {
					t.Errorf("errors.As(err, *json.SyntaxError) = false for %T (%v)", err, err)
				}
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadModelConfig(tc.path)
			if err == nil {
				t.Fatalf("LoadModelConfig(%q) expected error, got nil", tc.path)
			}
			tc.check(t, err)
		})
	}
}

func TestInjectedProviderConfigIsolation(t *testing.T) {
	custom := DefaultModelConfig()
	custom.ProviderModels["claude"] = ProviderModelConfig{
		DefaultModel:  "claude-opus-5-5",
		AllowedModels: []string{"claude-opus-5-5"},
	}
	custom.ProviderModels["codex"] = ProviderModelConfig{
		DefaultModel:  "gpt-6.1-sol",
		AllowedModels: []string{"gpt-6.1-sol"},
	}
	custom.ProviderModels["agy"] = ProviderModelConfig{
		DefaultModel:    "gemini-4-carbon-high",
		AllowedPrefixes: []string{"gemini-4-carbon-"},
	}

	t.Run("claude", func(t *testing.T) {
		if got, err := claudeModelWithConfig(&custom, ""); err != nil || got != "claude-opus-5-5" {
			t.Errorf("claudeModelWithConfig(&custom, \"\") = (%q, %v), want (claude-opus-5-5, nil)", got, err)
		}
		if _, err := claudeModelWithConfig(&custom, "claude-sonnet-5-5"); err == nil {
			t.Error("expected claude-sonnet-5-5 to be rejected under custom config")
		}
	})
	t.Run("codex", func(t *testing.T) {
		if got, err := codexModelWithConfig(&custom, ""); err != nil || got != "gpt-6.1-sol" {
			t.Errorf("codexModelWithConfig(&custom, \"\") = (%q, %v), want (gpt-6.1-sol, nil)", got, err)
		}
		if _, err := codexModelWithConfig(&custom, "o3"); err == nil {
			t.Error("expected o3 to be rejected under custom config")
		}
	})
	t.Run("agy", func(t *testing.T) {
		if got, err := ResolveAGYModelWithConfig(&custom, "", "", "", false); err != nil || got != "gemini-4-carbon-high" {
			t.Errorf("ResolveAGYModelWithConfig(&custom, ...) = (%q, %v), want (gemini-4-carbon-high, nil)", got, err)
		}
		if _, err := ResolveAGYModelWithConfig(&custom, "gemini-4-hydrogen-low", "", "", false); err == nil {
			t.Error("expected gemini-4-hydrogen-low to be rejected under custom config")
		}
	})
}

func TestInjectedProviderExecutionIsolation(t *testing.T) {
	orig := ActiveModelConfig()
	t.Cleanup(func() { SetActiveModelConfig(orig) })
	SetActiveModelConfig(DefaultModelConfig())

	custom := DefaultModelConfig()
	custom.ProviderModels["claude"] = ProviderModelConfig{
		DefaultModel:  "claude-opus-5-5",
		AllowedModels: []string{"claude-opus-5-5"},
	}
	custom.ProviderModels["codex"] = ProviderModelConfig{
		DefaultModel:  "gpt-6-astra",
		AllowedModels: []string{"gpt-6-astra"},
	}
	custom.ProviderModels["agy"] = ProviderModelConfig{
		DefaultModel:    "gemini-4-carbon-high",
		AllowedModels:   []string{"gemini-4-carbon-xhigh"},
		AllowedPrefixes: []string{"gemini-4-carbon-"},
	}

	makeScript := func(providerName, modelFile string) string {
		base := `prev=""
model=""
out=""
for arg in "$@"; do
  if [ "$prev" = "--model" ]; then
    model="$arg"
  elif [ "$prev" = "-o" ]; then
    out="$arg"
  fi
  prev="$arg"
done
printf '%s' "$model" > ` + modelFile + "\n"
		switch providerName {
		case "claude":
			return base + `printf '{"result":"ok","modelUsage":{"%s":{"inputTokens":1,"outputTokens":1}}}\n' "$model"` + "\n"
		case "codex":
			return base + `printf 'ok' > "$out"` + "\n"
		case "agy":
			return base + `printf '{"result":"ok"}\n'` + "\n"
		default:
			t.Fatalf("unknown provider %q", providerName)
			return ""
		}
	}

	type execCase struct {
		name      string
		provider  string
		cfg       *ModelConfig
		mutateAct *ModelConfig
		req       Request
		wantModel string
		wantErr   bool
	}

	mutatedActive := DefaultModelConfig()
	mutatedActive.ProviderModels["claude"] = ProviderModelConfig{
		DefaultModel:  "claude-haiku-5-5",
		AllowedModels: []string{"claude-haiku-5-5"},
	}
	mutatedActive.ProviderModels["codex"] = ProviderModelConfig{
		DefaultModel:  "gpt-6-luna",
		AllowedModels: []string{"gpt-6-luna"},
	}
	mutatedActive.ProviderModels["agy"] = ProviderModelConfig{
		DefaultModel:    "gemini-4-hydrogen-low",
		AllowedPrefixes: []string{"gemini-4-hydrogen-"},
	}

	mutatedActiveWithCarbon := DefaultModelConfig()
	mutatedActiveWithCarbon.ProviderModels["agy"] = ProviderModelConfig{
		DefaultModel:    "gemini-4-carbon-high",
		AllowedPrefixes: []string{"gemini-4-carbon-"},
	}

	tests := []execCase{
		{
			name:      "claude injected default",
			provider:  "claude",
			cfg:       &custom,
			req:       Request{Prompt: "hi"},
			wantModel: "claude-opus-5-5",
		},
		{
			name:     "claude injected rejects active model",
			provider: "claude",
			cfg:      &custom,
			req:      Request{Prompt: "hi", Model: "claude-sonnet-5-6"},
			wantErr:  true,
		},
		{
			name:      "claude nil config falls back to active",
			provider:  "claude",
			cfg:       nil,
			req:       Request{Prompt: "hi"},
			wantModel: "claude-sonnet-5-6",
		},
		{
			name:      "codex injected default",
			provider:  "codex",
			cfg:       &custom,
			req:       Request{Prompt: "hi"},
			wantModel: "gpt-6-astra",
		},
		{
			name:     "codex injected rejects active model",
			provider: "codex",
			cfg:      &custom,
			req:      Request{Prompt: "hi", Model: "gpt-6.1-sol"},
			wantErr:  true,
		},
		{
			name:      "codex nil config falls back to active",
			provider:  "codex",
			cfg:       nil,
			req:       Request{Prompt: "hi"},
			wantModel: "gpt-6.2-sol",
		},
		{
			name:      "agy injected default",
			provider:  "agy",
			cfg:       &custom,
			req:       Request{Prompt: "hi"},
			wantModel: "gemini-4-carbon-high",
		},
		{
			name:      "agy injected non-hydrogen xhigh",
			provider:  "agy",
			cfg:       &custom,
			req:       Request{Prompt: "hi", Model: "gemini-4-carbon-high", RawModel: "carbon", Routed: true, Effort: "xhigh"},
			wantModel: "gemini-4-carbon-xhigh",
		},
		{
			name:      "agy nil config neon xhigh",
			provider:  "agy",
			cfg:       nil,
			req:       Request{Prompt: "hi", Model: "gemini-4-neon-high", RawModel: "neon", Routed: true, Effort: "xhigh"},
			wantModel: "gemini-4-neon-xhigh",
		},
		{
			name:      "agy nil config non-hydrogen/non-neon xhigh downgrades",
			provider:  "agy",
			cfg:       nil,
			mutateAct: &mutatedActiveWithCarbon,
			req:       Request{Prompt: "hi", Model: "gemini-4-carbon-high", RawModel: "carbon", Routed: true, Effort: "xhigh"},
			wantModel: "gemini-4-carbon-high",
		},
		{
			name:     "agy injected rejects active model",
			provider: "agy",
			cfg:      &custom,
			req:      Request{Prompt: "hi", Model: "gemini-helium-low"},
			wantErr:  true,
		},
		{
			name:      "claude injected stays isolated after active config change",
			provider:  "claude",
			cfg:       &custom,
			mutateAct: &mutatedActive,
			req:       Request{Prompt: "hi"},
			wantModel: "claude-opus-5-5",
		},
		{
			name:      "codex injected stays isolated after active config change",
			provider:  "codex",
			cfg:       &custom,
			mutateAct: &mutatedActive,
			req:       Request{Prompt: "hi"},
			wantModel: "gpt-6-astra",
		},
		{
			name:      "agy injected xhigh stays isolated after active config change",
			provider:  "agy",
			cfg:       &custom,
			mutateAct: &mutatedActive,
			req:       Request{Prompt: "hi", Model: "gemini-4-carbon-high", RawModel: "carbon", Routed: true, Effort: "xhigh"},
			wantModel: "gemini-4-carbon-xhigh",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			SetActiveModelConfig(DefaultModelConfig())
			if tc.mutateAct != nil {
				SetActiveModelConfig(*tc.mutateAct)
			}
			modelFile := filepath.Join(t.TempDir(), "model.txt")
			cmd := fakeCommand(t, makeScript(tc.provider, modelFile))

			var res Result
			switch tc.provider {
			case "claude":
				res = (Claude{Command: cmd, Config: tc.cfg}).Execute(context.Background(), tc.req)
			case "codex":
				res = (Codex{Command: cmd, Config: tc.cfg}).Execute(context.Background(), tc.req)
			case "agy":
				res = (AGY{Command: cmd, Config: tc.cfg}).Execute(context.Background(), tc.req)
			}

			if tc.wantErr {
				if res.Error == nil || res.Error.Class != quota.ContractError {
					t.Fatalf("Execute() error = %+v, want ContractError", res.Error)
				}
				return
			}
			if res.Error != nil {
				t.Fatalf("Execute() unexpected error: %v", res.Error)
			}
			gotModel, err := os.ReadFile(modelFile)
			if err != nil {
				t.Fatalf("read recorded model: %v", err)
			}
			if string(gotModel) != tc.wantModel {
				t.Errorf("emitted --model = %q, want %q", string(gotModel), tc.wantModel)
			}
		})
	}
}

func TestMixedCaseProviderConfigResolution(t *testing.T) {
	cfg := ModelConfig{
		Providers: []string{"Claude", "Codex", "AGY"},
		Tiers: map[string]map[string]string{
			"balanced": {
				"Claude": "claude-custom-1",
				"Codex":  "gpt-custom-1",
				"AGY":    "gemini-custom-1",
			},
		},
		Roles: RoleConfig{
			Review: []string{"Claude", "Codex", "AGY"},
		},
		ProviderModels: map[string]ProviderModelConfig{
			"Claude": {
				DefaultModel:    "claude-custom-1",
				AllowedModels:   []string{"claude-custom-1"},
				AllowedPrefixes: []string{"claude-custom-"},
				Aliases:         map[string]string{"C-Alias": "claude-custom-1"},
				RoleAllowedPrefixes: map[string][]string{
					"Review": {"claude-custom-"},
				},
			},
			"Codex": {
				DefaultModel:    "gpt-custom-1",
				AllowedModels:   []string{"gpt-custom-1"},
				AllowedPrefixes: []string{"gpt-custom-"},
				Aliases:         map[string]string{"X-Alias": "gpt-custom-1"},
				RoleAllowedPrefixes: map[string][]string{
					"Review": {"gpt-custom-"},
				},
			},
			"AGY": {
				DefaultModel:    "gemini-custom-1",
				AllowedModels:   []string{"gemini-custom-1"},
				AllowedPrefixes: []string{"gemini-custom-"},
				Aliases:         map[string]string{"A-Alias": "gemini-custom-1"},
				RoleAllowedPrefixes: map[string][]string{
					"Review": {"gemini-custom-"},
				},
			},
		},
	}

	if err := validateConfig(cfg); err != nil {
		t.Fatalf("validateConfig(cfg) error = %v", err)
	}

	cases := []struct {
		name      string
		provider  string
		alias     string
		wantModel string
		resolve   func(string) (string, error)
	}{
		{
			name:      "claude",
			provider:  "claude",
			alias:     "c-alias",
			wantModel: "claude-custom-1",
			resolve:   func(m string) (string, error) { return claudeModelWithConfig(&cfg, m) },
		},
		{
			name:      "codex",
			provider:  "codex",
			alias:     "x-alias",
			wantModel: "gpt-custom-1",
			resolve:   func(m string) (string, error) { return codexModelWithConfig(&cfg, m) },
		},
		{
			name:      "agy",
			provider:  "agy",
			alias:     "a-alias",
			wantModel: "gemini-custom-1",
			resolve: func(m string) (string, error) {
				return ResolveAGYModelWithConfig(&cfg, m, "", "", true)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, input := range []string{"", tc.alias, tc.wantModel} {
				got, err := tc.resolve(input)
				if err != nil {
					t.Fatalf("resolve(%q) error = %v", input, err)
				}
				if got != tc.wantModel {
					t.Fatalf("resolve(%q) = %q, want %q", input, got, tc.wantModel)
				}
			}
			if !cfg.RoleAllowsModel("review", tc.provider, tc.wantModel) {
				t.Fatalf("RoleAllowsModel(%q, %q, %q) = false, want true", "review", tc.provider, tc.wantModel)
			}
		})
	}
}

func TestAutomaticCriticEffort(t *testing.T) {
	tests := []struct {
		name           string
		tier           string
		rawModel       string
		canonicalModel string
		want           string
	}{
		{"neon unpinned", "balanced", "neon", "gemini-4-neon-high", "high"},
		{"neon-low", "balanced", "neon-low", "gemini-4-neon-low", "low"},
		{"neon-medium", "balanced", "neon-medium", "gemini-4-neon-medium", "medium"},
		{"neon-high", "balanced", "neon-high", "gemini-4-neon-high", "high"},
		{"neon-xhigh", "balanced", "neon-xhigh", "gemini-4-neon-xhigh", "xhigh"},
		{"canonical neon-low without raw suffix", "balanced", "neon", "gemini-4-neon-low", "low"},
		{"carbon historical unpinned", "balanced", "carbon", "gemini-4-carbon-high", "high"},
		{"carbon-low", "balanced", "carbon-low", "gemini-4-carbon-low", "low"},
		{"balanced default", "balanced", "", "gpt-6.2-sol", "medium"},
		{"canonical helium-low", "balanced", "", "gemini-helium-low", "low"},
		{"fast default", "fast", "", "gpt-6.2-sol", "low"},
		{"fast with unsuffixed raw model", "FAST", "sol", "gpt-6.2-sol", "low"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := AutomaticCriticEffort(tc.tier, tc.rawModel, tc.canonicalModel); got != tc.want {
				t.Errorf("AutomaticCriticEffort(%q, %q, %q) = %q, want %q", tc.tier, tc.rawModel, tc.canonicalModel, got, tc.want)
			}
		})
	}
}

func TestDefaultTierEffort(t *testing.T) {
	tests := []struct {
		name           string
		tier           string
		canonicalModel string
		want           string
	}{
		{"fast tier", "fast", "gemini-helium-low", "low"},
		{"fast tier overrides high suffix", "fast", "claude-opus-5-5", "low"},
		{"deep tier", "deep", "gemini-4-neon-high", "high"},
		{"deep tier overrides low suffix", "deep", "gemini-helium-low", "high"},
		{"balanced default", "balanced", "claude-sonnet-5-5", "medium"},
		{"empty tier default", "", "gpt-6.1-sol", "medium"},
		{"auto tier default", "auto", "gpt-6.1-sol", "medium"},
		{"balanced explicit low", "balanced", "gemini-helium-low", "low"},
		{"balanced explicit medium", "balanced", "gemini-helium-medium", "medium"},
		{"balanced explicit high", "balanced", "gemini-helium-high", "high"},
		{"balanced explicit xhigh", "balanced", "gemini-helium-xhigh", "xhigh"},
		{"opus default high", "balanced", "claude-opus-5-5", "high"},
		{"astra default high", "balanced", "gpt-6-astra", "high"},
		{"neon default high", "balanced", "gemini-4-neon", "high"},
		{"carbon default high", "balanced", "gemini-4-carbon", "high"},
		{"neon explicit low", "balanced", "gemini-4-neon-low", "low"},
		{"neon explicit medium", "balanced", "gemini-4-neon-medium", "medium"},
		{"neon explicit xhigh", "balanced", "gemini-4-neon-xhigh", "xhigh"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := DefaultTierEffort(tc.tier, tc.canonicalModel); got != tc.want {
				t.Errorf("DefaultTierEffort(%q, %q) = %q, want %q", tc.tier, tc.canonicalModel, got, tc.want)
			}
		})
	}
}

func TestRoleFallbackProvidersLoadValidateAndDeepCopy(t *testing.T) {
	tests := []struct {
		name     string
		config   string
		want     map[string][]string
		wantErr  bool
		rankRole string
		rankProv string
		wantRank int
		wantOK   bool
	}{
		{
			name:     "valid normalized roles and providers",
			config:   `{"role_fallback_providers": {"critic": [" CLAUDE ", "claude"], " Reviewer ": ["codex", "agy"]}}`,
			want:     map[string][]string{"critic": {"claude"}, "review": {"codex", "agy"}},
			rankRole: "reviewer",
			rankProv: "AGY",
			wantRank: 1,
			wantOK:   true,
		},
		{
			name:    "unknown role rejected",
			config:  `{"role_fallback_providers": {"unknown": ["claude"]}}`,
			wantErr: true,
		},
		{
			name:    "runner alias rejected",
			config:  `{"role_fallback_providers": {"runner": ["claude"]}}`,
			wantErr: true,
		},
		{
			name:    "empty role rejected",
			config:  `{"role_fallback_providers": {"": ["claude"]}}`,
			wantErr: true,
		},
		{
			name:    "unknown provider rejected",
			config:  `{"role_fallback_providers": {"critic": ["bogus"]}}`,
			wantErr: true,
		},
		{
			name:    "empty provider rejected",
			config:  `{"role_fallback_providers": {"critic": [""]}}`,
			wantErr: true,
		},
		{
			name:    "duplicate normalized role alias rejected",
			config:  `{"role_fallback_providers": {"review": ["claude"], "reviewer": ["codex"]}}`,
			wantErr: true,
		},
		{
			name:    "alias cannot hide invalid provider",
			config:  `{"role_fallback_providers": {"review": ["bogus"], "reviewer": ["claude"]}}`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "models.json")
			if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadModelConfig(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("LoadModelConfig() = %+v, want error", cfg.RoleFallbackProviders)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadModelConfig() error = %v", err)
			}
			if !reflect.DeepEqual(cfg.RoleFallbackProviders, tc.want) {
				t.Fatalf("RoleFallbackProviders = %#v, want %#v", cfg.RoleFallbackProviders, tc.want)
			}
			gotRank, gotOK := cfg.RoleFallbackRank(tc.rankRole, tc.rankProv)
			if gotRank != tc.wantRank || gotOK != tc.wantOK {
				t.Fatalf("RoleFallbackRank(%q, %q) = (%d, %v), want (%d, %v)", tc.rankRole, tc.rankProv, gotRank, gotOK, tc.wantRank, tc.wantOK)
			}
			if _, ok := cfg.RoleFallbackRank("builder", "claude"); ok {
				t.Fatalf("RoleFallbackRank(builder, claude) = true, want false")
			}

			cloned := deepCopyConfig(cfg)
			cloned.RoleFallbackProviders["critic"][0] = "codex"
			if cfg.RoleFallbackProviders["critic"][0] != "claude" {
				t.Fatalf("deepCopyConfig mutated original RoleFallbackProviders: %#v", cfg.RoleFallbackProviders)
			}
		})
	}
}

func TestLoadModelConfigAllowlistOverrideClearsInheritedDefaults(t *testing.T) {
	tests := []struct {
		name         string
		config       string
		wantModels   []string
		wantPrefixes []string
		acceptModels []string
		rejectModels []string
	}{
		{
			name:         "allowed_models only clears inherited allowed_prefixes",
			config:       `{"provider_models":{"claude":{"allowed_models":["claude-opus-5-5"]}}}`,
			wantModels:   []string{"claude-opus-5-5"},
			wantPrefixes: nil,
			acceptModels: []string{"claude-opus-5-5"},
			rejectModels: []string{"claude-sonnet-5-5"},
		},
		{
			name:         "both allowed_models and allowed_prefixes preserved",
			config:       `{"provider_models":{"claude":{"allowed_models":["claude-opus-5-5"],"allowed_prefixes":["claude-haiku-"]}}}`,
			wantModels:   []string{"claude-opus-5-5"},
			wantPrefixes: []string{"claude-haiku-"},
			acceptModels: []string{"claude-opus-5-5", "claude-haiku-5-5"},
			rejectModels: []string{"claude-sonnet-5-5"},
		},
		{
			name:         "allowed_prefixes only clears allowed_models",
			config:       `{"provider_models":{"claude":{"allowed_prefixes":["claude-haiku-"]}}}`,
			wantModels:   nil,
			wantPrefixes: []string{"claude-haiku-"},
			acceptModels: []string{"claude-haiku-5-5"},
			rejectModels: []string{"claude-opus-5-5", "claude-sonnet-5-5"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "models.json")
			if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadModelConfig(path)
			if err != nil {
				t.Fatalf("LoadModelConfig() error = %v", err)
			}
			pm := cfg.ProviderModels["claude"]
			if !slices.Equal(pm.AllowedModels, tc.wantModels) {
				t.Errorf("claude AllowedModels = %#v, want %#v", pm.AllowedModels, tc.wantModels)
			}
			if !slices.Equal(pm.AllowedPrefixes, tc.wantPrefixes) {
				t.Errorf("claude AllowedPrefixes = %#v, want %#v", pm.AllowedPrefixes, tc.wantPrefixes)
			}
			for _, m := range tc.acceptModels {
				if _, err := ResolveClaudeModelWithConfig(&cfg, m); err != nil {
					t.Errorf("ResolveClaudeModelWithConfig(%q) unexpected error: %v", m, err)
				}
			}
			for _, m := range tc.rejectModels {
				if _, err := ResolveClaudeModelWithConfig(&cfg, m); err == nil {
					t.Errorf("ResolveClaudeModelWithConfig(%q) succeeded, want rejection", m)
				}
			}
		})
	}
}

func TestDecisionModelConfigLoadValidateAndDeepCopy(t *testing.T) {
	for _, tc := range []struct {
		name    string
		config  string
		wantErr string
		want    *DecisionModelConfig
	}{
		{name: "valid", config: `{"enabled":true,"providers":[" CoDeX ","agy"],"models":{" CLAUDE ":"claude-haiku-5-5"},"timeout_seconds":7}`,
			want: &DecisionModelConfig{Enabled: true, Providers: []string{" CoDeX ", "agy"},
				Models: map[string]string{" CLAUDE ": "claude-haiku-5-5"}, TimeoutSeconds: 7}},
		{name: "vertex", config: `{"enabled":true,"providers":[" Vertex ","codex"],"models":{" VERTEX ":"gemini-decision-2"," CLAUDE ":"claude-haiku-5-5"},"vertex_project":"test-project"}`,
			want: &DecisionModelConfig{Enabled: true, Providers: []string{" Vertex ", "codex"}, VertexProject: "test-project",
				Models: map[string]string{" VERTEX ": "gemini-decision-2", " CLAUDE ": "claude-haiku-5-5"}}},
		{name: "negative timeout", config: `{"timeout_seconds":-1}`, wantErr: "decision_model.timeout_seconds"},
		{name: "invalid vertex project on load", config: `{"vertex_project":".."}`, wantErr: "decision_model.vertex_project"},
		{name: "unknown provider", config: `{"providers":["unknown"]}`, wantErr: "decision_model.providers"},
		{name: "unknown model key", config: `{"models":{"unknown":"lite"}}`, wantErr: "decision_model.models"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "models.json")
			if err := os.WriteFile(path, []byte(`{"decision_model":`+tc.config+`}`), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadModelConfig(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("LoadModelConfig() error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if !reflect.DeepEqual(cfg.DecisionModel, want) {
				t.Fatalf("decision config = %+v, want %+v", cfg.DecisionModel, want)
			}
			copied := deepCopyConfig(cfg)
			copied.DecisionModel.Enabled = false
			copied.DecisionModel.VertexProject = "other-project"
			copied.DecisionModel.Providers[0] = "claude"
			copied.DecisionModel.Models[" CLAUDE "] = "changed"
			if !reflect.DeepEqual(cfg.DecisionModel, want) {
				t.Fatalf("copy mutated original decision config: %+v", cfg.DecisionModel)
			}
		})
	}
}

func TestDecisionModelConfigVertexProject(t *testing.T) {
	for _, tc := range []struct {
		project string
		valid   bool
	}{
		{"", true},
		{"test-project", true},
		{"123456789", true},
		{"example.com:test-project", true},
		{".", false},
		{"..", false},
		{"path/project", false},
		{"test project", false},
		{" test-project ", false},
		{"test_project", false},
		{"example..com:test-project", false},
		{"123-prod", false},
		{"example.com:123-prod", false},
	} {
		t.Run(tc.project, func(t *testing.T) {
			cfg := DecisionModelConfig{VertexProject: tc.project}
			err := cfg.Validate()
			if (err == nil) != tc.valid || (err != nil && !strings.Contains(err.Error(), "decision_model.vertex_project")) {
				t.Errorf("Validate() = %v, want valid = %v", err, tc.valid)
			}
		})
	}
}

func TestRoleMinRemainingQuotaLoadValidateAndDeepCopy(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		want    map[string]map[string]map[string]float64
		wantErr bool
	}{
		{
			name:   "valid normalized roles providers and windows",
			config: `{"role_min_remaining_quota": {"builder": {" CLAUDE ": {" Seven_Day ": 0.20}}, " Reviewer ": {"CODEX": {"five_hour": 1.0}}}}`,
			want: map[string]map[string]map[string]float64{
				"builder": {"claude": {"seven_day": 0.20}},
				"review":  {"codex": {"five_hour": 1.0}},
			},
		},
		{
			name:    "unknown role rejected",
			config:  `{"role_min_remaining_quota": {"unknown": {"claude": {"seven_day": 0.20}}}}`,
			wantErr: true,
		},
		{
			name:    "runner alias rejected",
			config:  `{"role_min_remaining_quota": {"runner": {"claude": {"seven_day": 0.20}}}}`,
			wantErr: true,
		},
		{
			name:    "empty role rejected",
			config:  `{"role_min_remaining_quota": {"": {"claude": {"seven_day": 0.20}}}}`,
			wantErr: true,
		},
		{
			name:    "duplicate normalized role alias rejected",
			config:  `{"role_min_remaining_quota": {"review": {"claude": {"seven_day": 0.2}}, "reviewer": {"codex": {"seven_day": 0.3}}}}`,
			wantErr: true,
		},
		{
			name:    "unknown provider rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"bogus": {"seven_day": 0.20}}}}`,
			wantErr: true,
		},
		{
			name:    "empty provider rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"": {"seven_day": 0.20}}}}`,
			wantErr: true,
		},
		{
			name:    "duplicate normalized provider rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"claude": {"seven_day": 0.2}, " CLAUDE ": {"five_hour": 0.3}}}}`,
			wantErr: true,
		},
		{
			name:    "empty window rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"claude": {"  ": 0.20}}}}`,
			wantErr: true,
		},
		{
			name:    "duplicate normalized window rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"claude": {"seven_day": 0.2, " SEVEN_DAY ": 0.3}}}}`,
			wantErr: true,
		},
		{
			name:    "repeated identical role key rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"claude": {"seven_day": 0.2}}, "builder": {"codex": {"seven_day": 0.3}}}}`,
			wantErr: true,
		},
		{
			name:    "repeated top-level quota field rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"claude": {"seven_day": 0.2}}}, "role_min_remaining_quota": {"critic": {"codex": {"seven_day": 0.1}}}}`,
			wantErr: true,
		},
		{
			name:    "repeated top-level quota field with normalized role collision rejected",
			config:  `{"role_min_remaining_quota": {"review": {"claude": {"seven_day": 0.2}}}, "role_min_remaining_quota": {"reviewer": {"codex": {"seven_day": 0.1}}}}`,
			wantErr: true,
		},
		{
			name:    "repeated top-level quota field after null rejected",
			config:  `{"role_min_remaining_quota": null, "role_min_remaining_quota": {"builder": {"claude": {"seven_day": 0.2}}}}`,
			wantErr: true,
		},
		{
			name:    "repeated identical provider key rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"claude": {"seven_day": 0.2}, "claude": {"five_hour": 0.3}}}}`,
			wantErr: true,
		},
		{
			name:    "repeated identical window key rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"claude": {"seven_day": 0.20, "seven_day": 0.05}}}}`,
			wantErr: true,
		},
		{
			name:    "zero threshold rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"claude": {"seven_day": 0}}}}`,
			wantErr: true,
		},
		{
			name:    "negative threshold rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"claude": {"seven_day": -0.1}}}}`,
			wantErr: true,
		},
		{
			name:    "threshold above 1 rejected",
			config:  `{"role_min_remaining_quota": {"builder": {"claude": {"seven_day": 1.01}}}}`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "models.json")
			if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadModelConfig(path)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("LoadModelConfig() = %+v, want error", cfg.RoleMinRemainingQuota)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadModelConfig() error = %v", err)
			}
			if !reflect.DeepEqual(cfg.RoleMinRemainingQuota, tc.want) {
				t.Fatalf("RoleMinRemainingQuota = %#v, want %#v", cfg.RoleMinRemainingQuota, tc.want)
			}
			got := cfg.RoleMinRemainingQuotas("reviewer", " CoDeX ")
			if !reflect.DeepEqual(got, map[string]float64{"five_hour": 1.0}) {
				t.Fatalf("RoleMinRemainingQuotas(reviewer, codex) = %#v", got)
			}
			if got := cfg.RoleMinRemainingQuotas("critic", "claude"); got != nil {
				t.Fatalf("RoleMinRemainingQuotas(critic, claude) = %#v, want nil", got)
			}

			cloned := deepCopyConfig(cfg)
			cloned.RoleMinRemainingQuota["builder"]["claude"]["seven_day"] = 0.99
			if cfg.RoleMinRemainingQuota["builder"]["claude"]["seven_day"] != 0.20 {
				t.Fatalf("deepCopyConfig mutated original RoleMinRemainingQuota: %#v", cfg.RoleMinRemainingQuota)
			}
		})
	}
}

func TestRoleMinRemainingQuotaDirectValidationAndLookup(t *testing.T) {
	t.Run("case-insensitive and role-alias lookup on direct struct", func(t *testing.T) {
		cfg := DefaultModelConfig()
		cfg.RoleMinRemainingQuota = map[string]map[string]map[string]float64{
			" Reviewer ": {
				" CLAUDE ": {"seven_day": 0.25},
			},
		}
		if err := validateConfig(cfg); err != nil {
			t.Fatalf("validateConfig() error = %v", err)
		}
		got := cfg.RoleMinRemainingQuotas("review", "claude")
		if !reflect.DeepEqual(got, map[string]float64{"seven_day": 0.25}) {
			t.Fatalf("RoleMinRemainingQuotas = %#v", got)
		}
	})

	t.Run("validateConfig rejects NaN and Inf and duplicates", func(t *testing.T) {
		cases := []struct {
			name  string
			quota map[string]map[string]map[string]float64
		}{
			{
				name:  "NaN",
				quota: map[string]map[string]map[string]float64{"builder": {"claude": {"seven_day": math.NaN()}}},
			},
			{
				name:  "+Inf",
				quota: map[string]map[string]map[string]float64{"builder": {"claude": {"seven_day": math.Inf(1)}}},
			},
			{
				name:  "duplicate normalized role",
				quota: map[string]map[string]map[string]float64{"review": {"claude": {"seven_day": 0.2}}, "reviewer": {"claude": {"seven_day": 0.2}}},
			},
			{
				name:  "duplicate normalized provider",
				quota: map[string]map[string]map[string]float64{"builder": {"claude": {"seven_day": 0.2}, " CLAUDE ": {"seven_day": 0.2}}},
			},
			{
				name:  "duplicate normalized window",
				quota: map[string]map[string]map[string]float64{"builder": {"claude": {"seven_day": 0.2, " SEVEN_DAY ": 0.3}}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := DefaultModelConfig()
				cfg.RoleMinRemainingQuota = tc.quota
				if err := validateConfig(cfg); err == nil {
					t.Fatalf("validateConfig() = nil, want error for %s", tc.name)
				}
			})
		}
	})
}

func TestModelEffortSuffix(t *testing.T) {
	tests := []struct {
		model string
		want  string
	}{
		{"gemini-4-neon-low", "low"},
		{"gemini-4-neon-medium", "medium"},
		{"gemini-4-neon-high", "high"},
		{"gemini-4-neon-xhigh", "xhigh"},
		{"  GEMINI-4-NEON-XHIGH  ", "xhigh"},
		{"gemini-4-neon", ""},
		{"claude-opus-5-5", ""},
		{"", ""},
	}
	for _, tc := range tests {
		t.Run(tc.model, func(t *testing.T) {
			if got := ModelEffortSuffix(tc.model); got != tc.want {
				t.Errorf("ModelEffortSuffix(%q) = %q, want %q", tc.model, got, tc.want)
			}
		})
	}
}

func TestRoleTierModel(t *testing.T) {
	cfg := ModelConfig{
		Tiers: map[string]map[string]string{
			"deep":     {"agy": "global-deep-model"},
			"balanced": {"agy": "global-balanced-model"},
		},
		ProviderModels: map[string]ProviderModelConfig{
			"agy": {
				DefaultModel: "default-model",
				RoleTiers: map[string]map[string]string{
					"builder":  {"deep": "gemini-4-neon-medium"},
					"Reviewer": {"Balanced": "gemini-4-neon-medium"},
					"dual":     {"deep": "gemini-4-neon-xhigh"},
				},
			},
		},
	}
	for _, tc := range []struct {
		name, role, tier, prov, want string
		wantOK                       bool
	}{
		{"builder deep", "builder", "deep", "agy", "gemini-4-neon-medium", true},
		{"reviewer alias balanced", "review", "balanced", "agy", "gemini-4-neon-medium", true},
		{"dual deep", "dual", "deep", "agy", "gemini-4-neon-xhigh", true},
		{"no global tier fallback", "research", "deep", "agy", "", false},
		{"no default fallback", "builder", "fast", "agy", "", false},
		{"empty role", "", "deep", "agy", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := cfg.RoleTierModel(tc.role, tc.tier, tc.prov)
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("RoleTierModel(%q, %q, %q) = (%q, %t), want (%q, %t)", tc.role, tc.tier, tc.prov, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestRoleTierEffort(t *testing.T) {
	cfg := DefaultModelConfig()
	agy := cfg.ProviderModels["agy"]
	agy.RoleTiers = map[string]map[string]string{
		"builder": {"deep": "gemini-4-neon-medium", "fast": "gemini-helium-low"},
		"review":  {"balanced": "gemini-4-neon-medium"},
		"dual":    {"deep": "gemini-4-neon-xhigh"},
	}
	cfg.ProviderModels["agy"] = agy

	tests := []struct {
		name           string
		cfg            *ModelConfig
		role           string
		tier           string
		prov           string
		rawModel       string
		canonicalModel string
		want           string
	}{
		{"dual deep xhigh", &cfg, "dual", "deep", "agy", "", "gemini-4-neon-xhigh", "xhigh"},
		{"builder deep medium", &cfg, "builder", "deep", "agy", "", "gemini-4-neon-medium", "medium"},
		{"review balanced medium", &cfg, "review", "balanced", "agy", "", "gemini-4-neon-medium", "medium"},
		{"builder fast low", &cfg, "builder", "fast", "agy", "", "gemini-helium-low", "low"},
		{"explicit rawModel falls back to DefaultTierEffort", &cfg, "builder", "deep", "agy", "helium", "gemini-helium-high", "high"},
		{"non-role-tier provider falls back to DefaultTierEffort", &cfg, "builder", "deep", "codex", "", "gpt-6.3-astra", "high"},
		{"nil cfg falls back to DefaultTierEffort", nil, "builder", "deep", "agy", "", "gemini-4-neon-medium", "high"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RoleTierEffort(tc.cfg, tc.role, tc.tier, tc.prov, tc.rawModel, tc.canonicalModel); got != tc.want {
				t.Errorf("RoleTierEffort() = %q, want %q", got, tc.want)
			}
		})
	}
}

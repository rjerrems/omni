package router

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
)

func TestGeminiAliasRouting(t *testing.T) {
	for _, model := range []string{
		"helium", "helium-low", "helium-high", "helium-xhigh", "gemini-helium-xhigh",
		"neon", "neon-high", "neon-low", "neon-xhigh", "gemini-4-neon-high",
		"hydrogen", "hydrogen-high", "gemini-4-hydrogen-high",
		"carbon", "carbon-high", "gemini-4-carbon-high",
		"flash", "flash-high", "gemini-3.8-flash-low",
		"argon", "argon-high", "argon-low", "gemini-4-argon-high",
	} {
		t.Run(model, func(t *testing.T) {
			candidates, err := Candidates(Task{}, Options{Model: model, NoFallback: true}, quota.State{}, time.Now())
			if strings.Contains(model, "flash") || strings.Contains(model, "argon") || strings.Contains(model, "carbon") || strings.Contains(model, "hydrogen") {
				if err == nil || !strings.Contains(err.Error(), "only gemini-helium-* and gemini-4-neon-* models are allowed") {
					t.Fatalf("Candidates() = %+v, %v; want rejected execution for unsupported agy model %q", candidates, err, model)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(candidates) != 1 || candidates[0].Provider != "agy" {
				t.Fatalf("Candidates() = %+v, want one agy candidate", candidates)
			}
			if strings.Contains(model, "helium") {
				if !strings.HasPrefix(candidates[0].Model, "gemini-helium-") {
					t.Fatalf("Candidates() = %+v, want canonical Gemini helium candidate", candidates)
				}
				if model == "helium" && candidates[0].Model != "gemini-helium-low" {
					t.Fatalf("Candidates() = %+v, want gemini-helium-low for helium", candidates)
				}
			} else {
				if !strings.HasPrefix(candidates[0].Model, "gemini-4-neon-") {
					t.Fatalf("Candidates() = %+v, want canonical Gemini neon candidate", candidates)
				}
				if model == "neon" && candidates[0].Model != "gemini-4-neon-high" {
					t.Fatalf("Candidates() = %+v, want gemini-4-neon-high for neon", candidates)
				}
			}
		})
	}
}

func TestProviderFamily(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  string
	}{
		{"claude", "claude"}, {"codex", "codex"}, {"agy", "agy"},
		{"helium", "agy"}, {"helium-high", "agy"}, {"helium-xhigh", "agy"},
		{"gemini-helium-low", "agy"}, {" HELIUM ", "agy"},
		{"hydrogen", "agy"}, {"hydrogen-high", "agy"}, {"hydrogen-xhigh", "agy"},
		{"gemini-4-hydrogen-low", "agy"}, {" HYDROGEN ", "agy"},
		{"gemini-4-argon-high", "agy"}, {"gemini-3.8-flash-high", "agy"}, {"gemini-4-carbon-medium", "agy"},
		{"claude-3-5-sonnet", "claude"}, {"gpt-5-codex", "codex"},
		{"argon", "agy"}, {"flash", "agy"}, {"flash-high", "agy"},
		{"carbon", "agy"}, {"carbon-high", "agy"},
		{"neon", "agy"}, {"neon-high", "agy"}, {"neon-xhigh", "agy"}, {"gemini-4-neon-high", "agy"},
		{"sonnet", "claude"}, {"opus", "claude"}, {"o3", "codex"},
		{"sonnet-5.6", "claude"}, {"sonnet-5-6", "claude"}, {"opus-5.6", "claude"}, {"opus-5-6", "claude"},
		{"claude-sonnet-5-6", "claude"}, {"claude-opus-5-6", "claude"},
		{"sonnet-5.5", "claude"}, {"sonnet-5-5", "claude"}, {"opus-5.5", "claude"}, {"opus-5-5", "claude"},
		{"claude-sonnet-5-5", "claude"}, {"claude-opus-5-5", "claude"},
		{" FLASH ", "agy"}, {" CARBON ", "agy"}, {"unknown", ""}, {"", ""},
		{"gemini-", ""}, {"gpt-5 codex", ""}, {"flashlight", ""}, {"hydrogenated", ""},
	} {
		t.Run(tc.value, func(t *testing.T) {
			got, err := ProviderFamily(tc.value)
			if got != tc.want || (err != nil) != (tc.want == "") {
				t.Fatalf("ProviderFamily(%q) = %q, %v; want %q", tc.value, got, err, tc.want)
			}
			if err != nil && !strings.Contains(err.Error(), "unknown provider or model") {
				t.Errorf("error = %v, want a descriptive normalization error", err)
			}
		})
	}
}

func TestWebSearchPreference(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     string
		mode     string
		provider string
		model    string
		blocked  bool
		exclude  []string
		want     string
	}{
		{name: "default research", kind: "research", want: "agy"},
		{name: "live search general", kind: "general", mode: "live", want: "agy"},
		{name: "cached search general", kind: "general", mode: "cached", want: "agy"},
		{name: "live search research", kind: "research", mode: "live", want: "agy"},
		{name: "live search fallback to claude when agy blocked", kind: "general", mode: "live", blocked: true, want: "claude"},
		{name: "live search fallback to claude when agy excluded", kind: "general", mode: "live", exclude: []string{"agy"}, want: "claude"},
		{name: "live search fallback to codex when agy and claude excluded", kind: "general", mode: "live", exclude: []string{"agy", "claude"}, want: "codex"},
		{name: "explicit codex with search", kind: "general", mode: "live", provider: "codex", want: "codex"},
		{name: "explicit claude with search", kind: "general", mode: "live", provider: "claude", want: "claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			state := quota.State{}
			if tc.blocked {
				state.Entries = map[string]quota.Entry{"agy/*": {Until: now.Add(time.Hour)}}
			}
			got, err := Candidates(Task{Kind: tc.kind}, Options{WebSearch: tc.mode, Provider: tc.provider, Model: tc.model, Exclude: tc.exclude}, state, now)
			if err != nil {
				t.Fatal(err)
			}
			if got[0].Provider != tc.want {
				t.Errorf("Candidates() = %+v; want %s first", got, tc.want)
			}
		})
	}
}

func TestWebSearchDisabledNoBonus(t *testing.T) {
	now := time.Now()
	for _, prov := range []string{"agy", "claude", "codex"} {
		t.Run(prov, func(t *testing.T) {
			off, err := Candidates(Task{}, Options{WebSearch: "disabled", Provider: prov}, quota.State{}, now)
			if prov == "agy" {
				if err == nil {
					t.Fatalf("Candidates() = %+v; want error for agy with web search disabled", off)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			none, err := Candidates(Task{}, Options{Provider: prov}, quota.State{}, now)
			if err != nil {
				t.Fatal(err)
			}
			live, err := Candidates(Task{}, Options{WebSearch: "live", Provider: prov}, quota.State{}, now)
			if err != nil {
				t.Fatal(err)
			}
			if off[0].Score != none[0].Score {
				t.Errorf("disabled score %v != no-search score %v", off[0].Score, none[0].Score)
			}
			if live[0].Score <= off[0].Score {
				t.Errorf("live score %v should exceed disabled score %v", live[0].Score, off[0].Score)
			}
		})
	}
}

func TestWebSearchDisabledExcludesAGY(t *testing.T) {
	now := time.Now()
	for _, mode := range []string{"disabled", " Disabled "} {
		explain, err := Explain(Task{Kind: "research"}, Options{WebSearch: mode}, quota.State{}, now)
		if err != nil {
			t.Fatal(err)
		}
		if len(explain.Candidates) == 0 {
			t.Fatal("no candidates")
		}
		for _, c := range explain.Candidates {
			if c.Provider == "agy" {
				t.Errorf("mode %q: agy candidate present: %+v", mode, explain.Candidates)
			}
		}
		if first := explain.Candidates[0].Provider; first != "claude" && first != "codex" {
			t.Errorf("mode %q: first = %s; want claude or codex", mode, first)
		}
		found := false
		for _, ex := range explain.Excluded {
			if ex.Provider == "agy" && ex.Reason == ReasonWebSearchDisabled {
				found = true
			}
		}
		if !found {
			t.Errorf("mode %q: agy not excluded with %s: %+v", mode, ReasonWebSearchDisabled, explain.Excluded)
		}
	}
	if _, err := Candidates(Task{}, Options{WebSearch: "disabled", Provider: "agy"}, quota.State{}, now); err == nil {
		t.Error("explicit agy with disabled web search: want error")
	}
}

func TestResearchRoleAccepted(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct{ provider, model string }{
		{"claude", ""},
		{"codex", ""},
		{"agy", ""},
		{"agy", "gemini-helium-medium"},
	} {
		t.Run(tc.provider+"/"+tc.model, func(t *testing.T) {
			opts := Options{Role: "research", Provider: tc.provider, Model: tc.model, Tier: "balanced"}
			got, err := Candidates(Task{}, opts, quota.State{}, now)
			if err != nil {
				t.Fatalf("Candidates: %v", err)
			}
			if len(got) == 0 || got[0].Provider != tc.provider {
				t.Fatalf("Candidates() = %+v, want %s", got, tc.provider)
			}
			if _, err := Explain(Task{}, opts, quota.State{}, now); err != nil {
				t.Fatalf("Explain: %v", err)
			}
		})
	}
}

func TestExplainExclusions(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name   string
		opts   Options
		state  quota.State
		reason map[string]ExcludeReason
	}{
		{name: "caller", opts: Options{Exclude: []string{"agy"}}, reason: map[string]ExcludeReason{"agy": ReasonCallerExcluded}},
		{name: "author", opts: Options{AuthorExclude: []string{"claude"}}, reason: map[string]ExcludeReason{"claude": ReasonAuthorExcluded}},
		{name: "strict sandbox", opts: Options{StrictSandbox: true}, reason: map[string]ExcludeReason{"agy": ReasonStrictSandbox, "claude": ReasonStrictSandbox}},
		{name: "cooldown provider", state: quota.State{Entries: map[string]quota.Entry{"agy/*": {Until: now.Add(time.Hour)}}}, reason: map[string]ExcludeReason{"agy": ReasonCooldownProv}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Explain(Task{}, tc.opts, tc.state, now)
			if err != nil {
				t.Fatal(err)
			}
			if got.ClassifierVersion != ClassifierVersion {
				t.Errorf("version = %q", got.ClassifierVersion)
			}
			if len(got.Candidates) == 0 || len(got.Candidates) > 4 {
				t.Errorf("candidates = %+v", got.Candidates)
			}
			seen := map[string]ExcludeReason{}
			for _, e := range got.Excluded {
				seen[e.Provider] = e.Reason
			}
			for p, r := range tc.reason {
				if seen[p] != r {
					t.Errorf("excluded[%s] = %q; want %q (all: %+v)", p, seen[p], r, got.Excluded)
				}
			}
			for _, c := range got.Candidates {
				if _, bad := tc.reason[c.Provider]; bad {
					t.Errorf("excluded provider %s listed as candidate", c.Provider)
				}
			}
		})
	}
}

func TestExplainModelCooldownRecordsModel(t *testing.T) {
	now := time.Now()
	base, err := Explain(Task{}, Options{}, quota.State{}, now)
	if err != nil || len(base.Candidates) == 0 {
		t.Fatalf("baseline Explain = %+v, %v", base, err)
	}
	top := base.Candidates[0]
	state := quota.State{Entries: map[string]quota.Entry{top.Provider + "/" + top.Model: {Until: now.Add(time.Hour)}}}
	got, err := Explain(Task{}, Options{}, state, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range got.Excluded {
		if e.Provider == top.Provider && e.Reason == ReasonCooldownModel {
			if e.Model != top.Model {
				t.Errorf("exclusion model = %q, want %q", e.Model, top.Model)
			}
			return
		}
	}
	t.Errorf("no model cooldown exclusion for %s/%s: %+v", top.Provider, top.Model, got.Excluded)
}

func TestExplainRoleModelExclusionRecordsModel(t *testing.T) {
	got, err := Explain(Task{}, Options{Role: "critic", Provider: "claude"}, quota.State{}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range got.Excluded {
		if e.Provider == "agy" && e.Reason == ReasonRoleDisallowed {
			if !strings.HasPrefix(e.Model, "gemini-helium-") || strings.Contains(e.Model, "neon") {
				t.Errorf("exclusion model = %q, want the rejected non-neon agy model", e.Model)
			}
			return
		}
	}
	t.Errorf("no model-level role exclusion for agy: %+v", got.Excluded)
}

func TestConfigHashDeterministic(t *testing.T) {
	cfg := provider.ActiveModelConfig()
	a, b := ConfigHash(cfg), ConfigHash(cfg)
	if a != b || len(a) != 16 {
		t.Fatalf("hash = %q, %q", a, b)
	}
	cfg.DisabledProviders = append(append([]string(nil), cfg.DisabledProviders...), "zzz")
	if ConfigHash(cfg) == a {
		t.Error("hash did not change with config")
	}
}

func TestAGYTierModels(t *testing.T) {
	for _, tc := range []struct{ tier, model string }{
		{"fast", "gemini-helium-low"},
		{"balanced", "gemini-helium-medium"},
		{"deep", "gemini-4-neon-high"},
	} {
		t.Run(tc.tier, func(t *testing.T) {
			candidates, err := Candidates(Task{}, Options{Provider: "agy", Tier: tc.tier, NoFallback: true}, quota.State{}, time.Now())
			if err != nil || len(candidates) != 1 || candidates[0].Model != tc.model {
				t.Fatalf("Candidates() = %+v, %v; want %s", candidates, err, tc.model)
			}
		})
	}
}

func TestAGYRoleTierModels(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name, role, model, wantModel, wantError string
		disallowedTier                          bool
	}{
		{name: "builder", role: "builder", wantModel: "gemini-helium-medium"},
		{name: "critic", role: "critic", wantModel: "gemini-4-neon-medium"},
		{name: "review", role: "reviewer", wantModel: "gemini-4-neon-medium"},
		{name: "dual", role: "dual", wantModel: "gemini-4-neon-medium"},
		{name: "explicit model", role: "critic", model: "neon-high", wantModel: "gemini-4-neon-high"},
		{name: "disallowed explicit model", role: "critic", model: "helium-high", wantError: "is not allowed for critic role"},
		{name: "disallowed role tier", role: "critic", disallowedTier: true, wantError: "is not allowed for critic role"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := provider.DefaultModelConfig()
			agy := cfg.ProviderModels["agy"]
			agy.RoleTiers = map[string]map[string]string{
				"builder": {"balanced": "gemini-helium-medium"},
				"critic":  {"balanced": "gemini-4-neon-medium"},
				"review":  {"balanced": "gemini-4-neon-medium"},
				"dual":    {"balanced": "gemini-4-neon-medium"},
			}
			if tc.disallowedTier {
				agy.RoleTiers["critic"]["balanced"] = "gemini-helium-high"
			}
			cfg.ProviderModels["agy"] = agy
			for _, prov := range []string{"auto", "agy"} {
				t.Run(prov, func(t *testing.T) {
					opts := Options{Provider: prov, Role: tc.role, Tier: "balanced", Model: tc.model, Config: &cfg}
					candidates, err := Candidates(Task{}, opts, quota.State{}, now)
					if tc.wantError != "" && (prov == "agy" || tc.model != "") {
						if err == nil || !strings.Contains(err.Error(), tc.wantError) {
							t.Fatalf("Candidates() = %+v, %v, want error containing %q", candidates, err, tc.wantError)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					idx := slices.IndexFunc(candidates, func(c Candidate) bool { return c.Provider == "agy" })
					if tc.wantModel == "" {
						if idx >= 0 {
							t.Fatalf("Candidates() included disallowed agy model %q", candidates[idx].Model)
						}
					} else if idx < 0 || candidates[idx].Model != tc.wantModel {
						t.Fatalf("Candidates() = %+v, want agy/%s", candidates, tc.wantModel)
					}
				})
			}
		})
	}
}

func TestOverlappingAliasAndPrefix(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	claudePM := cfg.ProviderModels["claude"]
	if claudePM.Aliases == nil {
		claudePM.Aliases = make(map[string]string)
	}
	// "gpt-review" matches both this Claude alias and Codex's "gpt-" prefix
	claudePM.Aliases["gpt-review"] = "claude-sonnet-5-5"
	cfg.ProviderModels["claude"] = claudePM

	// 1. inferProviderFromModel must resolve to claude deterministically
	family := inferProviderFromModel(&cfg, "gpt-review")
	if family != "claude" {
		t.Fatalf("inferProviderFromModel(gpt-review) = %q, want claude", family)
	}

	// 2. ProviderFamilyWithConfig must resolve to claude
	pf, err := ProviderFamilyWithConfig(&cfg, "gpt-review")
	if err != nil || pf != "claude" {
		t.Fatalf("ProviderFamilyWithConfig(gpt-review) = %q, %v; want claude", pf, err)
	}

	// 3. Candidates routing with --model gpt-review routes to claude
	candidates, err := Candidates(Task{}, Options{Config: &cfg, Model: "gpt-review", NoFallback: true}, quota.State{}, time.Now())
	if err != nil {
		t.Fatalf("Candidates(gpt-review) error: %v", err)
	}
	if len(candidates) != 1 || candidates[0].Provider != "claude" || candidates[0].Model != "claude-sonnet-5-5" {
		t.Fatalf("Candidates(gpt-review) = %+v; want claude claude-sonnet-5-5", candidates)
	}
}

func TestCodexAliasRouting(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	codexPM := cfg.ProviderModels["codex"]
	if codexPM.Aliases == nil {
		codexPM.Aliases = make(map[string]string)
	}
	codexPM.Aliases["sol"] = "gpt-6.1-sol"
	cfg.ProviderModels["codex"] = codexPM
	cfg.Tiers["fast"]["codex"] = "sol"
	// 1.Directly requested alias --model sol
	candidates, err := Candidates(Task{}, Options{Model: "sol", NoFallback: true, Config: &cfg}, quota.State{}, time.Now())
	if err != nil {
		t.Fatalf("Candidates(sol) error: %v", err)
	}
	if len(candidates) != 1 || candidates[0].Provider != "codex" || candidates[0].Model != "gpt-6.1-sol" {
		t.Fatalf("Candidates(sol) = %+v, want codex gpt-6.1-sol", candidates)
	}

	// 2. Alias used in tier mapping
	candidates, err = Candidates(Task{}, Options{Provider: "codex", Tier: "fast", NoFallback: true, Config: &cfg}, quota.State{}, time.Now())
	if err != nil {
		t.Fatalf("Candidates(tier fast) error: %v", err)
	}
	if len(candidates) != 1 || candidates[0].Provider != "codex" || candidates[0].Model != "gpt-6.1-sol" {
		t.Fatalf("Candidates(tier fast) = %+v, want codex gpt-6.1-sol", candidates)
	}
}

func TestCandidatesDeduplicatesProviders(t *testing.T) {
	t.Run("all active with duplicates and mixed case", func(t *testing.T) {
		cfg := provider.DefaultModelConfig()
		cfg.Providers = []string{"Codex", "codex", " Claude ", "claude", "AGY", "agy", "codex"}
		cfg.DisabledProviders = []string{}

		candidates, err := Candidates(Task{}, Options{Tier: "balanced", Config: &cfg}, quota.State{}, time.Now())
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 3 {
			t.Fatalf("Candidates() = %+v, want 3 unique providers", candidates)
		}
		seen := make(map[string]bool)
		for _, c := range candidates {
			if seen[c.Provider] {
				t.Errorf("duplicate candidate provider %q in %+v", c.Provider, candidates)
			}
			seen[c.Provider] = true
		}
		if candidates[0].Provider != "codex" || candidates[1].Provider != "claude" || candidates[2].Provider != "agy" {
			t.Errorf("Candidates() order = %+v, want [codex claude agy]", candidates)
		}
	})

	t.Run("disabled duplicates normalized", func(t *testing.T) {
		cfg := provider.DefaultModelConfig()
		cfg.Providers = []string{"Claude", "claude", "Codex", "AGY"}
		cfg.DisabledProviders = []string{"AGY", " agy "}

		candidates, err := Candidates(Task{}, Options{Tier: "balanced", Config: &cfg}, quota.State{}, time.Now())
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 2 || candidates[0].Provider != "claude" || candidates[1].Provider != "codex" {
			t.Fatalf("Candidates() = %+v, want [claude codex]", candidates)
		}
	})
}

func TestExcludedProvidersSkipModelValidation(t *testing.T) {
	// Narrow the Claude and AGY allowlists while retaining their inherited balanced tier models.
	cfg := provider.DefaultModelConfig()
	claudePM := cfg.ProviderModels["claude"]
	claudePM.AllowedPrefixes = []string{}
	claudePM.AllowedModels = []string{"claude-haiku-5-5"}
	cfg.ProviderModels["claude"] = claudePM

	agyPM := cfg.ProviderModels["agy"]
	agyPM.AllowedPrefixes = []string{}
	agyPM.AllowedModels = []string{"gemini-4-hydrogen-high"}
	cfg.ProviderModels["agy"] = agyPM

	for _, tc := range []struct {
		name         string
		options      Options
		wantProvider string
		wantModel    string
		wantErr      string
	}{
		{
			name:         "codex with no-fallback ignores narrowed claude and agy tier models",
			options:      Options{Provider: "codex", Tier: "balanced", NoFallback: true},
			wantProvider: "codex",
			wantModel:    "gpt-6.2-sol",
		},
		{
			name:         "inferred codex model with no-fallback ignores narrowed claude and agy tier models",
			options:      Options{Model: "gpt-6-astra", Tier: "balanced", NoFallback: true},
			wantProvider: "codex",
			wantModel:    "gpt-6-astra",
		},
		{
			name:         "strict sandbox auto provider ignores narrowed claude and agy tier models",
			options:      Options{Tier: "balanced", StrictSandbox: true},
			wantProvider: "codex",
			wantModel:    "gpt-6.2-sol",
		},
		{
			name:         "strict sandbox explicit codex ignores narrowed claude and agy tier models",
			options:      Options{Provider: "codex", Tier: "balanced", StrictSandbox: true},
			wantProvider: "codex",
			wantModel:    "gpt-6.2-sol",
		},
		{
			name:         "explicit exclude ignores narrowed claude and agy tier models",
			options:      Options{Tier: "balanced", Exclude: []string{"claude", "agy"}},
			wantProvider: "codex",
			wantModel:    "gpt-6.2-sol",
		},
		{
			name:    "eligible codex model validation preserved under no-fallback",
			options: Options{Provider: "codex", Model: "invalid-codex", Tier: "balanced", NoFallback: true},
			wantErr: "unsupported codex model",
		},
		{
			name:    "eligible codex model validation preserved under strict sandbox",
			options: Options{Provider: "codex", Model: "invalid-codex", Tier: "balanced", StrictSandbox: true},
			wantErr: "unsupported codex model",
		},
		{
			name:    "eligible fallback provider validation preserved when fallback enabled",
			options: Options{Provider: "codex", Tier: "balanced", NoFallback: false},
			wantErr: "unsupported claude model",
		},
		{
			name:    "explicit claude validation preserved under no-fallback",
			options: Options{Provider: "claude", Tier: "balanced", NoFallback: true},
			wantErr: "unsupported claude model",
		},
		{
			name:    "incompatible primary rejected under strict sandbox",
			options: Options{Provider: "claude", Tier: "balanced", StrictSandbox: true},
			wantErr: "cannot guarantee requested sandbox capability",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.options
			opts.Config = &cfg
			candidates, err := Candidates(Task{}, opts, quota.State{}, time.Now())
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Candidates() = %+v, %v; want error containing %q", candidates, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Candidates() unexpected error: %v", err)
			}
			if len(candidates) != 1 || candidates[0].Provider != tc.wantProvider || candidates[0].Model != tc.wantModel {
				t.Fatalf("Candidates() = %+v; want [%s/%s]", candidates, tc.wantProvider, tc.wantModel)
			}
		})
	}
}

func TestAGYEffortRoutingAndQuota(t *testing.T) {
	now := time.Now()

	t.Run("explicit effort overrides alias", func(t *testing.T) {
		candidates, err := Candidates(Task{}, Options{Provider: "agy", Model: "helium", Effort: "high", NoFallback: true}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 1 || candidates[0].Model != "gemini-helium-high" {
			t.Fatalf("Candidates() = %+v, want gemini-helium-high", candidates)
		}

		candidates, err = Candidates(Task{}, Options{Provider: "agy", Model: "helium", Effort: "xhigh", NoFallback: true}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 1 || candidates[0].Model != "gemini-helium-xhigh" {
			t.Fatalf("Candidates() = %+v, want gemini-helium-xhigh", candidates)
		}
	})

	t.Run("effort overrides tier default while empty effort preserves tier", func(t *testing.T) {
		candidates, err := Candidates(Task{}, Options{Provider: "agy", Effort: "high", NoFallback: true}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 1 || candidates[0].Model != "gemini-helium-high" {
			t.Fatalf("Candidates() = %+v, want gemini-helium-high", candidates)
		}

		candidates, err = Candidates(Task{}, Options{Provider: "agy", Effort: "", Tier: "deep", NoFallback: true}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 1 || candidates[0].Model != "gemini-4-neon-high" {
			t.Fatalf("Candidates() = %+v, want gemini-4-neon-high", candidates)
		}

		candidates, err = Candidates(Task{}, Options{Provider: "agy", Model: "neon", Effort: "low", NoFallback: true}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 1 || candidates[0].Model != "gemini-4-neon-low" {
			t.Fatalf("Candidates() = %+v, want gemini-4-neon-low", candidates)
		}

		candidates, err = Candidates(Task{}, Options{Provider: "agy", Model: "neon-high", Effort: "low", NoFallback: true}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 1 || candidates[0].Model != "gemini-4-neon-high" {
			t.Fatalf("Candidates() = %+v, want gemini-4-neon-high", candidates)
		}

		candidates, err = Candidates(Task{}, Options{Provider: "agy", Model: "neon", Effort: "xhigh", NoFallback: true}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 1 || candidates[0].Model != "gemini-4-neon-xhigh" {
			t.Fatalf("Candidates() = %+v, want gemini-4-neon-xhigh", candidates)
		}
	})

	t.Run("explicit suffix preserved over effort flag", func(t *testing.T) {
		candidates, err := Candidates(Task{}, Options{Provider: "agy", Model: "helium-low", Effort: "high", NoFallback: true}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 1 || candidates[0].Model != "gemini-helium-low" {
			t.Fatalf("Candidates() = %+v, want gemini-helium-low", candidates)
		}

		candidates, err = Candidates(Task{}, Options{Provider: "agy", Model: "helium-xhigh", Effort: "low", NoFallback: true}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 1 || candidates[0].Model != "gemini-helium-xhigh" {
			t.Fatalf("Candidates() = %+v, want gemini-helium-xhigh", candidates)
		}
	})

	t.Run("quota blocking applies to resolved effort model", func(t *testing.T) {
		state := quota.State{
			Entries: map[string]quota.Entry{
				"agy/gemini-helium-high": {Until: now.Add(time.Hour)},
			},
		}
		candidates, err := Candidates(Task{}, Options{Provider: "agy", Model: "helium", Effort: "high", NoFallback: true}, state, now)
		if err == nil {
			t.Fatalf("Candidates() = %+v, want quota blocked error", candidates)
		}
		if _, ok := err.(*UnavailableError); !ok {
			t.Fatalf("Candidates() error = %v, want *UnavailableError", err)
		}

		stateX := quota.State{
			Entries: map[string]quota.Entry{
				"agy/gemini-helium-xhigh": {Until: now.Add(time.Hour)},
			},
		}
		candidates, err = Candidates(Task{}, Options{Provider: "agy", Model: "helium", Effort: "xhigh", NoFallback: true}, stateX, now)
		if err == nil {
			t.Fatalf("Candidates() = %+v, want quota blocked error", candidates)
		}
		if _, ok := err.(*UnavailableError); !ok {
			t.Fatalf("Candidates() error = %v, want *UnavailableError", err)
		}
	})
}

func TestRoleScopedModelRouting(t *testing.T) {
	now := time.Now()

	t.Run("balanced tier role excludes agy flash and returns claude and codex", func(t *testing.T) {
		for _, role := range []string{"review", "reviewer", "critic", "dual", "synthesis"} {
			t.Run(role, func(t *testing.T) {
				candidates, err := Candidates(Task{}, Options{Role: role, Tier: "balanced"}, quota.State{}, now)
				if err != nil {
					t.Fatalf("Candidates() error: %v", err)
				}
				if len(candidates) != 2 {
					t.Fatalf("Candidates() = %+v, want exactly 2 candidates (claude and codex)", candidates)
				}
				for _, c := range candidates {
					if c.Provider == "agy" {
						t.Fatalf("Candidates() unexpectedly included agy: %+v", candidates)
					}
				}
				if (candidates[0].Provider != "claude" && candidates[0].Provider != "codex") ||
					(candidates[1].Provider != "claude" && candidates[1].Provider != "codex") {
					t.Fatalf("Candidates() = %+v, want claude and codex", candidates)
				}
			})
		}
	})

	t.Run("deep tier role includes agy neon-high", func(t *testing.T) {
		for _, role := range []string{"review", "critic", "dual", "synthesis"} {
			t.Run(role, func(t *testing.T) {
				candidates, err := Candidates(Task{}, Options{Role: role, Tier: "deep"}, quota.State{}, now)
				if err != nil {
					t.Fatalf("Candidates() error: %v", err)
				}
				var foundAGY *Candidate
				for i := range candidates {
					if candidates[i].Provider == "agy" {
						foundAGY = &candidates[i]
						break
					}
				}
				if foundAGY == nil {
					t.Fatalf("Candidates() = %+v, want agy included in candidates", candidates)
				}
				if foundAGY.Model != "gemini-4-neon-high" {
					t.Fatalf("Candidates() agy model = %q, want gemini-4-neon-high", foundAGY.Model)
				}
			})
		}
	})

	t.Run("explicit agy with balanced tier rejected for review role", func(t *testing.T) {
		candidates, err := Candidates(Task{}, Options{Role: "review", Provider: "agy", Tier: "balanced"}, quota.State{}, now)
		if err == nil {
			t.Fatalf("Candidates() = %+v, want error", candidates)
		}
		if _, ok := err.(*UnavailableError); ok {
			t.Fatalf("Candidates() returned *UnavailableError, want explicit validation error: %v", err)
		}
		wantMsg := "is not allowed for review role: only gemini-4-neon-* models are allowed"
		if !strings.Contains(err.Error(), wantMsg) {
			t.Fatalf("Candidates() error = %v, want substring %q", err, wantMsg)
		}
	})

	t.Run("explicit helium-high rejected for critic role", func(t *testing.T) {
		candidates, err := Candidates(Task{}, Options{Role: "critic", Model: "helium-high"}, quota.State{}, now)
		if err == nil {
			t.Fatalf("Candidates() = %+v, want error", candidates)
		}
		wantMsg := "is not allowed for critic role: only gemini-4-neon-* models are allowed"
		if !strings.Contains(err.Error(), wantMsg) {
			t.Fatalf("Candidates() error = %v, want substring %q", err, wantMsg)
		}
	})

	t.Run("explicit neon succeeds for critic role at balanced tier", func(t *testing.T) {
		candidates, err := Candidates(Task{}, Options{Role: "critic", Model: "neon", Tier: "balanced"}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) == 0 || candidates[0].Provider != "agy" || candidates[0].Model != "gemini-4-neon-high" {
			t.Fatalf("Candidates() = %+v, want primary agy/gemini-4-neon-high", candidates)
		}
	})

	t.Run("builder and runner allow both helium-medium and neon-high", func(t *testing.T) {
		for _, role := range []string{"builder", "runner"} {
			t.Run(role, func(t *testing.T) {
				balanced, err := Candidates(Task{}, Options{Role: role, Provider: "agy", Tier: "balanced"}, quota.State{}, now)
				if err != nil {
					t.Fatalf("Candidates(balanced) error: %v", err)
				}
				if len(balanced) == 0 || balanced[0].Model != "gemini-helium-medium" {
					t.Fatalf("Candidates(balanced) = %+v, want gemini-helium-medium", balanced)
				}

				deep, err := Candidates(Task{}, Options{Role: role, Provider: "agy", Tier: "deep"}, quota.State{}, now)
				if err != nil {
					t.Fatalf("Candidates(deep) error: %v", err)
				}
				if len(deep) == 0 || deep[0].Model != "gemini-4-neon-high" {
					t.Fatalf("Candidates(deep) = %+v, want gemini-4-neon-high", deep)
				}
			})
		}
	})

	t.Run("excluded agy validates unsupported model", func(t *testing.T) {
		for _, m := range []string{"gemini-4-argon-high", "flash-high"} {
			candidates, err := Candidates(Task{}, Options{Role: "review", Model: m, Exclude: []string{"agy"}}, quota.State{}, now)
			if err == nil {
				t.Fatalf("Candidates(%s) = %+v, want error", m, candidates)
			}
			if !strings.Contains(err.Error(), "unsupported agy model") {
				t.Fatalf("Candidates(%s) error = %v, want substring %q", m, err, "unsupported agy model")
			}
		}
	})

	t.Run("excluded agy validates role ineligible helium-high", func(t *testing.T) {
		candidates, err := Candidates(Task{}, Options{Role: "review", Model: "helium-high", Exclude: []string{"agy"}}, quota.State{}, now)
		if err == nil {
			t.Fatalf("Candidates() = %+v, want error", candidates)
		}
		wantMsg := "is not allowed for review role: only gemini-4-neon-* models are allowed"
		if !strings.Contains(err.Error(), wantMsg) {
			t.Fatalf("Candidates() error = %v, want substring %q", err, wantMsg)
		}
	})

	t.Run("excluded agy validates role ineligible balanced tier in dual", func(t *testing.T) {
		candidates, err := Candidates(Task{}, Options{Role: "dual", Provider: "agy", Tier: "balanced", Exclude: []string{"agy"}}, quota.State{}, now)
		if err == nil {
			t.Fatalf("Candidates() = %+v, want error", candidates)
		}
		wantMsg := "is not allowed for dual role: only gemini-4-neon-* models are allowed"
		if !strings.Contains(err.Error(), wantMsg) {
			t.Fatalf("Candidates() error = %v, want substring %q", err, wantMsg)
		}
	})

	t.Run("valid neon model excluded via author agy falls back to claude and codex", func(t *testing.T) {
		candidates, err := Candidates(Task{}, Options{Role: "review", Model: "neon", Exclude: []string{"agy"}}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 2 {
			t.Fatalf("Candidates() = %+v, want 2 fallback candidates (claude and codex)", candidates)
		}
		for _, c := range candidates {
			if c.Provider == "agy" {
				t.Fatalf("Candidates() unexpectedly included excluded agy: %+v", candidates)
			}
		}
	})

	t.Run("valid builder claude model when claude disabled falls back to codex and agy", func(t *testing.T) {
		cfg := provider.DefaultModelConfig()
		cfg.DisabledProviders = []string{"claude"}

		candidates, err := Candidates(Task{}, Options{Role: "builder", Model: "claude-sonnet-5-5", Config: &cfg}, quota.State{}, now)
		if err != nil {
			t.Fatalf("Candidates() error: %v", err)
		}
		if len(candidates) != 2 {
			t.Fatalf("Candidates() = %+v, want 2 fallback candidates (codex and agy)", candidates)
		}
		for _, c := range candidates {
			if c.Provider == "claude" {
				t.Fatalf("Candidates() unexpectedly included disabled claude: %+v", candidates)
			}
		}
	})
}

func TestOptionsConfigIsolation(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	beforeActive := provider.ActiveModelConfig()

	tests := []struct {
		name         string
		cfg          func() *provider.ModelConfig
		opts         Options
		wantProvider string
		wantModel    string
		wantAbsent   string
		wantErr      bool
		wantErrSub   string
	}{
		{
			name: "disabled providers in custom config without mutating active config",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.DisabledProviders = []string{"claude", "agy"}
				return &c
			},
			opts:         Options{},
			wantProvider: "codex",
			wantAbsent:   "claude",
		},
		{
			name: "custom tier and disabled provider in options config",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.Tiers["balanced"] = map[string]string{
					"codex": "gpt-5.4-mini",
				}
				c.DisabledProviders = []string{"claude"}
				return &c
			},
			opts:         Options{Role: "builder", Tier: "balanced"},
			wantProvider: "codex",
			wantModel:    "gpt-5.4-mini",
			wantAbsent:   "claude",
		},
		{
			name: "custom role provider restriction allows configured provider",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.Roles.Review = []string{"codex"}
				return &c
			},
			opts:         Options{Role: "review"},
			wantProvider: "codex",
			wantAbsent:   "claude",
		},
		{
			name: "custom role provider restriction rejects provider allowed by active config",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.Roles.Review = []string{"codex"}
				return &c
			},
			opts:       Options{Role: "review", Provider: "claude"},
			wantErr:    true,
			wantErrSub: "claude is not allowed for review role",
		},
		{
			name: "custom role model prefix allows matching model",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.ProviderModels["codex"] = provider.ProviderModelConfig{
					DefaultModel:        "gpt-5.4",
					AllowedPrefixes:     []string{"gpt-"},
					RoleAllowedPrefixes: map[string][]string{"review": {"gpt-5."}},
				}
				return &c
			},
			opts:         Options{Role: "review", Provider: "codex", Model: "gpt-5.4"},
			wantProvider: "codex",
			wantModel:    "gpt-5.4",
		},
		{
			name: "custom role model prefix rejects model allowed by active config",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.ProviderModels["codex"] = provider.ProviderModelConfig{
					DefaultModel:        "gpt-5.4",
					AllowedPrefixes:     []string{"gpt-"},
					RoleAllowedPrefixes: map[string][]string{"review": {"gpt-5."}},
				}
				return &c
			},
			opts:       Options{Role: "review", Provider: "codex", Model: "gpt-6-astra"},
			wantErr:    true,
			wantErrSub: "is not allowed for review role",
		},
		{
			name: "custom claude alias and allowlist accepted despite active config",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.ProviderModels["claude"] = provider.ProviderModelConfig{
					DefaultModel:  "claude-custom-1",
					AllowedModels: []string{"claude-custom-1"},
					Aliases:       map[string]string{"custom-sonnet": "claude-custom-1"},
				}
				return &c
			},
			opts:         Options{Provider: "claude", Model: "custom-sonnet"},
			wantProvider: "claude",
			wantModel:    "claude-custom-1",
		},
		{
			name: "custom claude allowlist rejects active config model",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.ProviderModels["claude"] = provider.ProviderModelConfig{
					DefaultModel:  "claude-custom-1",
					AllowedModels: []string{"claude-custom-1"},
				}
				return &c
			},
			opts:       Options{Provider: "claude", Model: "claude-sonnet-5-6"},
			wantErr:    true,
			wantErrSub: "unsupported claude model",
		},
		{
			name: "custom codex alias and allowlist accepted despite active config",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.ProviderModels["codex"] = provider.ProviderModelConfig{
					DefaultModel:  "custom-codex-1",
					AllowedModels: []string{"custom-codex-1"},
					Aliases:       map[string]string{"c-alias": "custom-codex-1"},
				}
				return &c
			},
			opts:         Options{Provider: "codex", Model: "c-alias"},
			wantProvider: "codex",
			wantModel:    "custom-codex-1",
		},
		{
			name: "custom codex allowlist rejects active config model",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.ProviderModels["codex"] = provider.ProviderModelConfig{
					DefaultModel:  "custom-codex-1",
					AllowedModels: []string{"custom-codex-1"},
				}
				return &c
			},
			opts:       Options{Provider: "codex", Model: "gpt-6.1-sol"},
			wantErr:    true,
			wantErrSub: "unsupported codex model",
		},
		{
			name: "custom agy allowlist with auto critic effort uses options config",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.ProviderModels["agy"] = provider.ProviderModelConfig{
					DefaultModel:  "gemini-5-carbon-high",
					AllowedModels: []string{"gemini-5-carbon", "gemini-5-carbon-high"},
					Aliases:       map[string]string{"custom-carbon": "gemini-5-carbon"},
				}
				return &c
			},
			opts:         Options{Provider: "agy", Model: "custom-carbon", AutoCriticEffort: true, Tier: "deep"},
			wantProvider: "agy",
			wantModel:    "gemini-5-carbon-high",
		},
		{
			name:         "active agy allowlist accepts helium model",
			cfg:          func() *provider.ModelConfig { return nil },
			opts:         Options{Provider: "agy", Model: "gemini-helium-low", AutoCriticEffort: true},
			wantProvider: "agy",
			wantModel:    "gemini-helium-low",
		},
		{
			name: "custom agy allowlist rejects active config model",
			cfg: func() *provider.ModelConfig {
				c := provider.DefaultModelConfig()
				c.ProviderModels["agy"] = provider.ProviderModelConfig{
					DefaultModel:  "gemini-5-carbon-high",
					AllowedModels: []string{"gemini-5-carbon-high"},
				}
				return &c
			},
			opts:       Options{Provider: "agy", Model: "gemini-helium-low", AutoCriticEffort: true},
			wantErr:    true,
			wantErrSub: "unsupported agy model",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := tc.cfg()
			opts := tc.opts
			opts.Config = cfg

			candidates, err := Candidates(Task{}, opts, quota.State{}, now)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Candidates() error = %v, wantErr %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(provider.ActiveModelConfig(), beforeActive) {
				t.Fatalf("ActiveModelConfig() mutated by Options.Config call")
			}
			if tc.wantErr {
				if tc.wantErrSub != "" && !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("Candidates() error = %q, want substring %q", err.Error(), tc.wantErrSub)
				}
				return
			}
			var found bool
			for _, c := range candidates {
				if c.Provider == tc.wantAbsent {
					t.Fatalf("Candidates() unexpectedly included %q: %+v", tc.wantAbsent, candidates)
				}
				if c.Provider == tc.wantProvider {
					found = true
					if tc.wantModel != "" && c.Model != tc.wantModel {
						t.Fatalf("Candidates() model = %q, want %q", c.Model, tc.wantModel)
					}
				}
			}
			if !found {
				t.Fatalf("Candidates() missing %q: %+v", tc.wantProvider, candidates)
			}
		})
	}
}

func TestProviderFamilyWithConfig(t *testing.T) {
	customCfg := provider.DefaultModelConfig()
	customCfg.ProviderModels["codex"] = provider.ProviderModelConfig{
		Aliases: map[string]string{
			"custom-codex-alias": "gpt-5.4",
		},
	}

	tests := []struct {
		name    string
		cfg     *provider.ModelConfig
		input   string
		want    string
		wantErr bool
	}{
		{
			name:  "custom config alias resolves to codex",
			cfg:   &customCfg,
			input: "custom-codex-alias",
			want:  "codex",
		},
		{
			name:    "default active config does not know custom alias",
			cfg:     nil,
			input:   "custom-codex-alias",
			wantErr: true,
		},
		{
			name:  "nil config falls back to active config for standard provider",
			cfg:   nil,
			input: "claude",
			want:  "claude",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ProviderFamilyWithConfig(tc.cfg, tc.input)
			if (err != nil) != tc.wantErr {
				t.Fatalf("ProviderFamilyWithConfig() error = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Fatalf("ProviderFamilyWithConfig() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOptionsIgnoreAdapterCooldown(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	cfg := provider.DefaultModelConfig()
	cfg.DisabledProviders = []string{"agy", "codex"}
	claudeModel := cfg.ProviderModels["claude"].DefaultModel

	tests := []struct {
		name                  string
		entries               map[string]quota.Entry
		ignoreAdapterCooldown bool
		wantErr               bool
		wantProvider          string
	}{
		{
			name: "respects model transient cooldown when IgnoreAdapterCooldown is false",
			entries: map[string]quota.Entry{
				"claude/" + claudeModel: {Class: quota.TransientExecError, Until: now.Add(10 * time.Minute)},
			},
			ignoreAdapterCooldown: false,
			wantErr:               true,
		},
		{
			name: "bypasses model transient cooldown when IgnoreAdapterCooldown is true",
			entries: map[string]quota.Entry{
				"claude/" + claudeModel: {Class: quota.TransientExecError, Until: now.Add(10 * time.Minute)},
			},
			ignoreAdapterCooldown: true,
			wantErr:               false,
			wantProvider:          "claude",
		},
		{
			name: "preserves provider-wide cooldown when IgnoreAdapterCooldown is true",
			entries: map[string]quota.Entry{
				"claude/*": {Class: quota.TransientExecError, Until: now.Add(10 * time.Minute)},
			},
			ignoreAdapterCooldown: true,
			wantErr:               true,
		},
		{
			name: "preserves QuotaExhausted circuit when IgnoreAdapterCooldown is true",
			entries: map[string]quota.Entry{
				"claude/" + claudeModel: {Class: quota.QuotaExhausted, Until: now.Add(10 * time.Minute)},
			},
			ignoreAdapterCooldown: true,
			wantErr:               true,
		},
		{
			name: "preserves AuthOrBinaryError circuit when IgnoreAdapterCooldown is true",
			entries: map[string]quota.Entry{
				"claude/" + claudeModel: {Class: quota.AuthOrBinaryError, Until: now.Add(10 * time.Minute)},
			},
			ignoreAdapterCooldown: true,
			wantErr:               true,
		},
		{
			name: "preserves RateLimited circuit when IgnoreAdapterCooldown is true",
			entries: map[string]quota.Entry{
				"claude/" + claudeModel: {Class: quota.RateLimited, Until: now.Add(10 * time.Minute)},
			},
			ignoreAdapterCooldown: true,
			wantErr:               true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			state := quota.State{Entries: tc.entries}
			candidates, err := Candidates(Task{}, Options{
				Config:                &cfg,
				IgnoreAdapterCooldown: tc.ignoreAdapterCooldown,
			}, state, now)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Candidates() error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr {
				if len(candidates) != 1 || candidates[0].Provider != tc.wantProvider {
					t.Fatalf("Candidates() = %+v, want single candidate %q", candidates, tc.wantProvider)
				}
			}
		})
	}
}

func TestOptionsIgnoreAdapterCooldownWithStore(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	cfg := provider.DefaultModelConfig()
	cfg.DisabledProviders = []string{"agy", "codex"}
	claudeModel := cfg.ProviderModels["claude"].DefaultModel

	tests := []struct {
		name             string
		record           func(ctx context.Context, store *quota.Store) error
		wantErr          bool
		wantProvider     string
		wantCircuitKey   string
		wantCircuitClass quota.ErrorClass
	}{
		{
			name: "adapter-only cooldown recorded via Store.Record is bypassed",
			record: func(ctx context.Context, store *quota.Store) error {
				return store.Record(ctx, "claude", claudeModel, quota.AdapterError, "malformed json", now)
			},
			wantErr:      false,
			wantProvider: "claude",
		},
		{
			name: "QuotaExhausted via Store.Record coexisting with AdapterError blocks repair",
			record: func(ctx context.Context, store *quota.Store) error {
				if err := store.Record(ctx, "claude", claudeModel, quota.AdapterError, "malformed json", now); err != nil {
					return err
				}
				return store.Record(ctx, "claude", claudeModel, quota.QuotaExhausted, "quota exceeded", now)
			},
			wantErr:          true,
			wantCircuitKey:   "claude/*",
			wantCircuitClass: quota.QuotaExhausted,
		},
		{
			name: "AuthOrBinaryError via Store.Record coexisting with AdapterError blocks repair",
			record: func(ctx context.Context, store *quota.Store) error {
				if err := store.Record(ctx, "claude", claudeModel, quota.AdapterError, "malformed json", now); err != nil {
					return err
				}
				return store.Record(ctx, "claude", claudeModel, quota.AuthOrBinaryError, "unauthorized", now)
			},
			wantErr:          true,
			wantCircuitKey:   "claude/*",
			wantCircuitClass: quota.AuthOrBinaryError,
		},
		{
			name: "RateLimited via Store.Record blocks repair",
			record: func(ctx context.Context, store *quota.Store) error {
				return store.Record(ctx, "claude", claudeModel, quota.RateLimited, "HTTP 429 rate limited", now)
			},
			wantErr:          true,
			wantCircuitKey:   "claude/" + claudeModel,
			wantCircuitClass: quota.RateLimited,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := &quota.Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := tc.record(ctx, store); err != nil {
				t.Fatalf("store.Record() error = %v", err)
			}
			state, err := store.Snapshot(ctx)
			if err != nil {
				t.Fatalf("store.Snapshot() error = %v", err)
			}
			candidates, err := Candidates(Task{}, Options{
				Config:                &cfg,
				IgnoreAdapterCooldown: true,
			}, state, now)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Candidates() error = %v, wantErr %v", err, tc.wantErr)
			}
			if !tc.wantErr {
				if len(candidates) != 1 || candidates[0].Provider != tc.wantProvider {
					t.Fatalf("Candidates() = %+v, want single candidate %q", candidates, tc.wantProvider)
				}
				return
			}
			if !state.Blocked("claude", claudeModel, now) {
				t.Fatalf("expected claude/%s to remain blocked", claudeModel)
			}
			entry, ok := state.Entries[tc.wantCircuitKey]
			if !ok || entry.Class != tc.wantCircuitClass || !entry.Until.After(now) {
				t.Fatalf("expected active %s entry for %q, got %+v (ok=%v)", tc.wantCircuitClass, tc.wantCircuitKey, entry, ok)
			}
		})
	}
}

func TestUnavailableErrorDetail(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name       string
		disabled   []string
		wantDetail string
	}{
		{
			name:       "all providers disabled populates Detail",
			disabled:   []string{"claude", "codex", "agy"},
			wantDetail: "disabled providers: claude, codex, agy",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := provider.DefaultModelConfig()
			cfg.DisabledProviders = tc.disabled

			_, err := Candidates(Task{}, Options{Config: &cfg}, quota.State{}, now)
			unavail, ok := err.(*UnavailableError)
			if !ok {
				t.Fatalf("Candidates() error = %v, want *UnavailableError", err)
			}
			if unavail.Detail != tc.wantDetail {
				t.Fatalf("UnavailableError.Detail = %q, want %q", unavail.Detail, tc.wantDetail)
			}
			const base = "no available providers: quota circuits or capability constraints exclude all candidates"
			wantErrMsg := base + " (" + tc.wantDetail + ")"
			if unavail.Error() != wantErrMsg {
				t.Fatalf("UnavailableError.Error() = %q, want %q", unavail.Error(), wantErrMsg)
			}
			if got := (&UnavailableError{}).Error(); got != base {
				t.Fatalf("empty-Detail Error() = %q, want %q", got, base)
			}
		})
	}
}

func TestRouteToAdapterMixedCaseProviderParity(t *testing.T) {
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	cfg := provider.ModelConfig{
		Providers: []string{"Claude", "Codex", "AGY"},
		Tiers: map[string]map[string]string{
			"balanced": {
				"Claude": "claude-custom-1",
				"Codex":  "gpt-custom-1",
				"AGY":    "gemini-custom-1",
			},
		},
		Roles: provider.RoleConfig{
			Review: []string{"Claude", "Codex", "AGY"},
		},
		ProviderModels: map[string]provider.ProviderModelConfig{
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

	cases := []struct {
		name         string
		providerName string
		alias        string
		wantModel    string
	}{
		{
			name:         "Claude mixed-case config",
			providerName: "claude",
			alias:        "c-alias",
			wantModel:    "claude-custom-1",
		},
		{
			name:         "Codex mixed-case config",
			providerName: "codex",
			alias:        "x-alias",
			wantModel:    "gpt-custom-1",
		},
		{
			name:         "AGY mixed-case config",
			providerName: "agy",
			alias:        "a-alias",
			wantModel:    "gemini-custom-1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cands, err := Candidates(Task{}, Options{
				Role:     "review",
				Provider: tc.providerName,
				Model:    tc.alias,
				Tier:     "balanced",
				Config:   &cfg,
			}, quota.State{}, now)
			if err != nil {
				t.Fatalf("Candidates() error = %v", err)
			}
			if len(cands) == 0 || cands[0].Provider != tc.providerName || cands[0].Model != tc.wantModel {
				t.Fatalf("Candidates()[0] = %+v, want provider=%q model=%q", cands, tc.providerName, tc.wantModel)
			}

			if !cfg.RoleAllowsModel("review", tc.providerName, cands[0].Model) {
				t.Fatalf("RoleAllowsModel(%q, %q, %q) = false, want true", "review", tc.providerName, cands[0].Model)
			}

			var resolved string
			switch tc.providerName {
			case "claude":
				resolved, err = provider.ResolveClaudeModelWithConfig(&cfg, cands[0].Model)
			case "codex":
				resolved, err = provider.ResolveCodexModelWithConfig(&cfg, cands[0].Model)
			case "agy":
				resolved, err = provider.ResolveAGYModelWithConfig(&cfg, cands[0].Model, "", "", true)
			default:
				t.Fatalf("unexpected provider %q", tc.providerName)
			}
			if err != nil {
				t.Fatalf("provider resolver(%q) error = %v", cands[0].Model, err)
			}
			if resolved != tc.wantModel {
				t.Fatalf("provider resolver(%q) = %q, want %q", cands[0].Model, resolved, tc.wantModel)
			}

			dir := t.TempDir()
			modelFile := filepath.Join(dir, "model.txt")
			scriptPath := filepath.Join(dir, "mock-cli.sh")
			script := "#!/bin/sh\nprev=\"\"\nmodel=\"\"\nout=\"\"\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"--model\" ]; then\n    model=\"$arg\"\n  elif [ \"$prev\" = \"-o\" ]; then\n    out=\"$arg\"\n  fi\n  prev=\"$arg\"\ndone\nprintf '%s' \"$model\" > " + modelFile + "\n"
			switch tc.providerName {
			case "claude":
				script += "printf '{\"result\":\"ok\",\"modelUsage\":{\"%s\":{\"inputTokens\":1,\"outputTokens\":1}}}\\n' \"$model\"\n"
			case "codex":
				script += "printf 'ok' > \"$out\"\n"
			case "agy":
				script += "printf '{\"result\":\"ok\"}\\n'\n"
			}
			if err := os.WriteFile(scriptPath, []byte(script), 0755); err != nil {
				t.Fatalf("write mock script: %v", err)
			}

			cmd := provider.Command{Path: scriptPath}
			req := provider.Request{Prompt: "hi", Model: cands[0].Model, RawModel: tc.alias, Routed: true}
			var res provider.Result
			switch tc.providerName {
			case "claude":
				res = (provider.Claude{Command: cmd, Config: &cfg}).Execute(context.Background(), req)
			case "codex":
				res = (provider.Codex{Command: cmd, Config: &cfg}).Execute(context.Background(), req)
			case "agy":
				res = (provider.AGY{Command: cmd, Config: &cfg}).Execute(context.Background(), req)
			}
			if res.Error != nil {
				t.Fatalf("%s.Execute() unexpected error: %v", tc.providerName, res.Error)
			}
			gotModel, err := os.ReadFile(modelFile)
			if err != nil {
				t.Fatalf("read recorded model: %v", err)
			}
			if string(gotModel) != tc.wantModel {
				t.Fatalf("emitted --model = %q, want %q", string(gotModel), tc.wantModel)
			}
		})
	}
}

func TestInvalidRoleContractError(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		provider string
		role     string
	}{
		{name: "auto provider typo", provider: "", role: "typo"},
		{name: "explicit provider typo", provider: "claude", role: "typo"},
		{name: "auto provider unknown", provider: "auto", role: "unknown-role"},
		{name: "explicit provider unknown", provider: "codex", role: "unknown-role"},
		{name: "auto provider unsupported coder", provider: "", role: "coder"},
		{name: "explicit provider unsupported coder", provider: "claude", role: "coder"},
		{name: "auto provider unsupported researcher", provider: "auto", role: "researcher"},
		{name: "explicit provider unsupported fast", provider: "agy", role: "fast"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidates, err := Candidates(Task{}, Options{Provider: tc.provider, Role: tc.role}, quota.State{}, now)
			if err == nil {
				t.Fatalf("Candidates() = %+v, want error", candidates)
			}
			if !strings.Contains(err.Error(), "invalid role") {
				t.Fatalf("Candidates() error = %v, want substring %q", err, "invalid role")
			}
		})
	}
}

func TestSupportedRolesAccepted(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	for _, role := range []string{"", "builder", "critic", "review", "reviewer", "dual", "synthesis", "runner"} {
		t.Run("role_"+role, func(t *testing.T) {
			candidates, err := Candidates(Task{}, Options{Role: role}, quota.State{}, now)
			if err != nil {
				t.Fatalf("Candidates(role=%q) unexpected error: %v", role, err)
			}
			if len(candidates) == 0 {
				t.Fatalf("Candidates(role=%q) returned no candidates", role)
			}
		})
	}
}

func TestRoutingPriorsAndPairingPreference(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name         string
		task         Task
		options      Options
		wantProvider string
	}{
		{
			name: "routing_priors_overrides_hardcoded_coding_preference",
			task: Task{Kind: "coding", Complexity: "complex"},
			options: Options{
				Config: func() *provider.ModelConfig {
					cfg := provider.DefaultModelConfig()
					cfg.RoutingPriors = map[string]map[string]map[string]int{
						"coding": {
							"complex": {
								"agy":    80,
								"codex":  10,
								"claude": 5,
							},
						},
					}
					return &cfg
				}(),
			},
			wantProvider: "agy",
		},
		{
			name: "nil_routing_priors_falls_back_to_hardcoded_coding",
			task: Task{Kind: "coding", Complexity: "complex"},
			options: Options{
				Tier: "deep",
				Config: func() *provider.ModelConfig {
					cfg := provider.DefaultModelConfig()
					return &cfg
				}(),
			},
			wantProvider: "codex",
		},
		{
			name: "pairing_preference_ranks_preferred_critic_first",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:          "critic",
				AuthorExclude: []string{"agy"},
				Config: func() *provider.ModelConfig {
					cfg := provider.DefaultModelConfig()
					cfg.PairingPreference = map[string][]string{
						"agy": {"claude", "codex"},
					}
					return &cfg
				}(),
			},
			wantProvider: "claude",
		},
		{
			name: "explicit_provider_pin_never_overridden_by_extreme_routing_priors",
			task: Task{Kind: "coding", Complexity: "complex"},
			options: Options{
				Provider: "codex",
				Config: func() *provider.ModelConfig {
					cfg := provider.DefaultModelConfig()
					cfg.RoutingPriors = map[string]map[string]map[string]int{
						"coding": {
							"complex": {
								"agy":   100000,
								"codex": -100000,
							},
						},
					}
					return &cfg
				}(),
			},
			wantProvider: "codex",
		},
		{
			name: "explicit_model_pin_never_overridden_by_extreme_routing_priors_or_pairing",
			task: Task{Kind: "coding", Complexity: "complex"},
			options: Options{
				Model:         "claude-sonnet-5-5",
				AuthorExclude: []string{"agy"},
				Config: func() *provider.ModelConfig {
					cfg := provider.DefaultModelConfig()
					cfg.RoutingPriors = map[string]map[string]map[string]int{
						"coding": {
							"complex": {
								"codex":  100000,
								"claude": -100000,
							},
						},
					}
					cfg.PairingPreference = map[string][]string{
						"agy": {"codex", "claude"},
					}
					return &cfg
				}(),
			},
			wantProvider: "claude",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			candidates, err := Candidates(tc.task, tc.options, quota.State{}, now)
			if err != nil {
				t.Fatalf("Candidates() error = %v", err)
			}
			if len(candidates) == 0 {
				t.Fatal("Candidates() returned empty slice")
			}
			if candidates[0].Provider != tc.wantProvider {
				t.Fatalf("top provider = %q, want %q (all=%+v)", candidates[0].Provider, tc.wantProvider, candidates)
			}
		})
	}
}

func TestBalanceRolesDistribution(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	cfg.DisabledProviders = []string{"claude"}
	cfg.BalanceRoles = []string{"builder"}
	reversed := cfg
	reversed.Providers = []string{"agy", "codex", "claude"}
	now := time.Now()
	wins := make(map[string]int)
	state := quota.State{}
	for i := 0; i < 200; i++ {
		opts := Options{Config: &cfg, Role: "builder", ExperimentSeed: fmt.Sprintf("workflow-%d", i)}
		candidates, err := Candidates(Task{}, opts, state, now)
		if err != nil || len(candidates) != 2 {
			t.Fatalf("Candidates(seed=%q) = %+v, %v, want two eligible providers", opts.ExperimentSeed, candidates, err)
		}
		winner := candidates[0].Provider
		wins[winner]++

		opts.Config = &reversed
		for _, noFallback := range []bool{false, true} {
			opts.NoFallback = noFallback
			wantCount := 2
			if noFallback {
				wantCount = 1
			}
			repeated, err := Candidates(Task{}, opts, state, now.Add(time.Second))
			if err != nil || len(repeated) != wantCount || repeated[0].Provider != winner {
				t.Fatalf("Candidates(seed=%q, NoFallback=%t) = %+v, %v, want %d candidates led by %s", opts.ExperimentSeed, noFallback, repeated, err, wantCount, winner)
			}
		}
	}
	for _, prov := range []string{"agy", "codex"} {
		if wins[prov] < 80 || wins[prov] > 120 {
			t.Errorf("wins = %v, want each provider to win 80–120 times across 200 seeds", wins)
		}
	}
}

func TestBalanceRolesSelection(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	cfg.BalanceRoles = []string{"builder"}
	baseline := []string{"claude", "codex", "agy"}
	now := time.Now()
	for _, tc := range []struct {
		name, prefixHash string
		options          Options
		want             []string
	}{
		{"workflow seed takes priority", "prefix-0", Options{Role: " BUILDER ", ExperimentSeed: "workflow-9"}, []string{"agy", "claude", "codex"}},
		{"prefix hash fallback", "prefix-0", Options{Role: "builder"}, []string{"codex", "claude", "agy"}},
		{"no seed", "", Options{Role: "builder"}, baseline},
		{"unconfigured role", "", Options{Role: "research", ExperimentSeed: "workflow-9"}, baseline},
		{"no role", "", Options{Role: "runner", ExperimentSeed: "workflow-9"}, baseline},
		{"provider pin", "", Options{Role: "builder", Provider: "claude", ExperimentSeed: "workflow-9"}, baseline},
		{"model pin", "", Options{Role: "builder", Model: "sonnet", ExperimentSeed: "workflow-9"}, baseline},
		{"experiment", "", Options{Role: "builder", ExperimentID: experiment.IDBuilderEffortAB, ExperimentSeed: "workflow-9"}, baseline},
		{"caller exclusion", "", Options{Role: "builder", Exclude: []string{"agy"}, ExperimentSeed: "workflow-0"}, []string{"codex", "claude"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.options
			opts.Config = &cfg
			candidates, err := Candidates(Task{PrefixHash: tc.prefixHash}, opts, quota.State{}, now)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, c := range candidates {
				got = append(got, c.Provider)
				if c.Arm != "" || c.SelectionProbability != 0 {
					t.Errorf("unexpected experiment metadata for %+v", c)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("candidate order = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestBoundedExplorationInvariants(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	exploreRoll := 0.02
	exploitRoll := 0.50

	restrictiveRoleCfg := func() *provider.ModelConfig {
		cfg := provider.DefaultModelConfig()
		cfg.ProviderModels["agy"] = provider.ProviderModelConfig{
			DefaultModel:        cfg.ProviderModels["agy"].DefaultModel,
			AllowedPrefixes:     cfg.ProviderModels["agy"].AllowedPrefixes,
			RoleAllowedPrefixes: map[string][]string{"critic": {}},
			Aliases:             cfg.ProviderModels["agy"].Aliases,
		}
		return &cfg
	}

	tests := []struct {
		name           string
		options        Options
		state          quota.State
		wantExplore    bool
		wantExploit    bool
		wantTop        string
		wantModel      string
		forbiddenProvs []string
	}{
		{
			name: "explores_non_top_when_roll_below_epsilon",
			options: Options{
				ExperimentID: "exp-1",
				ExploreRoll:  &exploreRoll,
			},
			wantExplore: true,
		},
		{
			name: "exploits_top_when_roll_above_epsilon",
			options: Options{
				ExperimentID: "exp-1",
				ExploreRoll:  &exploitRoll,
			},
			wantExploit: true,
		},
		{
			name: "explicit_provider_pin_never_explores",
			options: Options{
				Provider:     "claude",
				ExperimentID: "exp-1",
				ExploreRoll:  &exploreRoll,
			},
			wantTop: "claude",
		},
		{
			name: "explicit_model_pin_never_explores",
			options: Options{
				Model:        "claude-sonnet-5-5",
				ExperimentID: "exp-1",
				ExploreRoll:  &exploreRoll,
			},
			wantTop:   "claude",
			wantModel: "claude-sonnet-5-5",
		},
		{
			name: "exploration_preserves_orthogonality_and_role_disallowed",
			options: Options{
				Role:          "critic",
				AuthorExclude: []string{"agy"},
				ExperimentID:  "exp-2",
				ExploreRoll:   &exploreRoll,
			},
			wantExplore:    true,
			forbiddenProvs: []string{"agy"},
		},
		{
			name: "exploration_preserves_restrictive_role_allowlist",
			options: Options{
				Role:         "critic",
				Config:       restrictiveRoleCfg(),
				ExperimentID: "exp-3",
				ExploreRoll:  &exploreRoll,
			},
			wantExplore:    true,
			forbiddenProvs: []string{"agy"},
		},
		{
			name: "exploration_preserves_strict_sandbox",
			options: Options{
				Sandbox:       "workspace-write",
				StrictSandbox: true,
				ExperimentID:  "exp-4",
				ExploreRoll:   &exploreRoll,
			},
			wantTop:        "codex",
			forbiddenProvs: []string{"claude", "agy"},
		},
		{
			name: "exploration_preserves_blocked_quota",
			options: Options{
				ExperimentID: "exp-5",
				ExploreRoll:  &exploreRoll,
			},
			state: quota.State{
				Entries: map[string]quota.Entry{
					"codex/*": {Until: now.Add(time.Hour)},
				},
			},
			wantExplore:    true,
			forbiddenProvs: []string{"codex"},
		},
		{
			name: "exploration_preserves_ordinary_exclusions",
			options: Options{
				Exclude:      []string{"codex"},
				ExperimentID: "exp-6",
				ExploreRoll:  &exploreRoll,
			},
			wantExplore:    true,
			forbiddenProvs: []string{"codex"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			task := Task{Kind: "coding", Complexity: "medium"}
			baselineOpts := tc.options
			baselineOpts.ExperimentID = ""
			baselineOpts.ExploreRoll = nil
			baseline, err := Candidates(task, baselineOpts, tc.state, now)
			if err != nil {
				t.Fatalf("baseline Candidates() error = %v", err)
			}

			candidates, err := Candidates(task, tc.options, tc.state, now)
			if err != nil {
				t.Fatalf("Candidates() error = %v", err)
			}
			if len(candidates) == 0 {
				t.Fatal("Candidates() returned empty slice")
			}
			top := candidates[0]
			if tc.wantTop != "" && top.Provider != tc.wantTop {
				t.Fatalf("top.Provider = %q, want %q", top.Provider, tc.wantTop)
			}
			if tc.wantModel != "" && top.Model != tc.wantModel {
				t.Fatalf("top.Model = %q, want %q", top.Model, tc.wantModel)
			}
			if tc.wantExplore {
				if top.SelectionProbability <= 0 || top.SelectionProbability >= 1.0 {
					t.Fatalf("SelectionProbability = %v, want in (0, 1)", top.SelectionProbability)
				}
				if !strings.HasPrefix(top.Arm, "explore:") {
					t.Fatalf("Arm = %q, want prefix explore:", top.Arm)
				}
				if top.Provider == baseline[0].Provider && top.Model == baseline[0].Model {
					t.Fatalf("exploration selected baseline top candidate %+v; want non-top eligible candidate", top)
				}
			}
			if tc.wantExploit {
				if top.SelectionProbability <= 0 || top.SelectionProbability >= 1.0 {
					t.Fatalf("SelectionProbability = %v, want in (0, 1)", top.SelectionProbability)
				}
				if !strings.HasPrefix(top.Arm, "exploit:") {
					t.Fatalf("Arm = %q, want prefix exploit:", top.Arm)
				}
				if top.Provider != baseline[0].Provider || top.Model != baseline[0].Model {
					t.Fatalf("exploit selected %+v, want baseline top %+v", top, baseline[0])
				}
			}
			if !tc.wantExplore && !tc.wantExploit {
				if top.Arm != "" || top.SelectionProbability != 0 {
					t.Fatalf("expected no exploration metadata when pinned, got Arm=%q Prob=%v", top.Arm, top.SelectionProbability)
				}
			}
			cfg := provider.ActiveModelConfig()
			if tc.options.Config != nil {
				cfg = *tc.options.Config
			}
			for _, c := range candidates {
				if !cfg.RoleAllowsModel(tc.options.Role, c.Provider, c.Model) {
					t.Fatalf("candidate %+v violates RoleAllowsModel(%q)", c, tc.options.Role)
				}
				for _, forbidden := range tc.forbiddenProvs {
					if c.Provider == forbidden {
						t.Fatalf("forbidden provider %q appeared in candidates: %+v", forbidden, candidates)
					}
				}
			}
		})
	}
}

func TestRegisteredExperimentAndDisableExplorationSkipExploration(t *testing.T) {
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	roll := 0.001
	task := Task{Kind: "coding", Complexity: "medium"}
	cases := []struct {
		name        string
		opts        Options
		wantExplore bool
	}{
		{"builder", Options{ExperimentID: experiment.IDBuilderEffortAB}, false},
		{"pair", Options{ExperimentID: experiment.IDPairRoutingAB}, false},
		{"critic", Options{ExperimentID: experiment.IDCriticEffortAB}, false},
		{"disabled", Options{ExperimentID: "exp-1", DisableExploration: true}, false},
		{"adhoc", Options{ExperimentID: "exp-1"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.opts.ExploreRoll = &roll
			cands, err := Candidates(task, tc.opts, quota.State{}, now)
			if err != nil {
				t.Fatalf("Candidates() error = %v", err)
			}
			if len(cands) == 0 {
				t.Fatal("no candidates")
			}
			top := cands[0]
			if tc.wantExplore {
				if top.Arm == "" || top.SelectionProbability == 0 {
					t.Fatalf("expected exploration metadata, got %+v", top)
				}
				return
			}
			if top.Arm != "" || top.SelectionProbability != 0 {
				t.Fatalf("unexpected exploration metadata: %+v", top)
			}
		})
	}
}

func TestApplyBoundedExplorationUniformSampling(t *testing.T) {
	const epsilon = 0.10
	for _, n := range []int{2, 3, 4, 5, 150} {
		t.Run(fmt.Sprintf("candidates_%d", n), func(t *testing.T) {
			cands := make([]Candidate, n)
			for i := range cands {
				cands[i] = Candidate{Provider: fmt.Sprintf("p%03d", i), Model: fmt.Sprintf("m%03d", i), Score: 100 - i}
			}
			alts := n - 1
			wantProb := epsilon / float64(alts)
			binWidth := epsilon / float64(alts)

			// Boundary checks for each alternative interval [i*binWidth, (i+1)*binWidth).
			for i := 0; i < alts; i++ {
				lo := float64(i)*binWidth + 1e-12
				hi := float64(i+1)*binWidth - 1e-12
				if i == 0 {
					lo = 0
				}
				if i == alts-1 {
					hi = math.Nextafter(epsilon, 0)
				}
				for _, roll := range []float64{lo, hi} {
					got := ApplyBoundedExploration(cands, "exp-u", false, epsilon, roll)
					wantProv := cands[1+i].Provider
					if got[0].Provider != wantProv {
						t.Fatalf("roll=%v (alt %d/%d): got provider %q, want %q", roll, i, alts, got[0].Provider, wantProv)
					}
					if math.Abs(got[0].SelectionProbability-wantProb) > 1e-12 {
						t.Fatalf("roll=%v: SelectionProbability = %v, want %v", roll, got[0].SelectionProbability, wantProb)
					}
					if got[0].Arm != "explore:"+wantProv+"/"+cands[1+i].Model {
						t.Fatalf("roll=%v: Arm = %q", roll, got[0].Arm)
					}
				}
			}

			// Grid check: every alternative receives equal counts across a fine uniform grid.
			const stepsPerAlt = 10
			totalSteps := alts * stepsPerAlt
			counts := make(map[string]int, alts)
			for s := 0; s < totalSteps; s++ {
				roll := (float64(s) + 0.5) / float64(totalSteps) * epsilon
				got := ApplyBoundedExploration(cands, "exp-u", false, epsilon, roll)
				counts[got[0].Provider]++
			}
			for i := 1; i < n; i++ {
				if counts[cands[i].Provider] != stepsPerAlt {
					t.Fatalf("alt %s count = %d, want %d", cands[i].Provider, counts[cands[i].Provider], stepsPerAlt)
				}
			}

			// Exploit boundary: roll == epsilon selects top candidate with 1 - epsilon.
			exploit := ApplyBoundedExploration(cands, "exp-u", false, epsilon, epsilon)
			if exploit[0].Provider != cands[0].Provider {
				t.Fatalf("exploit provider = %q, want %q", exploit[0].Provider, cands[0].Provider)
			}
			if math.Abs(exploit[0].SelectionProbability-(1.0-epsilon)) > 1e-12 {
				t.Fatalf("exploit SelectionProbability = %v, want %v", exploit[0].SelectionProbability, 1.0-epsilon)
			}
		})
	}
}

func TestResolveTier(t *testing.T) {
	tests := []struct {
		name          string
		requestedTier string
		complexity    string
		want          string
	}{
		{"empty simple", "", "simple", "fast"},
		{"empty complex", "", "complex", "deep"},
		{"empty medium", "", "medium", "balanced"},
		{"auto simple", "auto", "simple", "fast"},
		{"auto complex", "AUTO", "COMPLEX", "deep"},
		{"auto empty", " auto ", "", "balanced"},
		{"explicit fast", "fast", "complex", "fast"},
		{"explicit balanced", " BALANCED ", "simple", "balanced"},
		{"explicit deep", "Deep", "simple", "deep"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResolveTier(tc.requestedTier, tc.complexity); got != tc.want {
				t.Errorf("ResolveTier(%q, %q) = %q, want %q", tc.requestedTier, tc.complexity, got, tc.want)
			}
		})
	}
}

func TestExplorationRollSeed(t *testing.T) {
	t1 := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Nanosecond)

	// Unseeded rolls at t1 and t2 must differ and cross the exploration boundary.
	u1 := explorationRoll("exp-seed-test", "", t1, nil)
	u2 := explorationRoll("exp-seed-test", "", t2, nil)
	if u1 < defaultExploreEpsilon || u2 >= defaultExploreEpsilon {
		t.Fatalf("expected unseeded rolls to cross epsilon (%v): u1=%v, u2=%v", defaultExploreEpsilon, u1, u2)
	}

	// Seeded rolls must return the exact same deterministic SHA-256 hash value across timestamps.
	sum := sha256.Sum256([]byte("exp-seed-test:workflow-123"))
	wantSeeded := float64(binary.BigEndian.Uint32(sum[:4])) / float64(uint64(1)<<32)
	s1 := explorationRoll("exp-seed-test", "workflow-123", t1, nil)
	s2 := explorationRoll("exp-seed-test", "workflow-123", t2, nil)
	if s1 != wantSeeded || s2 != wantSeeded {
		t.Fatalf("seeded rolls = (%v, %v), want %v", s1, s2, wantSeeded)
	}

	// Explicit override must take precedence even when a seed is provided.
	override := 0.75
	if got := explorationRoll("exp-seed-test", "workflow-123", t1, &override); got != override {
		t.Fatalf("override roll = %v, want %v", got, override)
	}
}

func TestExperimentSeedDeterministic(t *testing.T) {
	t1 := time.Date(2026, 11, 21, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Nanosecond)

	// Without ExperimentSeed, t1 (exploit) and t2 (explore) select different arms.
	unseededOpts := Options{
		Role:         "builder",
		Tier:         "balanced",
		ExperimentID: "exp-seed-test",
	}
	u1, err := Candidates(Task{}, unseededOpts, quota.State{}, t1)
	if err != nil {
		t.Fatalf("unseeded Candidates(t1) error: %v", err)
	}
	u2, err := Candidates(Task{}, unseededOpts, quota.State{}, t2)
	if err != nil {
		t.Fatalf("unseeded Candidates(t2) error: %v", err)
	}
	if len(u1) < 2 || len(u2) < 2 {
		t.Fatalf("expected multiple eligible candidates, got %d and %d", len(u1), len(u2))
	}
	if u1[0].Provider == u2[0].Provider {
		t.Fatalf("expected unseeded Candidates at t1 and t2 to select different arms, both selected %q", u1[0].Provider)
	}

	// With ExperimentSeed, both timestamps select the exact same candidates and probabilities.
	opts := Options{
		Role:           "builder",
		Tier:           "balanced",
		ExperimentID:   "exp-seed-test",
		ExperimentSeed: "workflow-123",
	}
	c1, err := Candidates(Task{}, opts, quota.State{}, t1)
	if err != nil {
		t.Fatalf("Candidates(t1) error: %v", err)
	}
	c2, err := Candidates(Task{}, opts, quota.State{}, t2)
	if err != nil {
		t.Fatalf("Candidates(t2) error: %v", err)
	}
	if len(c1) < 2 || len(c1) != len(c2) {
		t.Fatalf("candidate lengths differ or < 2: %d vs %d", len(c1), len(c2))
	}
	for i := range c1 {
		if c1[i].Provider != c2[i].Provider || c1[i].Model != c2[i].Model || c1[i].SelectionProbability != c2[i].SelectionProbability {
			t.Fatalf("mismatch at %d: %+v vs %+v", i, c1[i], c2[i])
		}
	}
}

func TestRoleFallbackProviders(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	exploreRoll := 0.01
	exploreLastRoll := 0.09
	newCfg := func(fallbacks map[string][]string) *provider.ModelConfig {
		cfg := provider.DefaultModelConfig()
		cfg.Roles.Critic = []string{"codex", "agy", "claude"}
		agyPM := cfg.ProviderModels["agy"]
		agyPM.RoleTiers = map[string]map[string]string{
			"critic": {"balanced": "gemini-4-neon-medium"},
			"review": {"balanced": "gemini-4-neon-medium"},
		}
		cfg.ProviderModels["agy"] = agyPM
		cfg.RoleFallbackProviders = fallbacks
		return &cfg
	}

	tests := []struct {
		name      string
		task      Task
		options   Options
		state     quota.State
		wantOrder []string
	}{
		{
			name: "critic_author_codex_demotes_claude_behind_agy",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:          "critic",
				Tier:          "balanced",
				AuthorExclude: []string{"codex"},
				Config:        newCfg(map[string][]string{"critic": {"claude"}}),
			},
			wantOrder: []string{"agy", "claude"},
		},
		{
			name: "critic_author_agy_coding_demotes_claude_behind_codex",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:          "critic",
				Tier:          "balanced",
				AuthorExclude: []string{"agy"},
				Config:        newCfg(map[string][]string{"critic": {"claude"}}),
			},
			wantOrder: []string{"codex", "claude"},
		},
		{
			name: "critic_author_agy_research_live_web_demotes_claude_behind_codex",
			task: Task{Kind: "research", Complexity: "medium"},
			options: Options{
				Role:          "critic",
				Tier:          "balanced",
				WebSearch:     "live",
				AuthorExclude: []string{"agy"},
				Config:        newCfg(map[string][]string{"critic": {"claude"}}),
			},
			wantOrder: []string{"codex", "claude"},
		},
		{
			name: "critic_failover_to_claude_when_primary_on_cooldown",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:          "critic",
				Tier:          "balanced",
				AuthorExclude: []string{"codex"},
				Config:        newCfg(map[string][]string{"critic": {"claude"}}),
			},
			state: quota.State{
				Entries: map[string]quota.Entry{
					"agy/*": {Until: now.Add(time.Hour)},
				},
			},
			wantOrder: []string{"claude"},
		},
		{
			name: "review_author_codex_unaffected_by_critic_fallback",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:          "review",
				Tier:          "balanced",
				AuthorExclude: []string{"codex"},
				Config:        newCfg(map[string][]string{"critic": {"claude"}}),
			},
			wantOrder: []string{"claude", "agy"},
		},
		{
			name: "review_author_agy_unaffected_by_critic_fallback",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:          "review",
				Tier:          "balanced",
				AuthorExclude: []string{"agy"},
				Config:        newCfg(map[string][]string{"critic": {"claude"}}),
			},
			wantOrder: []string{"claude", "codex"},
		},
		{
			name: "explicit_provider_pin_overrides_role_fallback",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:          "critic",
				Tier:          "balanced",
				Provider:      "claude",
				AuthorExclude: []string{"codex"},
				Config:        newCfg(map[string][]string{"critic": {"claude"}}),
			},
			wantOrder: []string{"claude", "agy"},
		},
		{
			name: "explicit_model_pin_overrides_role_fallback",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:          "critic",
				Tier:          "deep",
				Model:         "claude-opus-5-5",
				AuthorExclude: []string{"codex"},
				Config:        newCfg(map[string][]string{"critic": {"claude"}}),
			},
			wantOrder: []string{"claude", "agy"},
		},
		{
			name: "multiple_fallbacks_preserve_configured_order",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:   "critic",
				Tier:   "balanced",
				Config: newCfg(map[string][]string{"critic": {"claude", "codex"}}),
			},
			wantOrder: []string{"agy", "claude", "codex"},
		},
		{
			name: "routing_priors_do_not_reverse_fallback_order",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role: "critic",
				Tier: "balanced",
				Config: func() *provider.ModelConfig {
					cfg := newCfg(map[string][]string{"critic": {"claude", "codex"}})
					cfg.RoutingPriors = map[string]map[string]map[string]int{
						"coding": {
							"medium": {"codex": 200, "claude": -200},
						},
					}
					return cfg
				}(),
			},
			wantOrder: []string{"agy", "claude", "codex"},
		},
		{
			name: "balance_roles_does_not_promote_fallback_ahead_of_primary",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:           "critic",
				Tier:           "balanced",
				AuthorExclude:  []string{"codex"},
				ExperimentSeed: "seed-2", // sha256("critic:seed-2")[:4] is odd (0x6e00308d), so balancing across [agy, claude] would pick claude
				Config: func() *provider.ModelConfig {
					cfg := newCfg(map[string][]string{"critic": {"claude"}})
					cfg.BalanceRoles = []string{"critic"}
					return cfg
				}(),
			},
			wantOrder: []string{"agy", "claude"},
		},
		{
			name: "exploration_does_not_promote_fallback_with_single_primary",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:          "critic",
				Tier:          "balanced",
				AuthorExclude: []string{"codex"},
				ExperimentID:  "unregistered-exp",
				ExploreRoll:   &exploreRoll,
				Config:        newCfg(map[string][]string{"critic": {"claude"}}),
			},
			wantOrder: []string{"agy", "claude"},
		},
		{
			name: "exploration_only_swaps_among_primaries",
			task: Task{Kind: "coding", Complexity: "medium"},
			options: Options{
				Role:         "critic",
				Tier:         "balanced",
				ExperimentID: "unregistered-exp",
				ExploreRoll:  &exploreLastRoll,
				Config:       newCfg(map[string][]string{"critic": {"claude"}}),
			},
			wantOrder: []string{"agy", "codex", "claude"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			candidates, err := Candidates(tc.task, tc.options, tc.state, now)
			if err != nil {
				t.Fatalf("Candidates() error = %v", err)
			}
			got := make([]string, len(candidates))
			for i, c := range candidates {
				got[i] = c.Provider
			}
			if !slices.Equal(got, tc.wantOrder) {
				t.Fatalf("candidate order = %v, want %v (all=%+v)", got, tc.wantOrder, candidates)
			}
		})
	}
}

func TestQuotaReserveGating(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	newCfg := func(balance bool) *provider.ModelConfig {
		cfg := provider.DefaultModelConfig()
		cfg.RoleMinRemainingQuota = map[string]map[string]map[string]float64{
			"builder": {
				"claude": {"seven_day": 0.20},
			},
		}
		if balance {
			cfg.BalanceRoles = []string{"builder"}
		}
		return &cfg
	}
	winState := func(util float64, resetsAt time.Time) quota.State {
		return quota.State{
			Windows: map[string]map[string]quota.Window{
				"claude": {
					"seven_day": {
						Utilization: util,
						ResetsAt:    resetsAt,
						UpdatedAt:   now,
					},
				},
			},
		}
	}

	tests := []struct {
		name           string
		role           string
		options        Options
		state          quota.State
		wantProviders  []string
		wantExcluded   map[string]ExcludeReason
		wantFirstOneOf []string
	}{
		{
			name:          "unpinned builder excludes claude below 20% remaining",
			role:          "builder",
			options:       Options{Tier: "balanced", Config: newCfg(false)},
			state:         winState(0.81, now.Add(24*time.Hour)),
			wantProviders: []string{"codex", "agy"},
			wantExcluded:  map[string]ExcludeReason{"claude": ReasonQuotaReserve},
		},
		{
			name:          "critic remains eligible when builder reserve triggered",
			role:          "critic",
			options:       Options{Tier: "balanced", Config: newCfg(false)},
			state:         winState(0.81, now.Add(24*time.Hour)),
			wantProviders: []string{"claude", "codex"},
		},
		{
			name:          "review remains eligible when builder reserve triggered",
			role:          "review",
			options:       Options{Tier: "balanced", Config: newCfg(false)},
			state:         winState(0.81, now.Add(24*time.Hour)),
			wantProviders: []string{"claude", "codex"},
		},
		{
			name:          "dual remains eligible when builder reserve triggered",
			role:          "dual",
			options:       Options{Tier: "balanced", Config: newCfg(false)},
			state:         winState(0.81, now.Add(24*time.Hour)),
			wantProviders: []string{"claude", "codex"},
		},
		{
			name:          "exact boundary 0.80 with minRemaining 0.20 is allowed",
			role:          "builder",
			options:       Options{Tier: "balanced", Config: newCfg(false)},
			state:         winState(0.80, now.Add(24*time.Hour)),
			wantProviders: []string{"claude", "codex", "agy"},
		},
		{
			name:          "expired window allows claude again",
			role:          "builder",
			options:       Options{Tier: "balanced", Config: newCfg(false)},
			state:         winState(0.95, now),
			wantProviders: []string{"claude", "codex", "agy"},
		},
		{
			name:          "explicit provider pin overrides reserve gate",
			role:          "builder",
			options:       Options{Tier: "balanced", Provider: "claude", Config: newCfg(false)},
			state:         winState(0.95, now.Add(24*time.Hour)),
			wantProviders: []string{"claude", "codex", "agy"},
		},
		{
			name:          "explicit model pin overrides reserve gate",
			role:          "builder",
			options:       Options{Tier: "balanced", Model: "sonnet", Config: newCfg(false)},
			state:         winState(0.95, now.Add(24*time.Hour)),
			wantProviders: []string{"claude", "codex", "agy"},
		},
		{
			name:    "hard cooldown takes precedence over quota reserve",
			role:    "builder",
			options: Options{Tier: "balanced", Config: newCfg(false)},
			state: quota.State{
				Entries: map[string]quota.Entry{
					"claude/*": {Until: now.Add(time.Hour)},
				},
				Windows: winState(0.95, now.Add(24*time.Hour)).Windows,
			},
			wantProviders: []string{"codex", "agy"},
			wantExcluded:  map[string]ExcludeReason{"claude": ReasonCooldownProv},
		},
		{
			name:          "internal provider preference does not bypass quota reserve",
			role:          "builder",
			options:       Options{Tier: "balanced", Provider: "claude", InternalProviderPreference: true, Config: newCfg(false)},
			state:         winState(0.95, now.Add(24*time.Hour)),
			wantProviders: []string{"codex", "agy"},
			wantExcluded:  map[string]ExcludeReason{"claude": ReasonQuotaReserve},
		},
		{
			name:          "explicit pin does not exempt fallback candidate from quota reserve",
			role:          "builder",
			options:       Options{Tier: "balanced", Provider: "codex", Config: newCfg(false)},
			state:         winState(0.95, now.Add(24*time.Hour)),
			wantProviders: []string{"codex", "agy"},
			wantExcluded:  map[string]ExcludeReason{"claude": ReasonQuotaReserve},
		},
		{
			name: "explicit pin exempts pinned provider only while fallback still respects reserve",
			role: "builder",
			options: Options{Tier: "balanced", Provider: "claude", Config: func() *provider.ModelConfig {
				cfg := newCfg(false)
				cfg.RoleMinRemainingQuota["builder"]["codex"] = map[string]float64{"seven_day": 0.20}
				return cfg
			}()},
			state: quota.State{
				Windows: map[string]map[string]quota.Window{
					"claude": {"seven_day": {Utilization: 0.95, ResetsAt: now.Add(24 * time.Hour), UpdatedAt: now}},
					"codex":  {"seven_day": {Utilization: 0.95, ResetsAt: now.Add(24 * time.Hour), UpdatedAt: now}},
				},
			},
			wantProviders: []string{"claude", "agy"},
			wantExcluded:  map[string]ExcludeReason{"codex": ReasonQuotaReserve},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.options
			opts.Role = tc.role
			ex, err := Explain(Task{Kind: "coding", Complexity: "medium"}, opts, tc.state, now)
			if err != nil {
				t.Fatalf("Explain() error = %v", err)
			}
			got := make([]string, len(ex.Candidates))
			for i, c := range ex.Candidates {
				got[i] = c.Provider
			}
			for _, wantProv := range tc.wantProviders {
				if !slices.Contains(got, wantProv) {
					t.Fatalf("Explain() candidates = %v, missing %q (excluded=%+v)", got, wantProv, ex.Excluded)
				}
			}
			if len(got) != len(tc.wantProviders) {
				t.Fatalf("Explain() candidates = %v, want %v", got, tc.wantProviders)
			}
			for prov, wantReason := range tc.wantExcluded {
				found := false
				for _, e := range ex.Excluded {
					if e.Provider == prov && e.Reason == wantReason {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("Explain() excluded = %+v, want %s excluded with %q", ex.Excluded, prov, wantReason)
				}
			}
		})
	}

	t.Run("BalanceRoles rotates across remaining providers when claude excluded", func(t *testing.T) {
		state := winState(0.90, now.Add(24*time.Hour))
		cfg := newCfg(true)
		seenFirst := make(map[string]bool)
		for i := 0; i < 30; i++ {
			cands, err := Candidates(Task{Kind: "coding", Complexity: "medium"}, Options{
				Role:           "builder",
				Tier:           "balanced",
				ExperimentSeed: fmt.Sprintf("seed-%d", i),
				Config:         cfg,
			}, state, now)
			if err != nil {
				t.Fatalf("Candidates() error = %v", err)
			}
			if len(cands) != 2 {
				t.Fatalf("Candidates() len = %d, want 2 (%+v)", len(cands), cands)
			}
			for _, c := range cands {
				if c.Provider == "claude" {
					t.Fatalf("unexpected claude in balanced candidates: %+v", cands)
				}
			}
			seenFirst[cands[0].Provider] = true
		}
		if !seenFirst["codex"] || !seenFirst["agy"] {
			t.Fatalf("BalanceRoles did not rotate across codex and agy: %v", seenFirst)
		}
	})
}

func TestAGYRoleTierSuffixPreservation(t *testing.T) {
	cfg := provider.DefaultModelConfig()
	agy := cfg.ProviderModels["agy"]
	agy.RoleTiers = map[string]map[string]string{
		"builder": {"deep": "gemini-4-neon-medium"},
		"review":  {"balanced": "gemini-4-neon-medium"},
		"dual":    {"deep": "gemini-4-neon-xhigh"},
	}
	cfg.ProviderModels["agy"] = agy
	now := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		role      string
		tier      string
		effort    string
		wantModel string
	}{
		{"builder deep preserves medium", "builder", "deep", "", "gemini-4-neon-medium"},
		{"review balanced preserves medium", "review", "balanced", "", "gemini-4-neon-medium"},
		{"dual deep preserves xhigh", "dual", "deep", "", "gemini-4-neon-xhigh"},
		{"explicit effort overrides role tier", "builder", "deep", "high", "gemini-4-neon-high"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cands, err := Candidates(Task{}, Options{
				Role:       tc.role,
				Provider:   "agy",
				Tier:       tc.tier,
				Effort:     tc.effort,
				NoFallback: true,
				Config:     &cfg,
			}, quota.State{}, now)
			if err != nil {
				t.Fatalf("Candidates() error = %v", err)
			}
			if len(cands) != 1 || cands[0].Model != tc.wantModel {
				t.Fatalf("Candidates() = %+v, want model %q", cands, tc.wantModel)
			}
		})
	}
}

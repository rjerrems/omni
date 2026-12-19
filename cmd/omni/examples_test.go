package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
)

func TestExamplesModelConfigs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name               string
		relPath            string
		wantDisabled       []string
		wantEnabled        []string
		wantPairing        map[string][]string
		wantDefaultModels  map[string]string
		wantRoleCandidates []string
	}{
		{
			name:         "two-family starter",
			relPath:      filepath.Join("..", "..", "examples", "models.json"),
			wantDisabled: []string{"agy"},
			wantEnabled:  []string{"claude", "codex"},
			wantPairing: map[string][]string{
				"claude": {"codex"},
				"codex":  {"claude"},
			},
			wantDefaultModels: map[string]string{
				"claude": "claude-sonnet-5-5",
				"codex":  "gpt-6.2-sol",
			},
			wantRoleCandidates: []string{"claude", "codex", "agy"},
		},
		{
			name:         "single-provider starter",
			relPath:      filepath.Join("..", "..", "examples", "models-single-provider.json"),
			wantDisabled: []string{"claude", "agy"},
			wantEnabled:  []string{"codex"},
			wantDefaultModels: map[string]string{
				"codex": "gpt-6.2-sol",
			},
			wantRoleCandidates: []string{"claude", "codex", "agy"},
		},
		{
			name:         "full reference",
			relPath:      filepath.Join("..", "..", "examples", "models-full.json"),
			wantDisabled: []string{},
			wantEnabled:  []string{"claude", "codex", "agy"},
			wantPairing: map[string][]string{
				"claude": {"codex", "agy"},
				"codex":  {"claude", "agy"},
				"agy":    {"claude", "codex"},
			},
			wantDefaultModels: map[string]string{
				"claude": "claude-sonnet-5-5",
				"codex":  "gpt-6.2-sol",
				"agy":    "gemini-4-hydrogen-medium",
			},
			wantRoleCandidates: []string{"claude", "codex", "agy"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			data, err := os.ReadFile(tc.relPath)
			if err != nil {
				t.Fatalf("read %s: %v", tc.relPath, err)
			}

			var raw provider.ModelConfig
			dec := json.NewDecoder(bytes.NewReader(data))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&raw); err != nil {
				t.Fatalf("strict decode %s: %v", tc.relPath, err)
			}
			var extra any
			if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
				t.Fatalf("unexpected trailing JSON token in %s: %v", tc.relPath, err)
			}

			cfg, err := provider.LoadModelConfig(tc.relPath)
			if err != nil {
				t.Fatalf("LoadModelConfig(%s): %v", tc.relPath, err)
			}

			if !slices.Equal(cfg.DisabledProviders, tc.wantDisabled) {
				t.Fatalf("DisabledProviders = %v, want %v", cfg.DisabledProviders, tc.wantDisabled)
			}
			for _, p := range tc.wantDisabled {
				if !(&cfg).IsDisabled(p) {
					t.Errorf("IsDisabled(%q) = false, want true", p)
				}
			}
			for _, p := range tc.wantEnabled {
				if (&cfg).IsDisabled(p) {
					t.Errorf("IsDisabled(%q) = true, want false", p)
				}
			}

			if !slices.Equal(cfg.Providers, tc.wantRoleCandidates) {
				t.Fatalf("Providers = %v, want %v", cfg.Providers, tc.wantRoleCandidates)
			}

			roleLists := map[string][]string{
				"builder":  cfg.Roles.Builder,
				"critic":   cfg.Roles.Critic,
				"review":   cfg.Roles.Review,
				"research": cfg.Roles.Research,
				"dual":     cfg.Roles.Dual,
			}
			for role, got := range roleLists {
				if !slices.Equal(got, tc.wantRoleCandidates) {
					t.Errorf("Roles.%s = %v, want %v", role, got, tc.wantRoleCandidates)
				}
				for _, p := range tc.wantEnabled {
					if !cfg.RoleAllows(role, p) {
						t.Errorf("RoleAllows(%q, %q) = false, want true", role, p)
					}
				}
				for _, p := range tc.wantDisabled {
					if cfg.RoleAllows(role, p) {
						t.Errorf("RoleAllows(%q, %q) = true, want false", role, p)
					}
				}
			}

			for prov, wantDefault := range tc.wantDefaultModels {
				pm, ok := cfg.ProviderModels[prov]
				if !ok {
					t.Fatalf("ProviderModels missing %q", prov)
				}
				if pm.DefaultModel != wantDefault {
					t.Errorf("ProviderModels[%q].DefaultModel = %q, want %q", prov, pm.DefaultModel, wantDefault)
				}
				resolved, _, ok := (&cfg).ResolveProviderModel(prov, "", "")
				if !ok || resolved != wantDefault {
					t.Errorf("ResolveProviderModel(%q, \"\", \"\") = (%q, %v), want (%q, true)", prov, resolved, ok, wantDefault)
				}
			}

			if !maps.EqualFunc(cfg.PairingPreference, tc.wantPairing, slices.Equal) {
				t.Errorf("PairingPreference = %v, want %v", cfg.PairingPreference, tc.wantPairing)
			}

			if tc.name == "full reference" {
				var fields map[string]any
				if err := json.Unmarshal(data, &fields); err != nil {
					t.Fatalf("decode raw fields in %s: %v", tc.relPath, err)
				}
				for _, key := range []string{
					"providers", "disabled_providers", "tiers", "roles", "balance_roles",
					"role_fallback_providers", "role_min_remaining_quota", "routing_priors", "pairing_preference", "decision_model", "provider_models",
				} {
					if _, ok := fields[key]; !ok {
						t.Errorf("%s missing top-level key %q", tc.relPath, key)
					}
				}
				if cfg.DecisionModel == nil {
					t.Fatalf("%s DecisionModel = nil, want non-nil", tc.relPath)
				}
				if cfg.DecisionModel.Enabled {
					t.Errorf("DecisionModel.Enabled = true, want false")
				}
				if want := []string{"codex", "claude"}; !slices.Equal(cfg.DecisionModel.Providers, want) {
					t.Errorf("DecisionModel.Providers = %v, want %v", cfg.DecisionModel.Providers, want)
				}
				wantDecisionModels := map[string]string{
					"codex":  "gpt-6-luna",
					"claude": "claude-haiku-5-5",
				}
				if !maps.Equal(cfg.DecisionModel.Models, wantDecisionModels) {
					t.Errorf("DecisionModel.Models = %v, want %v", cfg.DecisionModel.Models, wantDecisionModels)
				}
				decisionFields, ok := fields["decision_model"].(map[string]any)
				if !ok {
					t.Fatalf("%s decision_model = %T, want object", tc.relPath, fields["decision_model"])
				}
				if project, ok := decisionFields["vertex_project"].(string); !ok || project != "" {
					t.Errorf("%s decision_model.vertex_project = %#v, want an explicit empty string", tc.relPath, decisionFields["vertex_project"])
				}
				if cfg.DecisionModel.VertexProject != "" {
					t.Errorf("DecisionModel.VertexProject = %q, want an empty string", cfg.DecisionModel.VertexProject)
				}
				if cfg.DecisionModel.TimeoutSeconds != 15 {
					t.Errorf("DecisionModel.TimeoutSeconds = %d, want 15", cfg.DecisionModel.TimeoutSeconds)
				}
				wantReserves := map[string]float64{"seven_day": 0.2}
				if got := cfg.RoleMinRemainingQuotas("builder", "claude"); !maps.Equal(got, wantReserves) {
					t.Errorf("RoleMinRemainingQuotas(builder, claude) = %v, want %v", got, wantReserves)
				}
				providerModels, ok := fields["provider_models"].(map[string]any)
				if !ok {
					t.Fatalf("%s provider_models = %T, want object", tc.relPath, fields["provider_models"])
				}
				for _, name := range tc.wantEnabled {
					modelFields, ok := providerModels[name].(map[string]any)
					if !ok {
						t.Errorf("%s provider_models.%s = %T, want object", tc.relPath, name, providerModels[name])
						continue
					}
					for _, key := range []string{
						"default_model", "allowed_models", "allowed_prefixes", "role_allowed_prefixes", "role_tiers", "aliases",
					} {
						if _, ok := modelFields[key]; !ok {
							t.Errorf("%s provider_models.%s missing key %q", tc.relPath, name, key)
						}
					}
				}

				if want := []string{"builder"}; !slices.Equal(cfg.BalanceRoles, want) {
					t.Errorf("BalanceRoles = %v, want %v", cfg.BalanceRoles, want)
				}
				wantFallbacks := map[string][]string{
					"critic": {"agy"},
					"review": {"agy"},
				}
				if !maps.EqualFunc(cfg.RoleFallbackProviders, wantFallbacks, slices.Equal) {
					t.Errorf("RoleFallbackProviders = %v, want %v", cfg.RoleFallbackProviders, wantFallbacks)
				}
				if cfg.RoutingPriors["coding"]["complex"]["codex"] != 2 || cfg.RoutingPriors["coding"]["complex"]["claude"] != 1 || cfg.RoutingPriors["reasoning"]["medium"]["claude"] != 2 || cfg.RoutingPriors["reasoning"]["medium"]["codex"] != 1 {
					t.Errorf("RoutingPriors = %v, want coding/complex/{codex:2,claude:1} and reasoning/medium/{claude:2,codex:1}", cfg.RoutingPriors)
				}
				if got := cfg.ProviderModels["claude"].RoleTiers["critic"]["balanced"]; got != "claude-opus-5-5" {
					t.Errorf("claude RoleTiers[critic][balanced] = %q, want claude-opus-5-5", got)
				}
				if got := cfg.ProviderModels["claude"].RoleAllowedPrefixes["critic"]; !slices.Equal(got, []string{"claude-sonnet-", "claude-opus-"}) {
					t.Errorf("claude RoleAllowedPrefixes[critic] = %v, want [claude-sonnet- claude-opus-]", got)
				}
				if got := cfg.ProviderModels["agy"].RoleAllowedPrefixes["critic"]; !slices.Equal(got, []string{"gemini-4-neon-"}) {
					t.Errorf("agy RoleAllowedPrefixes[critic] = %v, want [gemini-4-neon-]", got)
				}

				now := time.Unix(0, 0)
				for _, tc := range []struct{ tier, model string }{
					{"balanced", "gpt-6.2-sol"},
					{"deep", "gpt-6.3-astra"},
				} {
					candidates, err := router.Candidates(router.Task{}, router.Options{
						Role:   "critic",
						Tier:   tc.tier,
						Config: &cfg,
					}, quota.State{}, now)
					if err != nil {
						t.Errorf("Candidates(critic, %s): %v", tc.tier, err)
						continue
					}
					if !slices.ContainsFunc(candidates, func(c router.Candidate) bool {
						return c.Provider == "codex" && c.Model == tc.model
					}) {
						t.Errorf("Candidates(critic, %s) = %+v, want codex/%s among candidates", tc.tier, candidates, tc.model)
					}
				}

				cooldown := quota.Entry{Class: quota.QuotaExhausted, Until: now.Add(time.Minute), Failures: 1}
				state := quota.State{Entries: map[string]quota.Entry{
					"claude/*": cooldown,
					"codex/*":  cooldown,
				}}
				for _, tier := range []string{"fast", "balanced", "deep"} {
					candidates, err := router.Candidates(router.Task{}, router.Options{
						Role:   "review",
						Tier:   tier,
						Config: &cfg,
					}, state, now)
					if err != nil {
						t.Errorf("Candidates(review, %s): %v", tier, err)
						continue
					}
					if len(candidates) != 1 || candidates[0].Provider != "agy" || !strings.HasPrefix(candidates[0].Model, "gemini-4-neon-") {
						t.Errorf("Candidates(review, %s) = %+v, want only agy with a gemini-4-neon-* model", tier, candidates)
					}
				}
			}
		})
	}
}

func decodeStrictJSON(t *testing.T, relPath string, dst any) {
	t.Helper()
	data, err := os.ReadFile(relPath)
	if err != nil {
		t.Fatalf("read %s: %v", relPath, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		t.Fatalf("strict decode %s: %v", relPath, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected trailing JSON token in %s: %v", relPath, err)
	}
}

func TestExamplesExperimentConfig(t *testing.T) {
	t.Parallel()

	relPath := filepath.Join("..", "..", "examples", "experiments.json")
	var raw experiment.Config
	decodeStrictJSON(t, relPath, &raw)

	if raw.Active == nil {
		t.Fatalf("raw Active is nil in %s", relPath)
	}
	if raw.Active.Version != 1 {
		t.Errorf("raw Active.Version = %d, want 1", raw.Active.Version)
	}
	if !slices.Equal(raw.Active.Subcommands, []string{"refine"}) {
		t.Errorf("raw Active.Subcommands = %v, want [refine]", raw.Active.Subcommands)
	}
	if raw.Active.Salt == "" {
		t.Errorf("raw Active.Salt is empty in %s", relPath)
	}
	if raw.Active.StartedAt.IsZero() {
		t.Errorf("raw Active.StartedAt is zero in %s", relPath)
	}
	if raw.Active.ExpiresAt.IsZero() {
		t.Errorf("raw Active.ExpiresAt is zero in %s", relPath)
	}
	if !raw.Active.ExpiresAt.After(raw.Active.StartedAt) {
		t.Errorf("raw Active.ExpiresAt (%v) must be after StartedAt (%v)", raw.Active.ExpiresAt, raw.Active.StartedAt)
	}
	if raw.Active.TargetPerArm != 150 {
		t.Errorf("raw Active.TargetPerArm = %d, want 150", raw.Active.TargetPerArm)
	}

	cfg, err := experiment.LoadConfig(relPath)
	if err != nil {
		t.Fatalf("LoadConfig(%s): %v", relPath, err)
	}
	if cfg.Active == nil {
		t.Fatalf("Active is nil in %s", relPath)
	}
	if cfg.Active.ID != experiment.IDBuilderEffortAB {
		t.Errorf("Active.ID = %q, want %q", cfg.Active.ID, experiment.IDBuilderEffortAB)
	}
	if cfg.Active.Version != 1 {
		t.Errorf("Active.Version = %d, want 1", cfg.Active.Version)
	}
	if !slices.Equal(cfg.Active.Subcommands, []string{"refine"}) {
		t.Errorf("Active.Subcommands = %v, want [refine]", cfg.Active.Subcommands)
	}
	if cfg.Active.TargetPerArm != 150 {
		t.Errorf("Active.TargetPerArm = %d, want 150", cfg.Active.TargetPerArm)
	}
}

func TestExamplesQuotaState(t *testing.T) {
	t.Parallel()

	relPath := filepath.Join("..", "..", "examples", "quota.json")
	var raw quota.State
	decodeStrictJSON(t, relPath, &raw)

	data, err := os.ReadFile(relPath)
	if err != nil {
		t.Fatalf("read %s: %v", relPath, err)
	}
	tmpPath := filepath.Join(t.TempDir(), "quota.json")
	if err := os.WriteFile(tmpPath, data, 0o600); err != nil {
		t.Fatalf("write temp quota file: %v", err)
	}

	store := &quota.Store{Path: tmpPath}
	state, err := store.Snapshot(t.Context())
	if err != nil {
		t.Fatalf("Store.Snapshot(%s): %v", relPath, err)
	}
	if len(state.Entries) < 2 {
		t.Errorf("len(Entries) = %d, want >= 2", len(state.Entries))
	}
	if e, ok := state.Entries["agy/*"]; !ok || e.Class != quota.QuotaExhausted || e.Failures != 1 || e.Until.IsZero() {
		t.Errorf("Entries[agy/*] = %+v (ok=%v), want quota_exhausted with 1 failure and non-zero Until", e, ok)
	}
	if e, ok := state.Entries["codex/gpt-6.2-sol"]; !ok || e.Class != quota.RateLimited || e.Failures != 2 || e.Until.IsZero() {
		t.Errorf("Entries[codex/gpt-6.2-sol] = %+v (ok=%v), want rate_limited with 2 failures and non-zero Until", e, ok)
	}
	prefixKey := regexp.MustCompile(`^(claude|codex|agy):[0-9a-f]{64}$`)
	var hasClaudeAffinity bool
	for key, p := range state.Prefixes {
		if !prefixKey.MatchString(key) {
			t.Errorf("Prefixes key %q, want <provider>:<64 lowercase hex digits>", key)
			continue
		}
		if strings.HasPrefix(key, "claude:") && p.Model == "claude-sonnet-5-5" && !p.Until.IsZero() {
			hasClaudeAffinity = true
		}
	}
	if !hasClaudeAffinity {
		t.Errorf("Prefixes = %+v, want a Claude affinity for claude-sonnet-5-5 with non-zero Until", state.Prefixes)
	}
	claudeWindows, ok := state.Windows["claude"]
	if !ok || len(claudeWindows) < 2 {
		t.Fatalf("Windows[claude] = %+v (ok=%v), want at least 2 windows", claudeWindows, ok)
	}
	for _, name := range []string{"five_hour", "seven_day"} {
		w, ok := claudeWindows[name]
		if !ok {
			t.Errorf("Windows[claude][%q] missing", name)
			continue
		}
		if w.Utilization < 0 || w.Utilization > 1 {
			t.Errorf("Windows[claude][%q].Utilization = %v, want in [0, 1]", name, w.Utilization)
		}
		if w.ResetsAt.IsZero() || w.UpdatedAt.IsZero() {
			t.Errorf("Windows[claude][%q] timestamps = (resets_at=%v, updated_at=%v), want non-zero", name, w.ResetsAt, w.UpdatedAt)
		}
	}
}

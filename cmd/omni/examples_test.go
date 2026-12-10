package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/rjerrems/omni/internal/provider"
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
		})
	}
}

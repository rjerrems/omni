package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rjerrems/omni/internal/decision2"
)

var modelSuffixPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

// RoleConfig defines which provider families are permitted for each workflow role.
type RoleConfig struct {
	// Builder lists provider names eligible for builder/implementation roles.
	Builder []string `json:"builder"`
	// Critic lists provider names eligible for critic/review-gate roles.
	Critic []string `json:"critic"`
	// Review lists provider names eligible for standalone code review roles.
	Review []string `json:"review"`
	// Research lists provider names eligible for web-research roles.
	Research []string `json:"research"`
	// Dual lists provider names eligible for dual-model comparison roles.
	Dual []string `json:"dual"`
}

// ProviderModelConfig defines allowed models, prefixes, default model, aliases, and role restrictions for a provider.
type ProviderModelConfig struct {
	// DefaultModel is the fallback model selected when no explicit model or tier is requested.
	DefaultModel string `json:"default_model"`
	// AllowedModels enumerates exact model names permitted for this provider (matched case-insensitively after normalization).
	AllowedModels []string `json:"allowed_models,omitempty"`
	// AllowedPrefixes enumerates model name prefixes permitted for this provider.
	// Inputs are trimmed and lowercased; a model matches when it equals the normalized prefix exactly
	// (e.g., "o3") or has an optional leading "-" or "." separator followed by a valid suffix
	// ([a-z0-9][a-z0-9.-]*, with trailing separators rejected).
	AllowedPrefixes []string `json:"allowed_prefixes,omitempty"`
	// RoleAllowedPrefixes imposes an additional prefix allowlist by normalized role name (e.g., "critic", "review").
	// When a role has no override, no role-specific model restriction is added; an explicitly empty override rejects all models for that role.
	RoleAllowedPrefixes map[string][]string `json:"role_allowed_prefixes,omitempty"`
	// RoleTiers maps role and tier names to provider-specific model overrides.
	RoleTiers map[string]map[string]string `json:"role_tiers,omitempty"`
	// Aliases maps shorthand or legacy model names (lowercased/trimmed) to canonical model identifiers before validation.
	Aliases map[string]string `json:"aliases,omitempty"`
}

// DecisionModelConfig configures optional model-assisted orchestration decisions.
type DecisionModelConfig struct {
	Enabled        bool              `json:"enabled"`
	Providers      []string          `json:"providers,omitempty"`
	Models         map[string]string `json:"models,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	VertexProject  string            `json:"vertex_project,omitempty"`
}

// Validate checks the decision policy retained by both normal loads and forced resets.
func (c *DecisionModelConfig) Validate() error {
	if c == nil {
		return nil
	}
	if c.TimeoutSeconds < 0 {
		return fmt.Errorf("decision_model.timeout_seconds must not be negative")
	}
	if c.VertexProject != "" && !decision2.ValidProject(c.VertexProject) {
		return fmt.Errorf("decision_model.vertex_project must be a valid GCP project")
	}
	known := func(name string) bool {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "claude", "codex", "agy", "vertex":
			return true
		default:
			return false
		}
	}
	for _, name := range c.Providers {
		if !known(name) {
			return fmt.Errorf("unknown provider %q in decision_model.providers", name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Models)) {
		if !known(name) {
			return fmt.Errorf("unknown provider %q in decision_model.models", name)
		}
	}
	return nil
}

// ModelConfig configures provider execution, tier mappings, role eligibility, and model validation.
type ModelConfig struct {
	// Providers lists the enabled provider names in preference order.
	Providers []string `json:"providers"`
	// DisabledProviders lists provider names explicitly excluded from execution even if present in Providers.
	DisabledProviders []string `json:"disabled_providers,omitempty"`
	// Tiers maps normalized tier names (e.g., "fast", "balanced", "deep") to per-provider canonical model names.
	Tiers map[string]map[string]string `json:"tiers"`
	// Roles defines provider eligibility lists per workflow role.
	Roles RoleConfig `json:"roles"`
	// ProviderModels maps each provider name to its model allowlist, prefixes, aliases, and default model.
	ProviderModels map[string]ProviderModelConfig `json:"provider_models"`
	// RoutingPriors maps task kind -> complexity -> provider -> score delta.
	RoutingPriors map[string]map[string]map[string]int `json:"routing_priors,omitempty"`
	// PairingPreference maps builder_provider -> ordered critic_providers.
	PairingPreference map[string][]string `json:"pairing_preference,omitempty"`
	// BalanceRoles lists roles that use seeded selection among eligible providers.
	BalanceRoles []string `json:"balance_roles,omitempty"`
	// RoleFallbackProviders maps normalized role names to ordered fallback provider names
	// demoted behind primary providers when routing without an explicit pin.
	RoleFallbackProviders map[string][]string `json:"role_fallback_providers,omitempty"`
	// RoleMinRemainingQuota maps normalized role -> normalized provider -> normalized window name
	// -> minimum remaining quota fraction in (0, 1].
	RoleMinRemainingQuota map[string]map[string]map[string]float64 `json:"role_min_remaining_quota,omitempty"`
	DecisionModel         *DecisionModelConfig                     `json:"decision_model,omitempty"`
}

// DefaultModelConfig returns the standard configuration with claude, codex, and agy.
func DefaultModelConfig() ModelConfig {
	return ModelConfig{
		Providers:         []string{"claude", "codex", "agy"},
		DisabledProviders: []string{},
		Tiers: map[string]map[string]string{
			"fast": {
				"claude": "claude-haiku-5-5",
				"codex":  "gpt-6-luna",
				"agy":    "gemini-helium-low",
			},
			"balanced": {
				"claude": "claude-sonnet-5-6",
				"codex":  "gpt-6.2-sol",
				"agy":    "gemini-helium-medium",
			},
			"deep": {
				"claude": "claude-opus-5-6",
				"codex":  "gpt-6.3-astra",
				"agy":    "gemini-4-neon-high",
			},
		},
		Roles: RoleConfig{
			Builder:  []string{"claude", "codex", "agy"},
			Critic:   []string{"claude", "codex", "agy"},
			Review:   []string{"claude", "codex", "agy"},
			Research: []string{"claude", "codex", "agy"},
			Dual:     []string{"claude", "codex", "agy"},
		},
		ProviderModels: map[string]ProviderModelConfig{
			"agy": {
				DefaultModel:    "gemini-helium-medium",
				AllowedPrefixes: []string{"gemini-helium-", "gemini-4-neon-"},
				RoleAllowedPrefixes: map[string][]string{
					"critic": {"gemini-4-neon-"},
					"review": {"gemini-4-neon-"},
					"dual":   {"gemini-4-neon-"},
				},
				Aliases: map[string]string{
					"helium":        "gemini-helium-low",
					"helium-low":    "gemini-helium-low",
					"helium-medium": "gemini-helium-medium",
					"helium-high":   "gemini-helium-high",
					"helium-xhigh":  "gemini-helium-xhigh",
					"gemini-helium": "gemini-helium-low",
					"neon":          "gemini-4-neon-high",
					"neon-low":      "gemini-4-neon-low",
					"neon-medium":   "gemini-4-neon-medium",
					"neon-high":     "gemini-4-neon-high",
					"neon-xhigh":    "gemini-4-neon-xhigh",
					"gemini-4-neon": "gemini-4-neon-high",
				},
			},
			"claude": {
				DefaultModel:    "claude-sonnet-5-6",
				AllowedPrefixes: []string{"claude-"},
				Aliases: map[string]string{
					"sonnet":            "claude-sonnet-5-6",
					"sonnet-5.6":        "claude-sonnet-5-6",
					"sonnet-5-6":        "claude-sonnet-5-6",
					"claude-sonnet-5-6": "claude-sonnet-5-6",
					"opus":              "claude-opus-5-6",
					"opus-5.6":          "claude-opus-5-6",
					"opus-5-6":          "claude-opus-5-6",
					"claude-opus-5-6":   "claude-opus-5-6",
					"sonnet-5.5":        "claude-sonnet-5-5",
					"sonnet-5-5":        "claude-sonnet-5-5",
					"claude-sonnet-5-5": "claude-sonnet-5-5",
					"opus-5.5":          "claude-opus-5-5",
					"opus-5-5":          "claude-opus-5-5",
					"claude-opus-5-5":   "claude-opus-5-5",
					"haiku":             "claude-haiku-5-5",
					"haiku-5.5":         "claude-haiku-5-5",
					"haiku-5-5":         "claude-haiku-5-5",
					"claude-haiku-5-5":  "claude-haiku-5-5",
				},
			},
			"codex": {
				DefaultModel:    "gpt-6.2-sol",
				AllowedPrefixes: []string{"gpt-", "o3", "o4"},
				Aliases: map[string]string{
					"terra":         "gpt-6.1-terra",
					"gpt-6.1-terra": "gpt-6.1-terra",
					"luna":          "gpt-6-luna",
					"gpt-6-luna":    "gpt-6-luna",
					"sol":           "gpt-6.2-sol",
					"gpt-6.2-sol":   "gpt-6.2-sol",
					"astra":         "gpt-6.3-astra",
					"gpt-6.3-astra": "gpt-6.3-astra",
					"gpt-6.2-astra": "gpt-6.2-astra",
				},
			},
		},
	}
}

// NormalizeRole normalizes workflow role identifiers.
func NormalizeRole(role string) string {
	r := strings.ToLower(strings.TrimSpace(role))
	switch r {
	case "reviewer":
		return "review"
	case "synthesis":
		return "dual"
	case "runner":
		return ""
	default:
		return r
	}
}

func lookupRolePrefixes(m map[string][]string, role string) ([]string, bool) {
	if len(m) == 0 {
		return nil, false
	}
	norm := NormalizeRole(role)
	if norm == "" {
		return nil, false
	}
	if p, ok := m[norm]; ok {
		return p, true
	}
	for k, v := range m {
		if NormalizeRole(k) == norm {
			return v, true
		}
	}
	return nil, false
}

// LookupProviderModel returns the ProviderModelConfig for provider using
// case-insensitive, whitespace-trimmed key matching.
func LookupProviderModel(m map[string]ProviderModelConfig, provider string) (ProviderModelConfig, bool) {
	if len(m) == 0 {
		return ProviderModelConfig{}, false
	}
	p := strings.ToLower(strings.TrimSpace(provider))
	if pm, ok := m[p]; ok {
		return pm, true
	}
	for k, v := range m {
		if strings.EqualFold(strings.TrimSpace(k), p) {
			return v, true
		}
	}
	return ProviderModelConfig{}, false
}

// RoleTierModel returns only the provider's role_tiers[role][tier] override,
// without falling back to global tiers or the provider's default model.
func (c ModelConfig) RoleTierModel(role, tier, prov string) (string, bool) {
	role = NormalizeRole(role)
	tier = strings.ToLower(strings.TrimSpace(tier))
	prov = strings.ToLower(strings.TrimSpace(prov))
	if role == "" {
		return "", false
	}
	pm, _ := LookupProviderModel(c.ProviderModels, prov)
	if model, _ := lookupModelMapping(pm.RoleTiers[role], tier); model != "" {
		return model, true
	}
	for key, tiers := range pm.RoleTiers {
		if key != role && NormalizeRole(key) == role {
			if model, _ := lookupModelMapping(tiers, tier); model != "" {
				return model, true
			}
		}
	}
	return "", false
}

// TierModel returns a role-specific tier model, global tier model, or provider default.
func (c ModelConfig) TierModel(role, tier, prov string) (string, bool) {
	if model, ok := c.RoleTierModel(role, tier, prov); ok {
		return model, true
	}
	tier = strings.ToLower(strings.TrimSpace(tier))
	prov = strings.ToLower(strings.TrimSpace(prov))
	pm, _ := LookupProviderModel(c.ProviderModels, prov)
	if model, ok := lookupModelMapping(c.Tiers[tier], prov); ok {
		return model, true
	}
	return pm.DefaultModel, pm.DefaultModel != ""
}

func lookupModelMapping(models map[string]string, key string) (string, bool) {
	if model, ok := models[key]; ok {
		return model, true
	}
	for name, model := range models {
		if strings.EqualFold(strings.TrimSpace(name), key) {
			return model, true
		}
	}
	return "", false
}

// BalancesRole reports whether the role uses seeded provider selection.
func (c ModelConfig) BalancesRole(role string) bool {
	role = NormalizeRole(role)
	return role != "" && slices.ContainsFunc(c.BalanceRoles, func(configured string) bool {
		return NormalizeRole(configured) == role
	})
}

// RoleFallbackRank reports whether provider is configured as a fallback for role
// and returns its 0-based rank in RoleFallbackProviders.
func (c ModelConfig) RoleFallbackRank(role, provider string) (int, bool) {
	if len(c.RoleFallbackProviders) == 0 {
		return 0, false
	}
	normRole := NormalizeRole(role)
	if normRole == "" {
		return 0, false
	}
	normProv := strings.ToLower(strings.TrimSpace(provider))
	if normProv == "" {
		return 0, false
	}
	if provs, ok := lookupRolePrefixes(c.RoleFallbackProviders, normRole); ok {
		for idx, p := range provs {
			if strings.ToLower(strings.TrimSpace(p)) == normProv {
				return idx, true
			}
		}
	}
	return 0, false
}

// RoleMinRemainingQuotas returns the configured per-window minimum remaining quota
// thresholds for (role, provider), supporting case-insensitive and role-alias lookup.
func (c ModelConfig) RoleMinRemainingQuotas(role, provider string) map[string]float64 {
	if len(c.RoleMinRemainingQuota) == 0 {
		return nil
	}
	normRole := NormalizeRole(role)
	if normRole == "" {
		return nil
	}
	normProv := strings.ToLower(strings.TrimSpace(provider))
	if normProv == "" {
		return nil
	}
	provMap, ok := c.RoleMinRemainingQuota[normRole]
	if !ok {
		for _, k := range slices.Sorted(maps.Keys(c.RoleMinRemainingQuota)) {
			if NormalizeRole(k) == normRole {
				provMap = c.RoleMinRemainingQuota[k]
				ok = true
				break
			}
		}
	}
	if !ok || len(provMap) == 0 {
		return nil
	}
	if winMap, exists := provMap[normProv]; exists {
		return winMap
	}
	for _, k := range slices.Sorted(maps.Keys(provMap)) {
		if strings.ToLower(strings.TrimSpace(k)) == normProv {
			return provMap[k]
		}
	}
	return nil
}

// RoleMinRemainingQuotaField decodes a top-level role_min_remaining_quota JSON
// field while rejecting repeated occurrences of the field in the same object.
type RoleMinRemainingQuotaField struct {
	Set   bool
	Quota map[string]map[string]map[string]float64
}

// UnmarshalJSON decodes raw into f and rejects repeated top-level occurrences.
func (f *RoleMinRemainingQuotaField) UnmarshalJSON(raw []byte) error {
	if f.Set {
		return fmt.Errorf("duplicate role_min_remaining_quota field")
	}
	f.Set = true
	decoded, err := DecodeRoleMinRemainingQuota(raw)
	if err != nil {
		return err
	}
	f.Quota = decoded
	return nil
}

// DecodeRoleMinRemainingQuota decodes and normalizes a role_min_remaining_quota
// JSON object while rejecting duplicate keys at the role, provider, or window
// levels (both exact repeats and normalized collisions).
func DecodeRoleMinRemainingQuota(raw json.RawMessage) (map[string]map[string]map[string]float64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("decode role_min_remaining_quota: %w", err)
	}
	if tok != json.Delim('{') {
		return nil, fmt.Errorf("decode role_min_remaining_quota: expected JSON object, got %v", tok)
	}

	out := make(map[string]map[string]map[string]float64)
	seenRoles := make(map[string]string)
	for dec.More() {
		roleTok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("decode role_min_remaining_quota role key: %w", err)
		}
		role, ok := roleTok.(string)
		if !ok {
			return nil, fmt.Errorf("decode role_min_remaining_quota: expected string role key, got %T", roleTok)
		}
		normRole := NormalizeRole(role)
		switch normRole {
		case "builder", "critic", "review", "research", "dual":
		default:
			return nil, fmt.Errorf("unknown role %q in role_min_remaining_quota", role)
		}
		if prev, exists := seenRoles[normRole]; exists {
			return nil, fmt.Errorf("duplicate role %q in role_min_remaining_quota (conflicts with %q)", role, prev)
		}
		seenRoles[normRole] = role

		provDelim, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("decode role_min_remaining_quota[%q]: %w", role, err)
		}
		if provDelim != json.Delim('{') {
			return nil, fmt.Errorf("decode role_min_remaining_quota[%q]: expected JSON object, got %v", role, provDelim)
		}
		normProvs := make(map[string]map[string]float64)
		seenProvs := make(map[string]string)
		for dec.More() {
			provTok, err := dec.Token()
			if err != nil {
				return nil, fmt.Errorf("decode role_min_remaining_quota[%q] provider key: %w", role, err)
			}
			prov, ok := provTok.(string)
			if !ok {
				return nil, fmt.Errorf("decode role_min_remaining_quota[%q]: expected string provider key, got %T", role, provTok)
			}
			normProv := strings.ToLower(strings.TrimSpace(prov))
			if normProv == "" {
				return nil, fmt.Errorf("empty provider in role_min_remaining_quota[%q]", role)
			}
			if prev, exists := seenProvs[normProv]; exists {
				return nil, fmt.Errorf("duplicate provider %q in role_min_remaining_quota[%q] (conflicts with %q)", prov, role, prev)
			}
			seenProvs[normProv] = prov

			winDelim, err := dec.Token()
			if err != nil {
				return nil, fmt.Errorf("decode role_min_remaining_quota[%q][%q]: %w", role, prov, err)
			}
			if winDelim != json.Delim('{') {
				return nil, fmt.Errorf("decode role_min_remaining_quota[%q][%q]: expected JSON object, got %v", role, prov, winDelim)
			}
			normWins := make(map[string]float64)
			seenWins := make(map[string]string)
			for dec.More() {
				winTok, err := dec.Token()
				if err != nil {
					return nil, fmt.Errorf("decode role_min_remaining_quota[%q][%q] window key: %w", role, prov, err)
				}
				win, ok := winTok.(string)
				if !ok {
					return nil, fmt.Errorf("decode role_min_remaining_quota[%q][%q]: expected string window key, got %T", role, prov, winTok)
				}
				normWin := strings.ToLower(strings.TrimSpace(win))
				if normWin == "" {
					return nil, fmt.Errorf("empty window name in role_min_remaining_quota[%q][%q]", role, prov)
				}
				if prev, exists := seenWins[normWin]; exists {
					return nil, fmt.Errorf("duplicate window %q in role_min_remaining_quota[%q][%q] (conflicts with %q)", win, role, prov, prev)
				}
				seenWins[normWin] = win

				var threshold float64
				if err := dec.Decode(&threshold); err != nil {
					return nil, fmt.Errorf("decode role_min_remaining_quota[%q][%q][%q]: %w", role, prov, win, err)
				}
				normWins[normWin] = threshold
			}
			if _, err := dec.Token(); err != nil {
				return nil, fmt.Errorf("decode role_min_remaining_quota[%q][%q]: %w", role, prov, err)
			}
			normProvs[normProv] = normWins
		}
		if _, err := dec.Token(); err != nil {
			return nil, fmt.Errorf("decode role_min_remaining_quota[%q]: %w", role, err)
		}
		out[normRole] = normProvs
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("decode role_min_remaining_quota: %w", err)
	}
	return out, nil
}

// RoleAllowsConfigured reports whether provider is permitted for role under the configuration,
// without checking whether the provider is in DisabledProviders.
func (c ModelConfig) RoleAllowsConfigured(role, provider string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	normRole := NormalizeRole(role)
	var allowed []string
	switch normRole {
	case "builder":
		allowed = c.Roles.Builder
	case "critic":
		allowed = c.Roles.Critic
	case "review":
		allowed = c.Roles.Review
	case "research":
		allowed = c.Roles.Research
	case "dual":
		allowed = c.Roles.Dual
	default:
		return false
	}
	for _, a := range allowed {
		if strings.ToLower(strings.TrimSpace(a)) == p {
			return true
		}
	}
	return false
}

// IsDisabled reports whether the named provider is disabled in the configuration.
// If c is nil, it checks ActiveModelConfig().
func (c *ModelConfig) IsDisabled(name string) bool {
	cfg := c
	if cfg == nil {
		active := ActiveModelConfig()
		cfg = &active
	}
	p := strings.ToLower(strings.TrimSpace(name))
	for _, dis := range cfg.DisabledProviders {
		if strings.ToLower(strings.TrimSpace(dis)) == p {
			return true
		}
	}
	return false
}

// RoleAllows reports whether provider is permitted for role under the configuration.
func (c ModelConfig) RoleAllows(role, provider string) bool {
	if (&c).IsDisabled(provider) {
		return false
	}
	return c.RoleAllowsConfigured(role, provider)
}

// RoleAllowsModelConfigured reports whether a specific model is permitted for provider and role,
// without checking whether the provider is in DisabledProviders.
func (c ModelConfig) RoleAllowsModelConfigured(role, provider, model string) bool {
	normRole := NormalizeRole(role)
	if normRole == "" {
		return true
	}
	if !c.RoleAllowsConfigured(normRole, provider) {
		return false
	}
	pm, ok := LookupProviderModel(c.ProviderModels, provider)
	if ok && pm.RoleAllowedPrefixes != nil {
		prefixes, hasRole := lookupRolePrefixes(pm.RoleAllowedPrefixes, normRole)
		if hasRole {
			_, matched := matchAllowlist(model, ProviderModelConfig{AllowedPrefixes: prefixes})
			return matched
		}
	}
	return true
}

// RoleAllowsModel reports whether a specific model is permitted for provider and role.
func (c ModelConfig) RoleAllowsModel(role, provider, model string) bool {
	normRole := NormalizeRole(role)
	if normRole == "" {
		return true
	}
	if !c.RoleAllows(normRole, provider) {
		return false
	}
	return c.RoleAllowsModelConfigured(normRole, provider, model)
}

// FormatRoleAllowlist returns human-readable text describing allowed models for the role and provider.
func (c ModelConfig) FormatRoleAllowlist(role, provider string) string {
	normRole := NormalizeRole(role)
	if pm, ok := LookupProviderModel(c.ProviderModels, provider); ok && pm.RoleAllowedPrefixes != nil {
		if prefixes, hasRole := lookupRolePrefixes(pm.RoleAllowedPrefixes, normRole); hasRole {
			return formatAllowlist(ProviderModelConfig{AllowedPrefixes: prefixes})
		}
	}
	return "provider is not allowed"
}

// ResolveProviderModel normalizes model, applies the provider's default and aliases,
// and checks whether the result matches the provider's allowlist.
// If c is nil, it uses ActiveModelConfig().
func (c *ModelConfig) ResolveProviderModel(provider, model, fallbackDefault string) (string, ProviderModelConfig, bool) {
	cfg := c
	if cfg == nil {
		active := ActiveModelConfig()
		cfg = &active
	}
	pm, _ := LookupProviderModel(cfg.ProviderModels, provider)
	resolved := strings.ToLower(strings.TrimSpace(model))
	if resolved == "" {
		resolved = strings.ToLower(strings.TrimSpace(pm.DefaultModel))
		if resolved == "" {
			resolved = fallbackDefault
		}
	}
	if canonical, ok := resolveAlias(pm.Aliases, resolved); ok {
		resolved = strings.ToLower(strings.TrimSpace(canonical))
	}
	matched, ok := matchAllowlist(resolved, pm)
	if ok {
		return matched, pm, true
	}
	return resolved, pm, false
}

// ExcludedForRole returns the list of known providers that are excluded from role.
func (c ModelConfig) ExcludedForRole(role string) []string {
	var excluded []string
	for _, norm := range DeterministicProviders(c) {
		if !c.RoleAllows(role, norm) {
			excluded = append(excluded, norm)
		}
	}
	return excluded
}

var (
	activeConfigMu sync.RWMutex
	activeConfig   = DefaultModelConfig()
)

// ActiveModelConfig returns a copy of the current active model configuration.
func ActiveModelConfig() ModelConfig {
	activeConfigMu.RLock()
	defer activeConfigMu.RUnlock()
	return deepCopyConfig(activeConfig)
}

// SetActiveModelConfig updates the current active model configuration.
func SetActiveModelConfig(cfg ModelConfig) {
	activeConfigMu.Lock()
	defer activeConfigMu.Unlock()
	activeConfig = deepCopyConfig(cfg)
}

// NormalizeProviders trims, lowercases, and deduplicates provider names while preserving order.
func NormalizeProviders(providers []string) []string {
	seen := make(map[string]bool, len(providers))
	out := make([]string, 0, len(providers))
	for _, p := range providers {
		norm := strings.ToLower(strings.TrimSpace(p))
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, norm)
	}
	return out
}

func lookupAliasOnce(aliases map[string]string, key string) (string, bool) {
	if len(aliases) == 0 || key == "" {
		return "", false
	}
	if canonical, ok := aliases[key]; ok {
		return strings.TrimSpace(canonical), true
	}
	for k, v := range aliases {
		if strings.EqualFold(strings.TrimSpace(k), key) {
			return strings.TrimSpace(v), true
		}
	}
	return "", false
}

func resolveAlias(aliases map[string]string, key string) (string, bool) {
	if len(aliases) == 0 || key == "" {
		return "", false
	}
	cur := strings.TrimSpace(key)
	matched := false
	seen := map[string]bool{strings.ToLower(cur): true}

	for i := 0; i < len(aliases)+1; i++ {
		next, ok := lookupAliasOnce(aliases, cur)
		if !ok {
			break
		}
		matched = true
		if next == "" {
			return "", true
		}
		if strings.EqualFold(next, cur) {
			return next, true
		}
		if seen[strings.ToLower(next)] {
			return "", true
		}
		seen[strings.ToLower(next)] = true
		cur = next
	}

	if !matched {
		return "", false
	}
	return cur, true
}

func matchAllowlist(candidate string, cfg ProviderModelConfig) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(candidate))
	if norm == "" {
		return "", false
	}
	for _, allowed := range cfg.AllowedModels {
		trimmedAllowed := strings.TrimSpace(allowed)
		if trimmedAllowed != "" && strings.EqualFold(trimmedAllowed, norm) {
			return trimmedAllowed, true
		}
	}
	for _, prefix := range cfg.AllowedPrefixes {
		normPrefix := strings.ToLower(strings.TrimSpace(prefix))
		if normPrefix == "" || !strings.HasPrefix(norm, normPrefix) {
			continue
		}
		if strings.HasSuffix(norm, "-") || strings.HasSuffix(norm, ".") {
			continue
		}
		rest := norm[len(normPrefix):]
		if strings.HasSuffix(normPrefix, "-") || strings.HasSuffix(normPrefix, ".") {
			if modelSuffixPattern.MatchString(rest) {
				return norm, true
			}
			continue
		}
		if rest == "" {
			if modelSuffixPattern.MatchString(normPrefix) {
				return norm, true
			}
			continue
		}
		if strings.HasPrefix(rest, "-") || strings.HasPrefix(rest, ".") {
			if modelSuffixPattern.MatchString(rest[1:]) {
				return norm, true
			}
			continue
		}
		if modelSuffixPattern.MatchString(rest) {
			return norm, true
		}
	}
	return "", false
}

// DeterministicProviders returns the ordered list of provider names under cfg.
func DeterministicProviders(cfg ModelConfig) []string {
	ordered := NormalizeProviders(cfg.Providers)
	seen := make(map[string]bool, len(ordered)+3)
	for _, p := range ordered {
		seen[p] = true
	}
	for _, p := range []string{"claude", "codex", "agy"} {
		if !seen[p] {
			seen[p] = true
			ordered = append(ordered, p)
		}
	}
	var extra []string
	for p := range cfg.ProviderModels {
		p = strings.ToLower(strings.TrimSpace(p))
		if p != "" && !seen[p] {
			extra = append(extra, p)
		}
	}
	slices.Sort(extra)
	for _, p := range extra {
		if !seen[p] {
			seen[p] = true
			ordered = append(ordered, p)
		}
	}
	return ordered
}

func validateConfig(cfg ModelConfig) error {
	if err := cfg.DecisionModel.Validate(); err != nil {
		return err
	}
	exactClaim := make(map[string]string)
	provs := DeterministicProviders(cfg)
	for _, prov := range provs {
		pm, ok := LookupProviderModel(cfg.ProviderModels, prov)
		if !ok {
			continue
		}
		for alias := range pm.Aliases {
			norm := strings.ToLower(strings.TrimSpace(alias))
			if norm == "" {
				continue
			}
			target, ok := resolveAlias(pm.Aliases, alias)
			if ok && target == "" {
				return fmt.Errorf("alias cycle or empty target for %q in provider %q", alias, prov)
			}
			if existing, found := exactClaim[norm]; found && existing != prov {
				return fmt.Errorf("ambiguous exact match %q configured for providers %q and %q", norm, existing, prov)
			}
			exactClaim[norm] = prov
		}
		for _, allowed := range pm.AllowedModels {
			norm := strings.ToLower(strings.TrimSpace(allowed))
			if norm == "" {
				continue
			}
			if existing, found := exactClaim[norm]; found && existing != prov {
				return fmt.Errorf("ambiguous exact match %q configured for providers %q and %q", norm, existing, prov)
			}
			exactClaim[norm] = prov
		}
	}
	if len(cfg.RoleFallbackProviders) > 0 {
		knownProvs := make(map[string]bool, len(provs))
		for _, prov := range provs {
			knownProvs[prov] = true
		}
		seenRoles := make(map[string]string, len(cfg.RoleFallbackProviders))
		for _, role := range slices.Sorted(maps.Keys(cfg.RoleFallbackProviders)) {
			normRole := NormalizeRole(role)
			switch normRole {
			case "builder", "critic", "review", "research", "dual":
			default:
				return fmt.Errorf("unknown role %q in role_fallback_providers", role)
			}
			if prev, exists := seenRoles[normRole]; exists {
				return fmt.Errorf("duplicate role %q in role_fallback_providers (conflicts with %q)", role, prev)
			}
			seenRoles[normRole] = role
			for _, prov := range cfg.RoleFallbackProviders[role] {
				normProv := strings.ToLower(strings.TrimSpace(prov))
				if normProv == "" || !knownProvs[normProv] {
					return fmt.Errorf("unknown provider %q in role_fallback_providers[%q]", prov, role)
				}
			}
		}
	}
	if len(cfg.RoleMinRemainingQuota) > 0 {
		knownProvs := make(map[string]bool, len(provs))
		for _, prov := range provs {
			knownProvs[prov] = true
		}
		seenRoles := make(map[string]string, len(cfg.RoleMinRemainingQuota))
		for _, role := range slices.Sorted(maps.Keys(cfg.RoleMinRemainingQuota)) {
			normRole := NormalizeRole(role)
			switch normRole {
			case "builder", "critic", "review", "research", "dual":
			default:
				return fmt.Errorf("unknown role %q in role_min_remaining_quota", role)
			}
			if prev, exists := seenRoles[normRole]; exists {
				return fmt.Errorf("duplicate role %q in role_min_remaining_quota (conflicts with %q)", role, prev)
			}
			seenRoles[normRole] = role
			provMap := cfg.RoleMinRemainingQuota[role]
			seenProvs := make(map[string]string, len(provMap))
			for _, prov := range slices.Sorted(maps.Keys(provMap)) {
				normProv := strings.ToLower(strings.TrimSpace(prov))
				if normProv == "" || !knownProvs[normProv] {
					return fmt.Errorf("unknown provider %q in role_min_remaining_quota[%q]", prov, role)
				}
				if prev, exists := seenProvs[normProv]; exists {
					return fmt.Errorf("duplicate provider %q in role_min_remaining_quota[%q] (conflicts with %q)", prov, role, prev)
				}
				seenProvs[normProv] = prov
				winMap := provMap[prov]
				seenWins := make(map[string]string, len(winMap))
				for _, win := range slices.Sorted(maps.Keys(winMap)) {
					normWin := strings.ToLower(strings.TrimSpace(win))
					if normWin == "" {
						return fmt.Errorf("empty window name in role_min_remaining_quota[%q][%q]", role, prov)
					}
					if prev, exists := seenWins[normWin]; exists {
						return fmt.Errorf("duplicate window %q in role_min_remaining_quota[%q][%q] (conflicts with %q)", win, role, prov, prev)
					}
					seenWins[normWin] = win
					threshold := winMap[win]
					if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold <= 0 || threshold > 1 {
						return fmt.Errorf("invalid threshold %v in role_min_remaining_quota[%q][%q][%q]: must be in (0, 1]", threshold, role, prov, win)
					}
				}
			}
		}
	}
	return nil
}

// LoadModelConfig reads and merges configuration from path onto DefaultModelConfig.
// If path does not exist, it returns DefaultModelConfig() with nil error.
func LoadModelConfig(path string) (ModelConfig, error) {
	cfg := DefaultModelConfig()
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return ModelConfig{}, fmt.Errorf("read model config: %w", err)
	}

	type rawRoleConfig struct {
		Builder  *[]string `json:"builder"`
		Critic   *[]string `json:"critic"`
		Review   *[]string `json:"review"`
		Research *[]string `json:"research"`
		Dual     *[]string `json:"dual"`
	}
	type rawProviderModelConfig struct {
		DefaultModel        string                        `json:"default_model"`
		AllowedModels       *[]string                     `json:"allowed_models"`
		AllowedPrefixes     *[]string                     `json:"allowed_prefixes"`
		RoleAllowedPrefixes map[string]*[]string          `json:"role_allowed_prefixes"`
		RoleTiers           map[string]*map[string]string `json:"role_tiers"`
		Aliases             map[string]string             `json:"aliases"`
	}
	var raw struct {
		Providers             *[]string                            `json:"providers"`
		DisabledProviders     *[]string                            `json:"disabled_providers"`
		Tiers                 map[string]map[string]string         `json:"tiers"`
		Roles                 *rawRoleConfig                       `json:"roles"`
		ProviderModels        map[string]rawProviderModelConfig    `json:"provider_models"`
		RoutingPriors         map[string]map[string]map[string]int `json:"routing_priors"`
		PairingPreference     map[string][]string                  `json:"pairing_preference"`
		BalanceRoles          *[]string                            `json:"balance_roles"`
		RoleFallbackProviders map[string][]string                  `json:"role_fallback_providers"`
		RoleMinRemainingQuota RoleMinRemainingQuotaField           `json:"role_min_remaining_quota"`
		DecisionModel         *DecisionModelConfig                 `json:"decision_model"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return ModelConfig{}, fmt.Errorf("decode model config %q: %w", path, err)
	}

	if raw.Providers != nil {
		cfg.Providers = NormalizeProviders(*raw.Providers)
	}
	cfg.DecisionModel = raw.DecisionModel
	if raw.DisabledProviders != nil {
		cfg.DisabledProviders = NormalizeProviders(*raw.DisabledProviders)
	}
	if raw.RoutingPriors != nil {
		cfg.RoutingPriors = raw.RoutingPriors
	}
	if raw.PairingPreference != nil {
		cfg.PairingPreference = raw.PairingPreference
	}
	if raw.BalanceRoles != nil {
		cfg.BalanceRoles = make([]string, 0, len(*raw.BalanceRoles))
		for _, role := range *raw.BalanceRoles {
			switch norm := NormalizeRole(role); norm {
			case "builder", "critic", "review", "research", "dual":
				if !slices.Contains(cfg.BalanceRoles, norm) {
					cfg.BalanceRoles = append(cfg.BalanceRoles, norm)
				}
			}
		}
	}
	if raw.RoleFallbackProviders != nil {
		cfg.RoleFallbackProviders = make(map[string][]string, len(raw.RoleFallbackProviders))
		seenRoles := make(map[string]string, len(raw.RoleFallbackProviders))
		for _, role := range slices.Sorted(maps.Keys(raw.RoleFallbackProviders)) {
			provs := raw.RoleFallbackProviders[role]
			key := NormalizeRole(role)
			if key == "" {
				return ModelConfig{}, fmt.Errorf("unknown role %q in role_fallback_providers", role)
			}
			if prev, exists := seenRoles[key]; exists {
				return ModelConfig{}, fmt.Errorf("duplicate role %q in role_fallback_providers (conflicts with %q)", role, prev)
			}
			seenRoles[key] = role
			normProvs := make([]string, 0, len(provs))
			seen := make(map[string]bool, len(provs))
			for _, p := range provs {
				norm := strings.ToLower(strings.TrimSpace(p))
				if norm == "" {
					normProvs = append(normProvs, "")
					continue
				}
				if !seen[norm] {
					seen[norm] = true
					normProvs = append(normProvs, norm)
				}
			}
			cfg.RoleFallbackProviders[key] = normProvs
		}
	}
	if raw.RoleMinRemainingQuota.Set {
		cfg.RoleMinRemainingQuota = raw.RoleMinRemainingQuota.Quota
	}
	for tierName, tierMap := range raw.Tiers {
		normTier := strings.ToLower(strings.TrimSpace(tierName))
		if normTier == "" {
			continue
		}
		if cfg.Tiers[normTier] == nil {
			cfg.Tiers[normTier] = make(map[string]string)
		}
		for prov, model := range tierMap {
			normProv := strings.ToLower(strings.TrimSpace(prov))
			if normProv != "" && model != "" {
				cfg.Tiers[normTier][normProv] = model
			}
		}
	}
	if raw.Roles != nil {
		if raw.Roles.Builder != nil {
			cfg.Roles.Builder = NormalizeProviders(*raw.Roles.Builder)
		}
		if raw.Roles.Critic != nil {
			cfg.Roles.Critic = NormalizeProviders(*raw.Roles.Critic)
		}
		if raw.Roles.Review != nil {
			cfg.Roles.Review = NormalizeProviders(*raw.Roles.Review)
		}
		if raw.Roles.Research != nil {
			cfg.Roles.Research = NormalizeProviders(*raw.Roles.Research)
		}
		if raw.Roles.Dual != nil {
			cfg.Roles.Dual = NormalizeProviders(*raw.Roles.Dual)
		}
	}
	for _, prov := range slices.Sorted(maps.Keys(raw.ProviderModels)) {
		pm := raw.ProviderModels[prov]
		normProv := strings.ToLower(strings.TrimSpace(prov))
		if normProv == "" {
			continue
		}
		basePM, exists := cfg.ProviderModels[normProv]
		if !exists {
			basePM = ProviderModelConfig{Aliases: make(map[string]string)}
		}
		if pm.DefaultModel != "" {
			basePM.DefaultModel = pm.DefaultModel
		}
		switch {
		case pm.AllowedModels != nil && pm.AllowedPrefixes == nil:
			basePM.AllowedModels = cloneStrings(*pm.AllowedModels)
			basePM.AllowedPrefixes = nil
		case pm.AllowedPrefixes != nil && pm.AllowedModels == nil:
			basePM.AllowedPrefixes = cloneStrings(*pm.AllowedPrefixes)
			basePM.AllowedModels = nil
		default:
			if pm.AllowedModels != nil {
				basePM.AllowedModels = cloneStrings(*pm.AllowedModels)
			}
			if pm.AllowedPrefixes != nil {
				basePM.AllowedPrefixes = cloneStrings(*pm.AllowedPrefixes)
			}
		}
		if pm.RoleAllowedPrefixes != nil {
			if basePM.RoleAllowedPrefixes == nil {
				basePM.RoleAllowedPrefixes = make(map[string][]string)
			}
			for rk, rv := range pm.RoleAllowedPrefixes {
				normRK := NormalizeRole(rk)
				if normRK == "" {
					continue
				}
				if rv == nil {
					delete(basePM.RoleAllowedPrefixes, normRK)
				} else {
					basePM.RoleAllowedPrefixes[normRK] = cloneStrings(*rv)
				}
			}
		}
		if pm.RoleTiers != nil {
			if basePM.RoleTiers == nil {
				basePM.RoleTiers = make(map[string]map[string]string)
			}
			for _, role := range slices.Sorted(maps.Keys(pm.RoleTiers)) {
				normRole := NormalizeRole(role)
				if normRole == "" {
					continue
				}
				overrides := pm.RoleTiers[role]
				if overrides == nil {
					delete(basePM.RoleTiers, normRole)
					continue
				}
				tiers := basePM.RoleTiers[normRole]
				if tiers == nil {
					tiers = make(map[string]string)
				}
				for _, tier := range slices.Sorted(maps.Keys(*overrides)) {
					normTier := strings.ToLower(strings.TrimSpace(tier))
					if normTier == "" {
						continue
					}
					if model := strings.TrimSpace((*overrides)[tier]); model != "" {
						tiers[normTier] = model
					} else {
						delete(tiers, normTier)
					}
				}
				if len(tiers) == 0 {
					delete(basePM.RoleTiers, normRole)
				} else {
					basePM.RoleTiers[normRole] = tiers
				}
			}
		}
		if pm.Aliases != nil {
			if basePM.Aliases == nil {
				basePM.Aliases = make(map[string]string)
			}
			for k, v := range pm.Aliases {
				basePM.Aliases[k] = v
			}
		}
		cfg.ProviderModels[normProv] = basePM
	}

	if err := validateConfig(cfg); err != nil {
		return ModelConfig{}, err
	}

	return cfg, nil
}

func cloneStrings(s []string) []string {
	if s == nil {
		return nil
	}
	out := make([]string, len(s))
	copy(out, s)
	return out
}

func deepCopyConfig(c ModelConfig) ModelConfig {
	cp := ModelConfig{
		Providers:         cloneStrings(c.Providers),
		DisabledProviders: cloneStrings(c.DisabledProviders),
		BalanceRoles:      cloneStrings(c.BalanceRoles),
		Tiers:             make(map[string]map[string]string, len(c.Tiers)),
		Roles: RoleConfig{
			Builder:  cloneStrings(c.Roles.Builder),
			Critic:   cloneStrings(c.Roles.Critic),
			Review:   cloneStrings(c.Roles.Review),
			Research: cloneStrings(c.Roles.Research),
			Dual:     cloneStrings(c.Roles.Dual),
		},
		ProviderModels: make(map[string]ProviderModelConfig, len(c.ProviderModels)),
	}
	for k, v := range c.Tiers {
		tierCopy := make(map[string]string, len(v))
		for pk, pv := range v {
			tierCopy[pk] = pv
		}
		cp.Tiers[k] = tierCopy
	}
	for k, v := range c.ProviderModels {
		pmCopy := ProviderModelConfig{
			DefaultModel:    v.DefaultModel,
			AllowedModels:   cloneStrings(v.AllowedModels),
			AllowedPrefixes: cloneStrings(v.AllowedPrefixes),
		}
		if v.RoleAllowedPrefixes != nil {
			pmCopy.RoleAllowedPrefixes = make(map[string][]string, len(v.RoleAllowedPrefixes))
			for rk, rv := range v.RoleAllowedPrefixes {
				pmCopy.RoleAllowedPrefixes[rk] = cloneStrings(rv)
			}
		}
		if v.RoleTiers != nil {
			pmCopy.RoleTiers = make(map[string]map[string]string, len(v.RoleTiers))
			for role, tiers := range v.RoleTiers {
				pmCopy.RoleTiers[role] = maps.Clone(tiers)
			}
		}
		if v.Aliases != nil {
			pmCopy.Aliases = make(map[string]string, len(v.Aliases))
			for ak, av := range v.Aliases {
				pmCopy.Aliases[ak] = av
			}
		}
		cp.ProviderModels[k] = pmCopy
	}
	if c.RoutingPriors != nil {
		cp.RoutingPriors = make(map[string]map[string]map[string]int, len(c.RoutingPriors))
		for kind, byComplexity := range c.RoutingPriors {
			cc := make(map[string]map[string]int, len(byComplexity))
			for cx, byProvider := range byComplexity {
				pc := make(map[string]int, len(byProvider))
				for prov, score := range byProvider {
					pc[prov] = score
				}
				cc[cx] = pc
			}
			cp.RoutingPriors[kind] = cc
		}
	}
	if c.PairingPreference != nil {
		cp.PairingPreference = make(map[string][]string, len(c.PairingPreference))
		for k, v := range c.PairingPreference {
			cp.PairingPreference[k] = cloneStrings(v)
		}
	}
	if c.RoleFallbackProviders != nil {
		cp.RoleFallbackProviders = make(map[string][]string, len(c.RoleFallbackProviders))
		for k, v := range c.RoleFallbackProviders {
			cp.RoleFallbackProviders[k] = cloneStrings(v)
		}
	}
	if c.RoleMinRemainingQuota != nil {
		cp.RoleMinRemainingQuota = make(map[string]map[string]map[string]float64, len(c.RoleMinRemainingQuota))
		for role, provs := range c.RoleMinRemainingQuota {
			pc := make(map[string]map[string]float64, len(provs))
			for prov, wins := range provs {
				pc[prov] = maps.Clone(wins)
			}
			cp.RoleMinRemainingQuota[role] = pc
		}
	}
	if c.DecisionModel != nil {
		decision := *c.DecisionModel
		decision.Providers = cloneStrings(decision.Providers)
		decision.Models = maps.Clone(decision.Models)
		cp.DecisionModel = &decision
	}
	return cp
}

// AutomaticCriticEffort determines the default reasoning effort for a refine critic
// when neither --critic-effort nor --effort was explicitly specified.
func AutomaticCriticEffort(tier, rawModel, canonicalModel string) string {
	rm := strings.ToLower(strings.TrimSpace(rawModel))
	switch {
	case strings.HasSuffix(rm, "-low"):
		return "low"
	case strings.HasSuffix(rm, "-medium"):
		return "medium"
	case strings.HasSuffix(rm, "-high"):
		return "high"
	case strings.HasSuffix(rm, "-xhigh"):
		return "xhigh"
	}
	cm := strings.ToLower(strings.TrimSpace(canonicalModel))
	switch {
	case strings.HasSuffix(cm, "-low"):
		return "low"
	case strings.HasSuffix(cm, "-medium"):
		return "medium"
	case strings.HasSuffix(cm, "-high"):
		return "high"
	case strings.HasSuffix(cm, "-xhigh"):
		return "xhigh"
	case strings.Contains(cm, "opus") || strings.Contains(cm, "astra") || strings.Contains(cm, "carbon") || strings.Contains(cm, "neon"):
		return "high"
	case rm == "" && strings.EqualFold(strings.TrimSpace(tier), "deep"):
		return "high"
	case strings.EqualFold(strings.TrimSpace(tier), "fast"):
		return "low"
	default:
		return "medium"
	}
}

// ModelEffortSuffix returns the trailing effort suffix ("low", "medium",
// "high", or "xhigh") of model, or "" when none is present.
func ModelEffortSuffix(model string) string {
	norm := strings.ToLower(strings.TrimSpace(model))
	switch {
	case strings.HasSuffix(norm, "-low"):
		return "low"
	case strings.HasSuffix(norm, "-medium"):
		return "medium"
	case strings.HasSuffix(norm, "-xhigh"):
		return "xhigh"
	case strings.HasSuffix(norm, "-high"):
		return "high"
	default:
		return ""
	}
}

// RoleTierEffort returns the reasoning effort for a routed candidate, honoring
// a configured role_tiers suffix when rawModel was not explicitly pinned.
func RoleTierEffort(cfg *ModelConfig, role, tier, prov, rawModel, canonicalModel string) string {
	if strings.TrimSpace(rawModel) == "" && cfg != nil {
		if rtm, ok := cfg.RoleTierModel(role, tier, prov); ok {
			if s := ModelEffortSuffix(rtm); s != "" {
				return s
			}
		}
	}
	return DefaultTierEffort(tier, canonicalModel)
}

// DefaultTierEffort returns the default reasoning effort for a tier and canonical model.
func DefaultTierEffort(tier, canonicalModel string) string {
	t := strings.ToLower(strings.TrimSpace(tier))
	cm := strings.ToLower(strings.TrimSpace(canonicalModel))
	switch t {
	case "fast":
		return "low"
	case "deep":
		return "high"
	default:
		if strings.Contains(cm, "opus") || strings.Contains(cm, "astra") || strings.Contains(cm, "neon") || strings.Contains(cm, "carbon") {
			switch {
			case strings.HasSuffix(cm, "-low"):
				return "low"
			case strings.HasSuffix(cm, "-medium"):
				return "medium"
			case strings.HasSuffix(cm, "-xhigh"):
				return "xhigh"
			default:
				return "high"
			}
		}
		switch {
		case strings.HasSuffix(cm, "-low"):
			return "low"
		case strings.HasSuffix(cm, "-medium"):
			return "medium"
		case strings.HasSuffix(cm, "-high"):
			return "high"
		case strings.HasSuffix(cm, "-xhigh"):
			return "xhigh"
		default:
			return "medium"
		}
	}
}

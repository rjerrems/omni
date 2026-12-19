package router

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
)

// Candidate represents a ranked provider and model pair eligible for a task.
type Candidate struct {
	// Provider is the normalized provider name.
	Provider string `json:"provider"`
	// Model is the resolved model identifier for the provider.
	Model string `json:"model"`
	// Score is the routing priority score used to order candidates.
	Score int `json:"score"`
	// CacheAffinity reports whether the candidate matches a warm prompt-cache prefix.
	CacheAffinity bool `json:"cache_affinity"`
	// SelectionProbability records the probability (< 1.0) when bounded exploration is active.
	SelectionProbability float64 `json:"selection_probability,omitempty"`
	// Arm records the experiment arm identifier when bounded exploration is active.
	Arm string `json:"arm,omitempty"`
}

// Options configures candidate selection and ranking in Candidates.
type Options struct {
	// Role restricts providers and models to those allowed for the named role.
	Role string
	// Provider pins or prefers a specific primary provider ("auto" clears preference).
	Provider string
	// InternalProviderPreference marks Provider as an internal selection or
	// probe rather than an explicit user pin, so role_min_remaining_quota
	// reserves still apply to it.
	InternalProviderPreference bool
	// Model requests a specific model identifier or alias.
	Model string
	// RawModel preserves the unnormalized model string when resolving agy effort.
	RawModel *string
	// Effort specifies the reasoning effort level for supported providers.
	Effort string
	// AutoBuilderEffort enables automatic builder effort selection when Effort is empty.
	AutoBuilderEffort bool
	// FallbackEffort supplies the stage default effort when AutoBuilderEffort is
	// true and no RoleTierModel suffix applies.
	FallbackEffort string
	// AutoCriticEffort enables automatic effort selection when Effort is empty.
	AutoCriticEffort bool
	// WebSearch enables web search capability scoring when non-empty.
	WebSearch string
	// Tier selects the model tier ("auto", "fast", "balanced", or "deep").
	Tier string
	// Sandbox specifies the requested sandbox mode.
	Sandbox string
	// StrictSandbox requires a provider that guarantees the requested sandbox.
	StrictSandbox bool
	// NoFallback restricts the returned slice to at most the primary candidate.
	NoFallback bool
	// Exclude lists provider names to exclude from candidate selection.
	Exclude []string
	// AuthorExclude lists provider families excluded as the work's author.
	AuthorExclude []string
	// Config overrides provider.ActiveModelConfig() when non-nil.
	Config *provider.ModelConfig
	// IgnoreAdapterCooldown bypasses model-level AdapterError and
	// TransientExecError cooldowns while preserving provider-wide cooldowns and
	// QuotaExhausted, AuthOrBinaryError, and RateLimited circuits, as well as
	// hard eligibility, disabled-provider, and contract checks.
	IgnoreAdapterCooldown bool
	// ExperimentID enables opt-in bounded exploration when non-empty and no
	// explicit model or provider pin is set.
	ExperimentID string
	// DisableExploration suppresses bounded exploration even when ExperimentID is set.
	DisableExploration bool
	// ExperimentSeed supplies a deterministic seed for bounded exploration and
	// role balancing so preflight and execution agree on provider selection.
	ExperimentSeed string
	// ExploreRoll optionally supplies a deterministic [0, 1) roll for
	// bounded exploration (primarily for testing).
	ExploreRoll *float64
}

// Candidates ranks eligible provider/model candidates for task given options,
// quota state, and the current time.
func Candidates(task Task, options Options, state quota.State, now time.Time) ([]Candidate, error) {
	candidates, _, err := candidatesExplain(task, options, state, now)
	return candidates, err
}

// ClassifierVersion identifies the routing classifier revision.
const ClassifierVersion = "v1"

// ExcludeReason explains why a provider was removed from routing.
type ExcludeReason string

// Exclusion reasons reported in RouteExplain.Excluded.
const (
	ReasonDisabled       ExcludeReason = "disabled"
	ReasonRoleDisallowed ExcludeReason = "role_disallowed"
	ReasonCallerExcluded ExcludeReason = "caller_excluded"
	ReasonAuthorExcluded ExcludeReason = "author_excluded"
	ReasonOrthogonality  ExcludeReason = "orthogonality"
	ReasonStrictSandbox  ExcludeReason = "strict_sandbox"

	ReasonWebSearchDisabled ExcludeReason = "web_search_disabled"

	ReasonCooldownProv  ExcludeReason = "cooldown_provider"
	ReasonCooldownModel ExcludeReason = "cooldown_model"
	ReasonQuotaReserve  ExcludeReason = "quota_reserve"
)

const maxExplainedCandidate = 4

// ExplainCandidate is a ranked eligible candidate in a RouteExplain.
type ExplainCandidate struct {
	Provider               string  `json:"provider"`
	Model                  string  `json:"model"`
	Score                  int     `json:"score"`
	CacheAffinityPredicted bool    `json:"cache_affinity_predicted"`
	SelectionProbability   float64 `json:"selection_probability,omitempty"`
	Arm                    string  `json:"arm,omitempty"`
}

// ExplainExclusion records a provider excluded from routing and why.
type ExplainExclusion struct {
	Provider string        `json:"provider"`
	Model    string        `json:"model,omitempty"`
	Reason   ExcludeReason `json:"reason"`
}

// RouteExplain captures the ranked candidates (up to 4) and exclusions.
type RouteExplain struct {
	ClassifierVersion string             `json:"classifier_version"`
	Candidates        []ExplainCandidate `json:"candidates"`
	Excluded          []ExplainExclusion `json:"excluded"`
}

// Explain runs Candidates and reports eligible candidates and exclusions.
func Explain(task Task, options Options, state quota.State, now time.Time) (RouteExplain, error) {
	cands, excluded, err := candidatesExplain(task, options, state, now)
	ex := RouteExplain{ClassifierVersion: ClassifierVersion, Candidates: []ExplainCandidate{}, Excluded: excluded}
	if ex.Excluded == nil {
		ex.Excluded = []ExplainExclusion{}
	}
	for i, c := range cands {
		if i >= maxExplainedCandidate {
			break
		}
		ex.Candidates = append(ex.Candidates, ExplainCandidate{
			Provider:               c.Provider,
			Model:                  c.Model,
			Score:                  c.Score,
			CacheAffinityPredicted: c.CacheAffinity,
			SelectionProbability:   c.SelectionProbability,
			Arm:                    c.Arm,
		})
	}
	return ex, err
}

// ConfigHash returns a deterministic 16-hex SHA-256 prefix of cfg's canonical JSON.
func ConfigHash(cfg provider.ModelConfig) string {
	data, err := json.Marshal(cfg) // map keys are sorted by encoding/json
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

func candidatesExplain(task Task, options Options, state quota.State, now time.Time) ([]Candidate, []ExplainExclusion, error) {
	var excluded []ExplainExclusion
	cands, err := rankCandidates(task, options, state, now, &excluded)
	return cands, excluded, err
}

func rankCandidates(task Task, options Options, state quota.State, now time.Time, excluded *[]ExplainExclusion) ([]Candidate, error) {
	exclude := func(name string, reason ExcludeReason) {
		*excluded = append(*excluded, ExplainExclusion{Provider: name, Reason: reason})
	}
	webSearchDisabled := strings.EqualFold(strings.TrimSpace(options.WebSearch), "disabled")
	normRole := provider.NormalizeRole(options.Role)
	tier := ResolveTier(options.Tier, task.Complexity)
	var cfg provider.ModelConfig
	if options.Config != nil {
		cfg = *options.Config
	} else {
		cfg = provider.ActiveModelConfig()
	}
	if !isSupportedRole(normRole) {
		return nil, fmt.Errorf("invalid role %q (use builder, critic, review, dual, research)", options.Role)
	}
	providers := provider.NormalizeProviders(cfg.Providers)
	disabled := provider.NormalizeProviders(cfg.DisabledProviders)
	if _, ok := cfg.Tiers[tier]; !ok {
		return nil, fmt.Errorf("invalid tier %q (use auto, fast, balanced, deep)", tier)
	}
	primary := options.Provider
	if primary == "auto" {
		primary = ""
	}
	if options.Model != "" && primary == "" {
		primary = inferProviderFromModel(&cfg, options.Model)
		if primary == "" {
			return nil, fmt.Errorf("cannot infer provider for model %q", options.Model)
		}
	}
	if primary != "" {
		normPrimary := strings.ToLower(strings.TrimSpace(primary))
		known := slices.Contains(providers, normPrimary)
		if !known && (normPrimary == "claude" || normPrimary == "codex" || normPrimary == "agy") {
			known = true
		}
		if !known {
			return nil, fmt.Errorf("unknown provider %q", primary)
		}
		primary = normPrimary

		if options.StrictSandbox && primary != "codex" {
			return nil, fmt.Errorf("provider %s cannot guarantee requested sandbox capability", primary)
		}
		if webSearchDisabled && primary == "agy" {
			return nil, fmt.Errorf("provider agy does not support disabling web search")
		}
		if normRole != "" && !cfg.RoleAllowsConfigured(normRole, primary) {
			return nil, fmt.Errorf("%s is not allowed for %s role", primary, normRole)
		}
		primaryModel, _ := cfg.TierModel(normRole, tier, primary)
		if options.Model != "" {
			primaryModel = options.Model
		}
		resolvedPrimary, err := resolveProviderModel(&cfg, primary, primaryModel, options, primary, tier)
		if err != nil {
			return nil, err
		}
		if normRole != "" && !cfg.RoleAllowsModelConfigured(normRole, primary, resolvedPrimary) {
			return nil, fmt.Errorf("model %q (%s) is not allowed for %s role: %s", resolvedPrimary, primary, normRole, cfg.FormatRoleAllowlist(normRole, primary))
		}
	}
	pinned := primary != "" || strings.TrimSpace(options.Model) != ""
	type rankedCandidate struct {
		candidate    Candidate
		isFallback   bool
		fallbackRank int
	}
	var ranked []rankedCandidate
	for i, name := range providers {
		if slices.Contains(disabled, name) {
			exclude(name, ReasonDisabled)
			continue
		}
		if slices.ContainsFunc(options.Exclude, func(ex string) bool {
			return strings.EqualFold(strings.TrimSpace(ex), name)
		}) {
			exclude(name, ReasonCallerExcluded)
			continue
		}
		if slices.ContainsFunc(options.AuthorExclude, func(ex string) bool {
			return strings.EqualFold(strings.TrimSpace(ex), name)
		}) {
			exclude(name, ReasonAuthorExcluded)
			continue
		}
		if normRole != "" && !cfg.RoleAllows(normRole, name) {
			if name == primary {
				return nil, fmt.Errorf("%s is not allowed for %s role", name, normRole)
			}
			exclude(name, ReasonRoleDisallowed)
			continue
		}
		if options.StrictSandbox && name != "codex" {
			if name == primary {
				return nil, fmt.Errorf("provider %s cannot guarantee requested sandbox capability", name)
			}
			exclude(name, ReasonStrictSandbox)
			continue
		}
		if webSearchDisabled && name == "agy" {
			exclude(name, ReasonWebSearchDisabled)
			continue
		}
		if options.NoFallback && primary != "" && name != primary {
			continue
		}
		model, _ := cfg.TierModel(normRole, tier, name)
		if name == primary && options.Model != "" {
			model = options.Model
		}
		model, err := resolveProviderModel(&cfg, name, model, options, primary, tier)
		if err != nil {
			return nil, err
		}
		if normRole != "" && !cfg.RoleAllowsModel(normRole, name, model) {
			if name == primary {
				return nil, fmt.Errorf("model %q (%s) is not allowed for %s role: %s", model, name, normRole, cfg.FormatRoleAllowlist(normRole, name))
			}
			*excluded = append(*excluded, ExplainExclusion{Provider: name, Model: model, Reason: ReasonRoleDisallowed})
			continue
		}
		if isBlocked(state, name, model, now, options.IgnoreAdapterCooldown) {
			if state.Entries[name+"/*"].Until.After(now) {
				exclude(name, ReasonCooldownProv)
			} else {
				*excluded = append(*excluded, ExplainExclusion{Provider: name, Model: model, Reason: ReasonCooldownModel})
			}
			continue
		}
		exemptFromReserve := pinned && name == primary && !options.InternalProviderPreference
		if !exemptFromReserve && normRole != "" {
			if quotas := cfg.RoleMinRemainingQuotas(normRole, name); len(quotas) > 0 {
				reserveBlocked := false
				for _, windowName := range slices.Sorted(maps.Keys(quotas)) {
					minRemaining := quotas[windowName]
					if util, ok := state.WindowUtilization(name, windowName, now); ok && (1.0-util) < (minRemaining-1e-9) {
						exclude(name, ReasonQuotaReserve)
						reserveBlocked = true
						break
					}
				}
				if reserveBlocked {
					continue
				}
			}
		}
		score := 100 - i
		if provider.WebSearchEnabled(options.WebSearch) {
			switch name {
			case "agy":
				// Antigravity provides native first-party Google Search grounding.
				score += 100
			case "claude":
				// Claude Code provides native WebSearch and WebFetch tools.
				score += 90
			case "codex":
				// codex exec enables web search through the web_search config
				// override; it has no --web-search flag.
				score += 85
			}
		}
		if !pinned && len(cfg.RoutingPriors) > 0 {
			score += routingPriorDelta(cfg.RoutingPriors, task.Kind, task.Complexity, name)
		} else if !pinned {
			if task.Kind == "coding" {
				switch {
				case tier == "balanced" && name == "claude":
					score += 30
				case tier == "balanced" && name == "codex":
					score += 25
				case name == "codex":
					score += 30
				case name == "claude":
					score += 25
				}
			}
			if task.Kind == "research" && name == "agy" {
				score += 30
			}
			if task.Kind == "reasoning" && name == "claude" {
				score += 30
			}
			if tier == "fast" && name == "agy" {
				score += 10
			}
		}
		if !pinned && len(cfg.PairingPreference) > 0 && len(options.AuthorExclude) > 0 {
			score += pairingPreferenceBonus(cfg.PairingPreference, options.AuthorExclude, name)
		}
		var affinity quota.Affinity
		hasPrefix := task.PrefixHash != "" || (name == "claude" && task.LegacyPrefixHash != "")
		if hasPrefix {
			if task.PrefixHash != "" {
				if a, ok := state.Prefixes[name+":"+task.PrefixHash]; ok {
					affinity = a
				}
			}
			if affinity.Model == "" && name == "claude" {
				// Backward compatibility with legacy unprefixed quota.json entries.
				legacyKey := task.LegacyPrefixHash
				if legacyKey == "" {
					legacyKey = task.PrefixHash
				}
				if legacyKey != "" {
					affinity = state.Prefixes[legacyKey]
				}
			}
		}
		cached := (name == "claude" || name == "codex") && hasPrefix && affinity.Model == model && affinity.Until.After(now)
		if cached {
			score += 50
		}
		isFallback := false
		fallbackRank := 0
		if !pinned && normRole != "" {
			if idx, ok := cfg.RoleFallbackRank(normRole, name); ok {
				isFallback = true
				fallbackRank = idx
			}
		}
		if name == primary {
			score += 1000
		}
		ranked = append(ranked, rankedCandidate{
			candidate:    Candidate{Provider: name, Model: model, Score: score, CacheAffinity: cached},
			isFallback:   isFallback,
			fallbackRank: fallbackRank,
		})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].isFallback != ranked[j].isFallback {
			return !ranked[i].isFallback
		}
		if ranked[i].isFallback && ranked[i].fallbackRank != ranked[j].fallbackRank {
			return ranked[i].fallbackRank < ranked[j].fallbackRank
		}
		return ranked[i].candidate.Score > ranked[j].candidate.Score
	})
	candidates := make([]Candidate, len(ranked))
	nonFallbackCount := 0
	for i, r := range ranked {
		candidates[i] = r.candidate
		if !r.isFallback {
			nonFallbackCount++
		}
	}
	if !pinned && options.ExperimentID == "" && normRole != "" && cfg.BalancesRole(normRole) && nonFallbackCount > 1 {
		seed := options.ExperimentSeed
		if seed == "" {
			seed = task.PrefixHash
		}
		if seed != "" {
			names := make([]string, 0, nonFallbackCount)
			for _, candidate := range candidates[:nonFallbackCount] {
				names = append(names, candidate.Provider)
			}
			slices.Sort(names)
			sum := sha256.Sum256([]byte(normRole + ":" + seed))
			winner := names[binary.BigEndian.Uint32(sum[:4])%uint32(len(names))]
			idx := slices.IndexFunc(candidates[:nonFallbackCount], func(c Candidate) bool { return c.Provider == winner })
			chosen := candidates[idx]
			copy(candidates[1:idx+1], candidates[:idx])
			candidates[0] = chosen
		}
	}
	if options.NoFallback && len(candidates) > 1 {
		candidates = candidates[:1]
		if nonFallbackCount > 1 {
			nonFallbackCount = 1
		}
	}
	if len(candidates) == 0 {
		var detail string
		if len(disabled) > 0 {
			detail = "disabled providers: " + strings.Join(disabled, ", ")
		}
		return nil, &UnavailableError{Detail: detail}
	}
	if options.ExperimentID != "" && !options.DisableExploration && !experiment.IsRegistered(options.ExperimentID) && !pinned && nonFallbackCount > 1 {
		roll := explorationRoll(options.ExperimentID, options.ExperimentSeed, now, options.ExploreRoll)
		explored := ApplyBoundedExploration(candidates[:nonFallbackCount], options.ExperimentID, pinned, defaultExploreEpsilon, roll)
		candidates = append(explored, candidates[nonFallbackCount:]...)
	}
	return candidates, nil
}

const defaultExploreEpsilon = 0.10

func routingPriorDelta(priors map[string]map[string]map[string]int, kind, complexity, prov string) int {
	byComplexity, ok := priors[kind]
	if !ok {
		return 0
	}
	byProvider, ok := byComplexity[complexity]
	if !ok {
		return 0
	}
	delta := byProvider[prov]
	if delta > 200 {
		return 200
	}
	if delta < -200 {
		return -200
	}
	return delta
}

func pairingPreferenceBonus(prefs map[string][]string, authors []string, prov string) int {
	best := 0
	for _, author := range authors {
		ordered, ok := prefs[strings.ToLower(strings.TrimSpace(author))]
		if !ok {
			continue
		}
		for idx, candidate := range ordered {
			if strings.EqualFold(strings.TrimSpace(candidate), prov) {
				bonus := (len(ordered) - idx) * 20
				if bonus > best {
					best = bonus
				}
				break
			}
		}
	}
	if best > 200 {
		return 200
	}
	return best
}

// ResolveTier normalizes requestedTier and resolves "auto" or empty tiers
// based on task complexity.
func ResolveTier(requestedTier, complexity string) string {
	tier := strings.ToLower(strings.TrimSpace(requestedTier))
	if tier == "" || tier == "auto" {
		switch strings.ToLower(strings.TrimSpace(complexity)) {
		case "simple":
			return "fast"
		case "complex":
			return "deep"
		default:
			return "balanced"
		}
	}
	return tier
}

func explorationRoll(experimentID, seed string, now time.Time, override *float64) float64 {
	if override != nil {
		return *override
	}
	input := fmt.Sprintf("%s:%d", experimentID, now.UnixNano())
	if seed != "" {
		input = fmt.Sprintf("%s:%s", experimentID, seed)
	}
	sum := sha256.Sum256([]byte(input))
	val := binary.BigEndian.Uint32(sum[:4])
	return float64(val) / float64(uint64(1)<<32)
}

// ApplyBoundedExploration applies epsilon-greedy exploration over already-eligible
// candidates when experimentID is non-empty and not pinned. All hard constraints
// (RoleAllowsModel, orthogonality, StrictSandbox, and quota) are preserved
// because only eligible candidates are considered.
func ApplyBoundedExploration(candidates []Candidate, experimentID string, pinned bool, epsilon float64, roll float64) []Candidate {
	if experimentID == "" || pinned || len(candidates) <= 1 || epsilon <= 0 || epsilon >= 1 {
		return candidates
	}
	out := make([]Candidate, len(candidates))
	copy(out, candidates)
	if roll < epsilon {
		if roll < 0 {
			roll = 0
		}
		alts := len(out) - 1
		pos := int(math.Floor((roll / epsilon) * float64(alts)))
		if pos >= alts {
			pos = alts - 1
		}
		idx := 1 + pos
		out[0], out[idx] = out[idx], out[0]
		out[0].SelectionProbability = epsilon / float64(alts)
		out[0].Arm = "explore:" + out[0].Provider + "/" + out[0].Model
		return out
	}
	out[0].SelectionProbability = 1.0 - epsilon
	out[0].Arm = "exploit:" + out[0].Provider + "/" + out[0].Model
	return out
}

func isBlocked(state quota.State, provider, model string, now time.Time, ignoreAdapterCooldown bool) bool {
	if state.Entries[provider+"/*"].Until.After(now) {
		return true
	}
	entry := state.Entries[provider+"/"+model]
	if !entry.Until.After(now) {
		return false
	}
	if !ignoreAdapterCooldown {
		return true
	}
	return entry.Class != quota.AdapterError && entry.Class != quota.TransientExecError
}

// ProviderFamily resolves a provider name or model identifier for author
// exclusion using provider.ActiveModelConfig(). Historical model IDs are
// accepted even when execution is pinned to newer models.
func ProviderFamily(value string) (string, error) {
	cfg := provider.ActiveModelConfig()
	return ProviderFamilyWithConfig(&cfg, value)
}

// ProviderFamilyWithConfig resolves a provider name or model identifier for
// author exclusion using cfg (falling back to provider.ActiveModelConfig()
// when cfg is nil).
func ProviderFamilyWithConfig(cfg *provider.ModelConfig, value string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(value))
	switch normalized {
	case "claude", "codex", "agy":
		return normalized, nil
	}
	if family := inferProviderFromModel(cfg, normalized); family != "" {
		return family, nil
	}
	return "", fmt.Errorf("unknown provider or model %q (use claude, codex, agy, or a recognized model ID or alias)", value)
}

var modelIdentifier = regexp.MustCompile(`^[a-z0-9]+(?:[.-][a-z0-9]+)*$`)

func inferProviderFromModel(cfg *provider.ModelConfig, model string) string {
	if !modelIdentifier.MatchString(model) {
		return ""
	}
	var resolvedCfg provider.ModelConfig
	if cfg != nil {
		resolvedCfg = *cfg
	} else {
		resolvedCfg = provider.ActiveModelConfig()
	}
	provs := provider.DeterministicProviders(resolvedCfg)

	// Step 1: Resolve exact aliases and exact model matches across all providers first.
	for _, provName := range provs {
		pmCfg, ok := provider.LookupProviderModel(resolvedCfg.ProviderModels, provName)
		if !ok {
			continue
		}
		for alias := range pmCfg.Aliases {
			if strings.EqualFold(strings.TrimSpace(alias), model) {
				return provName
			}
		}
		for _, allowed := range pmCfg.AllowedModels {
			if strings.EqualFold(strings.TrimSpace(allowed), model) {
				return provName
			}
		}
	}

	// Step 2: Consider prefixes across providers in deterministic prefix precedence.
	for _, provName := range provs {
		pmCfg, ok := provider.LookupProviderModel(resolvedCfg.ProviderModels, provName)
		if !ok {
			continue
		}
		for _, prefix := range pmCfg.AllowedPrefixes {
			normPrefix := strings.ToLower(strings.TrimSpace(prefix))
			if normPrefix != "" && strings.HasPrefix(model, normPrefix) {
				return provName
			}
		}
	}

	// Step 3: Built-in and historical patterns.
	switch {
	case strings.HasPrefix(model, "gemini-"), model == "argon", strings.HasPrefix(model, "argon-"),
		model == "helium", strings.HasPrefix(model, "helium-"),
		model == "hydrogen", strings.HasPrefix(model, "hydrogen-"),
		model == "neon", strings.HasPrefix(model, "neon-"),
		model == "flash", strings.HasPrefix(model, "flash-"),
		model == "carbon", strings.HasPrefix(model, "carbon-"):
		return "agy"
	case strings.HasPrefix(model, "gpt-"), model == "o3", strings.HasPrefix(model, "o3-"), model == "o4", strings.HasPrefix(model, "o4-"):
		return "codex"
	case strings.HasPrefix(model, "claude-"):
		return "claude"
	default:
		if _, _, ok := (&resolvedCfg).ResolveProviderModel("claude", model, "claude-sonnet-5-5"); ok {
			return "claude"
		}
		return ""
	}
}

// UnavailableError distinguishes exhausted routing from invalid options.
type UnavailableError struct {
	// Detail provides optional context such as providers disabled in config.
	Detail string
}

// Error implements the error interface.
func (e *UnavailableError) Error() string {
	const base = "no available providers: quota circuits or capability constraints exclude all candidates"
	if e != nil && e.Detail != "" {
		return base + " (" + e.Detail + ")"
	}
	return base
}

// Unwrap returns nil as UnavailableError has no underlying cause.
func (*UnavailableError) Unwrap() error { return nil }

func resolveProviderModel(cfg *provider.ModelConfig, name, model string, options Options, primary, tier string) (string, error) {
	switch name {
	case "claude":
		return provider.ResolveClaudeModelWithConfig(cfg, model)
	case "codex":
		return provider.ResolveCodexModelWithConfig(cfg, model)
	case "agy":
		raw := ""
		if (primary == "" || name == primary) && options.RawModel != nil {
			raw = *options.RawModel
		} else if name == primary && options.Model != "" {
			raw = options.Model
		}
		if options.Effort == "" && options.AutoCriticEffort {
			base, err := provider.ResolveAGYModelWithConfig(cfg, model, "", "", false)
			if err != nil {
				return "", err
			}
			eff := provider.AutomaticCriticEffort(tier, raw, base)
			return provider.ResolveAGYModelWithConfig(cfg, model, raw, eff, true)
		}
		if options.Effort == "" && options.AutoBuilderEffort {
			base, err := provider.ResolveAGYModelWithConfig(cfg, model, "", "", false)
			if err != nil {
				return "", err
			}
			eff := ""
			if strings.TrimSpace(raw) == "" && cfg != nil {
				if rtm, ok := cfg.RoleTierModel(options.Role, tier, name); ok {
					eff = provider.ModelEffortSuffix(rtm)
				}
			}
			if eff == "" {
				if options.FallbackEffort != "" {
					eff = options.FallbackEffort
				} else {
					eff = provider.RoleTierEffort(cfg, options.Role, tier, name, raw, base)
				}
			}
			return provider.ResolveAGYModelWithConfig(cfg, model, raw, eff, true)
		}
		return provider.ResolveAGYModelWithConfig(cfg, model, raw, options.Effort, true)
	default:
		return model, nil
	}
}

func isSupportedRole(normRole string) bool {
	switch normRole {
	case "", "builder", "critic", "review", "dual", "research":
		return true
	default:
		return false
	}
}

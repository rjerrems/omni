package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/paths"
	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
)

// experimentStatusReport describes the durable experiment configuration and progress.
type experimentStatusReport struct {
	ExperimentsFile      string                       `json:"experiments_file"`
	Active               *experiment.ActiveExperiment `json:"active,omitempty"`
	State                *experiment.State            `json:"state,omitempty"`
	DaysRemaining        *float64                     `json:"days_remaining,omitempty"`
	Expired              bool                         `json:"expired"`
	Capped               bool                         `json:"capped"`
	ConfigHashMatch      *bool                        `json:"config_hash_match,omitempty"`
	AvailableExperiments []string                     `json:"available_experiments"`
}

// buildExperimentStatus is shared by `status` and `experiment` reporting.
func buildExperimentStatus(expPath string, activeConfigHash string, store experiment.Store, now time.Time) (*experimentStatusReport, error) {
	cfg, err := experiment.LoadConfig(expPath)
	if err != nil {
		return nil, err
	}
	rep := &experimentStatusReport{ExperimentsFile: expPath, AvailableExperiments: []string{}}
	for _, s := range experiment.List() {
		rep.AvailableExperiments = append(rep.AvailableExperiments, s.ID)
	}
	a := cfg.Active
	if a == nil {
		return rep, nil
	}
	rep.Active = a
	rep.Expired = a.IsExpired(now)
	if !a.ExpiresAt.IsZero() {
		d := a.ExpiresAt.Sub(now).Hours() / 24
		if d < 0 {
			d = 0
		}
		rep.DaysRemaining = &d
	}
	if a.ConfigHash != "" && activeConfigHash != "" {
		m := a.ConfigHash == activeConfigHash
		rep.ConfigHashMatch = &m
	}
	if store.Dir != "" {
		st, err := store.ReadState(a.ID, a.Version)
		if err != nil {
			return nil, err
		}
		rep.State = &st
		if a.TargetPerArm > 0 {
			spec, ok := experiment.Lookup(a.ID)
			if ok && len(spec.Arms) > 0 {
				rep.Capped = true
				for _, arm := range spec.Arms {
					if st.UniqueTasksByArm[arm] < a.TargetPerArm {
						rep.Capped = false
					}
				}
			}
		}
	}
	return rep, nil
}

func resolveModelsPath(ctx context.Context, modelsFile, quotaPath string) (string, bool, error) {
	modelsPath := modelsFile
	explicit := modelsPath != ""
	if modelsPath == "" {
		modelsPath = paths.FirstEnv("OMNI_MODELS_FILE", "AGENT_RUNNER_MODELS_FILE")
		explicit = modelsPath != ""
	}
	if explicit {
		return modelsPath, true, nil
	}
	if quotaPath == "" {
		var err error
		quotaPath, err = quota.DefaultPath(ctx)
		if err != nil {
			return "", false, err
		}
	}
	return filepath.Join(filepath.Dir(quotaPath), "models.json"), false, nil
}

func runQuota(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	jsonOutput := wantsJSON(append([]string{"quota"}, args...))
	action := "status"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("quota", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var path string
	fs.StringVar(&path, "quota-file", "", "override quota ledger path")
	fs.BoolVar(&jsonOutput, "json", jsonOutput, "emit JSON errors (quota output is always JSON)")
	showHelp := func() error {
		_, writeErr := fmt.Fprintln(stdout, "Usage: omni quota [status|reset] [--quota-file PATH] [--json]")
		return writeErr
	}
	fs.Usage = func() {}
	jsonOnParseError := jsonOutput
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if helpErr := showHelp(); helpErr != nil {
				return 1
			}
			return 0
		}
		return emitError(ctx, stdout, stderr, jsonOnParseError, 2, err)
	}
	if fs.NArg() > 0 {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unexpected quota arguments"))
	}
	var err error
	if path == "" {
		path, err = quota.DefaultPath(ctx)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
		}
	}
	store := &quota.Store{Path: path}
	switch action {
	case "status":
	case "reset":
		err = store.Reset(ctx)
	default:
		err = fmt.Errorf("unknown quota action %q", action)
	}
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	state, err := store.Snapshot(ctx)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	return writeJSON(ctx, stdout, stderr, state.WithActive(time.Now().UTC()), 0)
}

// CLIStatus describes the resolved binary path, probed version, and availability for a provider CLI.
type CLIStatus struct {
	Available bool   `json:"available"`
	Disabled  bool   `json:"disabled,omitempty"`
	Path      string `json:"path,omitempty"`
	Version   string `json:"version,omitempty"`
	Hint      string `json:"hint,omitempty"`
}

func statusProviders(cfg provider.ModelConfig) []string {
	providers := provider.DeterministicProviders(cfg)
	seen := make(map[string]bool, len(providers))
	for _, p := range providers {
		seen[p] = true
	}
	var extraDisabled []string
	for _, p := range provider.NormalizeProviders(cfg.DisabledProviders) {
		if !seen[p] {
			seen[p] = true
			extraDisabled = append(extraDisabled, p)
		}
	}
	slices.Sort(extraDisabled)
	return append(providers, extraDisabled...)
}

func probeProviderCLIs(ctx context.Context, cfg provider.ModelConfig) map[string]CLIStatus {
	providers := statusProviders(cfg)
	results := make([]CLIStatus, len(providers))
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for i, prov := range providers {
		if (&cfg).IsDisabled(prov) {
			results[i] = CLIStatus{
				Available: false,
				Disabled:  true,
			}
			continue
		}
		// Names come from models.json; only built-in CLIs are safe to execute.
		switch prov {
		case "claude", "codex", "agy":
		default:
			results[i] = CLIStatus{
				Available: false,
				Hint:      fmt.Sprintf("unknown provider CLI %q", prov),
			}
			continue
		}
		resolved, err := exec.LookPath(prov)
		if err != nil {
			results[i] = CLIStatus{
				Available: false,
				Hint:      fmt.Sprintf("install %q on PATH or disable it via disabled_providers in models.json", prov),
			}
			continue
		}
		results[i] = CLIStatus{
			Available: true,
			Path:      resolved,
		}
		wg.Add(1)
		go func(idx int, binPath string) {
			defer wg.Done()
			results[idx].Version = provider.AdapterVersion(probeCtx, binPath)
		}(i, resolved)
	}
	wg.Wait()

	clis := make(map[string]CLIStatus, len(providers))
	for i, prov := range providers {
		clis[prov] = results[i]
	}
	return clis
}

func runStatus(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	jsonOutput := wantsJSON(append([]string{"status"}, args...))
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var quotaPath, modelsFile, experimentsFile string
	fs.StringVar(&quotaPath, "quota-file", "", "override quota ledger path")
	fs.StringVar(&modelsFile, "models-file", "", "override model configuration path")
	fs.StringVar(&experimentsFile, "experiments-file", "", "override experiments configuration path")
	fs.BoolVar(&jsonOutput, "json", jsonOutput, "emit JSON errors (status output is always JSON)")
	showHelp := func() error {
		_, writeErr := fmt.Fprintln(stdout, "Usage: omni status [--quota-file PATH] [--models-file PATH] [--experiments-file PATH] [--json]\n\nOnly built-in provider CLIs (claude, codex, agy) are probed; unknown active names are reported as unavailable.")
		return writeErr
	}
	fs.Usage = func() {}
	jsonOnParseError := jsonOutput
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if helpErr := showHelp(); helpErr != nil {
				return 1
			}
			return 0
		}
		return emitError(ctx, stdout, stderr, jsonOnParseError, 2, err)
	}
	if fs.NArg() > 0 {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unexpected status arguments"))
	}
	var err error
	if quotaPath == "" {
		quotaPath, err = quota.DefaultPath(ctx)
		if err != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
		}
	}
	state, err := (&quota.Store{Path: quotaPath}).Snapshot(ctx)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	modelsPath, explicitModelsFile, err := resolveModelsPath(ctx, modelsFile, quotaPath)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	if explicitModelsFile {
		if _, statErr := os.Stat(modelsPath); statErr != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("models configuration file: %w", statErr))
		}
	}
	cfg, err := provider.LoadModelConfig(modelsPath)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	experimentsPath := experimentsFile
	if experimentsPath == "" {
		experimentsPath, _ = experiment.DefaultPath(quotaPath)
	}
	now := time.Now().UTC()
	expReport, err := buildExperimentStatus(experimentsPath, router.ConfigHash(cfg), experiment.Store{Dir: experiment.DefaultStoreDir(experimentsPath)}, now)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}
	report := struct {
		quota.State
		ModelsFile        string                       `json:"models_file"`
		Providers         []string                     `json:"providers,omitempty"`
		DisabledProviders []string                     `json:"disabled_providers,omitempty"`
		Tiers             map[string]map[string]string `json:"tiers,omitempty"`
		CLIs              map[string]CLIStatus         `json:"clis"`
		ExperimentsFile   string                       `json:"experiments_file,omitempty"`
		Experiment        *experimentStatusReport      `json:"experiment,omitempty"`
	}{
		State:             state.WithActive(now),
		ModelsFile:        modelsPath,
		Providers:         cfg.Providers,
		DisabledProviders: cfg.DisabledProviders,
		Tiers:             cfg.Tiers,
		CLIs:              probeProviderCLIs(ctx, cfg),
	}
	if _, statErr := os.Stat(experimentsPath); statErr == nil {
		report.ExperimentsFile = experimentsPath
	}
	if expReport.Active != nil {
		report.ExperimentsFile = experimentsPath
		report.Experiment = expReport
	}
	return writeJSON(ctx, stdout, stderr, report, 0)
}

func runModels(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	jsonOutput := wantsJSON(append([]string{"models"}, args...))
	action := "status"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		action, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("models", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var modelsFile, quotaPath string
	var force bool
	fs.StringVar(&modelsFile, "models-file", "", "override model configuration path")
	fs.StringVar(&quotaPath, "quota-file", "", "override quota ledger path")
	fs.BoolVar(&force, "force", false, "reset providers, roles, tiers, and provider_models to defaults during sync")
	fs.BoolVar(&jsonOutput, "json", jsonOutput, "emit JSON errors (models output is always JSON)")
	showHelp := func() error {
		_, writeErr := fmt.Fprintf(stdout, "Usage: omni models [status|sync] [--force] [--models-file PATH] [--quota-file PATH] [--json]\n\n  --force  %s\n", fs.Lookup("force").Usage)
		return writeErr
	}
	fs.Usage = func() {}
	jsonOnParseError := jsonOutput
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if helpErr := showHelp(); helpErr != nil {
				return 1
			}
			return 0
		}
		return emitError(ctx, stdout, stderr, jsonOnParseError, 2, err)
	}
	if fs.NArg() > 0 {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unexpected models arguments"))
	}
	if action != "status" && action != "sync" {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unknown models action %q", action))
	}
	if force && action != "sync" {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("--force is only valid with models sync"))
	}

	modelsPath, explicitModelsFile, err := resolveModelsPath(ctx, modelsFile, quotaPath)
	if err != nil {
		return emitError(ctx, stdout, stderr, jsonOutput, 2, err)
	}

	switch action {
	case "status":
		if explicitModelsFile {
			if _, statErr := os.Stat(modelsPath); statErr != nil {
				return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("models configuration file: %w", statErr))
			}
		}
		cfg, loadErr := provider.LoadModelConfig(modelsPath)
		if loadErr != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, 2, loadErr)
		}
		return writeJSON(ctx, stdout, stderr, cfg, 0)
	case "sync":
		cfg, code, syncErr := syncModelsFile(ctx, modelsPath, force)
		if syncErr != nil {
			return emitError(ctx, stdout, stderr, jsonOutput, code, syncErr)
		}
		return writeJSON(ctx, stdout, stderr, modelConfigJSON(provider.DefaultModelConfig(), cfg, true), 0)
	default:
		return emitError(ctx, stdout, stderr, jsonOutput, 2, fmt.Errorf("unknown models action %q", action))
	}
}

func syncModelsFile(ctx context.Context, modelsPath string, force bool) (provider.ModelConfig, int, error) {
	if err := os.MkdirAll(filepath.Dir(modelsPath), 0700); err != nil {
		return provider.ModelConfig{}, 1, fmt.Errorf("create models directory: %w", err)
	}
	lockFile, err := os.OpenFile(modelsPath+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return provider.ModelConfig{}, 1, fmt.Errorf("open models lock: %w", err)
	}
	for {
		if err := ctx.Err(); err != nil {
			return provider.ModelConfig{}, proc.CancellationCode(ctx), errors.Join(context.Cause(ctx), lockFile.Close())
		}
		err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			return provider.ModelConfig{}, 1, errors.Join(fmt.Errorf("lock models file: %w", err), lockFile.Close())
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return provider.ModelConfig{}, proc.CancellationCode(ctx), errors.Join(context.Cause(ctx), lockFile.Close())
		case <-timer.C:
		}
	}
	unlockAndClose := func() error {
		return errors.Join(
			syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN),
			lockFile.Close(),
		)
	}
	if err := ctx.Err(); err != nil {
		return provider.ModelConfig{}, proc.CancellationCode(ctx), errors.Join(context.Cause(ctx), unlockAndClose())
	}

	defaults := provider.DefaultModelConfig()
	cfg := defaults
	if _, statErr := os.Stat(modelsPath); statErr == nil {
		var loadErr error
		if force {
			cfg, loadErr = loadForcedModelsConfig(modelsPath, defaults)
		} else {
			cfg, loadErr = provider.LoadModelConfig(modelsPath)
		}
		if loadErr != nil {
			return provider.ModelConfig{}, 2, errors.Join(fmt.Errorf("load existing model config: %w", loadErr), unlockAndClose())
		}
	} else if !os.IsNotExist(statErr) {
		return provider.ModelConfig{}, 2, errors.Join(fmt.Errorf("stat existing model config: %w", statErr), unlockAndClose())
	}

	var payload persistedModelConfig
	if !force {
		payload = buildPersistedModelConfig(defaults, cfg)
	} else {
		payload = modelConfigJSON(defaults, cfg, true)
	}
	data, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return provider.ModelConfig{}, 1, errors.Join(fmt.Errorf("marshal models config: %w", err), unlockAndClose())
	}
	data = append(data, '\n')
	if err := ctx.Err(); err != nil {
		return provider.ModelConfig{}, proc.CancellationCode(ctx), errors.Join(context.Cause(ctx), unlockAndClose())
	}
	if err := writeModelsFile(ctx, modelsPath, data); err != nil {
		if ctx.Err() != nil {
			return provider.ModelConfig{}, proc.CancellationCode(ctx), errors.Join(err, unlockAndClose())
		}
		return provider.ModelConfig{}, 1, errors.Join(fmt.Errorf("write models config: %w", err), unlockAndClose())
	}
	if err := unlockAndClose(); err != nil {
		return provider.ModelConfig{}, 1, fmt.Errorf("unlock models file: %w", err)
	}
	return cfg, 0, nil
}

func writeModelsFile(ctx context.Context, path string, data []byte) (err error) {
	file, err := os.CreateTemp(filepath.Dir(path), ".omni-models-*")
	if err != nil {
		return fmt.Errorf("create output: %w", err)
	}
	temp := file.Name()
	defer func() {
		removeErr := os.Remove(temp)
		if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove output temporary file: %w", removeErr))
		}
	}()
	if _, err = file.Write(data); err != nil {
		return errors.Join(fmt.Errorf("write output: %w", err), file.Close())
	}
	if err = file.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync output: %w", err), file.Close())
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("close output: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return context.Cause(ctx)
	}
	if err = os.Rename(temp, path); err != nil {
		return fmt.Errorf("replace output: %w", err)
	}
	return nil
}

// loadForcedModelsConfig reads only the settings that survive a forced reset.
func loadForcedModelsConfig(path string, cfg provider.ModelConfig) (provider.ModelConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return provider.ModelConfig{}, fmt.Errorf("read model config: %w", err)
	}
	var existing struct {
		DisabledProviders     []string                             `json:"disabled_providers"`
		RoutingPriors         map[string]map[string]map[string]int `json:"routing_priors"`
		PairingPreference     map[string][]string                  `json:"pairing_preference"`
		BalanceRoles          []string                             `json:"balance_roles"`
		RoleFallbackProviders map[string][]string                  `json:"role_fallback_providers"`
		RoleMinRemainingQuota provider.RoleMinRemainingQuotaField  `json:"role_min_remaining_quota"`
		DecisionModel         *provider.DecisionModelConfig        `json:"decision_model"`
	}
	if err := json.Unmarshal(data, &existing); err != nil {
		return provider.ModelConfig{}, fmt.Errorf("decode model config %q: %w", path, err)
	}
	if err := existing.DecisionModel.Validate(); err != nil {
		return provider.ModelConfig{}, err
	}
	cfg.DecisionModel = existing.DecisionModel
	cfg.DisabledProviders = provider.NormalizeProviders(existing.DisabledProviders)
	cfg.RoutingPriors = existing.RoutingPriors
	cfg.PairingPreference = existing.PairingPreference
	if existing.BalanceRoles != nil {
		cfg.BalanceRoles = make([]string, 0, len(existing.BalanceRoles))
		for _, role := range existing.BalanceRoles {
			switch norm := provider.NormalizeRole(role); norm {
			case "builder", "critic", "review", "research", "dual":
				if !slices.Contains(cfg.BalanceRoles, norm) {
					cfg.BalanceRoles = append(cfg.BalanceRoles, norm)
				}
			}
		}
	}
	if existing.RoleFallbackProviders != nil {
		cfg.RoleFallbackProviders = make(map[string][]string, len(existing.RoleFallbackProviders))
		known := make(map[string]bool)
		for _, p := range provider.DeterministicProviders(cfg) {
			known[p] = true
		}
		seenRoles := make(map[string]string, len(existing.RoleFallbackProviders))
		for _, role := range slices.Sorted(maps.Keys(existing.RoleFallbackProviders)) {
			provs := existing.RoleFallbackProviders[role]
			norm := provider.NormalizeRole(role)
			switch norm {
			case "builder", "critic", "review", "research", "dual":
			default:
				return provider.ModelConfig{}, fmt.Errorf("unknown role %q in role_fallback_providers", role)
			}
			if prev, exists := seenRoles[norm]; exists {
				return provider.ModelConfig{}, fmt.Errorf("duplicate role %q in role_fallback_providers (conflicts with %q)", role, prev)
			}
			seenRoles[norm] = role
			for _, p := range provs {
				normProv := strings.ToLower(strings.TrimSpace(p))
				if normProv == "" || !known[normProv] {
					return provider.ModelConfig{}, fmt.Errorf("role_fallback_providers[%q] references provider %q not present after forced reset (remove it or sync without --force)", role, p)
				}
			}
			cfg.RoleFallbackProviders[norm] = provider.NormalizeProviders(provs)
		}
	}
	if existing.RoleMinRemainingQuota.Set {
		decodedQuota := existing.RoleMinRemainingQuota.Quota
		if decodedQuota != nil {
			known := make(map[string]bool)
			for _, p := range provider.DeterministicProviders(cfg) {
				known[p] = true
			}
			for _, role := range slices.Sorted(maps.Keys(decodedQuota)) {
				provMap := decodedQuota[role]
				for _, prov := range slices.Sorted(maps.Keys(provMap)) {
					if !known[prov] {
						return provider.ModelConfig{}, fmt.Errorf("role_min_remaining_quota[%q] references provider %q not present after forced reset (remove it or sync without --force)", role, prov)
					}
					winMap := provMap[prov]
					for _, win := range slices.Sorted(maps.Keys(winMap)) {
						threshold := winMap[win]
						if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold <= 0 || threshold > 1 {
							return provider.ModelConfig{}, fmt.Errorf("invalid threshold %v in role_min_remaining_quota[%q][%q][%q]: must be in (0, 1]", threshold, role, prov, win)
						}
					}
				}
			}
		}
		cfg.RoleMinRemainingQuota = decodedQuota
	}
	return cfg, nil
}

type persistedModelConfig struct {
	Providers             *[]string                                 `json:"providers,omitempty"`
	DisabledProviders     []string                                  `json:"disabled_providers,omitempty"`
	Tiers                 map[string]map[string]string              `json:"tiers,omitempty"`
	Roles                 *persistedRoleConfig                      `json:"roles,omitempty"`
	ProviderModels        map[string]persistedProviderModelConfig   `json:"provider_models,omitempty"`
	RoutingPriors         *map[string]map[string]map[string]int     `json:"routing_priors,omitempty"`
	PairingPreference     *map[string][]string                      `json:"pairing_preference,omitempty"`
	BalanceRoles          *[]string                                 `json:"balance_roles,omitempty"`
	RoleFallbackProviders *map[string][]string                      `json:"role_fallback_providers,omitempty"`
	RoleMinRemainingQuota *map[string]map[string]map[string]float64 `json:"role_min_remaining_quota,omitempty"`
	DecisionModel         *provider.DecisionModelConfig             `json:"decision_model,omitempty"`
}

type persistedRoleConfig struct {
	Builder  *[]string `json:"builder,omitempty"`
	Critic   *[]string `json:"critic,omitempty"`
	Review   *[]string `json:"review,omitempty"`
	Research *[]string `json:"research,omitempty"`
	Dual     *[]string `json:"dual,omitempty"`
}

type persistedProviderModelConfig struct {
	DefaultModel        string                        `json:"default_model,omitempty"`
	AllowedModels       *[]string                     `json:"allowed_models,omitempty"`
	AllowedPrefixes     *[]string                     `json:"allowed_prefixes,omitempty"`
	RoleAllowedPrefixes *map[string]*[]string         `json:"role_allowed_prefixes,omitempty"`
	RoleTiers           *map[string]map[string]string `json:"role_tiers,omitempty"`
	Aliases             map[string]string             `json:"aliases,omitempty"`
}

func buildPersistedModelConfig(defaults, cfg provider.ModelConfig) persistedModelConfig {
	return modelConfigJSON(defaults, cfg, false)
}

// modelConfigJSON preserves empty overrides and role deletions when encoding
// either the effective config or just its overrides relative to defaults.
func modelConfigJSON(defaults, cfg provider.ModelConfig, full bool) persistedModelConfig {
	out := persistedModelConfig{
		Providers:         modelConfigList(cfg.Providers, defaults.Providers, full),
		DisabledProviders: cfg.DisabledProviders,
		Tiers:             make(map[string]map[string]string),
		ProviderModels:    make(map[string]persistedProviderModelConfig),
		DecisionModel:     cfg.DecisionModel,
	}
	if cfg.RoutingPriors != nil {
		out.RoutingPriors = &cfg.RoutingPriors
	}
	if cfg.PairingPreference != nil {
		out.PairingPreference = &cfg.PairingPreference
	}
	if cfg.BalanceRoles != nil {
		out.BalanceRoles = &cfg.BalanceRoles
	}
	if cfg.RoleFallbackProviders != nil {
		out.RoleFallbackProviders = &cfg.RoleFallbackProviders
	}
	if cfg.RoleMinRemainingQuota != nil {
		out.RoleMinRemainingQuota = &cfg.RoleMinRemainingQuota
	}
	for tier, models := range cfg.Tiers {
		defModels, exists := defaults.Tiers[tier]
		overrides := modelConfigMap(models, defModels, full)
		if full || !exists || len(overrides) > 0 {
			out.Tiers[tier] = overrides
		}
	}
	roles := persistedRoleConfig{
		Builder:  modelConfigList(cfg.Roles.Builder, defaults.Roles.Builder, full),
		Critic:   modelConfigList(cfg.Roles.Critic, defaults.Roles.Critic, full),
		Review:   modelConfigList(cfg.Roles.Review, defaults.Roles.Review, full),
		Research: modelConfigList(cfg.Roles.Research, defaults.Roles.Research, full),
		Dual:     modelConfigList(cfg.Roles.Dual, defaults.Roles.Dual, full),
	}
	if roles != (persistedRoleConfig{}) {
		out.Roles = &roles
	}
	for prov, pm := range cfg.ProviderModels {
		defPM, exists := defaults.ProviderModels[prov]
		overrides := modelConfigProvider(pm, defPM, full)
		if full || !exists || overrides.DefaultModel != "" || overrides.AllowedModels != nil ||
			overrides.AllowedPrefixes != nil || overrides.RoleAllowedPrefixes != nil ||
			overrides.RoleTiers != nil || len(overrides.Aliases) > 0 {
			out.ProviderModels[prov] = overrides
		}
	}
	return out
}

func modelConfigList(values, defaults []string, full bool) *[]string {
	if !full && slices.Equal(values, defaults) {
		return nil
	}
	if values == nil {
		values = []string{}
	}
	return &values
}

func modelConfigMap(values, defaults map[string]string, full bool) map[string]string {
	out := make(map[string]string)
	for key, value := range values {
		if def, exists := defaults[key]; full || !exists || value != def {
			out[key] = value
		}
	}
	return out
}

func modelConfigProvider(pm, defaults provider.ProviderModelConfig, full bool) persistedProviderModelConfig {
	out := persistedProviderModelConfig{Aliases: modelConfigMap(pm.Aliases, defaults.Aliases, full)}
	if full || pm.DefaultModel != defaults.DefaultModel {
		out.DefaultModel = pm.DefaultModel
	}
	if pm.AllowedModels != nil {
		out.AllowedModels = modelConfigList(pm.AllowedModels, defaults.AllowedModels, full || defaults.AllowedModels == nil)
	}
	if pm.AllowedPrefixes != nil {
		out.AllowedPrefixes = modelConfigList(pm.AllowedPrefixes, defaults.AllowedPrefixes, full || defaults.AllowedPrefixes == nil)
	}
	// LoadModelConfig clears the counterpart allowlist when only one is present,
	// so serialize both whenever either is emitted and both are configured.
	if out.AllowedModels != nil && pm.AllowedPrefixes != nil {
		out.AllowedPrefixes = modelConfigList(pm.AllowedPrefixes, defaults.AllowedPrefixes, true)
	}
	if out.AllowedPrefixes != nil && pm.AllowedModels != nil {
		out.AllowedModels = modelConfigList(pm.AllowedModels, defaults.AllowedModels, true)
	}

	prefixOverrides := make(map[string]*[]string)
	for role, prefixes := range pm.RoleAllowedPrefixes {
		defPrefixes, exists := defaults.RoleAllowedPrefixes[role]
		if override := modelConfigList(prefixes, defPrefixes, full || !exists); override != nil {
			prefixOverrides[role] = override
		}
	}
	if !full {
		for role := range defaults.RoleAllowedPrefixes {
			if _, exists := pm.RoleAllowedPrefixes[role]; !exists {
				prefixOverrides[role] = nil
			}
		}
	}
	if len(prefixOverrides) > 0 || (pm.RoleAllowedPrefixes != nil && (full || defaults.RoleAllowedPrefixes == nil)) {
		out.RoleAllowedPrefixes = &prefixOverrides
	}

	tierOverrides := make(map[string]map[string]string)
	for role, tiers := range pm.RoleTiers {
		defTiers := defaults.RoleTiers[role]
		overrides := modelConfigMap(tiers, defTiers, full)
		if !full {
			for tier := range defTiers {
				if _, exists := tiers[tier]; !exists {
					overrides[tier] = ""
				}
			}
		}
		if len(overrides) > 0 {
			tierOverrides[role] = overrides
		}
	}
	if !full {
		for role := range defaults.RoleTiers {
			if _, exists := pm.RoleTiers[role]; !exists {
				tierOverrides[role] = nil
			}
		}
	}
	if len(tierOverrides) > 0 || (pm.RoleTiers != nil && (full || defaults.RoleTiers == nil)) {
		out.RoleTiers = &tierOverrides
	}
	return out
}

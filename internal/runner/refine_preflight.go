package runner

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
	"github.com/rjerrems/omni/internal/workspace"
)

func (s *refinement) validateAndNormalize(ctx context.Context) (Request, bool) {
	s.rawEffort = strings.ToLower(strings.TrimSpace(s.req.Effort))
	s.rawModel = strings.TrimSpace(s.req.Model)
	req, err := normalize(s.req.Request)
	if err != nil {
		s.fail(ctx, ExitContractError, "", err)
		return Request{}, false
	}
	rawCopy := s.rawModel
	req.rawModel = &rawCopy
	if s.req.MaxRounds < 0 {
		s.fail(ctx, ExitContractError, "", fmt.Errorf("max rounds must not be negative"))
		return Request{}, false
	}
	if req.Sandbox == "read-only" {
		s.fail(ctx, ExitContractError, "", fmt.Errorf("refine requires a write sandbox"))
		return Request{}, false
	}
	if req.Schema != nil {
		s.fail(ctx, ExitContractError, "", fmt.Errorf("refine uses its embedded review schema"))
		return Request{}, false
	}
	if s.req.MaxRounds == 0 {
		s.req.MaxRounds = 2
		s.out.MaxRounds = 2
	}
	be := strings.ToLower(strings.TrimSpace(s.req.BuilderEffort))
	s.req.BuilderEffort = be
	if be != "" {
		switch be {
		case "low", "medium", "high", "xhigh", "max":
		default:
			s.fail(ctx, ExitContractError, "", fmt.Errorf("invalid builder effort %q", s.req.BuilderEffort))
			return Request{}, false
		}
	}
	ce := strings.ToLower(strings.TrimSpace(s.req.CriticEffort))
	s.req.CriticEffort = ce
	if ce != "" {
		switch ce {
		case "low", "medium", "high", "xhigh", "max":
		default:
			s.fail(ctx, ExitContractError, "", fmt.Errorf("invalid critic effort %q", s.req.CriticEffort))
			return Request{}, false
		}
	}
	ct := strings.ToLower(strings.TrimSpace(s.req.CriticTier))
	if ct == "" || ct == "auto" {
		s.criticTier = "balanced"
	} else if ct == "fast" || ct == "balanced" || ct == "deep" {
		s.criticTier = ct
	} else {
		s.fail(ctx, ExitContractError, "", fmt.Errorf("invalid critic tier %q", s.req.CriticTier))
		return Request{}, false
	}
	s.minimum, err = minimumSeverity(s.req.MinSeverity)
	if err != nil {
		s.fail(ctx, ExitContractError, "", err)
		return Request{}, false
	}
	for _, command := range s.req.Verify {
		if strings.TrimSpace(command) == "" {
			s.fail(ctx, ExitContractError, "", fmt.Errorf("verify command must not be empty"))
			return Request{}, false
		}
	}
	if req.WorkflowID == "" {
		req.WorkflowID = newWorkflowID()
	}
	req.Subcommand = "refine"
	baseTask := router.ClassifyText(req.Prompt)
	task := s.runner.classifySemantic(ctx, s.runner.modelConfig(), req, baseTask, &s.out.Response)
	if task != baseTask {
		req.classifiedTask = &task
	}
	if (ct == "" || ct == "auto") && s.req.CriticModel == "" && task.RiskTier == "high" && task.Complexity != "simple" {
		s.criticTier, s.autoDeepCritic = "deep", true
	}
	bt := strings.ToLower(strings.TrimSpace(req.Tier))
	if bt == "" || bt == "auto" {
		if task.Complexity == "simple" {
			req.Tier = "fast"
		} else {
			req.Tier = "balanced"
		}
	}
	s.req.Request = req
	s.objective, s.req.ClassifyText = req.Prompt, req.Prompt
	return req, true
}

func (s *refinement) reserveCriticAndPreflight(ctx context.Context, req Request) (string, bool) {
	builder := req.Provider
	if builder == "" || builder == "auto" {
		builder = req.Model
	}
	cfg := s.runner.modelConfig()
	var builderFamily string
	var err error
	if builder != "" {
		builderFamily, err = router.ProviderFamilyWithConfig(cfg, builder)
		if err != nil {
			s.fail(ctx, ExitContractError, "", err)
			return "", false
		}
	}
	if builderFamily != "" && !cfg.RoleAllows("builder", builderFamily) {
		s.fail(ctx, ExitContractError, "", fmt.Errorf("%s is not allowed for builder role", builderFamily))
		return "", false
	}
	if s.req.CriticModel != "" {
		s.criticFamily, err = router.ProviderFamilyWithConfig(cfg, s.req.CriticModel)
		if err != nil {
			s.fail(ctx, ExitContractError, "", err)
			return "", false
		}
		if !cfg.RoleAllows("critic", s.criticFamily) {
			s.fail(ctx, ExitContractError, "", fmt.Errorf("%s is not allowed for critic role", s.criticFamily))
			return "", false
		}
		s.criticModel = strings.ToLower(strings.TrimSpace(s.req.CriticModel))
		criticCheck := s.prepareCriticRequest(req, s.criticFamily, s.criticModel, s.req.CriticModel, true)
		checkEffort := ""
		if criticCheck.explicitEffort {
			checkEffort = criticCheck.Effort
		}
		if _, err := router.Candidates(router.Task{}, router.Options{
			Config:           cfg,
			Role:             criticCheck.Role,
			Provider:         criticCheck.Provider,
			Model:            criticCheck.Model,
			RawModel:         criticCheck.rawModel,
			Effort:           checkEffort,
			AutoCriticEffort: criticCheck.autoCriticEffort,
			NoFallback:       true,
		}, quota.State{}, time.Now()); err != nil {
			var unavailable *router.UnavailableError
			if !errors.As(err, &unavailable) {
				s.fail(ctx, ExitContractError, "", err)
				return "", false
			}
		}
		if builderFamily == s.criticFamily {
			s.fail(ctx, ExitContractError, "", fmt.Errorf("critic must be an orthogonal provider family to builder %s", builderFamily))
			return "", false
		}
	}
	// Preflight ignores a builder preference and no-fallback restriction when
	// counting families; it still honors exclusions, cooldowns and strict sandbox.
	preflight := req
	preflight.Role = "builder"
	preflight.Effort = s.builderEffort("build", 0)
	preflight.normalizedEffort = true
	if s.hasExplicitBuilderEffort() {
		preflight.explicitEffort = true
	} else {
		preflight.explicitEffort = false
		preflight.autoBuilderEffort = true
	}
	preflight.NoFallback = false
	preflight.routePurpose = "preflight"
	preflight.Exclude = append(append([]string(nil), preflight.Exclude...), cfg.ExcludedForRole("builder")...)
	if s.criticFamily != "" {
		// Exclude the explicit critic's provider family so an explicit builder's
		// cooldown or an automatic builder's routing falls back to an orthogonal
		// family. Explicit builder/critic conflicts were already rejected above.
		preflight.Exclude = append(preflight.Exclude, s.criticFamily)
	}
	route, err := s.runner.Route(ctx, preflight)
	if err != nil {
		s.fail(ctx, RouteErrorCode(err), "", err)
		return "", false
	}
	if s.criticFamily != "" {
		resolvedBuilder, familyErr := router.ProviderFamilyWithConfig(cfg, route.Candidates[0].Provider)
		if familyErr != nil {
			s.fail(ctx, ExitContractError, "", familyErr)
			return "", false
		}
		if resolvedBuilder == s.criticFamily {
			s.fail(ctx, ExitContractError, "", fmt.Errorf("critic must be an orthogonal provider family to builder %s", resolvedBuilder))
			return "", false
		}
		critic := s.prepareCriticRequest(req, s.criticFamily, s.criticModel, s.req.CriticModel, true)
		critic.routePurpose = "preflight"
		if _, err := s.runner.Route(ctx, critic); err != nil {
			s.fail(ctx, RouteErrorCode(err), "", err)
			return "", false
		}
		if s.runner.Providers[s.criticFamily] == nil {
			s.fail(ctx, ExitNoOrthogonalProvider, "", fmt.Errorf("critic provider %s is unavailable", s.criticFamily))
			return "", false
		}
	}
	// As in the reservation below, a pinned or no-fallback builder cannot give up
	// its family to a sole critic.
	pinnedFamily := ""
	if req.NoFallback || s.rawModel != "" {
		pinnedFamily = builderFamily
	}
	if s.autoDeepCritic && s.criticTier == "deep" && !s.criticPairable(ctx, req, route, builderFamily != "", pinnedFamily) {
		// Downgrade to keep a requested builder. If balanced cannot keep it
		// either, deep may use the builder fallback that preflight permits.
		s.criticTier = "balanced"
		if builderFamily != "" && !req.NoFallback && !s.criticPairable(ctx, req, route, true, pinnedFamily) {
			s.criticTier = "deep"
			if !s.criticPairable(ctx, req, route, false, pinnedFamily) {
				s.criticTier = "balanced"
			}
		}
		if s.criticTier == "balanced" {
			s.out.Warnings = append(s.out.Warnings, "classify_semantic skipped deep critic escalation: deep critic unavailable")
		}
	}
	available := make(map[string]bool)
	reservedCritic := s.criticFamily
	criticSet := make(map[string]bool)
	if s.criticFamily != "" {
		criticSet[s.criticFamily] = true
		available[s.criticFamily] = true
	} else {
		criticPreflight := s.prepareCriticRequest(req, "", "", "", false)
		criticPreflight.routePurpose = "preflight"
		criticFamilies := make(map[string]bool)
		var criticCandidates []router.Candidate
		if criticRoute, criticErr := s.runner.Route(ctx, criticPreflight); criticErr == nil {
			for _, candidate := range criticRoute.Candidates {
				if s.runner.Providers[candidate.Provider] != nil {
					criticFamilies[candidate.Provider] = true
					criticCandidates = append(criticCandidates, candidate)
				}
			}
		}
		if len(criticFamilies) == 0 {
			s.fail(ctx, ExitNoOrthogonalProvider, "", fmt.Errorf("refine requires an available critic"))
			return "", false
		}
		for family := range criticFamilies {
			criticSet[family] = true
			available[family] = true
			if len(criticFamilies) == 1 {
				if builderFamily == family && (req.NoFallback || s.rawModel != "") {
					s.fail(ctx, ExitNoOrthogonalProvider, "", fmt.Errorf("builder %s consumes the sole available critic family", family))
					return "", false
				}
				// Keep the sole reviewer available while Helium builds.
				reservedCritic = family
				preflight.Exclude = append(append([]string{}, preflight.Exclude...), family)
				route, err = s.runner.Route(ctx, preflight)
				if err != nil {
					s.fail(ctx, RouteErrorCode(err), "", err)
					return "", false
				}
			}
		}
		if len(criticFamilies) >= 2 {
			primaryBuilder := route.Candidates[0].Provider
			for _, candidate := range route.Candidates {
				if s.runner.Providers[candidate.Provider] != nil {
					primaryBuilder = candidate.Provider
					break
				}
			}
			pairedPreflight := criticPreflight
			pairedPreflight.AuthorExclude = append(append([]string{}, criticPreflight.AuthorExclude...), primaryBuilder)
			if pairedRoute, pairedErr := s.runner.Route(ctx, pairedPreflight); pairedErr == nil {
				for _, c := range pairedRoute.Candidates {
					if criticFamilies[c.Provider] && c.Provider != primaryBuilder {
						reservedCritic = c.Provider
						break
					}
				}
			}
			for _, c := range criticCandidates {
				if reservedCritic != "" {
					break
				}
				if criticFamilies[c.Provider] && c.Provider != primaryBuilder {
					reservedCritic = c.Provider
					break
				}
			}
			if reservedCritic == "" {
				for _, p := range provider.DeterministicProviders(*cfg) {
					if criticFamilies[p] && p != primaryBuilder {
						reservedCritic = p
						break
					}
				}
			}
			if reservedCritic == "" {
				for family := range criticFamilies {
					if family != route.Candidates[0].Provider {
						reservedCritic = family
						break
					}
				}
			}
		}
	}
	s.reservedCritic = reservedCritic
	for _, candidate := range route.Candidates {
		if s.runner.Providers[candidate.Provider] != nil {
			available[candidate.Provider] = true
		}
	}
	if len(available) < 2 {
		s.fail(ctx, ExitNoOrthogonalProvider, "", fmt.Errorf("refine requires two available provider families"))
		return "", false
	}
	execCheck := preflight
	execCheck.NoFallback = req.NoFallback
	execRoute, execErr := s.runner.Route(ctx, execCheck)
	if execErr != nil {
		s.fail(ctx, RouteErrorCode(execErr), "", execErr)
		return "", false
	}
	hasOrthogonalPair := false
	for _, b := range execRoute.Candidates {
		if s.runner.Providers[b.Provider] != nil {
			for c := range criticSet {
				if c != b.Provider {
					hasOrthogonalPair = true
					break
				}
			}
		}
		if hasOrthogonalPair {
			break
		}
	}
	if !hasOrthogonalPair {
		s.fail(ctx, ExitNoOrthogonalProvider, "", fmt.Errorf("refine requires an orthogonal builder and critic pair"))
		return "", false
	}
	return reservedCritic, true
}

// criticPairable reports whether a critic at the current tier, orthogonal to a
// builder, is routable. With keepBuilder, only the first available builder
// candidate counts. A sole critic family must not be pinnedFamily.
func (s *refinement) criticPairable(ctx context.Context, req Request, builders Route, keepBuilder bool, pinnedFamily string) bool {
	probe := s.prepareCriticRequest(req, "", "", "", false)
	probe.routePurpose = "preflight"
	critics, err := s.runner.Route(ctx, probe)
	if err != nil {
		return false
	}
	families := make(map[string]bool)
	for _, c := range critics.Candidates {
		if s.runner.Providers[c.Provider] != nil {
			families[c.Provider] = true
		}
	}
	if len(families) == 1 && families[pinnedFamily] {
		return false
	}
	for _, b := range builders.Candidates {
		if s.runner.Providers[b.Provider] == nil {
			continue
		}
		for family := range families {
			if family != b.Provider {
				return true
			}
		}
		if keepBuilder {
			break
		}
	}
	return false
}

func (s *refinement) initWorkspaceAndPrompt(ctx context.Context) bool {
	var err error
	s.workspace, err = workspace.Open(ctx, s.req.Dir)
	if err != nil {
		s.fail(ctx, ExitContractError, "", err)
		return false
	}
	release, lockErr := workspace.AcquireLock(ctx, s.workspace.Root, false)
	if lockErr != nil {
		code := ExitContractError
		if ctx.Err() != nil {
			code = ExitCode(proc.CancellationCode(ctx))
		}
		s.fail(ctx, code, "", lockErr)
		return false
	}
	s.releaseLock = release
	s.req.Request.workspaceLocked = true
	s.baseline, err = s.workspace.Capture(ctx)
	if err != nil {
		s.fail(ctx, ExitContractError, "", err)
		return false
	}
	if s.req.promptNonce == "" {
		nonce, nonceErr := generatePromptNonce()
		if nonceErr != nil {
			s.fail(ctx, ExitContractError, "", nonceErr)
			return false
		}
		s.req.promptNonce = nonce
	}
	s.promptNonce = s.req.promptNonce

	baseReq := s.req.Request
	baseReq.Prompt = ""
	baseReq.GitDiff = false
	baseReq.promptNonce = s.promptNonce
	s.frozenContext, err = PackagePrompt(ctx, baseReq, s.req.ContextFiles, "")
	if err != nil {
		s.fail(ctx, ExitContractError, "", err)
		return false
	}
	s.basePrompt = s.objective + s.frozenContext
	s.basePrompt += "\nImplement the objective. Preserve policy files (AGENTS.md, CLAUDE.md, GEMINI.md and agent configuration directories). Do not weaken tests to hide failures."
	s.basePrompt += "\nModify only files needed for the objective. Do not refactor unrelated code or add unrequested features. Preserve any pre-existing uncommitted changes in the worktree outside the target files."
	s.basePrompt += "\nBefore editing, check repository AGENTS.md or CLAUDE.md, if present, and sibling files in target packages for local architecture and style conventions."
	if len(s.req.Verify) > 0 {
		s.basePrompt += " Read target files first and apply focused, batched edits. Deterministic --verify commands execute automatically right after you finish; do not run full-repository test suites or repeated linter passes yourself.\nConfigured verify commands:\n" + strings.Join(s.req.Verify, "\n")
	} else {
		s.out.Degraded = true
		s.out.Warnings = append(s.out.Warnings, "no --verify commands were configured; convergence was not deterministically verified")
	}

	s.req.Prompt = s.basePrompt
	if s.req.GitDiff {
		initialDiff, diffErr := s.workspace.PromptDiffFromHead(ctx, workspace.PromptDiffOptions{})
		if diffErr != nil {
			s.fail(ctx, ExitContractError, "", diffErr)
			return false
		}
		if initialDiff != "" {
			s.req.Prompt += "\n" + nonceXMLBlock("git_diff", s.promptNonce, initialDiff)
		}
	}
	return true
}

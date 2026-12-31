package runner

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
	"github.com/rjerrems/omni/internal/telemetry"
)

const (
	// ExperimentBuilderEffortAB toggles round-0 builder effort between low and medium.
	ExperimentBuilderEffortAB = experiment.IDBuilderEffortAB
	// ExperimentCriticEffortAB toggles critic effort between medium and high.
	ExperimentCriticEffortAB = experiment.IDCriticEffortAB
	// ExperimentPairRoutingAB toggles between default routing and codex builder pairing.
	ExperimentPairRoutingAB = experiment.IDPairRoutingAB
)

func experimentProviderEligible(
	s *refinement,
	cfg *provider.ModelConfig,
	state quota.State,
	now time.Time,
	task router.Task,
	prov, role, tier, sandbox string,
	strictSandbox bool,
	exclude, authorExclude []string,
) bool {
	if s.runner == nil || s.runner.Providers[prov] == nil {
		return false
	}
	cands, err := router.Candidates(task, router.Options{
		Config:        cfg,
		Role:          role,
		Provider:      prov,
		Tier:          tier,
		Sandbox:       sandbox,
		StrictSandbox: strictSandbox,
		Exclude:       exclude,
		AuthorExclude: authorExclude,
		NoFallback:    true,
	}, state, now)
	return err == nil && len(cands) > 0 && cands[0].Provider == prov
}

// prepareRefineExperiment decides eligibility before any randomization, takes
// a single quota snapshot, enrolls root workflows by task key and applies the
// immutable treatment. Ineligible runs leave no experiment labels on req.
func prepareRefineExperiment(ctx context.Context, s *refinement, req *Request) {
	var active experiment.ActiveExperiment
	if req.ActiveExperiment != nil {
		active = *req.ActiveExperiment
	} else {
		spec, ok := experiment.Lookup(strings.ToLower(strings.TrimSpace(req.ExperimentID)))
		if !ok {
			return
		}
		active = experiment.ActiveExperiment{ID: spec.ID, Version: spec.Version, Subcommands: spec.Subcommands}
	}
	spec, ok := experiment.Lookup(active.ID)
	if !ok {
		return
	}
	if active.Version != spec.Version {
		req.ExperimentID, req.Arm = "", ""
		s.req.Request.ExperimentID, s.req.Request.Arm = "", ""
		s.out.Warnings = append(s.out.Warnings, fmt.Sprintf(
			"experiment %s active version v%d does not match registered v%d; skipping enrollment (stop and restart trial)",
			active.ID, active.Version, spec.Version,
		))
		return
	}
	s.disableRouterExplore = true
	req.disableExploration = true
	s.req.Request.disableExploration = true

	workspaceFP := canonicalWorkspaceFingerprint(req.Dir)
	taskKeyFP := experiment.TaskUnitKey(workspaceFP, req.Prompt)
	cfg := s.runner.modelConfig()
	cfgHash := router.ConfigHash(*cfg)
	req.taskKeyFP, s.req.Request.taskKeyFP = taskKeyFP, taskKeyFP
	req.configHash, s.req.Request.configHash = cfgHash, cfgHash
	s.expWorkspaceFP = workspaceFP

	markIneligible := func(reason string) {
		req.ineligibleReason = reason
		s.req.Request.ineligibleReason = reason
		req.ExperimentID, req.Arm = "", ""
		s.req.Request.ExperimentID, s.req.Request.Arm = "", ""
		if s.runner.ExperimentStore != nil {
			_ = s.runner.ExperimentStore.RecordIneligible(ctx, active, reason)
		}
	}

	if req.ExperimentSource != "flag" && req.ParentWorkflowID != "" {
		markIneligible("nested_workflow")
		return
	}

	switch active.ID {
	case experiment.IDBuilderEffortAB:
		if strings.TrimSpace(s.req.BuilderEffort) != "" || s.rawEffort != "" {
			markIneligible("explicit_effort")
			return
		}
		rawModel := strings.ToLower(s.rawModel)
		for _, suffix := range []string{"-low", "-medium", "-high", "-xhigh"} {
			if strings.HasSuffix(rawModel, suffix) {
				markIneligible("explicit_model_suffix")
				return
			}
		}
		if req.Tier != "balanced" {
			markIneligible("tier_ineligible")
			return
		}
	case experiment.IDCriticEffortAB:
		if strings.TrimSpace(s.req.CriticEffort) != "" || s.rawEffort != "" {
			markIneligible("explicit_effort")
			return
		}
		if strings.TrimSpace(s.req.CriticModel) != "" {
			markIneligible("explicit_critic_model")
			return
		}
		if s.criticTier != "balanced" {
			markIneligible("tier_ineligible")
			return
		}
	case experiment.IDPairRoutingAB:
		prov := strings.ToLower(strings.TrimSpace(req.Provider))
		if (prov != "" && prov != "auto") || s.rawModel != "" || strings.TrimSpace(s.req.CriticModel) != "" {
			markIneligible("explicit_routing")
			return
		}
		var state quota.State
		if s.runner.Store != nil {
			var err error
			state, err = s.runner.Store.Snapshot(ctx)
			if err != nil {
				markIneligible("quota_snapshot_error")
				return
			}
		}
		task := router.ClassifyText(req.Prompt)
		now := time.Now()
		defaultBuilder := ""
		if cands, err := router.Candidates(task, router.Options{
			Config: cfg, Role: "builder", Tier: req.Tier, Sandbox: req.Sandbox,
			StrictSandbox: req.StrictSandbox, Exclude: req.Exclude,
		}, state, now); err == nil {
			for _, c := range cands {
				if s.runner.Providers[c.Provider] != nil {
					defaultBuilder = c.Provider
					break
				}
			}
		}
		if !experimentProviderEligible(s, cfg, state, now, task, "codex", "builder", req.Tier, req.Sandbox, req.StrictSandbox, req.Exclude, nil) {
			markIneligible("codex_unavailable")
			return
		}
		if defaultBuilder == "codex" {
			markIneligible("already_codex")
			return
		}
		criticAuthorEx := append(append([]string(nil), req.AuthorExclude...), "codex")
		claudeAvail := experimentProviderEligible(s, cfg, state, now, task, "claude", "critic", s.criticTier, "read-only", req.StrictSandbox, req.Exclude, criticAuthorEx)
		rawCT := strings.ToLower(strings.TrimSpace(s.rawCriticTier))
		agyDeepAvail := (rawCT == "" || rawCT == "auto") &&
			experimentProviderEligible(s, cfg, state, now, task, "agy", "critic", "deep", "read-only", req.StrictSandbox, req.Exclude, criticAuthorEx)
		if !claudeAvail && !agyDeepAvail {
			markIneligible("no_orthogonal_critic")
			return
		}
		s.expDefaultBuilder = defaultBuilder
		s.expClaudeAvailable = claudeAvail
		s.expAgyDeepCriticAvailable = agyDeepAvail
	}

	arm, prob := experiment.AssignArm(spec, active.Salt, taskKeyFP)
	if s.runner.ExperimentStore != nil {
		enrolled, assignedArm, isRetry, skipReason, notice, err := s.runner.ExperimentStore.TryEnroll(ctx, active, taskKeyFP, arm, time.Now())
		if notice != "" {
			s.out.Warnings = append(s.out.Warnings, notice)
		}
		if err != nil {
			markIneligible("store_error")
			return
		}
		if !enrolled {
			markIneligible(skipReason)
			return
		}
		arm = assignedArm
		s.expIsRetry = isRetry
	}

	switch arm {
	case "builder_effort:low":
		s.experimentBuilderEffort = "low"
	case "builder_effort:medium":
		s.experimentBuilderEffort = "medium"
	case "critic_effort:medium":
		s.experimentCriticEffort = "medium"
	case "critic_effort:high":
		s.experimentCriticEffort = "high"
	case "pair:codex_builder":
		s.experimentPairMode = "codex_builder"
		req.Provider = "codex"
		s.req.Request.Provider = "codex"
		if !s.expClaudeAvailable && s.expAgyDeepCriticAvailable {
			s.criticTier = "deep"
		}
	case "pair:default":
		s.experimentPairMode = "default"
	}

	s.expActive = active
	s.expEnrolled = true
	s.expAssignedArm = arm
	req.ExperimentID = active.ID
	s.req.Request.ExperimentID = active.ID
	req.Arm = arm
	req.selectionProbability = prob
	req.experimentVersion = active.Version
	s.req.Request.Arm = arm
	s.req.Request.selectionProbability = prob
	s.req.Request.experimentVersion = active.Version
}

// recordRefineExperimentOutcome appends the durable ledger record for an
// enrolled run.
func recordRefineExperimentOutcome(ctx context.Context, s *refinement, durationMS int64) {
	if !s.expEnrolled || s.runner.ExperimentStore == nil {
		return
	}
	delivered, deviation := true, ""
	switch s.expActive.ID {
	case experiment.IDBuilderEffortAB:
		want := strings.TrimPrefix(s.expAssignedArm, "builder_effort:")
		if (want == "low" || want == "medium") && s.expInitialBuildEffort != want {
			delivered, deviation = false, "builder_effort_mismatch"
		}
	case experiment.IDCriticEffortAB:
		want := strings.TrimPrefix(s.expAssignedArm, "critic_effort:")
		if (want == "medium" || want == "high") && s.expInitialCriticEffort != want {
			delivered, deviation = false, "critic_effort_mismatch"
		}
	case experiment.IDPairRoutingAB:
		if s.expAssignedArm == "pair:codex_builder" && s.out.Builder != "codex" {
			delivered, deviation = false, "builder_not_codex"
		}
	}

	var reported, estimated float64
	estimatedComplete := len(s.out.Attempts) > 0
	tokens := map[string]experiment.TokenTotals{}
	for _, a := range s.out.Attempts {
		if a.CostUSD != nil {
			reported += *a.CostUSD
		}
		if a.TokenUsage == nil {
			estimatedComplete = false
			continue
		}
		_, uncached, cached, _, output, thinking, _, componentComplete := provider.NormalizeTokenUsage(a.Provider, a.TokenUsage)
		if !componentComplete {
			estimatedComplete = false
		}
		if cost, ok := telemetry.EstimateCostUSD(a.Provider, a.Model, uncached, cached, output, thinking); ok {
			estimated += cost
		} else {
			estimatedComplete = false
		}
		t := tokens[a.Provider]
		t.Input += int64(uncached)
		t.Cached += int64(cached)
		t.Output += int64(output)
		t.Reasoning += int64(thinking)
		tokens[a.Provider] = t
	}

	errCode := ""
	if !s.out.OK {
		errCode = telemetry.NormalizeErrorCode(s.out.Error, "", s.out.ReturnCode, s.out.ReturnCode == 124, s.out.StopReason)
	}
	rec := experiment.OutcomeRecord{
		Timestamp:             time.Now().UTC().Format(time.RFC3339),
		WorkflowID:            s.req.WorkflowID,
		TaskKeyFP:             s.req.taskKeyFP,
		ExperimentID:          s.expActive.ID,
		Version:               s.expActive.Version,
		Arm:                   s.expAssignedArm,
		SelectionProbability:  s.req.selectionProbability,
		IsRetry:               s.expIsRetry,
		Subcommand:            "refine",
		OuterHarness:          s.req.OuterHarness,
		ConfigHash:            s.req.configHash,
		WorkspaceFP:           s.expWorkspaceFP,
		DefaultBuilder:        s.expDefaultBuilder,
		ClaudeAvailable:       s.expClaudeAvailable,
		VerifyConfigured:      len(s.req.Verify) > 0,
		OK:                    s.out.OK,
		StopReason:            s.out.StopReason,
		ErrorCode:             errCode,
		Degraded:              s.out.Degraded || strings.Contains(s.out.Error, "degraded output"),
		Attempts:              len(s.out.Attempts),
		Rounds:                s.out.RoundsCompleted,
		SelfRepairs:           s.selfRepairs,
		FirstPassVerifyPassed: s.firstPassVerifyPassed,
		DurationMS:            durationMS,
		RealizedBuilder:       s.out.Builder,
		RealizedBuilderModel:  s.out.BuilderModel,
		RealizedCritic:        s.out.Critic,
		RealizedCriticModel:   s.out.CriticModel,
		TreatmentDelivered:    delivered,
		DeviationReason:       deviation,
		ReportedCostUSD:       reported,
		EstimatedCostUSD:      estimated,
		EstimatedCostComplete: estimatedComplete,
		QuotaCooldowns:        int(s.quotaCooldowns.Load()),
		ProviderTokens:        tokens,
		PricingVersion:        telemetry.PricingVersion,
	}
	_ = s.runner.ExperimentStore.AppendOutcome(context.WithoutCancel(ctx), rec)
}

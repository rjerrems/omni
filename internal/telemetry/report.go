package telemetry

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
)

// DataQuality summarizes input health.
type DataQuality struct {
	TotalEvents            int     `json:"total_events"`
	MalformedLines         int     `json:"malformed_lines"`
	UnfinishedWorkflows    int     `json:"unfinished_workflows"`
	WorkflowOtherErrorRate float64 `json:"workflow_other_error_rate"` // failed workflows with error_code "other" / failed workflows
	RoutePreflightCount    int     `json:"route_preflight_count"`
	RouteExecutionCount    int     `json:"route_execution_count"`
	UnpricedAttempts       int     `json:"unpriced_attempts,omitempty"`
	UnestimatedAttempts    int     `json:"unestimated_attempts,omitempty"`
	EstimatedCostCoverage  float64 `json:"estimated_cost_coverage,omitempty"`
}

// StratumStats aggregates outcomes per realized builder provider.
type StratumStats struct {
	Key               string  `json:"key"`
	Total             int     `json:"total"`
	VerifiedConverged int     `json:"verified_converged"`
	ConvergenceRate   float64 `json:"convergence_rate"`
	EstimatedCostUSD  float64 `json:"estimated_cost_usd"`
}

// HumanOutcomeSummary counts the latest tag in each dimension for the cohort.
type HumanOutcomeSummary struct {
	TaggedWorkflows int `json:"tagged_workflows,omitempty"`
	TaggedTasks     int `json:"tagged_tasks,omitempty"`
	Shipped         int `json:"shipped"`
	Reverted        int `json:"reverted"`
	CheckedClean    int `json:"checked_clean"`
	SilentBug       int `json:"silent_bug"`
	CriticOK        int `json:"critic_ok"`
	CriticNoise     int `json:"critic_noise"`
}

// ExperimentArmDetail is a ledger-backed per-arm summary.
type ExperimentArmDetail struct {
	Arm                               string         `json:"arm"`
	UniqueTasks                       int            `json:"unique_tasks"`
	TotalEnrolled                     int            `json:"total_enrolled"`
	PreflightFailed                   int            `json:"preflight_failed"`
	Completed                         int            `json:"completed"`
	Unfinished                        int            `json:"unfinished"`
	VerifiedConverged                 int            `json:"verified_converged"`
	UnverifiedConverged               int            `json:"unverified_converged"`
	ConvergenceRate                   float64        `json:"convergence_rate"`
	ConvergenceCILow                  float64        `json:"convergence_ci_low"`
	ConvergenceCIHigh                 float64        `json:"convergence_ci_high"`
	FirstPassVerifyRate               float64        `json:"first_pass_verify_rate"`
	SelfRepairRate                    float64        `json:"self_repair_rate"`
	StopReasons                       map[string]int `json:"stop_reasons,omitempty"`
	RoundsDist                        map[string]int `json:"rounds_dist,omitempty"`
	P50DurationMS                     int64          `json:"p50_duration_ms"`
	P90DurationMS                     int64          `json:"p90_duration_ms"`
	MeanEstimatedCostUSD              float64        `json:"mean_estimated_cost_usd"`
	MedianEstimatedCostUSD            float64        `json:"median_estimated_cost_usd"`
	CohortCostPerVerifiedConvergedUSD float64        `json:"cohort_cost_per_verified_converged_usd"`
	MeanReportedCostUSD               float64        `json:"mean_reported_cost_usd"`
	EstimatedCostCoverage             float64        `json:"estimated_cost_coverage"`
	TreatmentDeliveredRate            float64        `json:"treatment_delivered_rate"`
	QuotaCooldowns                    int            `json:"quota_cooldowns"`
	ProviderStrata                    []StratumStats `json:"provider_strata,omitempty"`

	HumanOutcomes *HumanOutcomeSummary `json:"human_outcomes,omitempty"`
}

// ExperimentSummary is a ledger-backed experiment summary.
type ExperimentSummary struct {
	ExperimentID           string                `json:"experiment_id"`
	Version                int                   `json:"version"`
	TargetPerArm           int                   `json:"target_per_arm,omitempty"`
	BelowTarget            bool                  `json:"below_target,omitempty"`
	SRMPValue              float64               `json:"srm_p_value"`
	SRMWarning             bool                  `json:"srm_warning,omitempty"`
	SRMStop                bool                  `json:"srm_stop,omitempty"`
	ConvergenceDelta       float64               `json:"convergence_delta"`
	ConvergenceDeltaCILow  float64               `json:"convergence_delta_ci_low"`
	ConvergenceDeltaCIHigh float64               `json:"convergence_delta_ci_high"`
	CurrentMDE             float64               `json:"current_mde"`
	IneligibleByReason     map[string]int        `json:"ineligible_by_reason,omitempty"`
	ConfigHashDrift        bool                  `json:"config_hash_drift,omitempty"`
	Arms                   []ExperimentArmDetail `json:"arms"`
}

// SubcommandStats aggregates workflows per subcommand.
type SubcommandStats struct {
	Subcommand  string         `json:"subcommand"`
	Total       int            `json:"total"`
	OK          int            `json:"ok"`
	Failed      int            `json:"failed"`
	Unfinished  int            `json:"unfinished"`
	StopReasons map[string]int `json:"stop_reasons,omitempty"`
}

// RefineStats aggregates refine workflows.
type RefineStats struct {
	Total              int     `json:"total"`
	Converged          int     `json:"converged"`
	ConvergenceRate    float64 `json:"convergence_rate"`
	VerifyPassed       int     `json:"verify_passed"`
	VerifyFailed       int     `json:"verify_failed"`
	CriticObservations int     `json:"critic_observations"`
}

// DecisionStats aggregates calls per (hook, provider, model).
type DecisionStats struct {
	Hook        string         `json:"hook"`
	Provider    string         `json:"provider"`
	Model       string         `json:"model,omitempty"`
	Calls       int            `json:"calls"`
	OK          int            `json:"ok"`
	Timeouts    int            `json:"timeouts"`
	Errors      int            `json:"errors"`
	Invalid     int            `json:"invalid"`
	P50MS       int64          `json:"p50_ms"`
	P90MS       int64          `json:"p90_ms"`
	TotalTokens int            `json:"total_tokens"`
	CostUSD     float64        `json:"cost_usd"`
	Actions     map[string]int `json:"actions,omitempty"`
}

// ProviderStats aggregates attempts per (role, provider, model). CostUSD is
// provider-reported only; EstimatedCostUSD is a reference-price estimate and is
// never mixed into CostUSD.
type ProviderStats struct {
	Role             string         `json:"role"`
	Provider         string         `json:"provider"`
	Model            string         `json:"model"`
	Attempts         int            `json:"attempts"`
	OK               int            `json:"ok"`
	SuccessRate      float64        `json:"success_rate"`
	P50MS            int64          `json:"p50_ms"`
	P90MS            int64          `json:"p90_ms"`
	InputTokens      int            `json:"input_tokens"`
	CachedTokens     int            `json:"cached_tokens"`
	OutputTokens     int            `json:"output_tokens"`
	CostUSD          float64        `json:"cost_usd"`
	EstimatedCostUSD float64        `json:"estimated_cost_usd,omitempty"`
	CostSource       string         `json:"cost_source,omitempty"`
	ErrorCodes       map[string]int `json:"error_codes,omitempty"`
}

// ExclusionStats counts routing exclusions.
type ExclusionStats struct {
	Provider string `json:"provider"`
	Model    string `json:"model,omitempty"`
	Reason   string `json:"reason"`
	Count    int    `json:"count"`
}

// PhaseStats aggregates attempts per (phase, effort, provider, model).
type PhaseStats struct {
	Phase       string  `json:"phase"`
	Effort      string  `json:"effort,omitempty"`
	Provider    string  `json:"provider"`
	Model       string  `json:"model"`
	Attempts    int     `json:"attempts"`
	OK          int     `json:"ok"`
	SuccessRate float64 `json:"success_rate"`
	P50MS       int64   `json:"p50_ms"`
	P90MS       int64   `json:"p90_ms"`
}

// ExperimentArmStats aggregates workflows and attributed costs per (experiment_id, arm).
type ExperimentArmStats struct {
	ExperimentID          string  `json:"experiment_id"`
	Arm                   string  `json:"arm"`
	Total                 int     `json:"total"`
	OK                    int     `json:"ok"`
	SuccessRate           float64 `json:"success_rate"`
	Converged             int     `json:"converged"`
	VerifiedConverged     int     `json:"verified_converged,omitempty"`
	UnverifiedConverged   int     `json:"unverified_converged,omitempty"`
	AvgRounds             float64 `json:"avg_rounds"`
	P50DurationMS         int64   `json:"p50_duration_ms"`
	TotalReportedCostUSD  float64 `json:"total_reported_cost_usd"`
	TotalEstimatedCostUSD float64 `json:"total_estimated_cost_usd"`
}

// Report is the aggregate telemetry summary.
type Report struct {
	DataQuality         DataQuality          `json:"data_quality"`
	Subcommands         []SubcommandStats    `json:"subcommands"`
	Refine              RefineStats          `json:"refine"`
	Providers           []ProviderStats      `json:"providers"`
	Decisions           []DecisionStats      `json:"decisions,omitempty"`
	Phases              []PhaseStats         `json:"phases,omitempty"`
	Experiments         []ExperimentArmStats `json:"experiments,omitempty"`
	Exclusions          []ExclusionStats     `json:"exclusions"`
	ExecutionExclusions []ExclusionStats     `json:"execution_exclusions,omitempty"`
	PreflightExclusions []ExclusionStats     `json:"preflight_exclusions,omitempty"`
	ExperimentSummaries []ExperimentSummary  `json:"experiment_summaries,omitempty"`

	// HumanOutcomes covers workflows included in the telemetry report.
	HumanOutcomes *HumanOutcomeSummary `json:"human_outcomes,omitempty"`

	TotalReportedCostUSD  float64 `json:"total_reported_cost_usd"`
	TotalEstimatedCostUSD float64 `json:"total_estimated_cost_usd"`
}

const maxExclusionRows = 20

type reportEvent struct {
	env Envelope
	ts  time.Time
}

type humanOutcomeTag struct {
	outcome string
	ts      time.Time
	seq     int
}

type humanOutcomeIndex map[string]map[string]humanOutcomeTag // workflow ID, then dimension

func (s *HumanOutcomeSummary) add(tags map[string]humanOutcomeTag) {
	for _, tag := range tags {
		switch tag.outcome {
		case "shipped":
			s.Shipped++
		case "reverted":
			s.Reverted++
		case "checked_clean":
			s.CheckedClean++
		case "silent_bug":
			s.SilentBug++
		case "critic_ok":
			s.CriticOK++
		case "critic_noise":
			s.CriticNoise++
		}
	}
}

// GenerateReport aggregates the given events files (and their ".1" rotated
// siblings when present). It errors only when none of the inputs exist.
func GenerateReport(paths []string, since time.Duration, now time.Time) (Report, error) {
	rep, _, _, err := generateReport(paths, since, now)
	return rep, err
}

func generateReport(paths []string, since time.Duration, now time.Time) (Report, humanOutcomeIndex, map[string]time.Time, error) {
	var rep Report
	var events []reportEvent
	found := false
	for _, p := range paths {
		for _, candidate := range []string{p + ".1", p} {
			f, err := os.Open(candidate)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return rep, nil, nil, fmt.Errorf("open telemetry file: %w", err)
			}
			found = true
			err = readEvents(f, &events, &rep.DataQuality)
			f.Close()
			if err != nil {
				return rep, nil, nil, fmt.Errorf("read %s: %w", candidate, err)
			}
		}
	}
	if !found {
		return rep, nil, nil, fmt.Errorf("telemetry file not found: %s", strings.Join(paths, ", "))
	}

	// Index tags independently of workflow events. The window selects workflows
	// and ledger records, which then receive their latest available tags.
	tags := humanOutcomeIndex{}
	// Workflow start time = earliest non-tag event timestamp.
	wfTime := map[string]time.Time{}
	for i, e := range events {
		id := e.env.WorkflowID
		if id == "" {
			continue
		}
		if e.env.Type == EventHumanOutcome {
			if Validate(e.env) == nil {
				if tags[id] == nil {
					tags[id] = map[string]humanOutcomeTag{}
				}
				outcome := e.env.HumanOutcome.Outcome
				dim := HumanOutcomeDimension(outcome)
				// Equal timestamps use stream order, with .1 read before the current file.
				if prev, ok := tags[id][dim]; !ok || !e.ts.Before(prev.ts) {
					tags[id][dim] = humanOutcomeTag{outcome: outcome, ts: e.ts, seq: i}
				}
			}
			continue
		}
		if t, ok := wfTime[id]; !ok || e.ts.Before(t) {
			wfTime[id] = e.ts
		}
	}
	cutoff := now.Add(-since)
	keep := func(e reportEvent) bool {
		if since <= 0 {
			return true
		}
		t := e.ts
		if start, ok := wfTime[e.env.WorkflowID]; ok {
			t = start
		}
		return !t.Before(cutoff)
	}

	type wfState struct {
		sub          string
		experimentID string
		arm          string
		finished     *WorkflowFinishedPayload
	}
	wfs := map[string]*wfState{}
	var wfOrder []string
	get := func(id string) *wfState {
		w := wfs[id]
		if w == nil {
			w = &wfState{}
			wfs[id] = w
			wfOrder = append(wfOrder, id)
		}
		return w
	}
	type pkey struct{ role, provider, model string }
	type pacc struct {
		st  ProviderStats
		dur []int64
	}
	provs := map[pkey]*pacc{}
	type phaseKey struct{ phase, effort, provider, model string }
	type phaseAcc struct {
		st  PhaseStats
		dur []int64
	}
	phases := map[phaseKey]*phaseAcc{}
	type decisionKey struct{ hook, provider, model string }
	type decisionAcc struct {
		st  DecisionStats
		dur []int64
	}
	decisions := map[decisionKey]*decisionAcc{}
	type attemptMeta struct {
		role   string
		phase  string
		effort string
	}
	attemptInfo := map[string]attemptMeta{}
	excl := map[[3]string]int{}
	execExcl := map[[3]string]int{}
	preflightExcl := map[[3]string]int{}
	wfReportedCost := map[string]float64{}
	wfEstimatedCost := map[string]float64{}
	refineVerify := map[string][2]int{}
	refineCritic := map[string]int{}
	dq := &rep.DataQuality
	kept := 0
	tokenAttempts := 0

	// Index attempt metadata first so start/finish order across files is irrelevant.
	for _, e := range events {
		if keep(e) && e.env.Type == EventAttemptStarted && e.env.AttemptStarted != nil && e.env.AttemptID != "" {
			attemptInfo[e.env.AttemptID] = attemptMeta{
				role:   e.env.AttemptStarted.Role,
				phase:  e.env.AttemptStarted.Phase,
				effort: e.env.AttemptStarted.Effort,
			}
		}
	}

	for _, e := range events {
		if !keep(e) {
			continue
		}
		kept++
		env := e.env
		if env.Type == EventHumanOutcome {
			continue
		}
		if env.WorkflowID != "" {
			get(env.WorkflowID)
		}
		switch env.Type {
		case EventWorkflowStarted:
			if env.WorkflowID != "" && env.WorkflowStarted != nil {
				w := get(env.WorkflowID)
				w.sub = env.WorkflowStarted.Subcommand
				w.experimentID = env.WorkflowStarted.ExperimentID
				w.arm = env.WorkflowStarted.Arm
			}
		case EventWorkflowFinished:
			if env.WorkflowID != "" && env.WorkflowFinished != nil {
				get(env.WorkflowID).finished = env.WorkflowFinished
			}
		case EventRouteDecided:
			if p := env.RouteDecided; p != nil {
				switch p.Purpose {
				case "preflight":
					dq.RoutePreflightCount++
				case "execution":
					dq.RouteExecutionCount++
				}
				for _, x := range p.Exclusions {
					k := [3]string{x.Provider, x.Model, x.Reason}
					excl[k]++
					switch p.Purpose {
					case "execution":
						execExcl[k]++
					case "preflight":
						preflightExcl[k]++
					}
				}
			}
		case EventAttemptFinished:
			p := env.AttemptFinished
			if p == nil {
				continue
			}
			meta := attemptInfo[env.AttemptID]
			k := pkey{meta.role, p.Provider, p.Model}
			a := provs[k]
			if a == nil {
				a = &pacc{st: ProviderStats{Role: k.role, Provider: k.provider, Model: k.model}}
				provs[k] = a
			}
			a.st.Attempts++
			if p.OK {
				a.st.OK++
			} else {
				if a.st.ErrorCodes == nil {
					a.st.ErrorCodes = map[string]int{}
				}
				code := p.ErrorCode
				if code == "" {
					code = CodeOther
				}
				a.st.ErrorCodes[code]++
			}
			a.dur = append(a.dur, p.DurationMS)
			if meta.phase != "" || meta.effort != "" {
				pk := phaseKey{meta.phase, meta.effort, p.Provider, p.Model}
				pa := phases[pk]
				if pa == nil {
					pa = &phaseAcc{st: PhaseStats{Phase: pk.phase, Effort: pk.effort, Provider: pk.provider, Model: pk.model}}
					phases[pk] = pa
				}
				pa.st.Attempts++
				if p.OK {
					pa.st.OK++
				}
				pa.dur = append(pa.dur, p.DurationMS)
			}
			if u := p.Usage; u != nil {
				a.st.InputTokens += u.InputTokens
				a.st.CachedTokens += u.CachedTokens
				a.st.OutputTokens += u.OutputTokens
				if u.CostUSD != nil {
					a.st.CostUSD += *u.CostUSD
					if env.WorkflowID != "" {
						wfReportedCost[env.WorkflowID] += *u.CostUSD
					}
				}
				est, ok := EstimateCostUSD(p.Provider, p.Model, uncachedForEstimate(p.Provider, u), u.CachedTokens, u.OutputTokens, reasoningForEstimate(p.Provider, u))
				if u.InputTokens > 0 || u.OutputTokens > 0 || u.CachedTokens > 0 || u.ReasoningTokens > 0 || u.TotalTokens > 0 {
					tokenAttempts++
					if !ok {
						dq.UnestimatedAttempts++
					}
				}
				if ok {
					a.st.EstimatedCostUSD += est
					if env.WorkflowID != "" {
						wfEstimatedCost[env.WorkflowID] += est
					}
				} else if u.CostUSD == nil && (u.InputTokens > 0 || u.OutputTokens > 0 || u.CachedTokens > 0 || u.ReasoningTokens > 0 || u.TotalTokens > 0) {
					dq.UnpricedAttempts++
				}
			}
		case EventVerifyFinished:
			if p := env.VerifyFinished; p != nil && env.WorkflowID != "" {
				v := refineVerify[env.WorkflowID]
				if p.Passed {
					v[0]++
				} else {
					v[1]++
				}
				refineVerify[env.WorkflowID] = v
			}
		case EventReviewObserved:
			if p := env.ReviewObserved; p != nil && p.Scope == "critic" && env.WorkflowID != "" {
				refineCritic[env.WorkflowID]++
			}
		case EventDecisionEvaluated:
			p := env.DecisionEvaluated
			if p == nil {
				continue
			}
			key := decisionKey{p.Hook, p.Provider, p.Model}
			a := decisions[key]
			if a == nil {
				a = &decisionAcc{st: DecisionStats{Hook: p.Hook, Provider: p.Provider, Model: p.Model}}
				decisions[key] = a
			}
			a.st.Calls++
			a.dur = append(a.dur, p.DurationMS)
			switch p.Outcome {
			case "ok":
				a.st.OK++
			case "timeout":
				a.st.Timeouts++
			case "error":
				a.st.Errors++
			case "invalid":
				a.st.Invalid++
			}
			if u := p.Usage; u != nil {
				a.st.TotalTokens += u.TotalTokens
				if u.CostUSD != nil {
					a.st.CostUSD += *u.CostUSD
				}
			}
			if p.Action != "" && p.Action != "none" {
				if a.st.Actions == nil {
					a.st.Actions = map[string]int{}
				}
				a.st.Actions[p.Action]++
			}
		}
	}
	dq.TotalEvents = kept
	if tokenAttempts > 0 {
		dq.EstimatedCostCoverage = float64(tokenAttempts-dq.UnestimatedAttempts) / float64(tokenAttempts)
	}

	subs := map[string]*SubcommandStats{}
	type expKey struct{ id, arm string }
	type expAcc struct {
		st       ExperimentArmStats
		finished int
		rounds   int
		dur      []int64
	}
	exps := map[expKey]*expAcc{}
	failed, failedOther := 0, 0
	var humanOutcomes HumanOutcomeSummary
	for _, id := range wfOrder {
		if t := tags[id]; len(t) > 0 {
			humanOutcomes.TaggedWorkflows++
			humanOutcomes.add(t)
		}
		w := wfs[id]
		name := w.sub
		if name == "" {
			name = "unknown"
		}
		s := subs[name]
		if s == nil {
			s = &SubcommandStats{Subcommand: name}
			subs[name] = s
		}
		s.Total++
		switch {
		case w.finished == nil:
			s.Unfinished++
			dq.UnfinishedWorkflows++
		case w.finished.OK:
			s.OK++
		default:
			s.Failed++
			failed++
			if w.finished.ErrorCode == CodeOther {
				failedOther++
			}
		}
		if w.finished != nil {
			reason := w.finished.StopReason
			if reason == "" && !w.finished.OK {
				reason = w.finished.ErrorCode
				if reason == "" {
					reason = CodeOther
				}
			}
			if reason == "" {
				reason = "ok"
			}
			if s.StopReasons == nil {
				s.StopReasons = map[string]int{}
			}
			s.StopReasons[reason]++
		}
		if name == "refine" {
			rep.Refine.Total++
			if w.finished != nil && w.finished.OK {
				rep.Refine.Converged++
			}
			rep.Refine.VerifyPassed += refineVerify[id][0]
			rep.Refine.VerifyFailed += refineVerify[id][1]
			rep.Refine.CriticObservations += refineCritic[id]
		}
		if w.experimentID != "" {
			ek := expKey{w.experimentID, w.arm}
			ea := exps[ek]
			if ea == nil {
				ea = &expAcc{st: ExperimentArmStats{ExperimentID: ek.id, Arm: ek.arm}}
				exps[ek] = ea
			}
			ea.st.Total++
			if w.finished != nil {
				ea.finished++
				ea.rounds += w.finished.Rounds
				ea.dur = append(ea.dur, w.finished.DurationMS)
				if w.finished.OK {
					ea.st.OK++
					ea.st.Converged++
					if w.sub == "refine" && w.finished.StopReason == "converged" {
						if w.finished.VerifyConfigured {
							ea.st.VerifiedConverged++
						} else {
							ea.st.UnverifiedConverged++
						}
					}
				}
			}
			ea.st.TotalReportedCostUSD += wfReportedCost[id]
			ea.st.TotalEstimatedCostUSD += wfEstimatedCost[id]
		}
	}
	if humanOutcomes.TaggedWorkflows > 0 {
		rep.HumanOutcomes = &humanOutcomes
	}
	if failed > 0 {
		dq.WorkflowOtherErrorRate = float64(failedOther) / float64(failed)
	}
	if rep.Refine.Total > 0 {
		rep.Refine.ConvergenceRate = float64(rep.Refine.Converged) / float64(rep.Refine.Total)
	}
	rep.Subcommands = []SubcommandStats{}
	for _, s := range subs {
		rep.Subcommands = append(rep.Subcommands, *s)
	}
	sort.Slice(rep.Subcommands, func(i, j int) bool { return rep.Subcommands[i].Subcommand < rep.Subcommands[j].Subcommand })

	rep.Providers = []ProviderStats{}
	for _, a := range provs {
		sort.Slice(a.dur, func(i, j int) bool { return a.dur[i] < a.dur[j] })
		a.st.P50MS = percentile(a.dur, 50)
		a.st.P90MS = percentile(a.dur, 90)
		if a.st.Attempts > 0 {
			a.st.SuccessRate = float64(a.st.OK) / float64(a.st.Attempts)
		}
		switch {
		case a.st.CostUSD > 0:
			a.st.CostSource = "reported"
		case a.st.EstimatedCostUSD > 0:
			a.st.CostSource = "estimated"
		default:
			a.st.CostSource = "none"
		}
		rep.TotalReportedCostUSD += a.st.CostUSD
		rep.TotalEstimatedCostUSD += a.st.EstimatedCostUSD
		rep.Providers = append(rep.Providers, a.st)
	}
	sort.Slice(rep.Providers, func(i, j int) bool {
		a, b := rep.Providers[i], rep.Providers[j]
		if a.Role != b.Role {
			return a.Role < b.Role
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.Model < b.Model
	})

	for _, a := range decisions {
		slices.Sort(a.dur)
		a.st.P50MS = percentile(a.dur, 50)
		a.st.P90MS = percentile(a.dur, 90)
		rep.Decisions = append(rep.Decisions, a.st)
	}
	sort.Slice(rep.Decisions, func(i, j int) bool {
		a, b := rep.Decisions[i], rep.Decisions[j]
		if a.Hook != b.Hook {
			return a.Hook < b.Hook
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.Model < b.Model
	})

	for _, pa := range phases {
		sort.Slice(pa.dur, func(i, j int) bool { return pa.dur[i] < pa.dur[j] })
		pa.st.P50MS = percentile(pa.dur, 50)
		pa.st.P90MS = percentile(pa.dur, 90)
		if pa.st.Attempts > 0 {
			pa.st.SuccessRate = float64(pa.st.OK) / float64(pa.st.Attempts)
		}
		rep.Phases = append(rep.Phases, pa.st)
	}
	sort.Slice(rep.Phases, func(i, j int) bool {
		a, b := rep.Phases[i], rep.Phases[j]
		if a.Phase != b.Phase {
			return a.Phase < b.Phase
		}
		if a.Effort != b.Effort {
			return a.Effort < b.Effort
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		return a.Model < b.Model
	})

	for _, ea := range exps {
		if ea.st.Total > 0 {
			ea.st.SuccessRate = float64(ea.st.OK) / float64(ea.st.Total)
		}
		if ea.finished > 0 {
			ea.st.AvgRounds = float64(ea.rounds) / float64(ea.finished)
		}
		sort.Slice(ea.dur, func(i, j int) bool { return ea.dur[i] < ea.dur[j] })
		ea.st.P50DurationMS = percentile(ea.dur, 50)
		rep.Experiments = append(rep.Experiments, ea.st)
	}
	sort.Slice(rep.Experiments, func(i, j int) bool {
		a, b := rep.Experiments[i], rep.Experiments[j]
		if a.ExperimentID != b.ExperimentID {
			return a.ExperimentID < b.ExperimentID
		}
		return a.Arm < b.Arm
	})

	rep.Exclusions = sortAndCapExclusions(excl)
	if len(execExcl) > 0 {
		rep.ExecutionExclusions = sortAndCapExclusions(execExcl)
	}
	if len(preflightExcl) > 0 {
		rep.PreflightExclusions = sortAndCapExclusions(preflightExcl)
	}
	return rep, tags, wfTime, nil
}

// GenerateReportWithExperiments is GenerateReport plus ledger-backed experiment
// summaries loaded from experimentsDir (skipped when empty).
func GenerateReportWithExperiments(paths []string, experimentsDir string, since time.Duration, now time.Time) (Report, error) {
	rep, tags, wfTime, err := generateReport(paths, since, now)
	if err != nil {
		return rep, err
	}
	if experimentsDir == "" {
		return rep, nil
	}
	store := experiment.Store{Dir: experimentsDir}
	ledgers, err := store.ListLedgers()
	if err != nil {
		return rep, err
	}
	cfg, err := experiment.LoadConfig(filepath.Join(filepath.Dir(experimentsDir), "experiments.json"))
	if err != nil {
		return rep, err
	}
	for _, path := range ledgers {
		base := strings.TrimSuffix(filepath.Base(path), ".jsonl")
		i := strings.LastIndex(base, "-v")
		if i <= 0 {
			continue
		}
		version, verr := strconv.Atoi(base[i+2:])
		if verr != nil {
			continue
		}
		id := base[:i]
		recs, rerr := store.ReadOutcomes(id, version)
		if rerr != nil {
			return rep, rerr
		}
		// Lifetime deduplicated task counts per arm (before the reporting window)
		// so Unfinished is not inflated by completions outside the window.
		lifetime := map[string]int{}
		lifeSeen := map[string]bool{}
		for _, rec := range recs {
			key := rec.TaskKeyFP
			if key == "" {
				key = rec.WorkflowID
			}
			if lifeSeen[key] {
				continue
			}
			lifeSeen[key] = true
			lifetime[rec.Arm]++
		}
		if since > 0 {
			cutoff := now.Add(-since)
			kept := recs[:0:0]
			for _, rec := range recs {
				ts, ok := wfTime[rec.WorkflowID]
				if !ok {
					var err error
					ts, err = time.Parse(time.RFC3339Nano, rec.Timestamp)
					ok = err == nil
				}
				if ok && ts.Before(cutoff) {
					continue
				}
				kept = append(kept, rec)
			}
			recs = kept
		}
		if len(recs) == 0 {
			continue
		}
		state, serr := store.ReadState(id, version)
		if serr != nil {
			return rep, serr
		}
		target := 0
		if cfg.Active != nil && cfg.Active.ID == id && cfg.Active.Version == version {
			target = cfg.Active.TargetPerArm
		}
		rep.ExperimentSummaries = append(rep.ExperimentSummaries, summarizeExperiment(id, version, target, recs, state, lifetime, tags))
	}
	return rep, nil
}

func recTime(rec experiment.OutcomeRecord) time.Time {
	ts, _ := time.Parse(time.RFC3339Nano, rec.Timestamp)
	return ts
}

func outcomeTaskKey(rec experiment.OutcomeRecord) string {
	if rec.TaskKeyFP != "" {
		return rec.TaskKeyFP
	}
	return rec.WorkflowID
}

func summarizeExperiment(id string, version, target int, recs []experiment.OutcomeRecord, state experiment.State, lifetime map[string]int, tags humanOutcomeIndex) ExperimentSummary {
	sum := ExperimentSummary{ExperimentID: id, Version: version, TargetPerArm: target}
	if len(state.IneligibleByReason) > 0 {
		sum.IneligibleByReason = map[string]int{}
		for k, v := range state.IneligibleByReason {
			sum.IneligibleByReason[k] = v
		}
	}
	sorted := append([]experiment.OutcomeRecord(nil), recs...)
	sort.SliceStable(sorted, func(i, j int) bool { return recTime(sorted[i]).Before(recTime(sorted[j])) })

	hashes := map[string]bool{}
	enrolled := map[string]int{}
	seen := map[string]bool{}
	taskArm := map[string]string{}
	taskTags := humanOutcomeIndex{}
	unique := map[string][]experiment.OutcomeRecord{}
	for _, rec := range sorted {
		if rec.ConfigHash != "" {
			hashes[rec.ConfigHash] = true
		}
		enrolled[rec.Arm]++
		key := outcomeTaskKey(rec)
		if !seen[key] {
			seen[key] = true
			taskArm[key] = rec.Arm
			unique[rec.Arm] = append(unique[rec.Arm], rec)
		}
		if rec.Arm == taskArm[key] {
			if wfTags := tags[rec.WorkflowID]; len(wfTags) > 0 {
				if taskTags[key] == nil {
					taskTags[key] = map[string]humanOutcomeTag{}
				}
				for dim, tag := range wfTags {
					prev, ok := taskTags[key][dim]
					if !ok || tag.ts.After(prev.ts) || (tag.ts.Equal(prev.ts) && tag.seq >= prev.seq) {
						taskTags[key][dim] = tag
					}
				}
			}
		}
	}
	sum.ConfigHashDrift = len(hashes) > 1

	var armOrder []string
	have := map[string]bool{}
	spec, registered := experiment.Lookup(id)
	if registered {
		for _, a := range spec.Arms {
			armOrder = append(armOrder, a)
			have[a] = true
		}
	}
	var extra []string
	for a := range enrolled {
		if !have[a] {
			extra = append(extra, a)
			have[a] = true
		}
	}
	if !registered {
		for a, n := range state.UniqueTasksByArm {
			if n > 0 && !have[a] {
				extra = append(extra, a)
				have[a] = true
			}
		}
	}
	sort.Strings(extra)
	armOrder = append(armOrder, extra...)

	counts := make([]int, len(armOrder))
	assignedTotal := 0
	minUnique := -1
	for i, arm := range armOrder {
		assigned := state.UniqueTasksByArm[arm]
		counts[i] = assigned
		assignedTotal += assigned
		a := summarizeArm(arm, enrolled[arm], unique[arm], assigned-lifetime[arm], taskTags)
		sum.Arms = append(sum.Arms, a)
		if minUnique < 0 || a.UniqueTasks < minUnique {
			minUnique = a.UniqueTasks
		}
	}
	// Legacy ledgers may have outcomes without any assignment state.
	if assignedTotal <= 0 {
		for i, a := range sum.Arms {
			counts[i] = a.UniqueTasks
		}
	}
	sum.SRMPValue = SRMPValue(counts)
	sum.SRMWarning = sum.SRMPValue < 0.01
	sum.SRMStop = sum.SRMPValue < 0.001
	if target > 0 && minUnique < target {
		sum.BelowTarget = true
	}
	if len(sum.Arms) >= 2 {
		c, t := sum.Arms[0], sum.Arms[1]
		sum.ConvergenceDelta, sum.ConvergenceDeltaCILow, sum.ConvergenceDeltaCIHigh =
			DiffProportionsCI(c.VerifiedConverged, c.UniqueTasks, t.VerifiedConverged, t.UniqueTasks)
		sum.ConvergenceDelta = t.ConvergenceRate - c.ConvergenceRate
	}
	if len(sum.Arms) >= 1 {
		sum.CurrentMDE = MinDetectableEffect(sum.Arms[0].ConvergenceRate, max(minUnique, 0))
	}
	return sum
}

func summarizeArm(arm string, totalEnrolled int, tasks []experiment.OutcomeRecord, unfinished int, tags humanOutcomeIndex) ExperimentArmDetail {
	d := ExperimentArmDetail{Arm: arm, UniqueTasks: len(tasks), TotalEnrolled: totalEnrolled}
	if unfinished > 0 {
		d.Unfinished = unfinished
	}
	d.StopReasons = map[string]int{}
	d.RoundsDist = map[string]int{}
	var durs []int64
	var costs []float64
	var estTotal, repTotal float64
	var fpKnown, fpPass, repairs, delivered, complete int
	strata := map[string]*StratumStats{}
	var humanOutcomes HumanOutcomeSummary
	for _, rec := range tasks {
		if t := tags[outcomeTaskKey(rec)]; len(t) > 0 {
			humanOutcomes.TaggedTasks++
			humanOutcomes.add(t)
		}
		verified := rec.Subcommand == "refine" && rec.OK && rec.StopReason == "converged" && rec.VerifyConfigured
		preflight := rec.Attempts == 0 && !rec.OK
		if preflight {
			d.PreflightFailed++
		} else {
			d.Completed++
			durs = append(durs, rec.DurationMS)
			d.RoundsDist[strconv.Itoa(rec.Rounds)]++
			if rec.SelfRepairs > 0 {
				repairs++
			}
		}
		if verified {
			d.VerifiedConverged++
		} else if rec.Subcommand == "refine" && rec.OK && rec.StopReason == "converged" {
			d.UnverifiedConverged++
		}
		reason := rec.StopReason
		if reason == "" {
			if rec.OK {
				reason = "ok"
			} else if reason = rec.ErrorCode; reason == "" {
				reason = CodeOther
			}
		}
		d.StopReasons[reason]++
		if rec.FirstPassVerifyPassed != nil {
			fpKnown++
			if *rec.FirstPassVerifyPassed {
				fpPass++
			}
		}
		if rec.TreatmentDelivered {
			delivered++
		}
		if rec.EstimatedCostComplete {
			complete++
		}
		d.QuotaCooldowns += rec.QuotaCooldowns
		estTotal += rec.EstimatedCostUSD
		repTotal += rec.ReportedCostUSD
		costs = append(costs, rec.EstimatedCostUSD)
		sk := rec.RealizedBuilder
		if sk == "" {
			sk = "unknown"
		}
		s := strata[sk]
		if s == nil {
			s = &StratumStats{Key: sk}
			strata[sk] = s
		}
		s.Total++
		s.EstimatedCostUSD += rec.EstimatedCostUSD
		if verified {
			s.VerifiedConverged++
		}
	}
	if humanOutcomes.TaggedTasks > 0 {
		d.HumanOutcomes = &humanOutcomes
	}
	n := float64(len(tasks))
	if len(tasks) > 0 {
		d.ConvergenceRate = float64(d.VerifiedConverged) / n
		d.ConvergenceCILow, d.ConvergenceCIHigh = WilsonCI(d.VerifiedConverged, len(tasks))
		d.MeanEstimatedCostUSD = estTotal / n
		d.MeanReportedCostUSD = repTotal / n
		d.EstimatedCostCoverage = float64(complete) / n
		d.TreatmentDeliveredRate = float64(delivered) / n
		sort.Float64s(costs)
		if m := len(costs); m%2 == 1 {
			d.MedianEstimatedCostUSD = costs[m/2]
		} else {
			d.MedianEstimatedCostUSD = (costs[m/2-1] + costs[m/2]) / 2
		}
	}
	if fpKnown > 0 {
		d.FirstPassVerifyRate = float64(fpPass) / float64(fpKnown)
	}
	if d.Completed > 0 {
		d.SelfRepairRate = float64(repairs) / float64(d.Completed)
	}
	if d.VerifiedConverged > 0 {
		d.CohortCostPerVerifiedConvergedUSD = estTotal / float64(d.VerifiedConverged)
	}
	sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
	d.P50DurationMS = percentile(durs, 50)
	d.P90DurationMS = percentile(durs, 90)
	for _, s := range strata {
		if s.Total > 0 {
			s.ConvergenceRate = float64(s.VerifiedConverged) / float64(s.Total)
		}
		d.ProviderStrata = append(d.ProviderStrata, *s)
	}
	sort.Slice(d.ProviderStrata, func(i, j int) bool { return d.ProviderStrata[i].Key < d.ProviderStrata[j].Key })
	return d
}

func formatHumanOutcomes(b *strings.Builder, s HumanOutcomeSummary) {
	fmt.Fprintf(b, "shipped=%d reverted=%d checked_clean=%d silent_bug=%d critic_ok=%d critic_noise=%d\n",
		s.Shipped, s.Reverted, s.CheckedClean, s.SilentBug, s.CriticOK, s.CriticNoise)
}

func formatExperimentSummaries(b *strings.Builder, sums []ExperimentSummary) {
	if len(sums) == 0 {
		return
	}
	b.WriteString("\nExperiment Summaries\n")
	for _, s := range sums {
		fmt.Fprintf(b, "  %s v%d  SRM p=%.4f\n", s.ExperimentID, s.Version, s.SRMPValue)
		if s.SRMStop {
			b.WriteString("    !! SRM STOP: sample ratio mismatch (p<0.001); results invalid\n")
		} else if s.SRMWarning {
			b.WriteString("    ! SRM WARNING: possible sample ratio mismatch (p<0.01)\n")
		}
		if s.BelowTarget {
			fmt.Fprintf(b, "    BELOW TARGET SAMPLE (target %d per arm)\n", s.TargetPerArm)
		}
		if len(s.IneligibleByReason) > 0 {
			fmt.Fprintf(b, "    ineligible: %s\n", fmtCounts(s.IneligibleByReason))
		}
		if s.ConfigHashDrift {
			b.WriteString("    ! CONFIG HASH DRIFT: multiple config hashes observed\n")
		}
		hasTags := slices.ContainsFunc(s.Arms, func(a ExperimentArmDetail) bool { return a.HumanOutcomes != nil })
		for _, a := range s.Arms {
			fmt.Fprintf(b, "    arm=%s unique/total=%d/%d preflight_failed=%d completed=%d unfinished=%d\n",
				a.Arm, a.UniqueTasks, a.TotalEnrolled, a.PreflightFailed, a.Completed, a.Unfinished)
			if hasTags {
				var outcomes HumanOutcomeSummary
				if a.HumanOutcomes != nil {
					outcomes = *a.HumanOutcomes
				}
				fmt.Fprintf(b, "      human outcomes tagged_tasks=%d/%d ", outcomes.TaggedTasks, a.UniqueTasks)
				formatHumanOutcomes(b, outcomes)
			}
			fmt.Fprintf(b, "      verified converged=%d (%.1f%%, 95%% CI %.1f%%-%.1f%%) unverified converged=%d\n",
				a.VerifiedConverged, a.ConvergenceRate*100, a.ConvergenceCILow*100, a.ConvergenceCIHigh*100, a.UnverifiedConverged)
			fmt.Fprintf(b, "      first-pass verify=%.1f%% self-repair=%.1f%% p50=%dms p90=%dms\n",
				a.FirstPassVerifyRate*100, a.SelfRepairRate*100, a.P50DurationMS, a.P90DurationMS)
			fmt.Fprintf(b, "      cohort $/converged=$%.4f delivery=%.1f%% cooldowns=%d\n",
				a.CohortCostPerVerifiedConvergedUSD, a.TreatmentDeliveredRate*100, a.QuotaCooldowns)
			for _, st := range a.ProviderStrata {
				fmt.Fprintf(b, "      stratum %s total=%d verified=%d (%.1f%%) est=$%.4f\n",
					st.Key, st.Total, st.VerifiedConverged, st.ConvergenceRate*100, st.EstimatedCostUSD)
			}
		}
		if len(s.Arms) >= 2 {
			fmt.Fprintf(b, "    treatment vs control delta=%+.1fpp (95%% CI %+.1f to %+.1f pp) current MDE=%.1fpp\n",
				s.ConvergenceDelta*100, s.ConvergenceDeltaCILow*100, s.ConvergenceDeltaCIHigh*100, s.CurrentMDE*100)
		}
	}
}

func sortAndCapExclusions(m map[[3]string]int) []ExclusionStats {
	out := make([]ExclusionStats, 0, len(m))
	for k, n := range m {
		out = append(out, ExclusionStats{Provider: k[0], Model: k[1], Reason: k[2], Count: n})
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Count != b.Count {
			return a.Count > b.Count
		}
		if a.Provider != b.Provider {
			return a.Provider < b.Provider
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		return a.Reason < b.Reason
	})
	if len(out) > maxExclusionRows {
		out = out[:maxExclusionRows]
	}
	return out
}

func readEvents(r io.Reader, out *[]reportEvent, dq *DataQuality) error {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			var env Envelope
			if jerr := json.Unmarshal(line, &env); jerr != nil || env.Type == "" {
				dq.MalformedLines++
			} else if ts, terr := time.Parse(time.RFC3339Nano, env.Timestamp); terr != nil {
				dq.MalformedLines++
			} else if env.Type == EventDecisionEvaluated && !validDecisionEvaluatedEnvelope(env) {
				dq.MalformedLines++
			} else {
				*out = append(*out, reportEvent{env: env, ts: ts})
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func validDecisionEvaluatedEnvelope(env Envelope) bool {
	if err := Validate(env); err != nil {
		return false
	}
	p := env.DecisionEvaluated
	if p == nil || p.Hook == "" || p.Provider == "" {
		return false
	}
	switch p.Outcome {
	case "ok", "timeout", "error", "invalid":
	default:
		return false
	}
	if p.DurationMS < 0 || p.Count < 0 {
		return false
	}
	if u := p.Usage; u != nil {
		if u.InputTokens < 0 || u.OutputTokens < 0 || u.CachedTokens < 0 || u.ReasoningTokens < 0 || u.TotalTokens < 0 {
			return false
		}
		if u.CostUSD != nil && (!(*u.CostUSD >= 0) || math.IsInf(*u.CostUSD, 0)) {
			return false
		}
	}
	return true
}

// percentile returns the nearest-rank percentile of sorted values.
func percentile(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := (p*len(sorted)+99)/100 - 1
	if idx < 0 {
		idx = 0
	}
	return sorted[idx]
}

func fmtCounts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
	}
	return strings.Join(parts, " ")
}

// FormatReportText renders r for terminal output.
func FormatReportText(r Report) string {
	var b strings.Builder
	dq := r.DataQuality
	fmt.Fprintf(&b, "Data quality\n  events: %d  malformed lines: %d  unfinished workflows: %d\n  other-error rate: %.1f%%  routes: preflight=%d execution=%d\n",
		dq.TotalEvents, dq.MalformedLines, dq.UnfinishedWorkflows, dq.WorkflowOtherErrorRate*100, dq.RoutePreflightCount, dq.RouteExecutionCount)
	if dq.UnpricedAttempts > 0 {
		fmt.Fprintf(&b, "  unpriced_attempts: %d\n", dq.UnpricedAttempts)
	}
	if dq.UnestimatedAttempts > 0 || dq.EstimatedCostCoverage > 0 {
		fmt.Fprintf(&b, "  unestimated_attempts: %d  estimated cost coverage: %.1f%%\n", dq.UnestimatedAttempts, dq.EstimatedCostCoverage*100)
	}
	b.WriteString("\nSubcommands\n")
	for _, s := range r.Subcommands {
		fmt.Fprintf(&b, "  %-10s total=%d ok=%d failed=%d unfinished=%d", s.Subcommand, s.Total, s.OK, s.Failed, s.Unfinished)
		if len(s.StopReasons) > 0 {
			fmt.Fprintf(&b, "  stop: %s", fmtCounts(s.StopReasons))
		}
		b.WriteString("\n")
	}
	if r.HumanOutcomes != nil {
		fmt.Fprintf(&b, "\nHuman outcomes\n  tagged_workflows=%d ", r.HumanOutcomes.TaggedWorkflows)
		formatHumanOutcomes(&b, *r.HumanOutcomes)
	}
	f := r.Refine
	fmt.Fprintf(&b, "\nRefine\n  total=%d converged=%d (%.1f%%) verify passed=%d failed=%d critic observations=%d\n",
		f.Total, f.Converged, f.ConvergenceRate*100, f.VerifyPassed, f.VerifyFailed, f.CriticObservations)
	b.WriteString("\nProviders\n")
	for _, p := range r.Providers {
		role := p.Role
		if role == "" {
			role = "-"
		}
		fmt.Fprintf(&b, "  %s %s/%s attempts=%d ok=%d (%.1f%%) p50=%dms p90=%dms tokens in/cached/out=%d/%d/%d cost=$%.4f est=$%.4f",
			role, p.Provider, p.Model, p.Attempts, p.OK, p.SuccessRate*100, p.P50MS, p.P90MS, p.InputTokens, p.CachedTokens, p.OutputTokens, p.CostUSD, p.EstimatedCostUSD)
		if len(p.ErrorCodes) > 0 {
			fmt.Fprintf(&b, "  errors: %s", fmtCounts(p.ErrorCodes))
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "  total reported cost=$%.4f  total estimated equivalent=$%.4f\n", r.TotalReportedCostUSD, r.TotalEstimatedCostUSD)
	if len(r.Decisions) > 0 {
		b.WriteString("\nDecisions\n")
		for _, d := range r.Decisions {
			name := d.Provider
			if d.Model != "" {
				name += "/" + d.Model
			}
			fmt.Fprintf(&b, "  %s %s calls=%d ok=%d timeouts=%d errors=%d invalid=%d p50=%dms p90=%dms tokens=%d cost=$%.4f",
				d.Hook, name, d.Calls, d.OK, d.Timeouts, d.Errors, d.Invalid, d.P50MS, d.P90MS, d.TotalTokens, d.CostUSD)
			if len(d.Actions) > 0 {
				fmt.Fprintf(&b, "  actions: %s", fmtCounts(d.Actions))
			}
			b.WriteByte('\n')
		}
	}
	if len(r.Phases) > 0 {
		b.WriteString("\nPhases\n")
		for _, p := range r.Phases {
			effort := p.Effort
			if effort == "" {
				effort = "-"
			}
			fmt.Fprintf(&b, "  %s effort=%s %s/%s attempts=%d ok=%d (%.1f%%) p50=%dms p90=%dms\n",
				p.Phase, effort, p.Provider, p.Model, p.Attempts, p.OK, p.SuccessRate*100, p.P50MS, p.P90MS)
		}
	}
	if len(r.Experiments) > 0 {
		b.WriteString("\nExperiments\n")
		for _, e := range r.Experiments {
			fmt.Fprintf(&b, "  %s arm=%s total=%d ok=%d (%.1f%%) converged=%d avg_rounds=%.1f p50=%dms cost=$%.4f est=$%.4f\n",
				e.ExperimentID, e.Arm, e.Total, e.OK, e.SuccessRate*100, e.Converged, e.AvgRounds, e.P50DurationMS, e.TotalReportedCostUSD, e.TotalEstimatedCostUSD)
		}
	}
	formatExperimentSummaries(&b, r.ExperimentSummaries)
	b.WriteString("\nTop exclusions\n")
	for _, e := range r.Exclusions {
		name := e.Provider
		if e.Model != "" {
			name += "/" + e.Model
		}
		fmt.Fprintf(&b, "  %s %s x%d\n", name, e.Reason, e.Count)
	}
	if len(r.ExecutionExclusions) > 0 {
		b.WriteString("\nExecution exclusions\n")
		for _, e := range r.ExecutionExclusions {
			name := e.Provider
			if e.Model != "" {
				name += "/" + e.Model
			}
			fmt.Fprintf(&b, "  %s %s x%d\n", name, e.Reason, e.Count)
		}
	}
	if len(r.PreflightExclusions) > 0 {
		b.WriteString("\nPreflight exclusions\n")
		for _, e := range r.PreflightExclusions {
			name := e.Provider
			if e.Model != "" {
				name += "/" + e.Model
			}
			fmt.Fprintf(&b, "  %s %s x%d\n", name, e.Reason, e.Count)
		}
	}
	return b.String()
}

package experiment

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// TokenTotals aggregates token usage.
type TokenTotals struct {
	Input     int64 `json:"input"`
	Cached    int64 `json:"cached"`
	Output    int64 `json:"output"`
	Reasoning int64 `json:"reasoning"`
}

// State is the persisted enrollment state of one experiment version.
type State struct {
	ExperimentID       string            `json:"experiment_id"`
	Version            int               `json:"version"`
	EnrolledByArm      map[string]int    `json:"enrolled_by_arm"`
	UniqueTasksByArm   map[string]int    `json:"unique_tasks_by_arm"`
	SeenTaskKeys       map[string]string `json:"seen_task_keys,omitempty"`
	IneligibleByReason map[string]int    `json:"ineligible_by_reason,omitempty"`
	NotifiedComplete   bool              `json:"notified_complete,omitempty"`
	CompletedReason    string            `json:"completed_reason,omitempty"`
}

// OutcomeRecord is one ledger line.
type OutcomeRecord struct {
	Timestamp             string                 `json:"timestamp"`
	WorkflowID            string                 `json:"workflow_id"`
	TaskKeyFP             string                 `json:"task_key_fp"`
	ExperimentID          string                 `json:"experiment_id"`
	Version               int                    `json:"version"`
	Arm                   string                 `json:"arm"`
	SelectionProbability  float64                `json:"selection_probability"`
	IsRetry               bool                   `json:"is_retry,omitempty"`
	Subcommand            string                 `json:"subcommand"`
	OuterHarness          string                 `json:"outer_harness,omitempty"`
	ConfigHash            string                 `json:"config_hash,omitempty"`
	WorkspaceFP           string                 `json:"workspace_fp,omitempty"`
	DefaultBuilder        string                 `json:"default_builder,omitempty"`
	ClaudeAvailable       bool                   `json:"claude_available,omitempty"`
	VerifyConfigured      bool                   `json:"verify_configured"`
	OK                    bool                   `json:"ok"`
	StopReason            string                 `json:"stop_reason,omitempty"`
	ErrorCode             string                 `json:"error_code,omitempty"`
	Degraded              bool                   `json:"degraded,omitempty"`
	Attempts              int                    `json:"attempts"`
	Rounds                int                    `json:"rounds"`
	SelfRepairs           int                    `json:"self_repairs,omitempty"`
	FirstPassVerifyPassed *bool                  `json:"first_pass_verify_passed,omitempty"`
	DurationMS            int64                  `json:"duration_ms"`
	RealizedBuilder       string                 `json:"realized_builder,omitempty"`
	RealizedBuilderModel  string                 `json:"realized_builder_model,omitempty"`
	RealizedCritic        string                 `json:"realized_critic,omitempty"`
	RealizedCriticModel   string                 `json:"realized_critic_model,omitempty"`
	TreatmentDelivered    bool                   `json:"treatment_delivered"`
	DeviationReason       string                 `json:"deviation_reason,omitempty"`
	ReportedCostUSD       float64                `json:"reported_cost_usd,omitempty"`
	EstimatedCostUSD      float64                `json:"estimated_cost_usd,omitempty"`
	EstimatedCostComplete bool                   `json:"estimated_cost_complete"`
	QuotaCooldowns        int                    `json:"quota_cooldowns,omitempty"`
	ProviderTokens        map[string]TokenTotals `json:"provider_tokens,omitempty"`
	PricingVersion        string                 `json:"pricing_version,omitempty"`
}

// Store persists experiment state and outcome ledgers under Dir.
type Store struct {
	Dir string
}

func (s Store) paths(id string, version int) (lock, state, ledger string, err error) {
	if id == "" || strings.ContainsAny(id, "/\\") {
		return "", "", "", fmt.Errorf("invalid experiment id %q", id)
	}
	if version < 1 {
		return "", "", "", fmt.Errorf("invalid experiment version %d", version)
	}
	b := filepath.Join(s.Dir, fmt.Sprintf("%s-v%d", id, version))
	return b + ".lock", b + ".state.json", b + ".jsonl", nil
}

func loadState(path, id string, version int) (State, error) {
	var st State
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return State{}, fmt.Errorf("read experiment state: %w", err)
		}
	} else if err := json.Unmarshal(data, &st); err != nil {
		return State{}, fmt.Errorf("parse experiment state: %w", err)
	}
	st.ExperimentID, st.Version = id, version
	if st.EnrolledByArm == nil {
		st.EnrolledByArm = map[string]int{}
	}
	if st.UniqueTasksByArm == nil {
		st.UniqueTasksByArm = map[string]int{}
	}
	if st.SeenTaskKeys == nil {
		st.SeenTaskKeys = map[string]string{}
	}
	if st.IneligibleByReason == nil {
		st.IneligibleByReason = map[string]int{}
	}
	return st, nil
}

func saveState(path string, st State) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal experiment state: %w", err)
	}
	return writeFileAtomic(path, append(data, '\n'))
}

// TryEnroll attempts to enroll a task into the experiment.
func (s Store) TryEnroll(ctx context.Context, active ActiveExperiment, taskKey, proposedArm string, now time.Time) (enrolled bool, assignedArm string, isRetry bool, skipReason string, completionNotice string, err error) {
	lock, statePath, _, err := s.paths(active.ID, active.Version)
	if err != nil {
		return false, "", false, "", "", err
	}
	spec, ok := Lookup(active.ID)
	if !ok {
		return false, "", false, "", "", fmt.Errorf("unknown experiment id %q", active.ID)
	}
	err = withFileLock(ctx, lock, func() error {
		st, err := loadState(statePath, active.ID, active.Version)
		if err != nil {
			return err
		}
		if taskKey != "" {
			if prev, exists := st.SeenTaskKeys[taskKey]; exists {
				st.EnrolledByArm[prev]++
				if err := saveState(statePath, st); err != nil {
					return err
				}
				enrolled, assignedArm, isRetry = true, prev, true
				return nil
			}
		}
		reason := ""
		if active.IsExpired(now) {
			reason = "expired"
		} else if active.TargetPerArm > 0 && len(spec.Arms) > 0 {
			all := true
			for _, a := range spec.Arms {
				if st.UniqueTasksByArm[a] < active.TargetPerArm {
					all = false
					break
				}
			}
			if all {
				reason = "target_reached"
			}
		}
		if reason != "" {
			skipReason = reason
			if !st.NotifiedComplete {
				st.NotifiedComplete = true
				st.CompletedReason = reason
				if err := saveState(statePath, st); err != nil {
					return err
				}
				completionNotice = fmt.Sprintf("experiment %s v%d complete: %s", active.ID, active.Version, reason)
			}
			return nil
		}
		if active.TargetPerArm > 0 && st.UniqueTasksByArm[proposedArm] >= active.TargetPerArm {
			st.IneligibleByReason["arm_capped"]++
			skipReason = "arm_capped"
			return saveState(statePath, st)
		}
		if taskKey != "" {
			st.SeenTaskKeys[taskKey] = proposedArm
		}
		st.EnrolledByArm[proposedArm]++
		st.UniqueTasksByArm[proposedArm]++
		if err := saveState(statePath, st); err != nil {
			return err
		}
		enrolled, assignedArm = true, proposedArm
		return nil
	})
	if err != nil {
		return false, "", false, "", "", err
	}
	return enrolled, assignedArm, isRetry, skipReason, completionNotice, nil
}

// RecordIneligible increments the ineligible counter for reason.
func (s Store) RecordIneligible(ctx context.Context, active ActiveExperiment, reason string) error {
	lock, statePath, _, err := s.paths(active.ID, active.Version)
	if err != nil {
		return err
	}
	return withFileLock(ctx, lock, func() error {
		st, err := loadState(statePath, active.ID, active.Version)
		if err != nil {
			return err
		}
		st.IneligibleByReason[reason]++
		return saveState(statePath, st)
	})
}

// AppendOutcome appends rec to the experiment ledger.
func (s Store) AppendOutcome(ctx context.Context, rec OutcomeRecord) error {
	lock, _, ledger, err := s.paths(rec.ExperimentID, rec.Version)
	if err != nil {
		return err
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal outcome record: %w", err)
	}
	line = append(line, '\n')
	return withFileLock(ctx, lock, func() error {
		f, err := os.OpenFile(ledger, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("open outcome ledger: %w", err)
		}
		if _, err := f.Write(line); err != nil {
			_ = f.Close()
			return fmt.Errorf("write outcome record: %w", err)
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("close outcome ledger: %w", err)
		}
		return nil
	})
}

// ReadState returns the persisted state; a missing file yields a zero State.
func (s Store) ReadState(id string, version int) (State, error) {
	_, statePath, _, err := s.paths(id, version)
	if err != nil {
		return State{}, err
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return State{}, nil
		}
		return State{}, fmt.Errorf("read experiment state: %w", err)
	}
	var st State
	if err := json.Unmarshal(data, &st); err != nil {
		return State{}, fmt.Errorf("parse experiment state: %w", err)
	}
	return st, nil
}

// ReadOutcomes returns all ledger records; a missing file yields nil.
func (s Store) ReadOutcomes(id string, version int) ([]OutcomeRecord, error) {
	_, _, ledger, err := s.paths(id, version)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(ledger)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("open outcome ledger: %w", err)
	}
	defer f.Close()
	var out []OutcomeRecord
	r := bufio.NewReader(f)
	for {
		line, rerr := r.ReadBytes('\n')
		if t := strings.TrimSpace(string(line)); t != "" {
			var rec OutcomeRecord
			if err := json.Unmarshal([]byte(t), &rec); err != nil {
				return nil, fmt.Errorf("parse outcome record: %w", err)
			}
			out = append(out, rec)
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return nil, fmt.Errorf("read outcome ledger: %w", rerr)
		}
	}
	return out, nil
}

// ListLedgers returns sorted paths of ledger files in Dir.
func (s Store) ListLedgers() ([]string, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read store dir: %w", err)
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jsonl") {
			out = append(out, filepath.Join(s.Dir, e.Name()))
		}
	}
	sort.Strings(out)
	return out, nil
}

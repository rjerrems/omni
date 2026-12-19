// Package eval implements the omni-eval benchmark manifest loader,
// isolated git-archive sandbox, and arm executors.
package eval

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Manifest defines a versioned suite of evaluation tasks.
type Manifest struct {
	Version int    `json:"version"`
	Tasks   []Task `json:"tasks"`
}

// HoldoutFile maps a holdout source file under the manifest directory to a
// workspace-relative destination injected after an arm finishes.
type HoldoutFile struct {
	Path   string `json:"path"`
	Source string `json:"source"`
}

// ExpectedDefect describes a defect expected to be flagged on a T3 review task.
type ExpectedDefect struct {
	ID          string   `json:"id"`
	File        string   `json:"file"`
	Keywords    []string `json:"keywords"`
	Description string   `json:"description,omitempty"`
	MinSeverity string   `json:"min_severity,omitempty"`
}

// ChecklistItem defines a deterministic grading criterion for T5 research tasks.
type ChecklistItem struct {
	ID           string   `json:"id"`
	Description  string   `json:"description"`
	MustMatch    []string `json:"must_match,omitempty"`
	MustNotMatch []string `json:"must_not_match,omitempty"`
}

// Task describes a single benchmark task across tracks T1, T2, T3, or T5.
type Task struct {
	ID              string           `json:"id"`
	Track           string           `json:"track"`
	Description     string           `json:"description,omitempty"`
	Repo            string           `json:"repo,omitempty"`
	BaseSHA         string           `json:"base_sha,omitempty"`
	ReferenceSHA    string           `json:"reference_sha,omitempty"`
	ReviewPatch     string           `json:"review_patch,omitempty"`
	PrewarmCmd      string           `json:"prewarm_cmd,omitempty"`
	Prompt          string           `json:"prompt"`
	VisibleVerify   []string         `json:"visible_verify,omitempty"`
	HoldoutFiles    []HoldoutFile    `json:"holdout_files,omitempty"`
	HoldoutVerify   []string         `json:"holdout_verify,omitempty"`
	AllowedPaths    []string         `json:"allowed_paths,omitempty"`
	MinSeverity     string           `json:"min_severity,omitempty"`
	Clean           bool             `json:"clean,omitempty"`
	ExpectedDefects []ExpectedDefect `json:"expected_defects,omitempty"`
	Checklist       []ChecklistItem  `json:"checklist,omitempty"`
	AsOf            string           `json:"as_of,omitempty"`
	UsedForTuning   bool             `json:"used_for_tuning,omitempty"`
	Tier            string           `json:"tier,omitempty"`
	TimeoutSeconds  int              `json:"timeout_seconds,omitempty"`
}

// LoadManifest reads, parses, and validates a manifest JSON file, returning
// the parsed manifest and the resolved absolute manifest base directory.
func LoadManifest(path string) (Manifest, string, error) {
	if strings.TrimSpace(path) == "" {
		return Manifest{}, "", fmt.Errorf("manifest path is required")
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("resolve manifest path: %w", err)
	}
	data, err := os.ReadFile(absPath)
	if err != nil {
		return Manifest{}, "", fmt.Errorf("read manifest: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return Manifest{}, "", fmt.Errorf("parse manifest json: %w", err)
	}
	if err := validateManifest(&m); err != nil {
		return Manifest{}, "", err
	}
	return m, filepath.Dir(absPath), nil
}

func validateManifest(m *Manifest) error {
	seen := make(map[string]bool, len(m.Tasks))
	for i := range m.Tasks {
		t := &m.Tasks[i]
		id := strings.TrimSpace(t.ID)
		if id == "" {
			return fmt.Errorf("task at index %d has empty id", i)
		}
		if seen[id] {
			return fmt.Errorf("duplicate task id %q", id)
		}
		seen[id] = true

		if strings.TrimSpace(t.Prompt) == "" {
			return fmt.Errorf("task %q: prompt is required", id)
		}
		if t.MinSeverity != "" {
			if _, ok := severityRanks[t.MinSeverity]; !ok {
				return fmt.Errorf("task %q: invalid min_severity %q", id, t.MinSeverity)
			}
		}
		switch t.Tier {
		case "", "fast", "balanced", "deep":
		default:
			return fmt.Errorf("task %q: invalid tier %q", id, t.Tier)
		}
		if t.TimeoutSeconds < 0 {
			return fmt.Errorf("task %q: timeout_seconds must be non-negative", id)
		}
		for j, defect := range t.ExpectedDefects {
			if strings.TrimSpace(defect.ID) == "" {
				return fmt.Errorf("task %q: expected_defects[%d] requires id", id, j)
			}
			if defect.MinSeverity != "" {
				if _, ok := severityRanks[defect.MinSeverity]; !ok {
					return fmt.Errorf("task %q: expected_defects[%d] has invalid min_severity %q", id, j, defect.MinSeverity)
				}
			}
		}
		for j, item := range t.Checklist {
			if strings.TrimSpace(item.ID) == "" {
				return fmt.Errorf("task %q: checklist[%d] requires id", id, j)
			}
		}
		for j, hf := range t.HoldoutFiles {
			if strings.TrimSpace(hf.Path) == "" || strings.TrimSpace(hf.Source) == "" {
				return fmt.Errorf("task %q: holdout_files[%d] requires path and source", id, j)
			}
		}

		switch t.Track {
		case "T1", "T2":
			if strings.TrimSpace(t.Repo) == "" {
				return fmt.Errorf("task %q (%s): repo is required", id, t.Track)
			}
			if strings.TrimSpace(t.BaseSHA) == "" {
				return fmt.Errorf("task %q (%s): base_sha is required", id, t.Track)
			}
			if len(t.HoldoutVerify) == 0 {
				return fmt.Errorf("task %q (%s): holdout_verify is required", id, t.Track)
			}
			for j, cmd := range t.HoldoutVerify {
				if strings.TrimSpace(cmd) == "" {
					return fmt.Errorf("task %q (%s): holdout_verify[%d] cannot be blank", id, t.Track, j)
				}
			}
		case "T3":
			if strings.TrimSpace(t.Repo) == "" {
				return fmt.Errorf("task %q (T3): repo is required", id)
			}
			if strings.TrimSpace(t.BaseSHA) == "" {
				return fmt.Errorf("task %q (T3): base_sha is required", id)
			}
			if t.Clean && len(t.ExpectedDefects) > 0 {
				return fmt.Errorf("task %q (T3): clean cannot be true when expected_defects is non-empty", id)
			}
			if !t.Clean && len(t.ExpectedDefects) == 0 {
				return fmt.Errorf("task %q (T3): requires clean=true or expected_defects", id)
			}
			if t.MinSeverity == "" {
				t.MinSeverity = "medium"
			}
		case "T5":
			// Prompt already validated above.
		default:
			return fmt.Errorf("task %q: invalid track %q", id, t.Track)
		}
	}
	return nil
}

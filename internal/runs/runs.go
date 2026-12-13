// Package runs persists and formats omni execution records.
package runs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/paths"
)

var runIDPattern = regexp.MustCompile(`^\d{8}T\d{6}\.\d{6}Z-[a-z0-9_-]+-[0-9a-f]{6}$`)

// readRunFile reads a regular file without following symlinks or blocking on FIFOs.
func readRunFile(path string) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	return io.ReadAll(f)
}

const defaultMaxKeep = 50

// Record is a persisted execution envelope stored in the managed run directory.
type Record struct {
	RunID      string          `json:"run_id"`
	WorkflowID string          `json:"workflow_id,omitempty"`
	Command    string          `json:"command"`
	CreatedAt  time.Time       `json:"created_at"`
	Cwd        string          `json:"cwd,omitempty"`
	OK         bool            `json:"ok"`
	ReturnCode int             `json:"returncode"`
	StopReason string          `json:"stop_reason,omitempty"`
	DurationS  float64         `json:"duration_s,omitempty"`
	TokensUsed int             `json:"tokens_used,omitempty"`
	Degraded   bool            `json:"degraded,omitempty"`
	Payload    json.RawMessage `json:"payload,omitempty"`
}

// Store manages persisted run records on disk.
type Store struct {
	Dir     string
	MaxKeep int
}

// ResolveDir returns the run store directory, honoring OMNI_RUNS_DIR or
// AGENT_RUNNER_RUNS_DIR, or defaulting to a sibling "runs" directory next to
// quotaPath (or under paths.StateDir() when quotaPath is empty).
// During `go test` (`testing.Testing()`), it returns "" for empty quotaPath or
// the active/legacy state config directories unless OMNI_RUNS_DIR or
// AGENT_RUNNER_RUNS_DIR is explicitly set.
func ResolveDir(quotaPath string) string {
	if env := paths.FirstEnv("OMNI_RUNS_DIR", "AGENT_RUNNER_RUNS_DIR"); env != "" {
		switch strings.ToLower(env) {
		case "off", "none":
			return ""
		}
		return env
	}
	if testing.Testing() {
		if quotaPath == "" {
			return ""
		}
		runsDir := filepath.Join(filepath.Dir(quotaPath), "runs")
		if isProtectedRunsDir(runsDir) {
			return ""
		}
		return runsDir
	}
	if quotaPath != "" {
		return filepath.Join(filepath.Dir(quotaPath), "runs")
	}
	dir, err := paths.StateDir()
	if err != nil || dir == "" {
		return filepath.Join(os.TempDir(), "omni-runs")
	}
	return filepath.Join(dir, "runs")
}

func isProtectedRunsDir(runsDir string) bool {
	cleanRuns := filepath.Clean(runsDir)
	resolvedRuns := resolveDirForComparison(runsDir)
	for _, baseFn := range []func() (string, error){paths.StateDir, paths.LegacyStateDir} {
		base, err := baseFn()
		if err != nil || base == "" {
			continue
		}
		protectedRunsDir := filepath.Join(base, "runs")
		if cleanRuns == filepath.Clean(protectedRunsDir) ||
			resolvedRuns == resolveDirForComparison(protectedRunsDir) {
			return true
		}
	}
	return false
}

// resolveDirForComparison resolves symlinks through the nearest existing ancestor.
func resolveDirForComparison(dir string) string {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return filepath.Clean(dir)
	}
	resolved, err := filepath.EvalSymlinks(absolute)
	if err == nil {
		return resolved
	}
	parent := filepath.Dir(absolute)
	if errors.Is(err, os.ErrNotExist) && parent != absolute {
		return filepath.Join(resolveDirForComparison(parent), filepath.Base(absolute))
	}
	return absolute
}

// Save atomically persists a command's JSON payload and prunes old records.
func (s *Store) Save(ctx context.Context, command, cwd string, payload []byte) (Record, string, error) {
	return s.SaveWithWorkflowID(ctx, command, cwd, "", payload)
}

// SaveWithWorkflowID persists a run with its telemetry correlation identifier.
func (s *Store) SaveWithWorkflowID(ctx context.Context, command, cwd, workflowID string, payload []byte) (Record, string, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, "", err
	}
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return Record{}, "", fmt.Errorf("run store directory is required")
	}
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return Record{}, "", fmt.Errorf("create run store directory: %w", err)
	}

	now := time.Now().UTC()
	runID := fmt.Sprintf("%s-%s-%s", now.Format("20060102T150405.000000Z"), sanitizeSegment(command), randomHex(3))
	rec := Record{
		RunID:      runID,
		WorkflowID: workflowID,
		Command:    command,
		CreatedAt:  now,
		Cwd:        cwd,
		Payload:    append(json.RawMessage(nil), payload...),
	}
	populateSummary(&rec, payload)

	encoded, err := json.Marshal(rec)
	if err != nil {
		return Record{}, "", fmt.Errorf("encode run record: %w", err)
	}

	target := filepath.Join(s.Dir, runID+".json")
	if err := writeAtomic(target, encoded); err != nil {
		return Record{}, "", err
	}
	s.prune()
	return rec, target, nil
}

// Load retrieves a run record by ID, or the most recent record when idOrLast is "" or "last"/"latest".
func (s *Store) Load(ctx context.Context, idOrLast string) (Record, string, error) {
	if err := ctx.Err(); err != nil {
		return Record{}, "", err
	}
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return Record{}, "", fmt.Errorf("run store directory is required")
	}

	targetID := strings.TrimSpace(idOrLast)
	if targetID == "" || targetID == "last" || targetID == "latest" {
		names, err := s.sortedRunFiles()
		if err != nil {
			return Record{}, "", err
		}
		if len(names) == 0 {
			return Record{}, "", fmt.Errorf("no saved runs found in %s", s.Dir)
		}
		targetID = strings.TrimSuffix(names[0], ".json")
	}
	if !isValidRunID(targetID) {
		return Record{}, "", fmt.Errorf("invalid run id %q", idOrLast)
	}

	path := filepath.Join(s.Dir, targetID+".json")
	data, err := readRunFile(path)
	if err != nil {
		return Record{}, "", fmt.Errorf("read run %q: %w", targetID, err)
	}
	var rec Record
	if err := json.Unmarshal(data, &rec); err != nil {
		return Record{}, "", fmt.Errorf("decode run %q: %w", targetID, err)
	}
	return rec, path, nil
}

// List returns up to limit recent run records (without Payload) ordered newest first.
func (s *Store) List(ctx context.Context, limit int) ([]Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return nil, fmt.Errorf("run store directory is required")
	}
	if limit <= 0 {
		limit = 20
	}
	names, err := s.sortedRunFiles()
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Record{}, nil
		}
		return nil, err
	}
	if len(names) > limit {
		names = names[:limit]
	}
	out := make([]Record, 0, len(names))
	for _, name := range names {
		data, readErr := readRunFile(filepath.Join(s.Dir, name))
		if readErr != nil {
			continue
		}
		var rec Record
		if unmarshalErr := json.Unmarshal(data, &rec); unmarshalErr != nil {
			continue
		}
		rec.Payload = nil
		out = append(out, rec)
	}
	return out, nil
}

func (s *Store) sortedRunFiles() ([]string, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, fmt.Errorf("list run store: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || !runIDPattern.MatchString(strings.TrimSuffix(entry.Name(), ".json")) {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	return names, nil
}

func (s *Store) prune() {
	maxKeep := s.MaxKeep
	if maxKeep <= 0 {
		maxKeep = defaultMaxKeep
	}
	names, err := s.sortedRunFiles()
	if err != nil || len(names) <= maxKeep {
		return
	}
	for _, name := range names[maxKeep:] {
		_ = os.Remove(filepath.Join(s.Dir, name))
	}
}

func populateSummary(rec *Record, payload []byte) {
	var meta struct {
		OK          *bool   `json:"ok"`
		ReturnCode  *int    `json:"returncode"`
		StopReason  string  `json:"stop_reason"`
		DurationS   float64 `json:"duration_s"`
		TokensUsed  int     `json:"tokens_used"`
		TotalTokens *int    `json:"total_tokens"`
		Degraded    bool    `json:"degraded"`
		Error       string  `json:"error"`
	}
	if err := json.Unmarshal(payload, &meta); err != nil {
		return
	}
	if meta.OK != nil {
		rec.OK = *meta.OK
	} else if meta.ReturnCode == nil && meta.Error == "" {
		rec.OK = true
	}
	if meta.ReturnCode != nil {
		rec.ReturnCode = *meta.ReturnCode
	}
	rec.StopReason = meta.StopReason
	rec.DurationS = meta.DurationS
	if meta.TotalTokens != nil {
		rec.TokensUsed = *meta.TotalTokens
	} else {
		rec.TokensUsed = meta.TokensUsed
	}
	rec.Degraded = meta.Degraded
}

func writeAtomic(path string, data []byte) (err error) {
	file, err := os.CreateTemp(filepath.Dir(path), ".run-*")
	if err != nil {
		return fmt.Errorf("create temp run file: %w", err)
	}
	temp := file.Name()
	defer func() {
		if removeErr := os.Remove(temp); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove temp run file: %w", removeErr))
		}
	}()
	if _, err = file.Write(data); err != nil {
		return errors.Join(fmt.Errorf("write run file: %w", err), file.Close())
	}
	if err = file.Sync(); err != nil {
		return errors.Join(fmt.Errorf("sync run file: %w", err), file.Close())
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("close run file: %w", err)
	}
	if err = os.Rename(temp, path); err != nil {
		return fmt.Errorf("commit run file: %w", err)
	}
	return nil
}

func sanitizeSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "run"
	}
	return b.String()
}

func randomHex(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%06x", time.Now().UnixNano()&0xffffff)
	}
	return hex.EncodeToString(buf)
}

func isValidRunID(id string) bool {
	return runIDPattern.MatchString(id)
}

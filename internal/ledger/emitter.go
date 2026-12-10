// Package ledger appends per-attempt usage records to the local token ledger spool.
package ledger

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/provider"
)

// Event is one provider attempt, written as a single JSON line.
// ReturnCode holds the process exit code (or mapped cancellation code) for the attempt.
type Event struct {
	Timestamp       string                         `json:"timestamp"`
	Caller          string                         `json:"caller"`
	WorkflowID      string                         `json:"workflow_id,omitempty"`
	Subcommand      string                         `json:"subcommand,omitempty"`
	Role            string                         `json:"role,omitempty"`
	AttemptID       string                         `json:"attempt_id,omitempty"`
	PhaseID         string                         `json:"phase_id,omitempty"`
	Phase           string                         `json:"phase,omitempty"`
	Round           int                            `json:"round,omitempty"`
	Attempt         int                            `json:"attempt"`
	Provider        string                         `json:"provider"`
	Model           string                         `json:"model"`
	SessionID       string                         `json:"session_id,omitempty"`
	OK              bool                           `json:"ok"`
	ReturnCode      int                            `json:"return_code"`
	DurationSeconds float64                        `json:"duration_seconds"`
	TokensUsed      int                            `json:"tokens_used"`
	CostUSD         *float64                       `json:"cost_usd,omitempty"`
	TokenUsage      *provider.TokenUsage           `json:"token_usage,omitempty"`
	ModelUsage      map[string]provider.TokenUsage `json:"model_usage,omitempty"`
}

// Caller identifies this program in every event.
const Caller = "agent-runner"

// Emitter appends usage events as JSON lines to a configured spool file.
// When Path is empty, it resolves the target with DefaultPath.
type Emitter struct {
	Path string
	mu   sync.Mutex
}

var defaultEmitter = &Emitter{}

// DefaultPath resolves the spool file path, or returns "" when emission is
// disabled or not opted in. TOKEN_LEDGER_DISABLE=1 always overrides explicit
// paths. Under go test, the real home directory is never written unless
// TOKEN_LEDGER_EVENTS_PATH is set.
func DefaultPath() string {
	return defaultPath(testing.Testing())
}

func defaultPath(isTest bool) string {
	if os.Getenv("TOKEN_LEDGER_DISABLE") == "1" {
		return ""
	}
	if explicit := os.Getenv("TOKEN_LEDGER_EVENTS_PATH"); explicit != "" {
		return explicit
	}
	if isTest {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	dir := filepath.Join(home, ".local", "share", "token-ledger")
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return ""
	}
	return filepath.Join(dir, "events.jsonl")
}

// Emit appends event to the emitter's target file, or to DefaultPath when Path
// is empty. It is safe for concurrent use within a process.
func (e *Emitter) Emit(event Event) error {
	if os.Getenv("TOKEN_LEDGER_DISABLE") == "1" {
		return nil
	}
	target := e.Path
	if target == "" {
		target = DefaultPath()
	}
	if target == "" {
		return nil
	}
	if event.Timestamp == "" {
		event.Timestamp = time.Now().UTC().Format(time.RFC3339Nano)
	}
	if event.Caller == "" {
		event.Caller = Caller
	}
	data, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal ledger event: %w", err)
	}
	data = append(data, '\n')
	e.mu.Lock()
	defer e.mu.Unlock()
	if err = os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return fmt.Errorf("create ledger directory: %w", err)
	}
	f, err := os.OpenFile(target, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open ledger file: %w", err)
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write ledger event: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close ledger file: %w", closeErr)
	}
	return nil
}

// Emit appends event to the default ledger spool. It is best-effort: a failure
// is returned for callers that care; callers may treat failures as non-fatal warnings.
func Emit(event Event) error {
	return defaultEmitter.Emit(event)
}

// Package quota classifies provider failures and persists cooldown state.
package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/rjerrems/omni/internal/paths"
)

// Entry records a provider or model cooldown and consecutive failure count.
type Entry struct {
	Class    ErrorClass `json:"error_class"`
	Until    time.Time  `json:"until"`
	Failures int        `json:"failures"`
	Active   bool       `json:"active,omitempty"`
}

// Affinity records a sticky model preference for a prompt prefix.
type Affinity struct {
	Model string    `json:"model"`
	Until time.Time `json:"until"`
}

// Window records a provider's observed utilization for a rate-limit window.
type Window struct {
	Utilization float64   `json:"utilization"`
	ResetsAt    time.Time `json:"resets_at"`
	UpdatedAt   time.Time `json:"updated_at"`
	Status      string    `json:"status,omitempty"`
}

func (w Window) validAt(now time.Time) bool {
	return w.ResetsAt.After(now) && w.Utilization >= 0 && !math.IsNaN(w.Utilization) && !math.IsInf(w.Utilization, 0)
}

func normalizeWindowKey(key string) string {
	return strings.ToLower(strings.TrimSpace(key))
}

// State holds the persisted cooldown entries, prefix affinities, and rate-limit windows.
type State struct {
	Entries  map[string]Entry             `json:"entries"`
	Prefixes map[string]Affinity          `json:"prefixes"`
	Windows  map[string]map[string]Window `json:"windows,omitempty"`
}

// Transition describes a circuit state change observed while mutating the store.
type Transition struct {
	Transition string // opened, extended, cleared, reset
	CircuitKey string
	PrevClass  ErrorClass
	NewClass   ErrorClass
	Failures   int
	Cooldown   time.Duration
	UntilUnix  int64
}

// Store persists quota State to a JSON file guarded by an advisory file lock.
type Store struct {
	Path string
	// OnTransition, if set, is invoked after the store lock is released for
	// each circuit transition.
	OnTransition func(Transition)
	// beforeTransaction is an optional test hook invoked in transaction right
	// before acquiring LOCK_EX and reading state.
	beforeTransaction func()
}

func (s *Store) emit(ts []Transition) {
	if s == nil || s.OnTransition == nil {
		return
	}
	for _, t := range ts {
		s.OnTransition(t)
	}
}

// DefaultPath returns the default quota ledger path under the resolved state directory.
func DefaultPath(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	dir, err := paths.StateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "quota.json"), nil
}

func (s *Store) validatePath() error {
	if s == nil || s.Path == "" {
		return fmt.Errorf("quota store path is required")
	}
	return nil
}

func acquireLock(ctx context.Context, lockPath string, how int) (*os.File, error) {
	fd, err := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	lock := os.NewFile(uintptr(fd), lockPath)
	if how == syscall.LOCK_EX {
		if err = lock.Chmod(0600); err != nil {
			return nil, errors.Join(err, lock.Close())
		}
	}
	for {
		err = syscall.Flock(fd, how|syscall.LOCK_NB)
		if err == nil {
			return lock, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return nil, errors.Join(err, lock.Close())
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, errors.Join(ctx.Err(), lock.Close())
		case <-timer.C:
		}
	}
}

// transaction holds a separate lock inode across atomic replacement of the
// ledger, so concurrent processes cannot accidentally lock different versions.
func (s *Store) transaction(ctx context.Context, update func(*State) error) (state State, err error) {
	state = State{Entries: map[string]Entry{}, Prefixes: map[string]Affinity{}}
	if err = s.validatePath(); err != nil {
		return state, err
	}
	if err = ctx.Err(); err != nil {
		return state, err
	}
	if err = os.MkdirAll(filepath.Dir(s.Path), 0700); err != nil {
		return state, err
	}
	if s.beforeTransaction != nil {
		s.beforeTransaction()
	}
	lock, err := acquireLock(ctx, s.Path+".lock", syscall.LOCK_EX)
	if err != nil {
		return state, err
	}
	defer func() {
		err = errors.Join(err, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN), lock.Close())
	}()
	data, err := os.ReadFile(s.Path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return state, err
	}
	if err == nil {
		if err = json.Unmarshal(data, &state); err != nil {
			return state, fmt.Errorf("decode quota ledger: %w", err)
		}
		if err = os.Chmod(s.Path, 0600); err != nil {
			return state, err
		}
	}
	if state.Entries == nil {
		state.Entries = map[string]Entry{}
	}
	if state.Prefixes == nil {
		state.Prefixes = map[string]Affinity{}
	}
	if update == nil {
		return state, nil
	}
	if err = update(&state); err != nil {
		return state, err
	}
	if err = ctx.Err(); err != nil {
		return state, err
	}
	data, err = json.MarshalIndent(state, "", "  ")
	if err != nil {
		return state, err
	}
	f, err := os.CreateTemp(filepath.Dir(s.Path), ".quota-*.json")
	if err != nil {
		return state, err
	}
	defer func() {
		removeErr := os.Remove(f.Name())
		if !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()
	if _, err = f.Write(data); err != nil {
		return state, errors.Join(err, f.Close())
	}
	if err = f.Sync(); err != nil {
		return state, errors.Join(err, f.Close())
	}
	if err = f.Close(); err != nil {
		return state, err
	}
	if err = os.Rename(f.Name(), s.Path); err != nil {
		return state, err
	}
	return state, nil
}

// Snapshot reads the current quota state under a shared lock without modifying
// the ledger file. Missing files return an empty initialized State.
func (s *Store) Snapshot(ctx context.Context) (state State, err error) {
	state = State{Entries: map[string]Entry{}, Prefixes: map[string]Affinity{}}
	if err = s.validatePath(); err != nil {
		return state, err
	}
	if err = ctx.Err(); err != nil {
		return state, err
	}
	if err = os.MkdirAll(filepath.Dir(s.Path), 0700); err != nil {
		return state, err
	}
	lock, err := acquireLock(ctx, s.Path+".lock", syscall.LOCK_SH)
	if err != nil {
		return state, err
	}
	defer func() {
		err = errors.Join(err, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN), lock.Close())
	}()
	data, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if err = json.Unmarshal(data, &state); err != nil {
		return state, fmt.Errorf("decode quota ledger: %w", err)
	}
	if state.Entries == nil {
		state.Entries = map[string]Entry{}
	}
	if state.Prefixes == nil {
		state.Prefixes = map[string]Affinity{}
	}
	return state, nil
}

// Reset clears all cooldown entries, prefix affinities, and rate-limit windows in the store.
func (s *Store) Reset(ctx context.Context) error {
	var ts []Transition
	_, err := s.transaction(ctx, func(state *State) error {
		ts = ts[:0]
		keys := make([]string, 0, len(state.Entries))
		for k := range state.Entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			e := state.Entries[k]
			ts = append(ts, Transition{Transition: "reset", CircuitKey: k, PrevClass: e.Class, Failures: e.Failures})
		}
		state.Entries = map[string]Entry{}
		state.Prefixes = map[string]Affinity{}
		state.Windows = nil
		return nil
	})
	if err == nil {
		s.emit(ts)
	}
	return err
}

// RecordWindows stores current observations and prunes expired windows for provider.
func (s *Store) RecordWindows(ctx context.Context, provider string, windows map[string]Window, now time.Time) error {
	if err := s.validatePath(); err != nil {
		return err
	}
	provider = normalizeWindowKey(provider)
	if provider == "" {
		return nil
	}
	valid := make(map[string]Window)
	for name, w := range windows {
		name = normalizeWindowKey(name)
		if name != "" && w.validAt(now) {
			w.UpdatedAt = now
			w.ResetsAt = w.ResetsAt.UTC()
			valid[name] = w
		}
	}
	if len(valid) == 0 {
		return nil
	}
	_, err := s.transaction(ctx, func(state *State) error {
		if state.Windows == nil {
			state.Windows = make(map[string]map[string]Window)
		}
		existing := state.Windows[provider]
		if existing == nil {
			existing = make(map[string]Window)
			state.Windows[provider] = existing
		}
		for name, w := range existing {
			if !w.ResetsAt.After(now) {
				delete(existing, name)
			}
		}
		for name, w := range valid {
			if previous, ok := existing[name]; ok {
				if previous.UpdatedAt.After(now) ||
					(previous.Utilization > w.Utilization && !w.ResetsAt.After(previous.ResetsAt)) {
					continue
				}
			}
			existing[name] = w
		}
		for key, windows := range state.Windows {
			if len(windows) == 0 {
				delete(state.Windows, key)
			}
		}
		if len(state.Windows) == 0 {
			state.Windows = nil
		}
		return nil
	})
	return err
}

// Record logs a provider or model failure and computes its cooldown expiry.
func (s *Store) Record(ctx context.Context, provider, model string, class ErrorClass, message string, now time.Time) error {
	if err := s.validatePath(); err != nil {
		return err
	}
	if class == ContractError {
		return nil
	}
	var ts []Transition
	_, err := s.transaction(ctx, func(state *State) error {
		ts = ts[:0]
		reset, ok := ParseReset(message, now)
		if class == TransientExecError && ok && reset.Sub(now) > 5*time.Minute {
			class = QuotaExhausted
		}
		key := provider + "/" + model
		if class == QuotaExhausted || class == AuthOrBinaryError {
			key = provider + "/*"
		}
		entry, existed := state.Entries[key]
		if class == AdapterError || class == TransientExecError {
			if entry.Until.After(now) && (entry.Class == RateLimited || entry.Class == QuotaExhausted || entry.Class == AuthOrBinaryError) {
				return nil
			}
		}
		entry.Class, entry.Failures = class, entry.Failures+1
		if !ok || !reset.After(now) {
			delay := time.Minute
			switch class {
			case QuotaExhausted:
				delay = time.Hour
			case AuthOrBinaryError:
				if entry.Failures <= 1 {
					delay = 5 * time.Minute
				} else {
					shift := min(entry.Failures-1, 9)
					delay = min(5*time.Minute*(1<<shift), maxCooldown)
				}
			case TransientExecError:
				delay = 10 * time.Second
			}
			reset = now.Add(delay)
		}
		kind := "opened"
		if existed && entry.Until.After(now) {
			kind = "extended"
		}
		prev := state.Entries[key].Class
		entry.Until = reset
		state.Entries[key] = entry
		ts = append(ts, Transition{Transition: kind, CircuitKey: key, PrevClass: prev, NewClass: class, Failures: entry.Failures, Cooldown: reset.Sub(now), UntilUnix: reset.Unix()})
		return nil
	})
	if err == nil {
		s.emit(ts)
	}
	return err
}

// Success clears any active cooldown for provider/model and records prefix affinity when applicable.
func (s *Store) Success(ctx context.Context, provider, model, prefix string, now time.Time) error {
	var ts []Transition
	_, err := s.transaction(ctx, func(state *State) error {
		ts = ts[:0]
		for _, key := range []string{provider + "/" + model, provider + "/*"} {
			if e, ok := state.Entries[key]; ok {
				ts = append(ts, Transition{Transition: "cleared", CircuitKey: key, PrevClass: e.Class, Failures: e.Failures})
				delete(state.Entries, key)
			}
		}
		for key, affinity := range state.Prefixes {
			if !affinity.Until.After(now) {
				delete(state.Prefixes, key)
			}
		}
		if (provider == "claude" || provider == "codex") && prefix != "" {
			state.Prefixes[provider+":"+prefix] = Affinity{Model: model, Until: now.Add(5 * time.Minute)}
		}
		return nil
	})
	if err == nil {
		s.emit(ts)
	}
	return err
}

// Blocked reports whether provider or provider/model has an active cooldown at now.
func (s State) Blocked(provider, model string, now time.Time) bool {
	return s.Entries[provider+"/*"].Until.After(now) || s.Entries[provider+"/"+model].Until.After(now)
}

// WindowUtilization returns the observed utilization of an unexpired window.
func (s State) WindowUtilization(provider, windowName string, now time.Time) (float64, bool) {
	w, ok := s.Windows[normalizeWindowKey(provider)][normalizeWindowKey(windowName)]
	if !ok || !w.validAt(now) {
		return 0, false
	}
	return w.Utilization, true
}

// WithActive returns a copy of s with each entry's Active field populated
// relative to now and only valid, unexpired windows.
func (s State) WithActive(now time.Time) State {
	out := State{
		Entries:  make(map[string]Entry, len(s.Entries)),
		Prefixes: make(map[string]Affinity, len(s.Prefixes)),
	}
	for k, e := range s.Entries {
		e.Active = e.Until.After(now)
		out.Entries[k] = e
	}
	for k, p := range s.Prefixes {
		out.Prefixes[k] = p
	}
	for provider, windows := range s.Windows {
		active := make(map[string]Window)
		for name, w := range windows {
			if w.validAt(now) {
				active[name] = w
			}
		}
		if len(active) == 0 {
			continue
		}
		if out.Windows == nil {
			out.Windows = make(map[string]map[string]Window, len(s.Windows))
		}
		out.Windows[provider] = active
	}
	return out
}

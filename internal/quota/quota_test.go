package quota

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestClassify(t *testing.T) {
	for _, tc := range []struct {
		name, message string
		code          int
		want          ErrorClass
	}{
		{"usage limit", "You've hit your limit · resets 3pm", 1, QuotaExhausted},
		{"hit your limit 2pm", "You've hit your limit · resets 2pm", 1, QuotaExhausted},
		{"limit reached", "limit reached", 1, QuotaExhausted},
		{"out of usage", "out of usage", 1, QuotaExhausted},
		{"out of extra usage", "out of extra usage", 1, QuotaExhausted},
		{"5-hour limit", "5-hour limit", 1, QuotaExhausted},
		{"weekly limit", "weekly limit", 1, QuotaExhausted},
		{"reached your usage limit", "reached your usage limit", 1, QuotaExhausted},
		{"structured quota", `{"error":{"code":"insufficient_quota"}}`, 1, QuotaExhausted},
		{"http rate limit", "HTTP 429 too many requests", 1, RateLimited},
		{"versioned http rate limit", "HTTP/1.1 429", 1, RateLimited},
		{"retry header", "Retry-After: 10", 1, RateLimited},
		{"authentication", "authentication failed", 1, AuthOrBinaryError},
		{"oauth session expired", "Failed to authenticate: OAuth session expired and could not be refreshed", 1, AuthOrBinaryError},
		{"http unauthorized", "HTTP 401", 1, AuthOrBinaryError},
		{"http forbidden", "HTTP/2 403", 1, AuthOrBinaryError},
		{"missing binary", "missing", 127, AuthOrBinaryError},
		{"invalid schema", "invalid schema", 1, ContractError},
		{"unexpected argument", "error: unexpected argument '--web-search' found", 2, AdapterError},
		{"unknown flag", "unknown flag: --mode", 2, AdapterError},
		{"undefined go flag", "flag provided but not defined: -x", 2, AdapterError},
		{"connection reset", "connection reset", 1, TransientExecError},
		{"uuid contains rate code", "session id: b3d429af-1429-4c00-a429-0123456789ab", 1, TransientExecError},
		{"uuid contains auth codes", "session id: b3d401af-1403-4c00-a401-0123456789ab", 1, TransientExecError},
		{"memory exhaustion", "memory exhausted", 1, TransientExecError},
		{"bare code", "request id 429", 1, TransientExecError},
		{"status suffix", "HTTP 4290", 1, TransientExecError},
		{"old quota diagnostic", "quota exhausted\n" + strings.Repeat("x", 2048) + "\nconnection reset", 1, TransientExecError},
		{"quota in tail", strings.Repeat("x", 2048) + "\nquota exceeded", 1, QuotaExhausted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Classify(tc.message, tc.code); got != tc.want {
				t.Errorf("Classify(%q, %d) = %s, want %s", tc.message, tc.code, got, tc.want)
			}
		})
	}
}

func TestParseReset(t *testing.T) {
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, message string
		want          time.Time
		ok            bool
	}{
		{"clock", "resets 2pm", now.Add(time.Hour), true},
		{"next day", "resets 12:30pm", now.Add(23*time.Hour + 30*time.Minute), true},
		{"retry seconds", "Retry-After: 90", now.Add(90 * time.Second), true},
		{"fractional seconds", `{"retry_after":2.5}`, now.Add(2500 * time.Millisecond), true},
		{"timezone", "resets at 2pm (UTC)", now.Add(time.Hour), true},
		{"timestamp", "reset 2026-10-24T14:00:00Z", now.Add(time.Hour), true},
		{"until timestamp", "until 2026-10-24T14:00:00Z", now.Add(time.Hour), true},
		{"retry timestamp", "retry at 2026-10-24T14:00:00Z", now.Add(time.Hour), true},
		{"past timestamp", "reset 2026-10-24T12:00:00Z", now.Add(-time.Hour), true},
		{"bare log timestamp", "2026-10-24T12:00:00Z quota exhausted", time.Time{}, false},
		{"unrelated timestamp", "created at 2026-10-24T14:00:00Z", time.Time{}, false},
		{"retry capped", "Retry-After: 99999999999999999999", now.Add(24 * time.Hour), true},
		{"timestamp capped", "reset 2099-01-01T00:00:00Z", now.Add(24 * time.Hour), true},
		{"exact maximum", "Retry-After: 86400", now.Add(24 * time.Hour), true},
		{"missing", "nothing", time.Time{}, false},
		{"invalid hour", "resets 25pm", time.Time{}, false},
		{"invalid minute", "resets 2:99pm", time.Time{}, false},
		{"negative retry", "Retry-After: -10", time.Time{}, false},
		{"invalid timezone", "resets 2pm (Not/AZone)", time.Time{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ParseReset(tc.message, now)
			if ok != tc.ok || !got.Equal(tc.want) {
				t.Errorf("ParseReset(%q) = %s, %v; want %s, %v", tc.message, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestCooldownDefaultsAndBounds(t *testing.T) {
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, message string
		class         ErrorClass
		want          time.Duration
	}{
		{"past quota reset", "reset 2026-10-24T12:00:00Z", QuotaExhausted, time.Hour},
		{"current quota reset", "reset 2026-10-24T13:00:00Z", QuotaExhausted, time.Hour},
		{"zero retry", "Retry-After: 0", QuotaExhausted, time.Hour},
		{"unrelated log date", "2026-10-24T12:00:00Z quota exhausted", QuotaExhausted, time.Hour},
		{"past rate reset", "reset 2026-10-24T12:00:00Z", RateLimited, time.Minute},
		{"past auth reset", "reset 2026-10-24T12:00:00Z", AuthOrBinaryError, 5 * time.Minute},
		{"past transient reset", "reset 2026-10-24T12:00:00Z", TransientExecError, 10 * time.Second},
		{"future reset", "Retry-After: 30", QuotaExhausted, 30 * time.Second},
		{"bounded retry", "Retry-After: 999999", QuotaExhausted, 24 * time.Hour},
		{"bounded timestamp", "until 2099-01-01T00:00:00Z", QuotaExhausted, 24 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := store.Record(context.Background(), "claude", "model", tc.class, tc.message, now); err != nil {
				t.Fatal(err)
			}
			state, err := store.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range state.Entries {
				if got := entry.Until.Sub(now); got != tc.want {
					t.Errorf("cooldown = %s, want %s", got, tc.want)
				}
			}
		})
	}
}

func TestRecordPromotesLongResetTransientError(t *testing.T) {
	now := time.Date(2026, 10, 24, 11, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		message   string
		wantKey   string
		wantClass ErrorClass
	}{
		{"long reset promotes to provider-wide quota", "some error; resets 2pm", "claude/*", QuotaExhausted},
		{"short reset stays model-scoped", "Retry-After: 60", "claude/sonnet", TransientExecError},
		{"past reset stays model-scoped", "reset 2026-10-24T10:00:00Z", "claude/sonnet", TransientExecError},
		{"missing reset stays model-scoped", "connection reset", "claude/sonnet", TransientExecError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := store.Record(context.Background(), "claude", "sonnet", TransientExecError, tc.message, now); err != nil {
				t.Fatal(err)
			}
			state, err := store.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			entry, ok := state.Entries[tc.wantKey]
			if !ok {
				t.Fatalf("expected entry for key %q, got entries: %v", tc.wantKey, state.Entries)
			}
			if entry.Class != tc.wantClass {
				t.Errorf("entry.Class = %s, want %s", entry.Class, tc.wantClass)
			}
		})
	}
}

func TestAuthOrBinaryBackoff(t *testing.T) {
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	ctx := context.Background()

	// Failure count sequence:
	// Failures = 1: 5m
	// Failures = 2: 5m * 2^1 = 10m
	// Failures = 3: 5m * 2^2 = 20m
	// Failures = 4: 5m * 2^3 = 40m
	// Failures = 5: 5m * 2^4 = 80m = 1h20m
	// Failures = 6: 5m * 2^5 = 160m = 2h40m
	// Failures = 7: 5m * 2^6 = 320m = 5h20m
	// Failures = 8: 5m * 2^7 = 640m = 10h40m
	// Failures = 9: shift = min(8, 9) = 8: 5m * 2^8 = 1280m = 21h20m
	// Failures = 10: shift = min(9, 9) = 9: 5m * 2^9 = 2560m clamped to maxCooldown (24h)
	// Failures = 11: shift = min(10, 9) = 9: 2560m clamped to maxCooldown (24h)
	expectedDurations := []time.Duration{
		5 * time.Minute,
		10 * time.Minute,
		20 * time.Minute,
		40 * time.Minute,
		80 * time.Minute,
		160 * time.Minute,
		320 * time.Minute,
		640 * time.Minute,
		1280 * time.Minute,
		24 * time.Hour,
		24 * time.Hour,
	}

	store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	for i, wantDuration := range expectedDurations {
		if err := store.Record(ctx, "claude", "model", AuthOrBinaryError, "authentication failed", now); err != nil {
			t.Fatalf("iteration %d: Record error: %v", i+1, err)
		}
		state, err := store.Snapshot(ctx)
		if err != nil {
			t.Fatalf("iteration %d: Snapshot error: %v", i+1, err)
		}
		entry := state.Entries["claude/*"]
		if entry.Failures != i+1 {
			t.Errorf("iteration %d: Failures = %d, want %d", i+1, entry.Failures, i+1)
		}
		gotDuration := entry.Until.Sub(now)
		if gotDuration != wantDuration {
			t.Errorf("iteration %d: cooldown = %s, want %s", i+1, gotDuration, wantDuration)
		}
	}

	// Future reset precedence over exponential backoff
	futureResetMsg := "Retry-After: 45"
	if err := store.Record(ctx, "claude", "model", AuthOrBinaryError, futureResetMsg, now); err != nil {
		t.Fatalf("Record with future reset error: %v", err)
	}
	state, err := store.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	if got := state.Entries["claude/*"].Until.Sub(now); got != 45*time.Second {
		t.Errorf("future reset precedence cooldown = %s, want 45s", got)
	}

	// Success clears failures and entries
	if err := store.Success(ctx, "claude", "model", "", now); err != nil {
		t.Fatalf("Success error: %v", err)
	}
	state, err = store.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	if _, exists := state.Entries["claude/*"]; exists {
		t.Errorf("expected claude/* entry cleared after Success")
	}

	// Next failure after success starts at 5m and Failures = 1
	if err := store.Record(ctx, "claude", "model", AuthOrBinaryError, "authentication failed", now); err != nil {
		t.Fatalf("Record after reset error: %v", err)
	}
	state, err = store.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot error: %v", err)
	}
	entry := state.Entries["claude/*"]
	if entry.Failures != 1 || entry.Until.Sub(now) != 5*time.Minute {
		t.Errorf("entry after success = %+v, want Failures=1 and 5m cooldown", entry)
	}
}

func TestConcurrentLedger(t *testing.T) {
	store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	ctx := context.Background()
	now := time.Now()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := store.Record(ctx, "claude", "model", QuotaExhausted, "resets 2pm", now); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	state, err := store.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.Entries["claude/*"].Failures != 20 || !state.Blocked("claude", "other", now) {
		t.Fatalf("lost updates: %+v", state)
	}
	info, err := os.Stat(store.Path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode %o", info.Mode().Perm())
	}
	if err = store.Success(ctx, "claude", "model", "prefix", now); err != nil {
		t.Fatal(err)
	}
	state, err = store.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.Blocked("claude", "model", now) || state.Prefixes["claude:prefix"].Model != "model" {
		t.Fatalf("bad success state %+v", state)
	}
	if err = store.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	state, err = store.Snapshot(ctx)
	if err != nil || len(state.Entries)+len(state.Prefixes) != 0 {
		t.Fatalf("reset: %+v %v", state, err)
	}
}

func TestSuccessPrefixAffinityProviders(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	for _, tc := range []struct {
		name     string
		provider string
		model    string
		prefix   string
		wantKey  string
	}{
		{"claude", "claude", "claude-sonnet-5-5", "abc123", "claude:abc123"},
		{"codex", "codex", "gpt-5.4", "def456", "codex:def456"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := store.Success(ctx, tc.provider, tc.model, tc.prefix, now); err != nil {
				t.Fatal(err)
			}
			state, err := store.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			got, ok := state.Prefixes[tc.wantKey]
			if !ok || got.Model != tc.model || !got.Until.Equal(now.Add(5*time.Minute)) {
				t.Fatalf("Prefixes[%q] = %+v (ok=%v), want model=%q until=%v", tc.wantKey, got, ok, tc.model, now.Add(5*time.Minute))
			}
		})
	}
}

func TestLockCancellation(t *testing.T) {
	store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	f, err := os.OpenFile(store.Path+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			t.Error(closeErr)
		}
	}()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if unlockErr := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); unlockErr != nil {
			t.Error(unlockErr)
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err = store.Snapshot(ctx); err == nil {
		t.Fatal("lock wait did not cancel")
	}
}

func TestEmptyStorePath(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	for _, tc := range []struct {
		name string
		fn   func(*Store) error
	}{
		{name: "Snapshot", fn: func(s *Store) error { _, err := s.Snapshot(ctx); return err }},
		{name: "Reset", fn: func(s *Store) error { return s.Reset(ctx) }},
		{name: "Record RateLimited", fn: func(s *Store) error { return s.Record(ctx, "claude", "model", RateLimited, "429", now) }},
		{name: "Record ContractError", fn: func(s *Store) error { return s.Record(ctx, "claude", "model", ContractError, "invalid schema", now) }},
		{name: "RecordWindows", fn: func(s *Store) error { return s.RecordWindows(ctx, "", nil, now) }},
		{name: "Success", fn: func(s *Store) error { return s.Success(ctx, "claude", "model", "", now) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.fn(&Store{})
			if err == nil {
				t.Fatalf("%s on empty Store.Path: got nil, want error", tc.name)
			}
			if !strings.Contains(err.Error(), "quota store path is required") {
				t.Fatalf("%s on empty Store.Path: got %q, want path validation error", tc.name, err.Error())
			}
		})
	}
}

func TestSnapshotMissingAndExisting(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name      string
		seed      bool
		wantCount int
	}{
		{name: "missing file returns zero state", seed: false, wantCount: 0},
		{name: "existing file returns persisted entries", seed: true, wantCount: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if tc.seed {
				if err := store.Record(ctx, "claude", "model", QuotaExhausted, "resets 2pm", now); err != nil {
					t.Fatal(err)
				}
			}
			state, err := store.Snapshot(ctx)
			if err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if state.Entries == nil || state.Prefixes == nil {
				t.Fatalf("expected non-nil maps in %+v", state)
			}
			if len(state.Entries) != tc.wantCount {
				t.Fatalf("got %d entries, want %d", len(state.Entries), tc.wantCount)
			}
		})
	}
}

func TestSnapshotPreservesPermissions(t *testing.T) {
	ctx := context.Background()
	store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	lockPath := store.Path + ".lock"

	if err := os.WriteFile(store.Path, []byte(`{"entries":{},"prefixes":{}}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(store.Path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lockPath, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockPath, 0644); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Snapshot(ctx); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	for _, path := range []string{store.Path, lockPath} {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("Stat(%s): %v", path, err)
		}
		if got := info.Mode().Perm(); got != 0644 {
			t.Fatalf("%s mode = %o, want 0644", path, got)
		}
	}
}

func TestStateWithActive(t *testing.T) {
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	state := State{
		Entries: map[string]Entry{
			"active/*":  {Class: QuotaExhausted, Until: now.Add(time.Minute), Failures: 1},
			"expired/*": {Class: RateLimited, Until: now.Add(-time.Minute), Failures: 1},
			"exact/*":   {Class: RateLimited, Until: now, Failures: 1},
		},
		Prefixes: map[string]Affinity{
			"p1": {Model: "m1", Until: now.Add(time.Minute)},
		},
	}
	got := state.WithActive(now)
	for _, tc := range []struct {
		key        string
		wantActive bool
	}{
		{key: "active/*", wantActive: true},
		{key: "expired/*", wantActive: false},
		{key: "exact/*", wantActive: false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			if got.Entries[tc.key].Active != tc.wantActive {
				t.Errorf("WithActive[%q].Active = %v, want %v", tc.key, got.Entries[tc.key].Active, tc.wantActive)
			}
			if state.Entries[tc.key].Active {
				t.Errorf("original state[%q].Active mutated to true", tc.key)
			}
		})
	}
}

func TestWindowUtilizationAndRecordValidation(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	future := now.Add(time.Hour)
	for _, tc := range []struct {
		name  string
		input Window
		valid bool
	}{
		{"active", Window{Utilization: 1.2, ResetsAt: future}, true},
		{"zero utilization", Window{ResetsAt: future}, true},
		{"expires at now", Window{ResetsAt: now}, false},
		{"expired", Window{ResetsAt: now.Add(-time.Second)}, false},
		{"zero reset", Window{Utilization: 0.5}, false},
		{"negative", Window{Utilization: -0.1, ResetsAt: future}, false},
		{"NaN", Window{Utilization: math.NaN(), ResetsAt: future}, false},
		{"positive infinity", Window{Utilization: math.Inf(1), ResetsAt: future}, false},
		{"negative infinity", Window{Utilization: math.Inf(-1), ResetsAt: future}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := State{Windows: map[string]map[string]Window{"claude": {"five_hour": tc.input}}}
			got, ok := state.WindowUtilization(" Claude ", " FIVE_HOUR ", now)
			if ok != tc.valid || (ok && got != tc.input.Utilization) || (!ok && got != 0) {
				t.Errorf("WindowUtilization = (%v, %t), valid = %t", got, ok, tc.valid)
			}
			store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := store.RecordWindows(ctx, " Claude ", map[string]Window{" FIVE_HOUR ": tc.input}, now); err != nil {
				t.Fatal(err)
			}
			if !tc.valid {
				if _, err := os.Stat(store.Path); !os.IsNotExist(err) {
					t.Fatalf("Stat after invalid observation = %v, want missing ledger", err)
				}
				return
			}
			saved, err := store.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got, ok := saved.WindowUtilization("claude", "five_hour", now); !ok || got != tc.input.Utilization {
				t.Errorf("persisted WindowUtilization = (%v, %t), want (%v, true)", got, ok, tc.input.Utilization)
			}
		})
	}
}

func TestRecordWindowsPersistenceAndReset(t *testing.T) {
	ctx := context.Background()
	store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	later := now.Add(time.Minute)
	reset := now.Add(time.Hour)
	for _, tc := range []struct {
		provider string
		at       time.Time
		input    map[string]Window
	}{
		{"elsewhere", now, map[string]Window{"expired": {ResetsAt: later}}},
		{"claude", now, map[string]Window{"expired": {ResetsAt: later}, "older": {ResetsAt: now.Add(time.Second)}}},
		{" CLAUDE ", later, map[string]Window{
			" FIVE_HOUR ": {Utilization: 0.75, ResetsAt: reset.In(time.FixedZone("offset", 3600)), UpdatedAt: now, Status: "allowed"},
			"invalid":     {Utilization: math.NaN(), ResetsAt: reset},
			"":            {ResetsAt: reset},
			" \t":         {ResetsAt: reset},
		}},
		{"claude", now, map[string]Window{"five_hour": {Utilization: 0.25, ResetsAt: reset}}},
		{" ", later, map[string]Window{"ignored": {ResetsAt: reset}}},
	} {
		if err := store.RecordWindows(ctx, tc.provider, tc.input, tc.at); err != nil {
			t.Fatal(err)
		}
	}
	state, err := store.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]Window{
		"claude":    {"five_hour": {Utilization: 0.75, ResetsAt: reset, UpdatedAt: later, Status: "allowed"}},
		"elsewhere": {"expired": {ResetsAt: later, UpdatedAt: now}},
	}
	if !reflect.DeepEqual(state.Windows, want) {
		t.Errorf("Windows = %+v, want %+v", state.Windows, want)
	}
	if got, ok := state.WindowUtilization("claude", "missing", now); ok || got != 0 {
		t.Errorf("missing WindowUtilization = (%v, %t), want (0, false)", got, ok)
	}
	if err := store.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	state, err = store.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if state.Windows != nil {
		t.Errorf("Windows after Reset = %+v, want nil", state.Windows)
	}
}

func TestRecordWindowsUtilizationAcrossResets(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	reset := now.Add(time.Hour)
	initial := Window{Utilization: 0.75, ResetsAt: reset, UpdatedAt: now, Status: "warning"}
	later := now.Add(time.Minute)
	for _, tc := range []struct {
		name string
		next Window
		want Window
	}{
		{"same reset keeps higher utilization", Window{Utilization: 0.25, ResetsAt: reset}, initial},
		{"same reset accepts an increase", Window{Utilization: 0.9, ResetsAt: reset}, Window{Utilization: 0.9, ResetsAt: reset, UpdatedAt: later}},
		{"earlier reset cannot lower utilization", Window{Utilization: 0.25, ResetsAt: reset.Add(-time.Minute)}, initial},
		{"later reset accepts lower utilization", Window{Utilization: 0.25, ResetsAt: reset.Add(time.Hour)}, Window{Utilization: 0.25, ResetsAt: reset.Add(time.Hour), UpdatedAt: later}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := store.RecordWindows(ctx, "claude", map[string]Window{"five_hour": initial}, now); err != nil {
				t.Fatal(err)
			}
			if err := store.RecordWindows(ctx, "claude", map[string]Window{"five_hour": tc.next}, later); err != nil {
				t.Fatal(err)
			}
			state, err := store.Snapshot(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if got := state.Windows["claude"]["five_hour"]; got != tc.want {
				t.Errorf("persisted window = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestWithActiveCopiesWindows(t *testing.T) {
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	window := Window{Utilization: 0.5, ResetsAt: now.Add(time.Hour)}
	state := State{Windows: map[string]map[string]Window{"claude": {"five_hour": window}}}
	copy := state.WithActive(now)
	if got := copy.Windows["claude"]["five_hour"]; got != window {
		t.Fatalf("copied window = %+v, want %+v", got, window)
	}
	delete(copy.Windows["claude"], "five_hour")
	delete(copy.Windows, "claude")
	if got := state.Windows["claude"]["five_hour"]; got != window {
		t.Errorf("original window after changing copy = %+v, want %+v", got, window)
	}
	state.Windows = map[string]map[string]Window{}
	if got := state.WithActive(now).Windows; got != nil {
		t.Errorf("copied empty Windows = %+v, want nil", got)
	}
}

func TestWithActiveOmitsExpiredAndInvalidWindows(t *testing.T) {
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	active := Window{Utilization: 0.5, ResetsAt: now.Add(time.Hour)}
	state := State{Windows: map[string]map[string]Window{
		"claude": {
			"active":   active,
			"at_reset": {ResetsAt: now},
			"invalid":  {Utilization: -0.1, ResetsAt: active.ResetsAt},
		},
		"codex": {"expired": {ResetsAt: now.Add(-time.Second)}},
		"agy":   {},
	}}
	for _, tc := range []struct {
		name string
		at   time.Time
		want map[string]map[string]Window
	}{
		{"only active window remains", now, map[string]map[string]Window{"claude": {"active": active}}},
		{"all windows expired", active.ResetsAt, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := state.WithActive(tc.at).Windows; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("WithActive().Windows = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestRecordPreservesActiveHigherPrecedenceCircuit(t *testing.T) {
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		seedClass ErrorClass
		seedKey   string
		newClass  ErrorClass
	}{
		{"rate_limited_vs_adapter_error", RateLimited, "claude/model", AdapterError},
		{"rate_limited_vs_transient_error", RateLimited, "claude/model", TransientExecError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			if err := store.Record(context.Background(), "claude", "model", tc.seedClass, "seed failure", now); err != nil {
				t.Fatal(err)
			}
			before, err := store.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Record(context.Background(), "claude", "model", tc.newClass, "adapter failure", now.Add(5*time.Second)); err != nil {
				t.Fatal(err)
			}
			after, err := store.Snapshot(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			got := after.Entries[tc.seedKey]
			want := before.Entries[tc.seedKey]
			if got.Class != want.Class || !got.Until.Equal(want.Until) || got.Failures != want.Failures {
				t.Fatalf("entry[%q] = %+v, want preserved %+v", tc.seedKey, got, want)
			}
		})
	}

	t.Run("interleaved_lock_preserves_rate_limit", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "quota.json")
		enteredTx := make(chan struct{})
		resumeTx := make(chan struct{})
		adapterStore := &Store{
			Path: path,
			beforeTransaction: func() {
				close(enteredTx)
				<-resumeTx
			},
		}
		rateLimitStore := &Store{Path: path}

		var wg sync.WaitGroup
		var recErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			recErr = adapterStore.Record(context.Background(), "claude", "model", AdapterError, "unexpected argument", now.Add(time.Second))
		}()

		// Wait until the AdapterError write has passed any pre-transaction check
		// and is paused right before transaction acquires LOCK_EX and reads state.
		<-enteredTx
		if err := rateLimitStore.Record(context.Background(), "claude", "model", RateLimited, "Retry-After: 120", now); err != nil {
			close(resumeTx)
			wg.Wait()
			t.Fatal(err)
		}
		close(resumeTx)
		wg.Wait()
		if recErr != nil {
			t.Fatal(recErr)
		}
		state, err := rateLimitStore.Snapshot(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		entry := state.Entries["claude/model"]
		if entry.Class != RateLimited || !entry.Until.Equal(now.Add(120*time.Second)) || entry.Failures != 1 {
			t.Fatalf("RateLimited circuit overwritten: got %+v", entry)
		}
	})
}

func TestOnTransition(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	record := func(t *testing.T, s *Store, p string, c ErrorClass) {
		t.Helper()
		if err := s.Record(context.Background(), p, "m", c, "", now); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *Store)
		want string
	}{
		{"opened", func(t *testing.T, s *Store) { record(t, s, "claude", RateLimited) }, "opened:claude/m"},
		{"extended", func(t *testing.T, s *Store) {
			record(t, s, "claude", RateLimited)
			record(t, s, "claude", RateLimited)
		}, "opened:claude/m,extended:claude/m"},
		{"cleared", func(t *testing.T, s *Store) {
			record(t, s, "claude", RateLimited)
			if err := s.Success(context.Background(), "claude", "m", "", now); err != nil {
				t.Fatal(err)
			}
		}, "opened:claude/m,cleared:claude/m"},
		{"reset", func(t *testing.T, s *Store) {
			record(t, s, "codex", QuotaExhausted)
			if err := s.Reset(context.Background()); err != nil {
				t.Fatal(err)
			}
		}, "opened:codex/*,reset:codex/*"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Store{Path: filepath.Join(t.TempDir(), "quota.json")}
			var got []string
			s.OnTransition = func(tr Transition) {
				// A shared lock is only obtainable once the exclusive lock is released.
				c, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				if _, err := s.Snapshot(c); err != nil {
					t.Errorf("callback ran while lock held: %v", err)
				}
				got = append(got, tr.Transition+":"+tr.CircuitKey)
			}
			tc.run(t, s)
			if strings.Join(got, ",") != tc.want {
				t.Fatalf("got %v want %s", got, tc.want)
			}
		})
	}
}

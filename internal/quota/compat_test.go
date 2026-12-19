package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func copyQuotaFixture(t *testing.T, fixturePath string) string {
	t.Helper()
	data, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read fixture %s: %v", fixturePath, err)
	}
	dst := filepath.Join(t.TempDir(), "quota.json")
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		t.Fatalf("write temp quota store: %v", err)
	}
	return dst
}

func TestV010QuotaCompatibility(t *testing.T) {
	ctx := context.Background()
	store := &Store{Path: copyQuotaFixture(t, filepath.Join("testdata", "v0.1.0_quota.json"))}

	state, err := store.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot(v0.1.0): %v", err)
	}
	if len(state.Entries) != 3 {
		t.Fatalf("len(Entries) = %d, want 3", len(state.Entries))
	}
	if len(state.Prefixes) != 3 {
		t.Fatalf("len(Prefixes) = %d, want 3", len(state.Prefixes))
	}
	if state.Windows != nil {
		t.Fatalf("Windows = %+v, want nil for v0.1.0 ledger", state.Windows)
	}
	for _, wantPrefix := range []string{"claude:abc123def456", "codex:7890fedcba98", "legacy-unprefixed-key"} {
		if _, ok := state.Prefixes[wantPrefix]; !ok {
			t.Errorf("missing prefix key %q in loaded state", wantPrefix)
		}
	}

	atActive := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		now      time.Time
		provider string
		model    string
		want     bool
	}{
		{"claude wildcard active", atActive, "claude", "claude-sonnet-5-5", true},
		{"codex model expired", atActive, "codex", "gpt-6.2-sol", false},
		{"agy model active", atActive, "agy", "gemini-4-hydrogen-medium", true},
		{"agy sibling model unblocked", atActive, "agy", "gemini-4-neon-high", false},
		{"after all cooldowns expire", atActive.Add(2 * time.Hour), "claude", "claude-sonnet-5-5", false},
	} {
		t.Run("Blocked/"+tc.name, func(t *testing.T) {
			if got := state.Blocked(tc.provider, tc.model, tc.now); got != tc.want {
				t.Errorf("Blocked(%q, %q, %s) = %v, want %v", tc.provider, tc.model, tc.now, got, tc.want)
			}
		})
	}

	withActive := state.WithActive(atActive)
	data, err := json.Marshal(withActive)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte(`"windows"`)) {
		t.Errorf("v0.1.0 ledger output contains windows: %s", data)
	}
	for key, wantActive := range map[string]bool{
		"claude/*":                     true,
		"codex/gpt-6.2-sol":            false,
		"agy/gemini-4-hydrogen-medium": true,
	} {
		entry, ok := withActive.Entries[key]
		if !ok {
			t.Fatalf("WithActive missing entry %q", key)
		}
		if entry.Active != wantActive {
			t.Errorf("WithActive.Entries[%q].Active = %v, want %v", key, entry.Active, wantActive)
		}
	}

	if err := store.Record(ctx, "codex", "gpt-6.2-sol", RateLimited, "Retry-After: 45", atActive); err != nil {
		t.Fatalf("Record on v0.1.0 store: %v", err)
	}
	updated, err := store.Snapshot(ctx)
	if err != nil {
		t.Fatalf("Snapshot after Record: %v", err)
	}
	if !updated.Blocked("codex", "gpt-6.2-sol", atActive) {
		t.Errorf("expected codex/gpt-6.2-sol to be blocked after Record")
	}
	if updated.Entries["codex/gpt-6.2-sol"].Failures != 2 {
		t.Errorf("codex failures = %d, want 2 (incremented from v0.1.0 entry)", updated.Entries["codex/gpt-6.2-sol"].Failures)
	}
	if !updated.Blocked("claude", "claude-sonnet-5-5", atActive) {
		t.Errorf("expected existing claude/* cooldown to remain active after Record")
	}
	if _, ok := updated.Prefixes["legacy-unprefixed-key"]; !ok {
		t.Errorf("expected legacy-unprefixed-key affinity to be preserved across Record")
	}
	if err := store.RecordWindows(ctx, "claude", map[string]Window{
		"five_hour": {Utilization: 0.5, ResetsAt: atActive.Add(time.Hour)},
	}, atActive); err != nil {
		t.Fatalf("RecordWindows on v0.1.0 store: %v", err)
	}
	withWindows, err := store.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := withWindows.WindowUtilization("claude", "five_hour", atActive); !ok || got != 0.5 {
		t.Errorf("WindowUtilization = (%v, %t), want (0.5, true)", got, ok)
	}
	if !reflect.DeepEqual(withWindows.Entries, updated.Entries) || !reflect.DeepEqual(withWindows.Prefixes, updated.Prefixes) {
		t.Errorf("RecordWindows changed existing cooldowns or affinities: %+v", withWindows)
	}
}

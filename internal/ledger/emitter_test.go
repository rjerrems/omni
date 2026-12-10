package ledger

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/rjerrems/omni/internal/provider"
)

func readEvents(t *testing.T, path string) []Event {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var events []Event
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		var event Event
		if err := json.Unmarshal(scanner.Bytes(), &event); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", scanner.Text(), err)
		}
		events = append(events, event)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan %q: %v", path, err)
	}
	return events
}

func TestDefaultPath(t *testing.T) {
	for _, tc := range []struct {
		name     string
		envPath  string
		disable  string
		wantPath string
	}{
		{
			name:     "disabled under go test by default",
			wantPath: "",
		},
		{
			name:     "explicit path overrides test guard",
			envPath:  "/tmp/custom-events.jsonl",
			wantPath: "/tmp/custom-events.jsonl",
		},
		{
			name:     "disable overrides explicit path",
			envPath:  "/tmp/custom-events.jsonl",
			disable:  "1",
			wantPath: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TOKEN_LEDGER_EVENTS_PATH", tc.envPath)
			t.Setenv("TOKEN_LEDGER_DISABLE", tc.disable)
			if got := DefaultPath(); got != tc.wantPath {
				t.Errorf("DefaultPath() = %q; want %q", got, tc.wantPath)
			}
		})
	}

	t.Run("opt-in requires existing token-ledger directory", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("TOKEN_LEDGER_EVENTS_PATH", "")
		t.Setenv("TOKEN_LEDGER_DISABLE", "")
		if got := defaultPath(false); got != "" {
			t.Fatalf("defaultPath(false) without token-ledger dir = %q; want empty", got)
		}
		dir := filepath.Join(home, ".local", "share", "token-ledger")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(dir, "events.jsonl")
		if got := defaultPath(false); got != want {
			t.Fatalf("defaultPath(false) with token-ledger dir = %q; want %q", got, want)
		}
	})
}

func TestEmitterEmit(t *testing.T) {
	cost := 0.25
	for _, tc := range []struct {
		name   string
		events []Event
	}{
		{
			name:   "minimal",
			events: []Event{{Attempt: 1, Provider: "codex", Model: "gpt-5.4", OK: true, TokensUsed: 42}},
		},
		{
			name: "full then append",
			events: []Event{
				{
					WorkflowID: "wf",
					Subcommand: "refine",
					Role:       "builder",
					Round:      1,
					Attempt:    1,
					Provider:   "claude",
					Model:      "m",
					SessionID:  "s",
					OK:         true,
					TokensUsed: 9,
					CostUSD:    &cost,
					TokenUsage: &provider.TokenUsage{InputTokens: 4, OutputTokens: 5, TotalTokens: 9},
					ModelUsage: map[string]provider.TokenUsage{"claude-sonnet-5-5": {TotalTokens: 9}},
				},
				{Attempt: 2, Provider: "codex", ReturnCode: 1},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "nested", "events.jsonl")
			e := &Emitter{Path: target}
			for _, event := range tc.events {
				if err := e.Emit(event); err != nil {
					t.Fatalf("Emit() error = %v", err)
				}
			}
			got := readEvents(t, target)
			if len(got) != len(tc.events) {
				t.Fatalf("events = %d; want %d", len(got), len(tc.events))
			}
			for i, event := range got {
				if event.Caller != Caller || event.Timestamp == "" {
					t.Errorf("event %d = %+v; want caller and timestamp filled", i, event)
				}
				if event.Attempt != tc.events[i].Attempt || event.Provider != tc.events[i].Provider || event.TokensUsed != tc.events[i].TokensUsed || event.ReturnCode != tc.events[i].ReturnCode {
					t.Errorf("event %d = %+v; want %+v", i, event, tc.events[i])
				}
			}
			if tc.events[0].TokenUsage != nil {
				if got[0].TokenUsage == nil || got[0].TokenUsage.TotalTokens != 9 || got[0].ModelUsage["claude-sonnet-5-5"].TotalTokens != 9 || got[0].CostUSD == nil || *got[0].CostUSD != cost {
					t.Errorf("usage not preserved: %+v", got[0])
				}
			}
		})
	}
}

func TestDefaultEmitAndDisabledHome(t *testing.T) {
	t.Run("package Emit uses TOKEN_LEDGER_EVENTS_PATH", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "nested", "events.jsonl")
		t.Setenv("TOKEN_LEDGER_EVENTS_PATH", target)
		t.Setenv("TOKEN_LEDGER_DISABLE", "")
		if err := Emit(Event{Attempt: 1, Provider: "codex", Model: "m", OK: true}); err != nil {
			t.Fatalf("Emit() error = %v", err)
		}
		got := readEvents(t, target)
		if len(got) != 1 || got[0].Caller != Caller || got[0].Provider != "codex" {
			t.Fatalf("unexpected events: %+v", got)
		}
	})

	for _, tc := range []struct {
		name    string
		disable string
	}{
		{name: "test binary does not touch home", disable: ""},
		{name: "disabled does not touch home", disable: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("TOKEN_LEDGER_EVENTS_PATH", "")
			t.Setenv("TOKEN_LEDGER_DISABLE", tc.disable)
			if err := Emit(Event{Provider: "x"}); err != nil {
				t.Fatalf("Emit() error = %v", err)
			}
			if _, err := os.Stat(filepath.Join(home, ".local")); !os.IsNotExist(err) {
				t.Errorf("Emit wrote under home: %v", err)
			}
		})
	}

	t.Run("disable overrides explicit Emitter.Path", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "explicit", "events.jsonl")
		t.Setenv("TOKEN_LEDGER_DISABLE", "1")
		e := &Emitter{Path: target}
		if err := e.Emit(Event{Provider: "codex"}); err != nil {
			t.Fatalf("Emit() error = %v", err)
		}
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Errorf("Emit wrote explicit path while disabled: stat err=%v", err)
		}
	})
}

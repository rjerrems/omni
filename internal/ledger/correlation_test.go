package ledger

import (
	"path/filepath"
	"testing"
	"time"
)

func TestEmitCorrelationFieldsAndNanoTimestamp(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	e := &Emitter{Path: path}
	if err := e.Emit(Event{Provider: "p", Model: "m", AttemptID: "a1", PhaseID: "ph1", Phase: "verify"}); err != nil {
		t.Fatal(err)
	}
	events := readEvents(t, path)
	if len(events) != 1 {
		t.Fatalf("got %d events", len(events))
	}
	ev := events[0]
	if ev.AttemptID != "a1" || ev.PhaseID != "ph1" || ev.Phase != "verify" || ev.Caller != Caller {
		t.Fatalf("unexpected event: %+v", ev)
	}
	if _, err := time.Parse(time.RFC3339Nano, ev.Timestamp); err != nil {
		t.Fatalf("timestamp not RFC3339Nano: %v", err)
	}
}

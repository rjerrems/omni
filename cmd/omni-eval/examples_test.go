package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/rjerrems/omni/internal/eval"
)

func TestExamplesEvalManifest(t *testing.T) {
	t.Parallel()

	manifestPath := filepath.Join("..", "..", "examples", "eval", "manifest.json")
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read %s: %v", manifestPath, err)
	}

	var strict eval.Manifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&strict); err != nil {
		t.Fatalf("strict decode %s: %v", manifestPath, err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		t.Fatalf("unexpected trailing JSON token in %s: %v", manifestPath, err)
	}

	m, dir, err := eval.LoadManifest(manifestPath)
	if err != nil {
		t.Fatalf("LoadManifest(%s): %v", manifestPath, err)
	}
	if m.Version != 1 {
		t.Errorf("Version = %d, want 1", m.Version)
	}
	if len(m.Tasks) == 0 {
		t.Fatalf("Tasks is empty, want at least 1 task")
	}

	task := m.Tasks[0]
	if task.Track != "T5" {
		t.Errorf("Tasks[0].Track = %q, want %q", task.Track, "T5")
	}
	if task.Description == "" {
		t.Errorf("Tasks[0].Description is empty")
	}
	if len(task.Checklist) == 0 {
		t.Errorf("Tasks[0].Checklist is empty")
	}
	if task.TimeoutSeconds <= 0 {
		t.Errorf("Tasks[0].TimeoutSeconds = %d, want > 0", task.TimeoutSeconds)
	}

	for _, res := range eval.ValidateManifest(t.Context(), m, dir) {
		if !res.Valid {
			t.Errorf("ValidateManifest(%s) failed: %s", res.TaskID, res.Error)
		}
	}

	var stdout, stderr bytes.Buffer
	code := runMain(t.Context(), []string{"--manifest", manifestPath, "--validate"}, &stdout, &stderr)
	if code != 0 || stderr.Len() != 0 {
		t.Fatalf("omni-eval --validate exited %d, stdout=%q, stderr=%q", code, &stdout, &stderr)
	}
}

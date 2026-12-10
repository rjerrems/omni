package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTelemetryReportCLI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	line := `{"type":"workflow_started","timestamp":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","workflow_id":"wf-1","workflow_started":{"subcommand":"run"}}` + "\nbad\n"
	if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errb bytes.Buffer
	if code := execute(context.Background(), []string{"telemetry", "report", "--telemetry-file", path, "--json", "--since", "24h"}, strings.NewReader(""), &out, &errb); code != 0 {
		t.Fatalf("code %d: %s %s", code, out.String(), errb.String())
	}
	var rep struct {
		DataQuality struct {
			TotalEvents    int `json:"total_events"`
			MalformedLines int `json:"malformed_lines"`
		} `json:"data_quality"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	if rep.DataQuality.TotalEvents != 1 || rep.DataQuality.MalformedLines != 1 {
		t.Errorf("report = %+v", rep)
	}
	out.Reset()
	if code := execute(context.Background(), []string{"telemetry", "report", "--telemetry-file", path}, strings.NewReader(""), &out, &errb); code != 0 || !strings.Contains(out.String(), "Data quality") {
		t.Errorf("text code %d: %s", code, out.String())
	}
}

func TestTelemetryReportCLIErrors(t *testing.T) {
	for _, args := range [][]string{
		{"telemetry"},
		{"telemetry", "bogus"},
		{"telemetry", "report", "--telemetry-file", filepath.Join(t.TempDir(), "missing.jsonl")},
		{"telemetry", "report", "--since", "-1h", "--telemetry-file", "x"},
	} {
		var out, errb bytes.Buffer
		if code := execute(context.Background(), args, strings.NewReader(""), &out, &errb); code == 0 {
			t.Errorf("%v: want non-zero exit", args)
		}
	}
}

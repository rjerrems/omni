package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPromptFlagAndHyphenPrompts(t *testing.T) {
	dir := t.TempDir()
	quotaPath := filepath.Join(dir, "quota.json")
	promptFile := filepath.Join(dir, "prompt.txt")
	if err := os.WriteFile(promptFile, []byte("from file"), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
	}{
		{name: "-p with hyphen prompt", args: []string{"route", "--quota-file", quotaPath, "-p", "- item"}, wantCode: 0},
		{name: "--prompt with hyphen prompt", args: []string{"route", "--quota-file", quotaPath, "--prompt", "- item"}, wantCode: 0},
		{name: "-- with hyphen prompt", args: []string{"route", "--quota-file", quotaPath, "--", "- item"}, wantCode: 0},
		{name: "-p conflicts with positional", args: []string{"route", "--quota-file", quotaPath, "-p", "a", "b"}, wantCode: 2},
		{name: "-p conflicts with -f", args: []string{"route", "--quota-file", quotaPath, "-p", "a", "-f", promptFile}, wantCode: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), tc.args, strings.NewReader(""), &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("runMain(%v) = %d, want %d; stdout=%s stderr=%s", tc.args, code, tc.wantCode, stdout.String(), stderr.String())
			}
		})
	}
}

package provider

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"
)

func writeScript(t *testing.T, body string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestAdapterVersionTimeoutBoundedByInheritedPipe(t *testing.T) {
	// The background child inherits stdout and outlives the killed parent.
	bin := writeScript(t, "sleep 30 &\nsleep 30")
	start := time.Now()
	if got := AdapterVersion(context.Background(), bin); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("AdapterVersion took %v, want bounded near the 2s timeout", d)
	}
}

func TestAdapterVersionConcurrentAndFailureCached(t *testing.T) {
	bin := writeScript(t, "echo boom >&2\nexit 1")
	before := versionRuns.Load()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := AdapterVersion(context.Background(), bin); got != "" {
				t.Errorf("got %q, want empty", got)
			}
		}()
	}
	wg.Wait()
	if n := versionRuns.Load() - before; n != 1 {
		t.Fatalf("concurrent probes = %d, want 1", n)
	}
	AdapterVersion(context.Background(), bin)
	if n := versionRuns.Load() - before; n != 1 {
		t.Fatalf("failure not cached: probes = %d, want 1", n)
	}
}

func TestAdapterVersionCallerCancelNotCached(t *testing.T) {
	bin := writeScript(t, "echo ok 9.9")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := AdapterVersion(ctx, bin); got != "" {
		t.Fatalf("cancelled got %q", got)
	}
	if got := AdapterVersion(context.Background(), bin); got != "ok 9.9" {
		t.Fatalf("retry got %q, want ok 9.9", got)
	}
}

func TestMergeChildEnv(t *testing.T) {
	t.Setenv("PATH", "/usr/bin")
	t.Setenv("HOME", "/home/x")
	tests := []struct {
		name  string
		base  []string
		trace TraceEnv
		want  []string
		deny  []string
	}{
		{"nil base inherits", nil, TraceEnv{RootWorkflowID: "r"}, []string{"PATH=/usr/bin", "HOME=/home/x", "OMNI_ROOT_WORKFLOW_ID=r"}, []string{"OMNI_PARENT_WORKFLOW_ID="}},
		{"replaces existing", []string{"A=1", "OMNI_ROOT_WORKFLOW_ID=old", "OMNI_PARENT_WORKFLOW_ID=old"}, TraceEnv{"r", "p"}, []string{"A=1", "OMNI_ROOT_WORKFLOW_ID=r", "OMNI_PARENT_WORKFLOW_ID=p"}, []string{"OMNI_ROOT_WORKFLOW_ID=old", "OMNI_PARENT_WORKFLOW_ID=old"}},
		{"empty trace keeps existing", []string{"OMNI_ROOT_WORKFLOW_ID=old"}, TraceEnv{}, []string{"OMNI_ROOT_WORKFLOW_ID=old"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var orig []string
			if tt.base != nil {
				orig = slices.Clone(tt.base)
			}
			got := MergeChildEnv(tt.base, tt.trace)
			for _, w := range tt.want {
				if !slices.Contains(got, w) {
					t.Errorf("missing %q in %v", w, got)
				}
			}
			for _, d := range tt.deny {
				if slices.Contains(got, d) {
					t.Errorf("unexpected %q", d)
				}
			}
			if !slices.Equal(orig, tt.base) {
				t.Errorf("base mutated: %v", tt.base)
			}
		})
	}
	if got := MergeChildEnv(nil, TraceEnv{}); len(got) != len(os.Environ()) {
		t.Errorf("nil base with empty trace should equal environ")
	}
}

func TestNormalizeTokenUsage(t *testing.T) {
	u := &TokenUsage{InputTokens: 100, CacheReadTokens: 30, CacheCreationTokens: 5, OutputTokens: 7, ThinkingTokens: 2, TotalTokens: 107}
	tests := []struct {
		name     string
		provider string
		u        *TokenUsage
		uncached int
		complete bool
	}{
		{"codex", "codex", u, 70, true},
		{"claude", "claude", u, 100, true},
		{"agy uncached separate", "agy", u, 100, true},
		{"codex clamps", "codex", &TokenUsage{InputTokens: 10, CacheReadTokens: 30}, 0, true},
		{"nil", "claude", nil, 0, false},
		{"empty", "codex", &TokenUsage{TotalTokens: 5}, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, unc, _, _, _, _, _, ok := NormalizeTokenUsage(tt.provider, tt.u)
			if unc != tt.uncached || ok != tt.complete {
				t.Errorf("got uncached=%d complete=%v", unc, ok)
			}
		})
	}
	raw, _, cr, cw, out, th, total, _ := NormalizeTokenUsage("claude", u)
	if raw != 100 || cr != 30 || cw != 5 || out != 7 || th != 2 || total != 107 {
		t.Errorf("component passthrough wrong")
	}
}

func TestAdapterVersionCaching(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho 'fake 1.2.3'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := versionRuns.Load()
	for i := 0; i < 3; i++ {
		if got := AdapterVersion(context.Background(), bin); got != "fake 1.2.3" {
			t.Fatalf("got %q", got)
		}
	}
	if n := versionRuns.Load() - before; n != 1 {
		t.Errorf("subprocess runs = %d, want 1", n)
	}
	if got := AdapterVersion(context.Background(), filepath.Join(dir, "missing")); got != "" {
		t.Errorf("missing binary = %q", got)
	}
}

package router

import (
	"github.com/rjerrems/omni/internal/quota"
	"strings"
	"testing"
	"time"
)

func TestClassification(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, kind, complexity, archetype string
		dual                                      bool
	}{
		{"coding", "implement a function", "coding", "medium", "B", false},
		{"research", "research sources", "research", "medium", "A", false},
		{"research about packages", "Research the best Go HTTP router package for our repository", "research", "medium", "A", false},
		{"repository investigation", "Investigate how the repository parses package metadata", "research", "medium", "A", false},
		{"coding with research terms", "Implement a function to research sources", "coding", "medium", "B", false},
		{"research with reasoning terms", "Research the repository architecture", "research", "medium", "A", false},
		{"code noun without an action", "Show the package metadata", "coding", "medium", "B", false},
		{"reasoning", "design distributed architecture", "reasoning", "complex", "A", false},
		{"simple", "quick summarize", "general", "simple", "A", false},
		{"dual", "compare answers", "general", "medium", "C", true},
		{"minimal complexity word boundary", "minimal complexity", "general", "medium", "A", false},
		{"implement feature and run flutter analyze", "implement feature and run flutter analyze", "coding", "medium", "B", false},
		{"coding with clean architecture", "refactor code with clean architecture", "coding", "medium", "B", false},
		{"boundary adjacent letters", "decomplexify something", "general", "medium", "A", false},
		{"boundary adjacent digits", "code123 is not a keyword", "general", "medium", "A", false},
		{"short prompt with typo", "fix typo", "coding", "simple", "B", false},
		{"long complex prompt", "security audit of the token system", "general", "complex", "A", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Classify(tc.prompt, tc.dual)
			if got.Kind != tc.kind || got.Complexity != tc.complexity || got.Archetype != tc.archetype {
				t.Errorf("Classify(%q) = %+v; want kind=%s, complexity=%s, archetype=%s", tc.prompt, got, tc.kind, tc.complexity, tc.archetype)
			}
		})
	}
}

func TestTierCandidates(t *testing.T) {
	for _, tc := range []struct{ name, claude string }{
		{"fast", "claude-haiku-5-5"}, {"balanced", "claude-sonnet-5-5"}, {"deep", "claude-opus-5-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidates, err := Candidates(Task{}, Options{Tier: tc.name}, quota.State{}, time.Now())
			if err != nil || len(candidates) != 3 {
				t.Fatalf("candidates = %+v, error = %v", candidates, err)
			}
			for _, c := range candidates {
				if c.Provider == "claude" && c.Model != tc.claude {
					t.Errorf("model = %s, want %s", c.Model, tc.claude)
				}
			}
		})
	}
}

func TestCodingTierPreference(t *testing.T) {
	task := ClassifyText("implement a token bucket")
	for _, tc := range []struct {
		tier, firstProvider, firstModel, secondProvider, secondModel string
	}{
		{"balanced", "claude", "claude-sonnet-5-5", "codex", "gpt-6.2-sol"},
		{"deep", "codex", "gpt-6.3-astra", "claude", "claude-opus-5-5"},
		{"fast", "codex", "gpt-6-luna", "claude", "claude-haiku-5-5"},
	} {
		t.Run(tc.tier, func(t *testing.T) {
			candidates, err := Candidates(task, Options{Tier: tc.tier}, quota.State{}, time.Now())
			if err != nil || len(candidates) < 2 {
				t.Fatalf("Candidates() = %+v, %v", candidates, err)
			}
			if candidates[0].Provider != tc.firstProvider || candidates[0].Model != tc.firstModel {
				t.Errorf("first = %+v, want %s/%s", candidates[0], tc.firstProvider, tc.firstModel)
			}
			if candidates[1].Provider != tc.secondProvider || candidates[1].Model != tc.secondModel {
				t.Errorf("second = %+v, want %s/%s", candidates[1], tc.secondProvider, tc.secondModel)
			}
		})
	}
}

func TestCacheAffinityAndHardFilters(t *testing.T) {
	now := time.Now()
	task := Classify(strings.Repeat("x", 4096)+" implement code", false)
	for _, tc := range []struct {
		name            string
		strict, blocked bool
		elapsed         time.Duration
		provider        string
		affinity        bool
		count           int
	}{
		{"cache affinity", false, false, 0, "claude", true, 3},
		{"strict sandbox", true, false, 0, "codex", false, 1},
		{"quota circuit", false, true, 0, "codex", false, 2},
		{"expired affinity and circuit", false, true, 2 * time.Minute, "claude", false, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := quota.State{Prefixes: map[string]quota.Affinity{task.PrefixHash: {Model: "claude-sonnet-5-5", Until: now.Add(time.Minute)}}}
			if tc.blocked {
				state.Entries = map[string]quota.Entry{"claude/*": {Until: now.Add(time.Minute)}}
			}
			candidates, err := Candidates(task, Options{StrictSandbox: tc.strict}, state, now.Add(tc.elapsed))
			if err != nil || len(candidates) != tc.count {
				t.Fatalf("candidates = %+v, error = %v", candidates, err)
			}
			if candidates[0].Provider != tc.provider || candidates[0].CacheAffinity != tc.affinity {
				t.Fatalf("first candidate = %+v", candidates[0])
			}
		})
	}
}

func TestComputePrefixHashAndAffinity(t *testing.T) {
	shortObj := "quick implement code"
	task := ClassifyText(shortObj)
	if task.Complexity == "complex" {
		t.Fatalf("ClassifyText(%q).Complexity = %q, should not be complex", shortObj, task.Complexity)
	}
	if task.PrefixHash != "" {
		t.Fatalf("ClassifyText(%q).PrefixHash = %q, want empty", shortObj, task.PrefixHash)
	}
	if longTask := ClassifyText(strings.Repeat("x", 4096) + " implement code"); longTask.PrefixHash != "" {
		t.Fatalf("ClassifyText(long).PrefixHash = %q, want empty", longTask.PrefixHash)
	}
	largeContext := shortObj + "\n<context_file>\n" + strings.Repeat("a", 4096) + "\n</context_file>"
	hash := ComputePrefixHash(largeContext, "workspace-write", "off")
	if hash == "" {
		t.Fatal("ComputePrefixHash returned empty for >=4096 byte prompt")
	}
	if ComputePrefixHash(shortObj, "workspace-write", "off") != "" {
		t.Fatal("ComputePrefixHash returned non-empty for <4096 byte prompt")
	}
	if hash == ComputePrefixHash(largeContext, "read-only", "off") {
		t.Fatal("ComputePrefixHash should differ when sandbox differs")
	}
	task.PrefixHash = hash
	legacyHash := ComputeLegacyPrefixHash(largeContext)
	if legacyHash == "" || legacyHash == hash {
		t.Fatalf("legacyHash = %q, want non-empty and distinct from %q", legacyHash, hash)
	}
	task.LegacyPrefixHash = legacyHash
	now := time.Now()
	for _, tc := range []struct {
		name     string
		provider string
		model    string
		key      string
		want     bool
	}{
		{"claude affinity", "claude", "claude-haiku-5-5", "claude:" + hash, true},
		{"codex affinity", "codex", "gpt-6-luna", "codex:" + hash, true},
		{"legacy claude unprefixed affinity", "claude", "claude-haiku-5-5", legacyHash, true},
		{"codex ignores legacy unprefixed affinity", "codex", "gpt-6-luna", legacyHash, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := quota.State{
				Prefixes: map[string]quota.Affinity{
					tc.key: {Model: tc.model, Until: now.Add(time.Minute)},
				},
			}
			candidates, err := Candidates(task, Options{Sandbox: "workspace-write"}, state, now)
			if err != nil {
				t.Fatalf("Candidates error = %v", err)
			}
			var found bool
			for _, c := range candidates {
				if c.Provider == tc.provider && c.Model == tc.model {
					found = true
					if c.CacheAffinity != tc.want {
						t.Fatalf("%s candidate CacheAffinity = %v, want %v", tc.provider, c.CacheAffinity, tc.want)
					}
				}
			}
			if !found {
				t.Fatalf("did not find %s/%s in candidates %+v", tc.provider, tc.model, candidates)
			}
		})
	}
}

func TestPinnedModelsAndNoFallback(t *testing.T) {
	for _, tc := range []struct {
		name    string
		options Options
		wantErr bool
	}{
		{"pinned opus", Options{Provider: "claude", Model: "opus", NoFallback: true}, false},
		{"invalid explicit model", Options{Provider: "claude", Model: "fable"}, true},
		{"incompatible explicit provider", Options{Provider: "claude", StrictSandbox: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidates, err := Candidates(Task{}, tc.options, quota.State{}, time.Now())
			if (err != nil) != tc.wantErr {
				t.Fatalf("candidates = %+v, error = %v", candidates, err)
			}
			if !tc.wantErr && (len(candidates) != 1 || candidates[0].Model != "claude-opus-5-5") {
				t.Fatalf("candidates = %+v", candidates)
			}
		})
	}
}

func TestExclusionsAndWriteSandboxes(t *testing.T) {
	for _, tc := range []struct {
		name, sandbox string
		exclude       []string
		strict        bool
		count         int
	}{
		{"workspace all", "workspace-write", nil, false, 3},
		{"full all", "danger-full-access", nil, false, 3},
		{"exclude builder", "read-only", []string{"codex"}, false, 2},
		{"exclude author and reviewer", "read-only", []string{"claude", "codex"}, false, 1},
		{"strict remains codex", "workspace-write", nil, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Candidates(ClassifyText("implement code"), Options{Sandbox: tc.sandbox, Exclude: tc.exclude, StrictSandbox: tc.strict}, quota.State{}, time.Now())
			if err != nil || len(got) != tc.count {
				t.Fatalf("got %v, %v; want %d candidates", got, err, tc.count)
			}
			for _, candidate := range got {
				for _, excluded := range tc.exclude {
					if candidate.Provider == excluded {
						t.Fatalf("got excluded family %s", excluded)
					}
				}
			}
		})
	}
}

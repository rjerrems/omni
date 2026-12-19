// Package router classifies tasks and ranks capability-compatible providers.
package router

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// Task describes the classified properties of a prompt used for routing.
type Task struct {
	// Kind is the primary task category (general, coding, research, or reasoning).
	Kind string `json:"kind"`
	// Complexity is the estimated prompt complexity (simple, medium, or complex).
	Complexity string `json:"complexity"`
	// Archetype is the routing archetype (A, B, or C).
	Archetype    string `json:"archetype"`
	RiskTier     string `json:"risk_tier,omitempty"`
	NeedsLiveWeb bool   `json:"needs_live_web,omitempty"`
	// PrefixHash is the SHA-256 hex digest of the first 4096 bytes for cache affinity.
	PrefixHash string `json:"prefix_hash"`
	// LegacyPrefixHash is the unprefixed SHA-256 hex digest of deliveredPrompt[:4096]
	// used only for backward-compatible Claude affinity lookups in existing quota.json files.
	LegacyPrefixHash string `json:"-"`
}

// Classify analyzes prompt and dual-mode state to produce a routing Task.
func Classify(prompt string, dual bool) Task {
	task := Task{Kind: "general", Complexity: "medium", Archetype: "A"}
	lower := strings.ToLower(prompt)
	switch {
	case hasWord(lower, "debug", "implement", "refactor", "fix", "wire", "unit test"):
		task.Kind, task.Archetype = "coding", "B"
	case hasWord(lower, "research", "sources", "investigate", "survey"):
		task.Kind = "research"
	case hasWord(lower, "code", "repository", "function", "package", "method", "struct", "widget"):
		task.Kind, task.Archetype = "coding", "B"
	case hasWord(lower, "prove", "reason", "architecture", "design", "analyze"):
		task.Kind = "reasoning"
	}
	if (len(prompt) < 300 && hasWord(lower, "summarize", "translate", "extract", "simple", "quick", "trivial", "typo", "rename")) ||
		(len(prompt) < 600 && hasWord(lower, "trivial", "boilerplate", "typo", "rename")) {
		task.Complexity = "simple"
	}
	if len(prompt) > 8000 || hasWord(lower, "complex", "prove", "distributed", "security audit") {
		task.Complexity = "complex"
	}
	if dual {
		task.Archetype = "C"
	}
	// Only sizeable stable prefixes qualify for prompt-cache affinity. Hash raw
	// bytes, preserving whitespace and avoiding storage of the user's prompt.
	if len(prompt) >= 4096 {
		task.PrefixHash = ComputeLegacyPrefixHash(prompt)
	}
	return task
}

func isWordChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func hasWord(s string, terms ...string) bool {
	for _, term := range terms {
		tLen := len(term)
		if tLen == 0 {
			continue
		}
		start := 0
		for {
			idx := strings.Index(s[start:], term)
			if idx == -1 {
				break
			}
			pos := start + idx
			start = pos + 1
			if pos > 0 && isWordChar(s[pos-1]) {
				continue
			}
			end := pos + tLen
			if end < len(s) && isWordChar(s[end]) {
				continue
			}
			return true
		}
	}
	return false
}

// ClassifyText classifies the objective independently of its context envelope,
// returning only semantic fields (Kind, Complexity, Archetype).
func ClassifyText(text string) Task {
	task := Classify(text, false)
	task.PrefixHash = ""
	return task
}

// ComputePrefixHash returns the SHA-256 hex digest of the execution context
// (sandbox, webSearch) and the first 4096 bytes of deliveredPrompt when
// len(deliveredPrompt) >= 4096.
func ComputePrefixHash(deliveredPrompt, sandbox, webSearch string) string {
	if len(deliveredPrompt) < 4096 {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(sandbox))
	h.Write([]byte{0})
	h.Write([]byte(webSearch))
	h.Write([]byte{0})
	h.Write([]byte(deliveredPrompt[:4096]))
	return hex.EncodeToString(h.Sum(nil))
}

// ComputeLegacyPrefixHash returns the legacy unprefixed SHA-256 hex digest of
// the first 4096 bytes of deliveredPrompt when len(deliveredPrompt) >= 4096.
func ComputeLegacyPrefixHash(deliveredPrompt string) string {
	if len(deliveredPrompt) < 4096 {
		return ""
	}
	sum := sha256.Sum256([]byte(deliveredPrompt[:4096]))
	return hex.EncodeToString(sum[:])
}

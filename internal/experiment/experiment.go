// Package experiment provides the A/B experiment registry, deterministic arm
// assignment, durable config and per-experiment enrollment persistence.
package experiment

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Experiment IDs.
const (
	IDBuilderEffortAB = "builder-effort-ab"
	IDPairRoutingAB   = "pair-routing-ab"
	IDCriticEffortAB  = "critic-effort-ab"
)

const maxPromptBytes = 512

// Spec describes a registered experiment.
type Spec struct {
	ID          string
	Version     int
	Subcommands []string
	Arms        []string
	Description string
}

// AllowsSubcommand reports whether sub is permitted for the experiment.
func (s Spec) AllowsSubcommand(sub string) bool {
	sub = strings.ToLower(strings.TrimSpace(sub))
	for _, c := range s.Subcommands {
		if strings.ToLower(strings.TrimSpace(c)) == sub {
			return true
		}
	}
	return false
}

func (s Spec) clone() Spec {
	s.Subcommands = append([]string(nil), s.Subcommands...)
	s.Arms = append([]string(nil), s.Arms...)
	return s
}

var registry = map[string]Spec{
	IDBuilderEffortAB: {ID: IDBuilderEffortAB, Version: 1, Subcommands: []string{"refine"},
		Arms: []string{"builder_effort:low", "builder_effort:medium"}, Description: "builder reasoning effort low vs medium"},
	IDPairRoutingAB: {ID: IDPairRoutingAB, Version: 1, Subcommands: []string{"refine"},
		Arms: []string{"pair:default", "pair:codex_builder"}, Description: "default pair vs codex builder"},
	IDCriticEffortAB: {ID: IDCriticEffortAB, Version: 1, Subcommands: []string{"refine"},
		Arms: []string{"critic_effort:auto", "critic_effort:medium"}, Description: "critic effort auto vs medium"},
}

// Lookup returns a copy of the spec registered under id.
func Lookup(id string) (Spec, bool) {
	s, ok := registry[strings.ToLower(strings.TrimSpace(id))]
	if !ok {
		return Spec{}, false
	}
	return s.clone(), true
}

// IsRegistered reports whether id is a known experiment.
func IsRegistered(id string) bool {
	_, ok := Lookup(id)
	return ok
}

// List returns all specs sorted by ID.
func List() []Spec {
	out := make([]Spec, 0, len(registry))
	for _, s := range registry {
		out = append(out, s.clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// IsOff reports whether v disables experiments.
func IsOff(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "off", "none", "disabled":
		return true
	}
	return false
}

// TaskUnitKey derives a stable short key for a workspace/prompt pair.
func TaskUnitKey(workspaceFP, prompt string) string {
	p := strings.TrimSpace(prompt)
	if len(p) > maxPromptBytes {
		n := maxPromptBytes
		for n > 0 && !utf8.RuneStart(p[n]) {
			n--
		}
		p = p[:n]
	}
	sum := sha256.Sum256([]byte(workspaceFP + "\x00" + p))
	return hex.EncodeToString(sum[:8])
}

// AssignArm deterministically picks an arm for unitKey.
func AssignArm(spec Spec, salt, unitKey string) (string, float64) {
	if len(spec.Arms) == 0 {
		return "", 0
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s:%d:%s:%s", spec.ID, spec.Version, salt, unitKey)))
	return spec.Arms[int(sum[0])%len(spec.Arms)], 1.0 / float64(len(spec.Arms))
}

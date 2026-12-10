// Package paths resolves state directories and environment overrides for omni.
package paths

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// FirstEnv returns the first non-empty trimmed value from os.Getenv among names.
func FirstEnv(names ...string) string {
	for _, name := range names {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

// LegacyStateDir returns the legacy agent-runner state directory (<home>/.gemini/config/agent-runner).
func LegacyStateDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory: %w", err)
	}
	if home == "" {
		return "", fmt.Errorf("resolve user home directory: empty home")
	}
	return filepath.Join(home, ".gemini", "config", "agent-runner"), nil
}

// StateDir resolves the active state directory:
// OMNI_HOME -> AGENT_RUNNER_HOME -> existing legacy ~/.gemini/config/agent-runner -> os.UserConfigDir()/omni.
func StateDir() (string, error) {
	if env := FirstEnv("OMNI_HOME", "AGENT_RUNNER_HOME"); env != "" {
		return env, nil
	}
	if legacy, err := LegacyStateDir(); err == nil {
		if info, statErr := os.Stat(legacy); statErr == nil && info.IsDir() {
			return legacy, nil
		}
	}
	cfgDir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config directory: %w", err)
	}
	return filepath.Join(cfgDir, "omni"), nil
}

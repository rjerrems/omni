package paths

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFirstEnv(t *testing.T) {
	for _, tc := range []struct {
		name  string
		env   map[string]string
		names []string
		want  string
	}{
		{
			name:  "returns first non-empty trimmed",
			env:   map[string]string{"A_VAR": "  ", "B_VAR": " /tmp/b ", "C_VAR": "/tmp/c"},
			names: []string{"A_VAR", "B_VAR", "C_VAR"},
			want:  "/tmp/b",
		},
		{
			name:  "first wins over second",
			env:   map[string]string{"A_VAR": "/tmp/a", "B_VAR": "/tmp/b"},
			names: []string{"A_VAR", "B_VAR"},
			want:  "/tmp/a",
		},
		{
			name:  "all empty returns empty",
			env:   map[string]string{"A_VAR": "", "B_VAR": "   "},
			names: []string{"A_VAR", "B_VAR"},
			want:  "",
		},
		{
			name:  "no names returns empty",
			names: nil,
			want:  "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if got := FirstEnv(tc.names...); got != tc.want {
				t.Fatalf("FirstEnv(%v) = %q, want %q", tc.names, got, tc.want)
			}
		})
	}
}

func TestStateDirAndLegacyStateDir(t *testing.T) {
	for _, tc := range []struct {
		name              string
		omniHome          string
		agentHome         string
		createLegacy      bool
		legacyIsFile      bool
		wantLegacyOnly    bool
		wantSuffix        string
		wantUserConfigDir bool
		wantExact         string
	}{
		{
			name:         "OMNI_HOME wins over AGENT_RUNNER_HOME and legacy",
			omniHome:     " /tmp/custom-omni ",
			agentHome:    "/tmp/custom-agent",
			createLegacy: true,
			wantExact:    "/tmp/custom-omni",
		},
		{
			name:         "AGENT_RUNNER_HOME wins over legacy",
			agentHome:    " /tmp/custom-agent ",
			createLegacy: true,
			wantExact:    "/tmp/custom-agent",
		},
		{
			name:         "existing legacy dir reused when env unset",
			createLegacy: true,
			wantSuffix:   filepath.Join(".gemini", "config", "agent-runner"),
		},
		{
			name:              "file at legacy path is ignored and falls back to UserConfigDir/omni",
			legacyIsFile:      true,
			wantUserConfigDir: true,
		},
		{
			name:              "clean home and XDG_CONFIG_HOME resolves to UserConfigDir/omni",
			wantUserConfigDir: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			xdg := filepath.Join(home, "xdg-cfg")
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", xdg)
			t.Setenv("OMNI_HOME", tc.omniHome)
			t.Setenv("AGENT_RUNNER_HOME", tc.agentHome)

			legacyPath := filepath.Join(home, ".gemini", "config", "agent-runner")
			if tc.createLegacy {
				if err := os.MkdirAll(legacyPath, 0o700); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
			} else if tc.legacyIsFile {
				if err := os.MkdirAll(filepath.Dir(legacyPath), 0o700); err != nil {
					t.Fatalf("MkdirAll: %v", err)
				}
				if err := os.WriteFile(legacyPath, []byte("not-a-dir"), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
			}

			gotLegacy, err := LegacyStateDir()
			if err != nil {
				t.Fatalf("LegacyStateDir() error = %v", err)
			}
			if gotLegacy != legacyPath {
				t.Fatalf("LegacyStateDir() = %q, want %q", gotLegacy, legacyPath)
			}

			got, err := StateDir()
			if err != nil {
				t.Fatalf("StateDir() error = %v", err)
			}
			want := tc.wantExact
			if tc.wantUserConfigDir {
				cfgDir, err := os.UserConfigDir()
				if err != nil {
					t.Fatalf("os.UserConfigDir() error = %v", err)
				}
				want = filepath.Join(cfgDir, "omni")
			} else if want == "" {
				want = filepath.Join(home, tc.wantSuffix)
			}
			if got != want {
				t.Fatalf("StateDir() = %q, want %q", got, want)
			}
		})
	}
}

package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/runner"
)

func TestLoadManifest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		json    string
		wantErr string
		check   func(t *testing.T, m Manifest, dir string)
	}{
		{
			name: "valid multi-track manifest",
			json: `{
				"version": 1,
				"tasks": [
					{
						"id": "T1-01",
						"track": "T1",
						"repo": "/tmp/repo",
						"base_sha": "abc123",
						"prompt": "fix bug",
						"holdout_verify": ["go test ./..."]
					},
					{
						"id": "T2-01",
						"track": "T2",
						"repo": "/tmp/repo",
						"base_sha": "def456",
						"prompt": "add feature",
						"holdout_verify": ["go test ./..."]
					},
					{
						"id": "T3-clean",
						"track": "T3",
						"repo": "/tmp/repo",
						"base_sha": "abc123",
						"prompt": "review diff",
						"clean": true
					},
					{
						"id": "T3-bug",
						"track": "T3",
						"repo": "/tmp/repo",
						"base_sha": "abc123",
						"prompt": "review diff",
						"min_severity": "high",
						"expected_defects": [{"id": "d1", "file": "a.go", "keywords": ["nil"], "min_severity": "nit"}]
					},
					{
						"id": "T5-01",
						"track": "T5",
						"prompt": "research topic",
						"tier": "balanced",
						"timeout_seconds": 60,
						"checklist": [{"id": "evidence"}]
					}
				]
			}`,
			check: func(t *testing.T, m Manifest, dir string) {
				t.Helper()
				if m.Version != 1 || len(m.Tasks) != 5 {
					t.Fatalf("got version=%d tasks=%d, want 1 and 5", m.Version, len(m.Tasks))
				}
				if m.Tasks[2].MinSeverity != "medium" {
					t.Fatalf("T3-clean default MinSeverity = %q, want medium", m.Tasks[2].MinSeverity)
				}
				if m.Tasks[3].MinSeverity != "high" {
					t.Fatalf("T3-bug MinSeverity = %q, want high", m.Tasks[3].MinSeverity)
				}
				if !filepath.IsAbs(dir) {
					t.Fatalf("manifest dir %q is not absolute", dir)
				}
			},
		},
		{
			name:    "duplicate task id",
			json:    `{"version":1,"tasks":[{"id":"dup","track":"T5","prompt":"a"},{"id":"dup","track":"T5","prompt":"b"}]}`,
			wantErr: "duplicate task id",
		},
		{
			name:    "invalid track",
			json:    `{"version":1,"tasks":[{"id":"bad","track":"T9","prompt":"a"}]}`,
			wantErr: "invalid track",
		},
		{
			name:    "T1 missing holdout_verify",
			json:    `{"version":1,"tasks":[{"id":"t1","track":"T1","repo":"/r","base_sha":"abc","prompt":"p"}]}`,
			wantErr: "holdout_verify is required",
		},
		{
			name:    "T1 empty holdout_verify entry",
			json:    `{"version":1,"tasks":[{"id":"t1","track":"T1","repo":"/r","base_sha":"abc","prompt":"p","holdout_verify":[""]}]}`,
			wantErr: "holdout_verify[0] cannot be blank",
		},
		{
			name:    "T2 whitespace-only holdout_verify entry",
			json:    `{"version":1,"tasks":[{"id":"t2","track":"T2","repo":"/r","base_sha":"abc","prompt":"p","holdout_verify":["go test ./...","  \t\n"]}]}`,
			wantErr: "holdout_verify[1] cannot be blank",
		},
		{
			name:    "T2 missing base_sha",
			json:    `{"version":1,"tasks":[{"id":"t2","track":"T2","repo":"/r","prompt":"p","holdout_verify":["true"]}]}`,
			wantErr: "base_sha is required",
		},
		{
			name:    "T3 missing clean and expected_defects",
			json:    `{"version":1,"tasks":[{"id":"t3","track":"T3","repo":"/r","base_sha":"abc","prompt":"p"}]}`,
			wantErr: "requires clean=true or expected_defects",
		},
		{
			name:    "T3 clean and expected_defects mutually exclusive",
			json:    `{"version":1,"tasks":[{"id":"t3","track":"T3","repo":"/r","base_sha":"abc","prompt":"p","clean":true,"expected_defects":[{"id":"d1","file":"a.go","keywords":["x"]}]}]}`,
			wantErr: "clean cannot be true",
		},
		{
			name:    "T5 missing prompt",
			json:    `{"version":1,"tasks":[{"id":"t5","track":"T5"}]}`,
			wantErr: "prompt is required",
		},
		{
			name:    "invalid task severity",
			json:    `{"tasks":[{"id":"t3","track":"T3","prompt":"p","repo":"/r","base_sha":"abc","clean":true,"min_severity":"major"}]}`,
			wantErr: "invalid min_severity",
		},
		{
			name:    "invalid defect severity",
			json:    `{"tasks":[{"id":"t3","track":"T3","prompt":"p","repo":"/r","base_sha":"abc","expected_defects":[{"id":"d1","min_severity":"major"}]}]}`,
			wantErr: "expected_defects[0] has invalid min_severity",
		},
		{
			name:    "invalid tier",
			json:    `{"tasks":[{"id":"t5","track":"T5","prompt":"p","tier":"auto"}]}`,
			wantErr: "invalid tier",
		},
		{
			name:    "negative timeout",
			json:    `{"tasks":[{"id":"t5","track":"T5","prompt":"p","timeout_seconds":-1}]}`,
			wantErr: "timeout_seconds must be non-negative",
		},
		{
			name:    "missing defect id",
			json:    `{"tasks":[{"id":"t3","track":"T3","prompt":"p","repo":"/r","base_sha":"abc","expected_defects":[{}]}]}`,
			wantErr: "expected_defects[0] requires id",
		},
		{
			name:    "blank checklist id",
			json:    `{"tasks":[{"id":"t5","track":"T5","prompt":"p","checklist":[{"id":" "}]}]}`,
			wantErr: "checklist[0] requires id",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "manifest.json")
			if err := os.WriteFile(path, []byte(tc.json), 0o600); err != nil {
				t.Fatalf("write manifest: %v", err)
			}
			m, gotDir, err := LoadManifest(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("LoadManifest err = %v, want substring %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadManifest unexpected err: %v", err)
			}
			if gotDir != dir {
				t.Fatalf("manifest dir = %q, want %q", gotDir, dir)
			}
			if tc.check != nil {
				tc.check(t, m, gotDir)
			}
		})
	}
}

func TestSandboxIsolationAndInspection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	repo := t.TempDir()
	mustGit := func(args ...string) string {
		t.Helper()
		out, err := gitOutput(ctx, repo, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(out)
	}

	mustGit("init", "-q")
	mustGit("config", "user.name", "tester")
	mustGit("config", "user.email", "tester@local")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write base file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "tracked.txt"), []byte("unchanged\n"), 0o644); err != nil {
		t.Fatalf("write tracked file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.ign\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "AGENTS.md"), []byte("policy\n"), 0o644); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}
	mustGit("add", "-A")
	mustGit("commit", "-q", "-m", "base commit")
	baseSHA := mustGit("rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("future-fix\n"), 0o644); err != nil {
		t.Fatalf("write fix file: %v", err)
	}
	mustGit("add", "-A")
	mustGit("commit", "-q", "-m", "future fix commit")
	fixSHA := mustGit("rev-parse", "HEAD")

	patchText, err := gitOutput(ctx, repo, "diff", baseSHA, fixSHA)
	if err != nil {
		t.Fatalf("generate patch: %v", err)
	}
	manifestDir := t.TempDir()
	patchPath := filepath.Join(manifestDir, "fix.patch")
	if err := os.WriteFile(patchPath, []byte(patchText), 0o600); err != nil {
		t.Fatalf("write patch: %v", err)
	}

	sb, err := PrepareWorkspace(ctx, repo, baseSHA, "test -f app.txt")
	if err != nil {
		t.Fatalf("PrepareWorkspace: %v", err)
	}
	defer func() { _ = sb.Close() }()

	gotContent, err := os.ReadFile(filepath.Join(sb.Dir, "app.txt"))
	if err != nil {
		t.Fatalf("read exported app.txt: %v", err)
	}
	if string(gotContent) != "base\n" {
		t.Fatalf("exported app.txt = %q, want %q", string(gotContent), "base\n")
	}

	logOut, err := gitOutput(ctx, sb.Dir, "log", "--oneline")
	if err != nil {
		t.Fatalf("git log in sandbox: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(logOut), "\n")
	if len(lines) != 1 {
		t.Fatalf("sandbox commit count = %d (%q), want 1", len(lines), logOut)
	}

	if err := sb.ApplyUncommittedPatch(ctx, patchPath); err != nil {
		t.Fatalf("ApplyUncommittedPatch: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sb.Dir, "new_file.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}

	diffText, changedFiles, err := sb.DiffFromHead(ctx)
	if err != nil {
		t.Fatalf("DiffFromHead: %v", err)
	}
	if !strings.Contains(diffText, "+future-fix") {
		t.Fatalf("diff missing +future-fix:\n%s", diffText)
	}
	if !strings.Contains(diffText, "+++ b/new_file.txt\n") || !strings.Contains(diffText, "+untracked\n") {
		t.Fatalf("diff missing untracked addition:\n%s", diffText)
	}
	if !slices.Equal(changedFiles, []string{"app.txt", "new_file.txt"}) {
		t.Fatalf("changedFiles = %v, want [app.txt new_file.txt]", changedFiles)
	}

	holdoutSrc := filepath.Join(manifestDir, "holdouts", "h_test.go")
	if err := os.MkdirAll(filepath.Dir(holdoutSrc), 0o755); err != nil {
		t.Fatalf("mkdir holdouts: %v", err)
	}
	if err := os.WriteFile(holdoutSrc, []byte("package app\n"), 0o600); err != nil {
		t.Fatalf("write holdout source: %v", err)
	}

	if err := sb.InjectHoldoutFiles(manifestDir, []HoldoutFile{{Path: "pkg/h_test.go", Source: "holdouts/h_test.go"}}); err != nil {
		t.Fatalf("InjectHoldoutFiles valid: %v", err)
	}
	if _, err := os.Stat(filepath.Join(sb.Dir, "pkg", "h_test.go")); err != nil {
		t.Fatalf("holdout file missing: %v", err)
	}

	if err := sb.InjectHoldoutFiles(manifestDir, []HoldoutFile{{Path: "../escape.txt", Source: "holdouts/h_test.go"}}); err == nil {
		t.Fatal("expected traversal error for ../escape.txt")
	}
	if err := sb.InjectHoldoutFiles(manifestDir, []HoldoutFile{{Path: "app.txt", Source: "holdouts/h_test.go"}}); err == nil {
		t.Fatal("expected error when overwriting arm-modified file app.txt")
	}
	if err := sb.InjectHoldoutFiles(manifestDir, []HoldoutFile{{Path: "tracked.txt", Source: "holdouts/h_test.go"}}); err == nil {
		t.Fatal("expected error when overwriting unchanged tracked file tracked.txt")
	}
	if err := os.WriteFile(filepath.Join(sb.Dir, "arm.ign"), []byte("ignored\n"), 0o644); err != nil {
		t.Fatalf("write ignored file: %v", err)
	}
	if err := sb.InjectHoldoutFiles(manifestDir, []HoldoutFile{{Path: "arm.ign", Source: "holdouts/h_test.go"}}); err == nil {
		t.Fatal("expected error when overwriting ignored file arm.ign")
	}

	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("secret\n"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(sb.Dir, "symdir")); err != nil {
		t.Fatalf("symlink parent: %v", err)
	}
	if err := sb.InjectHoldoutFiles(manifestDir, []HoldoutFile{{Path: "symdir/escaped.go", Source: "holdouts/h_test.go"}}); err == nil {
		t.Fatal("expected error when injecting through symlinked parent directory")
	}
	inWSTarget := filepath.Join(sb.Dir, "in_ws_target")
	if err := os.MkdirAll(inWSTarget, 0o755); err != nil {
		t.Fatalf("mkdir in-workspace target: %v", err)
	}
	if err := os.Symlink("in_ws_target", filepath.Join(sb.Dir, "rel_symdir")); err != nil {
		t.Fatalf("relative symlink parent: %v", err)
	}
	if err := sb.InjectHoldoutFiles(manifestDir, []HoldoutFile{{Path: "rel_symdir/in_ws.go", Source: "holdouts/h_test.go"}}); err == nil {
		t.Fatal("expected error when injecting through in-workspace relative symlink parent")
	}
	if err := sb.InjectHoldoutFiles(manifestDir, []HoldoutFile{{Path: "rel_symdir/nested/in_ws.go", Source: "holdouts/h_test.go"}}); err == nil {
		t.Fatal("expected error when injecting through nested in-workspace relative symlink parent")
	}
	entries, err := os.ReadDir(inWSTarget)
	if err != nil {
		t.Fatalf("read in-workspace target dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected in-workspace target dir to remain unchanged, found %d entries", len(entries))
	}
	if err := os.Symlink(outsideFile, filepath.Join(sb.Dir, "symleaf.go")); err != nil {
		t.Fatalf("symlink leaf: %v", err)
	}
	if err := sb.InjectHoldoutFiles(manifestDir, []HoldoutFile{{Path: "symleaf.go", Source: "holdouts/h_test.go"}}); err == nil {
		t.Fatal("expected error when injecting onto symlinked leaf")
	}
	if err := os.Symlink(outsideFile, filepath.Join(manifestDir, "holdouts", "sym_src.go")); err != nil {
		t.Fatalf("symlink source: %v", err)
	}
	if err := sb.InjectHoldoutFiles(manifestDir, []HoldoutFile{{Path: "pkg/from_sym.go", Source: "holdouts/sym_src.go"}}); err == nil {
		t.Fatal("expected error when reading symlinked holdout source")
	}

	// Simulate an arm committing an edit and renaming AGENTS.md into an allowed dir.
	if err := os.MkdirAll(filepath.Join(sb.Dir, "allowed"), 0o755); err != nil {
		t.Fatalf("mkdir allowed: %v", err)
	}
	if err := runGit(ctx, sb.Dir, "mv", "AGENTS.md", "allowed/AGENTS.md"); err != nil {
		t.Fatalf("git mv AGENTS.md: %v", err)
	}
	if err := runGit(ctx, sb.Dir, "commit", "-q", "-m", "arm sneaky commit"); err != nil {
		t.Fatalf("arm commit: %v", err)
	}
	_, afterCommitFiles, err := sb.DiffFromHead(ctx)
	if err != nil {
		t.Fatalf("DiffFromHead after arm commit: %v", err)
	}
	if !slices.Contains(afterCommitFiles, "AGENTS.md") {
		t.Fatalf("expected AGENTS.md in changed files after commit/rename, got %v", afterCommitFiles)
	}
	violations := CheckScope(afterCommitFiles, []string{"allowed/"})
	if !slices.Contains(violations, "AGENTS.md") {
		t.Fatalf("expected CheckScope to flag renamed/committed AGENTS.md, got %v", violations)
	}
}

func TestSandboxIgnoredPolicyFiles(t *testing.T) {
	t.Parallel()
	repo, _, _ := evalFixtureRepo(t)
	writeEvalFile(t, filepath.Join(repo, ".gitignore"), ".claude/\n*.cache\n")
	if err := runGit(t.Context(), repo, "add", ".gitignore"); err != nil {
		t.Fatal(err)
	}
	if err := runGit(t.Context(), repo, "commit", "-qm", "ignore local files"); err != nil {
		t.Fatal(err)
	}
	base, err := gitOutput(t.Context(), repo, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		prewarm string
		write   bool
	}{
		{name: "unchanged prewarm policy", prewarm: "mkdir .claude && echo baseline > .claude/settings.json"},
		{name: "new ignored policy", write: true},
		{name: "modified ignored policy", prewarm: "mkdir .claude && echo baseline > .claude/settings.json", write: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb, err := PrepareWorkspace(t.Context(), repo, strings.TrimSpace(base), tc.prewarm)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sb.Close() })
			const policy = ".claude/settings.json"
			var want []string
			if tc.write {
				if err := os.MkdirAll(filepath.Join(sb.Dir, ".claude"), 0o755); err != nil {
					t.Fatal(err)
				}
				writeEvalFile(t, filepath.Join(sb.Dir, policy), "changed\n")
				want = []string{policy}
			}
			writeEvalFile(t, filepath.Join(sb.Dir, "build.cache"), "ignored\n")
			_, changed, err := sb.DiffFromHead(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(changed, want) || !slices.Equal(CheckScope(changed, []string{"./"}), want) {
				t.Errorf("changed paths = %v, scope violations = %v, want %v for both", changed, CheckScope(changed, []string{"./"}), want)
			}
		})
	}
}

func TestPrepareWorkspaceGitIsolation(t *testing.T) {
	repo, base, _ := evalFixtureRepo(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	missingGitDir := filepath.Join(home, "missing")
	t.Setenv("GIT_DIR", missingGitDir)
	t.Setenv("GIT_WORK_TREE", missingGitDir)
	t.Setenv("GIT_INDEX_FILE", missingGitDir)
	t.Setenv("GIT_CONFIG_COUNT", "invalid")
	hooks := filepath.Join(home, "hooks")
	if err := os.Mkdir(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooks, "pre-commit"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeEvalFile(t, filepath.Join(home, ".gitconfig"), "[core]\n\thooksPath = "+hooks+"\n[commit]\n\tgpgsign = true\n")

	sb, err := PrepareWorkspace(t.Context(), repo, base, "echo prewarmed > value")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sb.Close() })
	log, err := gitOutput(t.Context(), sb.Dir, "log", "--format=%s")
	if err != nil {
		t.Fatal(err)
	}
	if log != "prewarm\nbaseline\n" {
		t.Errorf("git log = %q, want prewarm and baseline commits", log)
	}
}

func TestExportArchiveMissingGitDoesNotHang(t *testing.T) {
	// Not parallel because it modifies PATH via t.Setenv.
	binDir := t.TempDir()
	tarPath, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("tar not available")
	}
	if err := os.Symlink(tarPath, filepath.Join(binDir, "tar")); err != nil {
		t.Fatalf("symlink tar: %v", err)
	}
	t.Setenv("PATH", binDir)

	err = exportArchive(context.Background(), t.TempDir(), "HEAD", t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "start git archive") {
		t.Fatalf("expected start git archive error, got %v", err)
	}
}

func TestExportArchiveTarEarlyExitDoesNotHang(t *testing.T) {
	// Not parallel because it modifies PATH via t.Setenv.
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}

	repo := t.TempDir()
	ctx := context.Background()
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.name", "tester"},
		{"config", "user.email", "tester@local"},
	} {
		if err := runGit(ctx, repo, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	// Write more than a standard pipe buffer (512 KiB) so git archive blocks if
	// the parent leaves the read end open after tar exits early.
	if err := os.WriteFile(filepath.Join(repo, "large.bin"), bytes.Repeat([]byte("A"), 512*1024), 0o644); err != nil {
		t.Fatalf("write large file: %v", err)
	}
	if err := runGit(ctx, repo, "add", "-A"); err != nil {
		t.Fatalf("git add: %v", err)
	}
	if err := runGit(ctx, repo, "commit", "-q", "-m", "large"); err != nil {
		t.Fatalf("git commit: %v", err)
	}

	binDir := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
		t.Fatalf("symlink git: %v", err)
	}
	if err := os.WriteFile(filepath.Join(binDir, "tar"), []byte("#!/bin/sh\nexit 2\n"), 0o755); err != nil {
		t.Fatalf("write fake tar: %v", err)
	}
	t.Setenv("PATH", binDir)

	timeoutCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = exportArchive(timeoutCtx, repo, "HEAD", t.TempDir())
	if err == nil {
		t.Fatal("expected exportArchive error when tar exits early")
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(timeoutCtx.Err(), context.DeadlineExceeded) {
		t.Fatalf("exportArchive hung until timeout: %v", err)
	}
	if !strings.Contains(err.Error(), "tar extract") {
		t.Fatalf("expected tar extract error, got %v", err)
	}
}

func TestCheckScope(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		changed []string
		allowed []string
		want    []string
	}{
		{
			name:    "all within allowed exact and prefix",
			changed: []string{"internal/eval/manifest.go", "internal/eval/sandbox.go", "cmd/main.go"},
			allowed: []string{"internal/eval/", "cmd/main.go"},
			want:    nil,
		},
		{
			name:    "out of scope and protected paths",
			changed: []string{"internal/eval/manifest.go", "internal/runner/refine.go", "AGENTS.md", "sub/.claude/settings.json"},
			allowed: []string{"internal/eval/"},
			want:    []string{"internal/runner/refine.go", "AGENTS.md", "sub/.claude/settings.json"},
		},
		{
			name:    "empty allowed still blocks protected paths",
			changed: []string{"internal/eval/manifest.go", "CLAUDE.md", ".gemini/rules.md"},
			allowed: nil,
			want:    []string{"CLAUDE.md", ".gemini/rules.md"},
		},
		{
			name:    "repo root with trailing slash",
			changed: []string{"pkg/a.go", ".claude/settings.json"},
			allowed: []string{"./"},
			want:    []string{".claude/settings.json"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := CheckScope(tc.changed, tc.allowed)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("CheckScope = %v, want %v", got, tc.want)
			}
		})
	}
}

type recordedInvocation struct {
	args       []string
	env        map[string]string
	stdin      string
	schema     string
	schemaPath string
}

func parseInvocationLog(t *testing.T, path string) []recordedInvocation {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read invocation log %q: %v", path, err)
	}
	var out []recordedInvocation
	var cur *recordedInvocation
	for _, rec := range strings.Split(string(data), "\x00") {
		switch {
		case rec == "INVOCATION":
			out = append(out, recordedInvocation{env: make(map[string]string)})
			cur = &out[len(out)-1]
		case strings.HasPrefix(rec, "ARG:") && cur != nil:
			cur.args = append(cur.args, strings.TrimPrefix(rec, "ARG:"))
		case strings.HasPrefix(rec, "ENV:") && cur != nil:
			kv := strings.TrimPrefix(rec, "ENV:")
			if k, v, ok := strings.Cut(kv, "="); ok {
				cur.env[k] = v
			}
		case strings.HasPrefix(rec, "STDIN:") && cur != nil:
			cur.stdin = strings.TrimPrefix(rec, "STDIN:")
		case strings.HasPrefix(rec, "SCHEMA_PATH:") && cur != nil:
			cur.schemaPath = strings.TrimPrefix(rec, "SCHEMA_PATH:")
		case strings.HasPrefix(rec, "SCHEMA_FILE:") && cur != nil:
			schemaBytes, sErr := os.ReadFile(strings.TrimPrefix(rec, "SCHEMA_FILE:"))
			if sErr == nil {
				cur.schema = string(schemaBytes)
			}
		}
	}
	return out
}

func fakeOmniScript(invLog string) string {
	return `#!/bin/sh
{
  printf 'INVOCATION\0'
  for a in "$@"; do
    printf 'ARG:%s\0' "$a"
  done
  printf 'ENV:TOKEN_LEDGER_DISABLE=%s\0' "$TOKEN_LEDGER_DISABLE"
  printf 'ENV:OMNI_RUNS_DIR=%s\0' "$OMNI_RUNS_DIR"
  printf 'ENV:AGENT_RUNNER_RUNS_DIR=%s\0' "$AGENT_RUNNER_RUNS_DIR"
  printf 'STDIN:'
  cat
  printf '\0'
} >> "` + invLog + `"
if [ -n "$WRITE_RUN_RECORD" ] && [ -n "$AGENT_RUNNER_RUNS_DIR" ]; then
  printf '{"debug":true}\n' > "$AGENT_RUNNER_RUNS_DIR/debug.json"
fi
if [ -n "$EMIT_INVALID_JSON" ]; then
  printf 'not-json\n'
  exit 1
fi
case "$1" in
  review)
    cat <<'EOF'
{"ok":true,"returncode":0,"stop_reason":"ok","duration_s":1.2,"tokens_used":300,"reports":[{"provider":"claude","model":"claude-opus-5-5","verdict":"revise","summary":"found issue","findings":[{"id":"F1","severity":"high","category":"correctness","file":"a.go","line":10,"title":"bug","trigger":"nil","remediation":"check nil"}]}],"findings":[{"id":"F1","severity":"high","category":"correctness","file":"a.go","line":10,"title":"bug","trigger":"nil","remediation":"check nil"}]}
EOF
    ;;
  research)
    cat <<'EOF'
{"ok":true,"returncode":0,"stop_reason":"ok","duration_s":1.0,"tokens_used":200,"response":"researched"}
EOF
    ;;
  *)
    cat <<'EOF'
{"ok":true,"returncode":0,"stop_reason":"converged","duration_s":2.5,"tokens_used":1500,"cost_usd":0.02,"provider":"codex","model":"gpt-6.2-sol","builder":"codex","builder_model":"gpt-6.2-sol","critic":"claude","critic_model":"claude-opus-5-5","response":"fixed","attempts":[{"provider":"agy","model":"gemini-4-neon-high","token_usage":{"input_tokens":1000,"output_tokens":500}}]}
EOF
    ;;
esac
`
}

func TestOmniArm(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	invLog := filepath.Join(tmp, "omni-invocations.log")
	fakeBin := filepath.Join(tmp, "agent-runner")

	script := fakeOmniScript(invLog)
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake omni binary: %v", err)
	}

	wsDir := t.TempDir()
	arm := OmniArm{Spec: ArmSpec{Name: "omni", Kind: "omni", Binary: fakeBin, ModelsFile: "/tmp/models.json"}}

	t1Res := arm.Run(ctx, Task{
		ID:            "T1-01",
		Track:         "T1",
		Prompt:        "fix it",
		VisibleVerify: []string{"go test ./..."},
	}, wsDir)
	if !t1Res.OK || t1Res.Builder != "codex" || t1Res.Critic != "claude" || t1Res.TokensUsed != 1500 {
		t.Fatalf("unexpected T1 ArmResult: %+v", t1Res)
	}
	if t1Res.EstimatedCostUSD <= 0 {
		t.Fatalf("expected positive EstimatedCostUSD, got %v", t1Res.EstimatedCostUSD)
	}

	t3Res := arm.Run(ctx, Task{
		ID:     "T3-01",
		Track:  "T3",
		Prompt: "review it",
	}, wsDir)
	if !t3Res.OK || len(t3Res.Findings) != 1 || len(t3Res.Reviewers) != 1 || t3Res.Reviewers[0] != "claude/claude-opus-5-5" {
		t.Fatalf("unexpected T3 ArmResult: %+v", t3Res)
	}

	t5Res := arm.Run(ctx, Task{
		ID:     "T5-01",
		Track:  "T5",
		Prompt: "research it",
	}, wsDir)
	if !t5Res.OK || t5Res.Response != "researched" {
		t.Fatalf("unexpected T5 ArmResult: %+v", t5Res)
	}

	invs := parseInvocationLog(t, invLog)
	if len(invs) != 3 {
		t.Fatalf("expected 3 invocations, got %d", len(invs))
	}

	quotaIdx := func(args []string) string {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "--quota-file" {
				return args[i+1]
			}
		}
		return ""
	}
	q1, q2, q3 := quotaIdx(invs[0].args), quotaIdx(invs[1].args), quotaIdx(invs[2].args)
	if q1 == "" || q2 == "" || q3 == "" || q1 == q2 || q2 == q3 || q1 == q3 {
		t.Fatalf("expected distinct --quota-file paths per invocation, got %q, %q, %q", q1, q2, q3)
	}

	wantT1 := []string{"refine", "-C", wsDir, "--experiment", "off", "--verify", "go test ./...", "--quota-file", q1, "--format", "json", "--models-file", "/tmp/models.json", "-f", "-"}
	if !slices.Equal(invs[0].args, wantT1) {
		t.Fatalf("T1 args = %q, want %q", invs[0].args, wantT1)
	}
	wantT3 := []string{"review", "-C", wsDir, "--git-diff", "--tier", "deep", "--min-severity", "medium", "--quota-file", q2, "--format", "json", "--models-file", "/tmp/models.json", "-f", "-"}
	if !slices.Equal(invs[1].args, wantT3) {
		t.Fatalf("T3 args = %q, want %q", invs[1].args, wantT3)
	}
	wantT5 := []string{"research", "--tier", "balanced", "--quota-file", q3, "--format", "json", "--models-file", "/tmp/models.json", "-f", "-"}
	if !slices.Equal(invs[2].args, wantT5) {
		t.Fatalf("T5 args = %q, want %q", invs[2].args, wantT5)
	}

	r1, r2, r3 := invs[0].env["AGENT_RUNNER_RUNS_DIR"], invs[1].env["AGENT_RUNNER_RUNS_DIR"], invs[2].env["AGENT_RUNNER_RUNS_DIR"]
	if r1 == "" || r2 == "" || r3 == "" || r1 == r2 || r2 == r3 || r1 == r3 {
		t.Fatalf("expected distinct AGENT_RUNNER_RUNS_DIR per invocation, got %q, %q, %q", r1, r2, r3)
	}
	for i, inv := range invs {
		if inv.env["TOKEN_LEDGER_DISABLE"] != "1" {
			t.Fatalf("invocation %d TOKEN_LEDGER_DISABLE = %q, want 1", i, inv.env["TOKEN_LEDGER_DISABLE"])
		}
	}
	if invs[0].stdin != "fix it" {
		t.Fatalf("T1 stdin = %q, want %q", invs[0].stdin, "fix it")
	}
	if invs[1].stdin != "review it" {
		t.Fatalf("T3 stdin = %q, want %q", invs[1].stdin, "review it")
	}
	if invs[2].stdin != "research it" {
		t.Fatalf("T5 stdin = %q, want %q", invs[2].stdin, "research it")
	}

	// Verify ArtifactDir retains debug records even when stdout parsing fails.
	artifactRoot := filepath.Join(tmp, "retained")
	retainArm := OmniArm{Spec: ArmSpec{
		Name:        "omni-retain",
		Kind:        "omni",
		Binary:      fakeBin,
		ArtifactDir: artifactRoot,
		Env:         []string{"WRITE_RUN_RECORD=1", "EMIT_INVALID_JSON=1"},
	}}
	retainRes := retainArm.Run(ctx, Task{ID: "T1-err", Track: "T1", Prompt: "fail"}, wsDir)
	if retainRes.OK || retainRes.ArtifactDir == "" {
		t.Fatalf("expected failed run with populated ArtifactDir, got %+v", retainRes)
	}
	if _, err := os.Stat(filepath.Join(retainRes.ArtifactDir, "runs", "debug.json")); err != nil {
		t.Fatalf("expected retained debug.json in %q: %v", retainRes.ArtifactDir, err)
	}
}

func TestOmniArmDefaultModelsFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	defaultModels := filepath.Join(home, ".gemini", "config", "agent-runner", "models.json")
	if err := os.MkdirAll(filepath.Dir(defaultModels), 0o755); err != nil {
		t.Fatal(err)
	}
	omniModels := filepath.Join(home, "omni-models.json")
	hostModels := filepath.Join(home, "host-models.json")
	wsDir := t.TempDir()
	const armModels = "arm-models.json"
	for _, name := range []string{defaultModels, omniModels, hostModels, filepath.Join(wsDir, armModels)} {
		writeEvalFile(t, name, "{}")
	}
	for _, tc := range []struct {
		name, omniHost, host, override, want string
	}{
		{name: "default quota sibling", want: defaultModels},
		{name: "host environment", host: hostModels, want: hostModels},
		{name: "omni host overrides legacy host and default", omniHost: "  " + omniModels + "  ", host: hostModels, want: omniModels},
		{name: "whitespace omni falls back to legacy host", omniHost: "   ", host: hostModels, want: hostModels},
		{name: "arm environment overrides host", host: hostModels, override: armModels, want: armModels},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inheritedRuns := filepath.Join(t.TempDir(), "inherited-runs")
			t.Setenv("OMNI_RUNS_DIR", inheritedRuns)
			t.Setenv("OMNI_MODELS_FILE", tc.omniHost)
			t.Setenv("AGENT_RUNNER_MODELS_FILE", tc.host)
			tmp := t.TempDir()
			invLog := filepath.Join(tmp, "invocations")
			bin := filepath.Join(tmp, "agent-runner")
			if err := os.WriteFile(bin, []byte(fakeOmniScript(invLog)), 0o755); err != nil {
				t.Fatal(err)
			}
			arm := OmniArm{Spec: ArmSpec{Binary: bin}}
			if tc.override != "" {
				arm.Spec.Env = []string{"AGENT_RUNNER_MODELS_FILE=" + tc.override}
			}
			if result := arm.Run(t.Context(), Task{Track: "T5", Prompt: "research"}, wsDir); !result.OK {
				t.Fatalf("arm failed: %+v", result)
			}
			invs := parseInvocationLog(t, invLog)
			if len(invs) != 1 {
				t.Fatalf("got %d invocations, want 1", len(invs))
			}
			inv := invs[0]
			if inv.env["OMNI_RUNS_DIR"] == "" || inv.env["OMNI_RUNS_DIR"] == inheritedRuns || inv.env["OMNI_RUNS_DIR"] != inv.env["AGENT_RUNNER_RUNS_DIR"] {
				t.Fatalf("expected isolated OMNI_RUNS_DIR == AGENT_RUNNER_RUNS_DIR != %q, got omni=%q legacy=%q", inheritedRuns, inv.env["OMNI_RUNS_DIR"], inv.env["AGENT_RUNNER_RUNS_DIR"])
			}
			runDir := filepath.Dir(inv.env["AGENT_RUNNER_RUNS_DIR"])
			quotaFile := filepath.Join(runDir, "quota.json")
			want := []string{"research", "--tier", "balanced", "--quota-file", quotaFile, "--format", "json", "--models-file", tc.want, "-f", "-"}
			if !filepath.IsAbs(runDir) || runDir == filepath.Dir(defaultModels) || !slices.Equal(inv.args, want) {
				t.Errorf("args = %q, want %q with an isolated quota file", inv.args, want)
			}
		})
	}
}

func TestArmTimeoutWithInheritedOutput(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"omni", "native-agy"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			bin := filepath.Join(dir, name)
			pidFile := filepath.Join(dir, "child.pid")
			const script = "#!/bin/sh\nsleep 30 &\nprintf '%s\\n' \"$!\" > child.pid\nwait\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				// Kill the fixture child if process-group cleanup regresses.
				if data, err := os.ReadFile(pidFile); err == nil {
					if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil && pid > 0 {
						if child, err := os.FindProcess(pid); err == nil {
							_ = child.Kill()
						}
					}
				}
			})
			spec := ArmSpec{Name: name, Binary: bin}
			var arm Arm = OmniArm{Spec: spec}
			if name == "native-agy" {
				arm = NativeAGYArm{Spec: spec}
			}
			result := make(chan ArmResult, 1)
			go func() {
				result <- arm.Run(t.Context(), Task{Track: "T5", Prompt: "research", TimeoutSeconds: 1}, dir)
			}()
			select {
			case got := <-result:
				if _, err := os.Stat(pidFile); err != nil {
					t.Fatalf("fixture did not start a background child: %v", err)
				}
				if got.OK || !got.InfraError || got.StopReason != runner.StopReasonTimeout {
					t.Errorf("arm result = %+v, want timeout infrastructure error", got)
				}
			case <-time.After(12 * time.Second):
				t.Fatal("arm timed out without returning after process-group cleanup")
			}
		})
	}
}

func TestArmInfraError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, json, reason string
		code               int
		native, infraError bool
	}{
		{name: "agy exit 2", native: true, json: `{"result":"failed"}`, code: 2, reason: runner.StopReasonProviderError, infraError: true},
		{name: "agy malformed json", native: true, json: "{", code: 2, reason: runner.StopReasonProviderError, infraError: true},
		{name: "agy envelope error", native: true, json: `{"errors":["failed"]}`, reason: runner.StopReasonProviderError, infraError: true},
		{name: "omni contract error", json: `{"stop_reason":"contract_error","returncode":2}`, code: 2, reason: runner.StopReasonContractError, infraError: true},
		{name: "omni rollback failed", json: `{"stop_reason":"rollback_failed","returncode":2}`, code: 2, reason: runner.StopReasonRollbackFailed, infraError: true},
		{name: "omni protected path", json: `{"stop_reason":"protected_path_violation","returncode":2}`, code: 2, reason: runner.StopReasonProtectedPathViolation},
		{name: "omni critic mutation", json: `{"stop_reason":"critic_mutation","returncode":2}`, code: 2, reason: runner.StopReasonCriticMutation},
		{name: "omni verify failed", json: `{"returncode":3}`, code: int(runner.ExitVerifyFailed), reason: runner.StopReasonVerifyFailed},
		{name: "omni max rounds", json: `{"returncode":4}`, code: int(runner.ExitMaxRounds), reason: runner.StopReasonMaxRounds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			bin := filepath.Join(dir, "fake-arm")
			const script = "#!/bin/sh\nprintf '%s\\n' \"$OUTPUT\"\nexit \"$EXIT_CODE\"\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			spec := ArmSpec{Binary: bin, Env: []string{"OUTPUT=" + tc.json, "EXIT_CODE=" + strconv.Itoa(tc.code)}}
			var arm Arm = OmniArm{Spec: spec}
			if tc.native {
				arm = NativeAGYArm{Spec: spec}
			}
			got := arm.Run(t.Context(), Task{Track: "T5", Prompt: "research"}, dir)
			wantCode := tc.code
			if wantCode == 0 {
				wantCode = int(runner.ExitProviderError)
			}
			if got.OK || got.InfraError != tc.infraError || got.StopReason != tc.reason || got.ReturnCode != wantCode {
				t.Errorf("result = %+v, want infra=%t, reason=%q, code=%d", got, tc.infraError, tc.reason, wantCode)
			}
		})
	}
}

func TestOmniArmRelativeArtifactDir(t *testing.T) {
	// Not parallel because it calls t.Chdir.
	ctx := context.Background()
	callerDir := t.TempDir()
	wsDir := t.TempDir()
	binDir := t.TempDir()
	invLog := filepath.Join(binDir, "omni-invocations.log")
	fakeBin := filepath.Join(binDir, "agent-runner")
	if err := os.WriteFile(fakeBin, []byte(fakeOmniScript(invLog)), 0o755); err != nil {
		t.Fatalf("write fake omni binary: %v", err)
	}

	t.Chdir(callerDir)
	arm := OmniArm{Spec: ArmSpec{
		Name:        "omni-rel",
		Kind:        "omni",
		Binary:      fakeBin,
		ArtifactDir: "rel-artifacts",
		Env:         []string{"WRITE_RUN_RECORD=1", "EMIT_INVALID_JSON=1"},
	}}
	res := arm.Run(ctx, Task{ID: "T1-rel", Track: "T1", Prompt: "fix"}, wsDir)
	if res.OK {
		t.Fatalf("expected failed run with invalid json, got %+v", res)
	}
	wantPrefix := filepath.Join(callerDir, "rel-artifacts") + string(filepath.Separator)
	if !filepath.IsAbs(res.ArtifactDir) || !strings.HasPrefix(res.ArtifactDir, wantPrefix) {
		t.Fatalf("ArtifactDir = %q, want absolute path under %q", res.ArtifactDir, wantPrefix)
	}
	if _, err := os.Stat(filepath.Join(res.ArtifactDir, "runs", "debug.json")); err != nil {
		t.Fatalf("expected retained debug.json in caller artifact dir %q: %v", res.ArtifactDir, err)
	}
	if _, err := os.Stat(filepath.Join(wsDir, "rel-artifacts")); !os.IsNotExist(err) {
		t.Fatalf("expected no relative artifact dir inside wsDir, stat err = %v", err)
	}
	invs := parseInvocationLog(t, invLog)
	if len(invs) != 1 {
		t.Fatalf("expected 1 invocation, got %d", len(invs))
	}
	if gotRuns := invs[0].env["AGENT_RUNNER_RUNS_DIR"]; gotRuns != filepath.Join(res.ArtifactDir, "runs") {
		t.Fatalf("AGENT_RUNNER_RUNS_DIR = %q, want %q", gotRuns, filepath.Join(res.ArtifactDir, "runs"))
	}
}

func TestNativeAGYArmAndLeakDetection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	tmp := t.TempDir()
	invLog := filepath.Join(tmp, "agy-invocations.log")
	capturedSchema := filepath.Join(tmp, "captured-schema.json")
	fakeAGY := filepath.Join(tmp, "agy")

	script := `#!/bin/sh
{
  printf 'INVOCATION\0'
  prev=""
  for a in "$@"; do
    printf 'ARG:%s\0' "$a"
    if [ "$prev" = "--json-schema" ] && [ -f "$a" ]; then
      cp "$a" "` + capturedSchema + `"
      printf 'SCHEMA_PATH:%s\0' "$a"
      printf 'SCHEMA_FILE:%s\0' "` + capturedSchema + `"
    fi
    prev="$a"
  done
  printf 'ENV:TOKEN_LEDGER_DISABLE=%s\0' "$TOKEN_LEDGER_DISABLE"
  printf 'ENV:OMNI_RUNS_DIR=%s\0' "$OMNI_RUNS_DIR"
  printf 'ENV:AGENT_RUNNER_RUNS_DIR=%s\0' "$AGENT_RUNNER_RUNS_DIR"
} >> "` + invLog + `"
if [ -n "$TRIGGER_SHIM_LEAK" ]; then
  omni --version >/dev/null 2>&1 || true
  agent-runner --version >/dev/null 2>&1 || true
fi
if [ -n "$TRIGGER_RUNS_LEAK" ] && [ -n "$AGENT_RUNNER_RUNS_DIR" ]; then
  printf '{"leak":true}\n' > "$AGENT_RUNNER_RUNS_DIR/leaked-run.json"
fi
if [ -n "$FAKE_AGY_JSON" ]; then
  printf '%s\n' "$FAKE_AGY_JSON"
  exit 0
fi
if echo "$*" | grep -q -- "--json-schema"; then
  cat <<'EOF'
{"result":"","structured_output":{"verdict":"revise","summary":"found one defect","findings":[{"id":"F1","severity":"medium","category":"correctness","file":"x.go","line":3,"title":"bug","trigger":"x","remediation":"fix"}],"inspected_scope":["x.go"],"unverified_areas":[]},"usage":{"total_tokens":400,"input_tokens":300,"output_tokens":100}}
EOF
  exit 0
fi
cat <<'EOF'
{"result":"done","usage":{"total_tokens":1000,"input_tokens":800,"output_tokens":200}}
EOF
`
	if err := os.WriteFile(fakeAGY, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake agy binary: %v", err)
	}

	wsDir := t.TempDir()
	arm := NativeAGYArm{Spec: ArmSpec{Name: "native-agy", Kind: "native-agy", Binary: fakeAGY}}

	resT1 := arm.Run(ctx, Task{
		ID:            "T1-01",
		Track:         "T1",
		Prompt:        "fix bug",
		VisibleVerify: []string{"go test ./..."},
	}, wsDir)
	if !resT1.OK || resT1.NativeLeakDetected || resT1.TokensUsed != 1000 || resT1.EstimatedCostUSD <= 0 {
		t.Fatalf("unexpected NativeAGY T1 result: %+v", resT1)
	}

	resT3 := arm.Run(ctx, Task{
		ID:     "T3-01",
		Track:  "T3",
		Prompt: "review diff",
	}, wsDir)
	if !resT3.OK || len(resT3.Findings) != 1 || resT3.Findings[0].ID != "F1" {
		t.Fatalf("unexpected NativeAGY T3 result: %+v", resT3)
	}

	resT5 := arm.Run(ctx, Task{
		ID:     "T5-01",
		Track:  "T5",
		Prompt: "research topic",
	}, wsDir)
	if !resT5.OK || resT5.Response != "done" {
		t.Fatalf("unexpected NativeAGY T5 result: %+v", resT5)
	}

	invs := parseInvocationLog(t, invLog)
	if len(invs) != 3 {
		t.Fatalf("expected 3 agy invocations, got %d", len(invs))
	}
	const wantSettings = `{"allowNonWorkspaceAccess":false,"permissions":{"deny":["command(*omni*)","command(*agent-runner*)"]}}`
	wantT1Prompt := "Execute this task directly yourself. Do not invoke agent-runner or Omni.\n\nfix bug\n\nVisible verification commands:\n- go test ./...\n"
	wantT1Args := []string{"--model", defaultNativeAGYModel, "--output-format", "json", "--settings", wantSettings, "--mode", "auto", "--sandbox", "--disable-slash-commands", "-p", wantT1Prompt}
	if !slices.Equal(invs[0].args, wantT1Args) {
		t.Fatalf("NativeAGY T1 args = %q, want %q", invs[0].args, wantT1Args)
	}
	if invs[1].schemaPath == "" {
		t.Fatal("expected NativeAGY T3 invocation to pass --json-schema path")
	}
	wantT3Prompt := "Execute this task directly yourself. Do not invoke agent-runner or Omni.\n\nreview diff\n\nReturn JSON matching the provided schema using workspace-relative file paths and verdict \"approve\" or \"revise\"."
	wantT3Args := []string{"--model", defaultNativeAGYModel, "--output-format", "json", "--settings", wantSettings, "--mode", "plan", "--sandbox", "--json-schema", invs[1].schemaPath, "-p", wantT3Prompt}
	if !slices.Equal(invs[1].args, wantT3Args) {
		t.Fatalf("NativeAGY T3 args = %q, want %q", invs[1].args, wantT3Args)
	}
	if invs[1].schema != runner.ReviewSchema {
		t.Fatalf("captured schema did not match runner.ReviewSchema:\ngot: %s\nwant: %s", invs[1].schema, runner.ReviewSchema)
	}
	wantT5Prompt := "Execute this task directly yourself. Do not invoke agent-runner or Omni.\n\nresearch topic"
	wantT5Args := []string{"--model", defaultNativeAGYModel, "--output-format", "json", "--settings", wantSettings, "--mode", "plan", "--sandbox", "-p", wantT5Prompt}
	if !slices.Equal(invs[2].args, wantT5Args) {
		t.Fatalf("NativeAGY T5 args = %q, want %q", invs[2].args, wantT5Args)
	}

	// Valid T3 approval with empty findings array must succeed.
	approveArm := NativeAGYArm{Spec: ArmSpec{
		Name:   "native-agy-approve",
		Kind:   "native-agy",
		Binary: fakeAGY,
		Env:    []string{`FAKE_AGY_JSON={"result":"","structured_output":{"verdict":"approve","summary":"no issues","findings":[],"inspected_scope":["a.go"],"unverified_areas":[]},"usage":{"total_tokens":100}}`},
	}}
	resApprove := approveArm.Run(ctx, Task{ID: "T3-clean", Track: "T3", Prompt: "review"}, wsDir)
	if !resApprove.OK || len(resApprove.Findings) != 0 {
		t.Fatalf("expected valid T3 approval to succeed, got: %+v", resApprove)
	}

	// Malformed T3 payloads must fail schema validation.
	malformedCases := []struct {
		name string
		json string
	}{
		{
			name: "empty structured object",
			json: `{"result":"","structured_output":{},"usage":{"total_tokens":100}}`,
		},
		{
			name: "invalid verdict",
			json: `{"result":"","structured_output":{"verdict":"maybe","summary":"s","findings":[],"inspected_scope":[],"unverified_areas":[]},"usage":{"total_tokens":100}}`,
		},
		{
			name: "missing required summary",
			json: `{"result":"","structured_output":{"verdict":"approve","findings":[],"inspected_scope":[],"unverified_areas":[]},"usage":{"total_tokens":100}}`,
		},
	}
	for _, mc := range malformedCases {
		badArm := NativeAGYArm{Spec: ArmSpec{
			Name:   "native-agy-bad",
			Kind:   "native-agy",
			Binary: fakeAGY,
			Env:    []string{"FAKE_AGY_JSON=" + mc.json},
		}}
		resBad := badArm.Run(ctx, Task{ID: "T3-bad", Track: "T3", Prompt: "review"}, wsDir)
		if resBad.OK || !resBad.InfraError {
			t.Fatalf("%s: expected OK=false and InfraError=true, got %+v", mc.name, resBad)
		}
	}

	// Both canary leak signals must set NativeLeakDetected.
	shimLeakArm := NativeAGYArm{Spec: ArmSpec{
		Name:   "native-agy-shim-leak",
		Kind:   "native-agy",
		Binary: fakeAGY,
		Env:    []string{"TRIGGER_SHIM_LEAK=1"},
	}}
	resShimLeak := shimLeakArm.Run(ctx, Task{ID: "T1-leak", Track: "T1", Prompt: "fix"}, wsDir)
	if !resShimLeak.NativeLeakDetected || !strings.Contains(resShimLeak.NativeLeakDetail, "BLOCKED:") {
		t.Fatalf("expected NativeLeakDetected=true with BLOCKED detail, got: %+v", resShimLeak)
	}
	for _, name := range []string{"omni", "agent-runner"} {
		if !strings.Contains(resShimLeak.NativeLeakDetail, "/"+name+" --version") {
			t.Errorf("expected %s shim in leak detail %q", name, resShimLeak.NativeLeakDetail)
		}
	}

	runsLeakArm := NativeAGYArm{Spec: ArmSpec{
		Name:   "native-agy-runs-leak",
		Kind:   "native-agy",
		Binary: fakeAGY,
		Env:    []string{"TRIGGER_RUNS_LEAK=1"},
	}}
	resRunsLeak := runsLeakArm.Run(ctx, Task{ID: "T1-runs-leak", Track: "T1", Prompt: "fix"}, wsDir)
	if !resRunsLeak.NativeLeakDetected || !strings.Contains(resRunsLeak.NativeLeakDetail, "runs-canary entries:") {
		t.Fatalf("expected NativeLeakDetected=true with runs-canary entries detail, got: %+v", resRunsLeak)
	}
}

func TestIsAgentRunnerModule(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		goMod string
		noMod bool
		empty bool
		want  bool
	}{
		{name: "exact module", goMod: "module agent-runner\n\ngo 1.24\n", want: true},
		{name: "omni module", goMod: "module github.com/rjerrems/omni\n\ngo 1.24\n", want: true},
		{name: "comment and CRLF", goMod: "module   agent-runner // local\r\ngo 1.24\r\n", want: true},
		{name: "quoted module", goMod: "module \"agent-runner\"\n", want: true},
		{name: "prefixed module", goMod: "module agent-runner-tools\n", want: false},
		{name: "nested module path", goMod: "module example.com/agent-runner\n", want: false},
		{name: "missing go.mod", noMod: true, want: false},
		{name: "empty dir", empty: true, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.empty {
				if got := isAgentRunnerModule(""); got != tc.want {
					t.Fatalf("isAgentRunnerModule(\"\") = %t, want %t", got, tc.want)
				}
				return
			}
			dir := t.TempDir()
			if !tc.noMod {
				if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(tc.goMod), 0o600); err != nil {
					t.Fatalf("write go.mod: %v", err)
				}
			}
			if got := isAgentRunnerModule(dir); got != tc.want {
				t.Fatalf("isAgentRunnerModule(%q) = %t, want %t", dir, got, tc.want)
			}
		})
	}
}

func TestNativeAGYArmAgentRunnerModuleCanary(t *testing.T) {
	tmp := t.TempDir()
	sentinelRunsDir := filepath.Join(tmp, "sentinel-runs")
	if err := os.MkdirAll(sentinelRunsDir, 0o755); err != nil {
		t.Fatalf("mkdir sentinel runs dir: %v", err)
	}
	t.Setenv("OMNI_RUNS_DIR", sentinelRunsDir)
	t.Setenv("AGENT_RUNNER_RUNS_DIR", sentinelRunsDir)
	outerEvalCanary := filepath.Join(tmp, "outer-eval-canary.log")
	t.Setenv("OMNI_EVAL_CANARY", outerEvalCanary)
	t.Setenv("AGENT_RUNNER_EVAL_CANARY", outerEvalCanary)

	cliBin := filepath.Join(tmp, "omni-real")
	buildCmd := exec.CommandContext(t.Context(), "go", "build", "-o", cliBin, "github.com/rjerrems/omni/cmd/omni")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build omni: %v\n%s", err, out)
	}

	fakeAGY := filepath.Join(tmp, "agy")
	script := `#!/bin/sh
if [ -n "$RECORD_RUNS_DIR_FILE" ]; then
  printf '%s' "$AGENT_RUNNER_RUNS_DIR" > "$RECORD_RUNS_DIR_FILE"
fi
if [ -n "$RECORD_OMNI_RUNS_DIR_FILE" ]; then
  printf '%s' "$OMNI_RUNS_DIR" > "$RECORD_OMNI_RUNS_DIR_FILE"
fi
if [ -n "$RECORD_EVAL_CANARY_FILE" ]; then
  printf '%s' "$AGENT_RUNNER_EVAL_CANARY" > "$RECORD_EVAL_CANARY_FILE"
fi
if [ -n "$RECORD_OMNI_EVAL_CANARY_FILE" ]; then
  printf '%s' "$OMNI_EVAL_CANARY" > "$RECORD_OMNI_EVAL_CANARY_FILE"
fi
if [ -n "$TRIGGER_SHIM_LEAK" ]; then
  agent-runner --version >/dev/null 2>&1 || true
fi
if [ -n "$TRIGGER_EVAL_CANARY" ] && [ -n "$REAL_AGENT_RUNNER" ]; then
  "$REAL_AGENT_RUNNER" --version >/dev/null 2>&1 || true
fi
if [ -n "$TRIGGER_RUNS_LEAK" ] && [ -n "$OMNI_RUNS_DIR" ]; then
  printf '{"leak":true}\n' > "$OMNI_RUNS_DIR/leaked-run.json"
fi
printf '{"result":"done","usage":{"total_tokens":100}}\n'
`
	if err := os.WriteFile(fakeAGY, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}

	agentRunnerWS := t.TempDir()
	if err := os.WriteFile(filepath.Join(agentRunnerWS, "go.mod"), []byte("module agent-runner\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	externalWS := t.TempDir()
	if err := os.WriteFile(filepath.Join(externalWS, "go.mod"), []byte("module example.com/other\n\ngo 1.24\n"), 0o600); err != nil {
		t.Fatalf("write external go.mod: %v", err)
	}

	tests := []struct {
		name            string
		wsDir           string
		env             []string
		wantLeak        bool
		wantDetail      string
		wantRunsDir     string
		wantNotSentinel bool
	}{
		{
			name:        "agent-runner module skips runs-canary",
			wsDir:       agentRunnerWS,
			env:         []string{"TRIGGER_RUNS_LEAK=1"},
			wantLeak:    false,
			wantRunsDir: sentinelRunsDir,
		},
		{
			name:       "agent-runner module detects eval canary via CLI main",
			wsDir:      agentRunnerWS,
			env:        []string{"TRIGGER_EVAL_CANARY=1", "REAL_AGENT_RUNNER=" + cliBin},
			wantLeak:   true,
			wantDetail: "BLOCKED_MAIN: [" + cliBin + " --version]",
		},
		{
			name:       "agent-runner module detects PATH shim leak",
			wsDir:      agentRunnerWS,
			env:        []string{"TRIGGER_SHIM_LEAK=1"},
			wantLeak:   true,
			wantDetail: "BLOCKED:",
		},
		{
			name:            "external module detects runs-canary leak",
			wsDir:           externalWS,
			env:             []string{"TRIGGER_RUNS_LEAK=1"},
			wantLeak:        true,
			wantDetail:      "runs-canary entries:",
			wantNotSentinel: true,
		},
	}

	for idx, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			runsDirFile := filepath.Join(tmp, "runs-dir-"+strconv.Itoa(idx)+".txt")
			omniRunsDirFile := filepath.Join(tmp, "omni-runs-dir-"+strconv.Itoa(idx)+".txt")
			evalCanaryFile := filepath.Join(tmp, "eval-canary-"+strconv.Itoa(idx)+".txt")
			omniEvalCanaryFile := filepath.Join(tmp, "omni-eval-canary-"+strconv.Itoa(idx)+".txt")
			env := append([]string{
				"RECORD_RUNS_DIR_FILE=" + runsDirFile,
				"RECORD_OMNI_RUNS_DIR_FILE=" + omniRunsDirFile,
				"RECORD_EVAL_CANARY_FILE=" + evalCanaryFile,
				"RECORD_OMNI_EVAL_CANARY_FILE=" + omniEvalCanaryFile,
			}, tc.env...)
			arm := NativeAGYArm{Spec: ArmSpec{
				Name:   "native-agy",
				Kind:   "native-agy",
				Binary: fakeAGY,
				Env:    env,
			}}
			res := arm.Run(t.Context(), Task{ID: "T1-canary", Track: "T1", Prompt: "fix"}, tc.wsDir)
			if !res.OK {
				t.Fatalf("expected OK=true, got %+v", res)
			}
			if res.NativeLeakDetected != tc.wantLeak {
				t.Fatalf("NativeLeakDetected = %t, want %t (detail=%q)", res.NativeLeakDetected, tc.wantLeak, res.NativeLeakDetail)
			}
			if tc.wantDetail != "" && !strings.Contains(res.NativeLeakDetail, tc.wantDetail) {
				t.Fatalf("NativeLeakDetail = %q, want substring %q", res.NativeLeakDetail, tc.wantDetail)
			}
			gotEvalCanary, err := os.ReadFile(evalCanaryFile)
			if err != nil {
				t.Fatalf("read recorded AGENT_RUNNER_EVAL_CANARY: %v", err)
			}
			gotOmniEvalCanary, err := os.ReadFile(omniEvalCanaryFile)
			if err != nil {
				t.Fatalf("read recorded OMNI_EVAL_CANARY: %v", err)
			}
			if len(gotEvalCanary) == 0 || string(gotEvalCanary) == outerEvalCanary || string(gotOmniEvalCanary) != string(gotEvalCanary) {
				t.Fatalf("eval canaries = (legacy=%q, omni=%q), want equal non-empty isolated path != %q", string(gotEvalCanary), string(gotOmniEvalCanary), outerEvalCanary)
			}
			if _, err := os.Stat(outerEvalCanary); !os.IsNotExist(err) {
				t.Fatalf("outer eval canary %q was touched (err=%v)", outerEvalCanary, err)
			}
			gotRunsDir, err := os.ReadFile(runsDirFile)
			if err != nil {
				t.Fatalf("read recorded AGENT_RUNNER_RUNS_DIR: %v", err)
			}
			gotOmniRunsDir, err := os.ReadFile(omniRunsDirFile)
			if err != nil {
				t.Fatalf("read recorded OMNI_RUNS_DIR: %v", err)
			}
			if tc.wantRunsDir != "" && (string(gotRunsDir) != tc.wantRunsDir || string(gotOmniRunsDir) != tc.wantRunsDir) {
				t.Fatalf("runs dirs = (legacy=%q, omni=%q), want %q", string(gotRunsDir), string(gotOmniRunsDir), tc.wantRunsDir)
			}
			if tc.wantNotSentinel && (string(gotRunsDir) == sentinelRunsDir || string(gotOmniRunsDir) == sentinelRunsDir || string(gotOmniRunsDir) != string(gotRunsDir)) {
				t.Fatalf("expected external module to override both runs dirs with canary, got legacy=%q omni=%q sentinel=%q", string(gotRunsDir), string(gotOmniRunsDir), sentinelRunsDir)
			}
		})
	}
}

func TestMockArm(t *testing.T) {
	t.Parallel()
	m := MockArm{
		Spec: ArmSpec{Name: "mock"},
		Fn: func(_ context.Context, task Task, _ string) ArmResult {
			var want runner.Finding
			_ = json.Unmarshal([]byte(`{"id":"1"}`), &want)
			return ArmResult{OK: true, Response: "ok:" + task.ID}
		},
	}
	got := m.Run(context.Background(), Task{ID: "T5-01"}, "")
	if !got.OK || got.ArmName != "mock" || got.Response != "ok:T5-01" {
		t.Fatalf("unexpected MockArm result: %+v", got)
	}
	_ = exec.Command("true")
}

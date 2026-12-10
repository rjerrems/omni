package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func gitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s: %v", args, output, err)
	}
	return string(output)
}
func writeTest(t *testing.T, dir, path, content string) {
	t.Helper()
	actual := filepath.Join(dir, path)
	if err := os.MkdirAll(filepath.Dir(actual), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(actual, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}
func repoTest(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitTest(t, dir, "init", "-q")
	gitTest(t, dir, "config", "user.email", "test@example.invalid")
	gitTest(t, dir, "config", "user.name", "test")
	return dir
}
func TestSnapshotRestore(t *testing.T) {
	for _, tc := range []struct {
		name           string
		unborn, subdir bool
	}{
		{name: "dirty staged and untracked"}, {name: "unborn repository", unborn: true}, {name: "subdirectory scope", subdir: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			root := repoTest(t)
			prefix := ""
			if tc.subdir {
				prefix = "scope/"
			}
			writeTest(t, root, prefix+"tracked.txt", "original")
			writeTest(t, root, "outside.txt", "outside")
			gitTest(t, root, "add", ".")
			if !tc.unborn {
				gitTest(t, root, "commit", "-qm", "baseline")
			}
			writeTest(t, root, prefix+"tracked.txt", "staged")
			gitTest(t, root, "add", prefix+"tracked.txt")
			writeTest(t, root, prefix+"tracked.txt", "dirty")
			writeTest(t, root, prefix+"existing.txt", "existing untracked")
			writeTest(t, root, prefix+".gitignore", "*.ignored\n.codex/\n")
			writeTest(t, root, prefix+".codex/config", "policy")
			writeTest(t, root, prefix+"artifact.ignored", "unrelated")
			indexPath := strings.TrimSpace(gitTest(t, root, "rev-parse", "--path-format=absolute", "--git-path", "index"))
			beforeIndex, err := os.ReadFile(indexPath)
			if err != nil {
				t.Fatal(err)
			}
			w, err := Open(ctx, filepath.Join(root, prefix))
			if err != nil {
				t.Fatal(err)
			}
			base, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}
			writeTest(t, root, prefix+"tracked.txt", "broken")
			writeTest(t, root, prefix+"existing.txt", "modified untracked")
			writeTest(t, root, prefix+"new\nfile.txt", "new")
			writeTest(t, root, prefix+".codex/config", "changed policy")
			if tc.subdir {
				writeTest(t, root, "outside.txt", "outside edit")
			}
			current, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}
			diff, err := w.Diff(ctx, base, current)
			if err != nil || !strings.Contains(diff, "modified untracked") {
				t.Fatalf("got diff %q, err %v; want untracked change", diff, err)
			}
			if err = w.Restore(ctx, base); err != nil {
				t.Fatal(err)
			}
			restored, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if restored.Tree != base.Tree {
				t.Fatalf("got tree %s, want %s", restored.Tree, base.Tree)
			}
			for path, want := range map[string]string{"tracked.txt": "dirty", "existing.txt": "existing untracked", ".codex/config": "policy", "artifact.ignored": "unrelated"} {
				got, readErr := os.ReadFile(filepath.Join(root, prefix, path))
				if readErr != nil || string(got) != want {
					t.Fatalf("%s got %q, %v; want %q", path, got, readErr, want)
				}
			}
			if _, statErr := os.Stat(filepath.Join(root, prefix, "new\nfile.txt")); !os.IsNotExist(statErr) {
				t.Fatalf("new file got error %v, want absent", statErr)
			}
			afterIndex, err := os.ReadFile(indexPath)
			if err != nil || string(beforeIndex) != string(afterIndex) {
				t.Fatalf("got changed index, err %v; want original index bytes", err)
			}
			if tc.subdir {
				data, readErr := os.ReadFile(filepath.Join(root, "outside.txt"))
				if readErr != nil || string(data) != "outside edit" {
					t.Fatalf("got %q, %v; want outside edit", data, readErr)
				}
			}
		})
	}
}
func TestPathClassification(t *testing.T) {
	for _, tc := range []struct {
		name, path      string
		protected, test bool
	}{
		{"root policy", "AGENTS.md", true, false}, {"nested policy", "sub/CLAUDE.md", true, false}, {"gemini", ".gemini/settings", true, false}, {"agent prefix", "sub/.agents/config", true, false}, {"go test", "x_test.go", false, true}, {"python test", "test_x.py", false, true}, {"js test", "x_test.ts", false, true}, {"ordinary", "src/main.go", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Protected(tc.path); got != tc.protected {
				t.Fatalf("got protected %v, want %v", got, tc.protected)
			}
			if got := len(TestFiles([]string{tc.path})) > 0; got != tc.test {
				t.Fatalf("got test %v, want %v", got, tc.test)
			}
		})
	}
}
func TestRestoreTransitions(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after func(*testing.T, string)
	}{
		{"file to directory", func(t *testing.T, d string) { writeTest(t, d, "item", "file") }, func(t *testing.T, d string) {
			if err := os.Remove(filepath.Join(d, "item")); err != nil {
				t.Fatal(err)
			}
			writeTest(t, d, "item/nested", "nested")
		}},
		{"directory to file", func(t *testing.T, d string) { writeTest(t, d, "item/nested", "nested") }, func(t *testing.T, d string) {
			if err := os.RemoveAll(filepath.Join(d, "item")); err != nil {
				t.Fatal(err)
			}
			writeTest(t, d, "item", "file")
		}},
		{"file to symlink", func(t *testing.T, d string) { writeTest(t, d, "item", "file") }, func(t *testing.T, d string) {
			if err := os.Remove(filepath.Join(d, "item")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("missing", filepath.Join(d, "item")); err != nil {
				t.Fatal(err)
			}
		}},
		{"directory to symlink", func(t *testing.T, d string) { writeTest(t, d, "item/nested", "nested") }, func(t *testing.T, d string) {
			if err := os.RemoveAll(filepath.Join(d, "item")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(t.TempDir(), filepath.Join(d, "item")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := repoTest(t)
			tc.before(t, dir)
			w, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			base, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}
			tc.after(t, dir)
			if err = w.Restore(ctx, base); err != nil {
				t.Fatal(err)
			}
			got, err := w.Capture(ctx)
			if err != nil || !reflect.DeepEqual(got, base) {
				t.Fatalf("got %+v, %v; want %+v", got, err, base)
			}
		})
	}
}

func TestIndexVariants(t *testing.T) {
	for _, tc := range []struct {
		name  string
		split bool
	}{{"split index", true}, {"normal index", false}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := repoTest(t)
			writeTest(t, dir, "tracked", "before")
			gitTest(t, dir, "add", ".")
			gitTest(t, dir, "commit", "-qm", "base")
			if tc.split {
				gitTest(t, dir, "update-index", "--split-index")
			}
			w, err := Open(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			base, err := w.Capture(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			writeTest(t, dir, "tracked", "after")
			if err = w.Restore(context.Background(), base); err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(filepath.Join(dir, "tracked"))
			if err != nil || string(got) != "before" {
				t.Fatalf("got %q, %v; want before", got, err)
			}
		})
	}
}

func TestBinaryModeAndDeletion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		remove bool
	}{{"binary and executable mode", false}, {"deleted pre-existing untracked", true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := repoTest(t)
			path := filepath.Join(dir, "binary")
			original := []byte{0, 1, 2, 3}
			if err := os.WriteFile(path, original, 0755); err != nil {
				t.Fatal(err)
			}
			w, err := Open(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			base, err := w.Capture(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if tc.remove {
				if err = os.Remove(path); err != nil {
					t.Fatal(err)
				}
			} else {
				if err = os.WriteFile(path, []byte{0, 4, 5, 6}, 0644); err != nil {
					t.Fatal(err)
				}
				if err = os.Chmod(path, 0644); err != nil {
					t.Fatal(err)
				}
			}
			current, err := w.Capture(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			diff, err := w.Diff(context.Background(), base, current)
			if err != nil || !strings.Contains(diff, "GIT binary patch") {
				t.Fatalf("got diff %q err %v, want binary patch", diff, err)
			}
			if err = w.Restore(context.Background(), base); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != string(original) {
				t.Fatalf("got bytes %v err %v, want %v", data, err, original)
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0755 {
				t.Fatalf("got info %v err %v, want 0755", info, err)
			}
		})
	}
}

func TestPermissionOnlyRestore(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode os.FileMode
	}{{"private file", 0600}, {"executable file", 0700}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := repoTest(t)
			path := filepath.Join(dir, "AGENTS.md")
			if err := os.WriteFile(path, []byte("private policy"), tc.mode); err != nil {
				t.Fatal(err)
			}
			w, err := Open(context.Background(), dir)
			if err != nil {
				t.Fatal(err)
			}
			base, err := w.Capture(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if err = os.Chmod(path, tc.mode|0044); err != nil {
				t.Fatal(err)
			}
			current, err := w.Capture(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			paths, err := w.Changes(context.Background(), base, current)
			if err != nil || len(paths) != 1 || paths[0] != "AGENTS.md" {
				t.Fatalf("got paths %v err %v, want permission change", paths, err)
			}
			if err = w.Restore(context.Background(), base); err != nil {
				t.Fatal(err)
			}
			got, err := os.Stat(path)
			if err != nil || got.Mode().Perm() != tc.mode {
				t.Fatalf("got info %v err %v, want mode %o", got, err, tc.mode)
			}
		})
	}
}

func TestGitEmptyStderrError(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "show-ref missing quiet", args: []string{"show-ref", "--verify", "--quiet", "refs/heads/does-not-exist"}},
		{name: "rev-parse missing quiet", args: []string{"rev-parse", "--verify", "--quiet", "refs/heads/does-not-exist"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := repoTest(t)
			w, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			_, err = w.git(ctx, "", tc.args...)
			if err == nil {
				t.Fatal("expected git error, got nil")
			}
			msg := err.Error()
			if strings.Contains(msg, ": :") || strings.HasSuffix(msg, ":") || strings.Contains(msg, "workspace git: :") {
				t.Fatalf("unexpected empty-stderr colon in error %q", msg)
			}
		})
	}
}

func TestGitStderrError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		wantStderr string
	}{
		{
			name:       "rev-parse missing ref",
			args:       []string{"rev-parse", "--verify", "refs/heads/does-not-exist"},
			wantStderr: "fatal: Needed a single revision",
		},
		{
			name:       "unknown git subcommand",
			args:       []string{"not-a-git-subcommand"},
			wantStderr: "is not a git command",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := repoTest(t)
			w, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			_, err = w.git(ctx, "", tc.args...)
			if err == nil {
				t.Fatal("expected git error, got nil")
			}
			var wsErr *Error
			if !errors.As(err, &wsErr) {
				t.Fatalf("expected *Error via errors.As, got %T", err)
			}
			cause := errors.Unwrap(wsErr)
			if cause == nil {
				t.Fatal("expected wrapped cause, got nil")
			}
			if !errors.Is(err, cause) {
				t.Fatalf("expected errors.Is(err, cause) to be true")
			}
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) {
				t.Fatalf("expected *exec.ExitError via errors.As, got %v", err)
			}
			msg := err.Error()
			causeIdx := strings.Index(msg, exitErr.Error())
			stderrIdx := strings.Index(msg, tc.wantStderr)
			if causeIdx < 0 || stderrIdx < 0 || causeIdx >= stderrIdx {
				t.Fatalf("expected <cause>: <stderr> ordering in %q (cause=%d, stderr=%d)", msg, causeIdx, stderrIdx)
			}
		})
	}
}

func TestDiffFromHead(t *testing.T) {
	for _, tc := range []struct {
		name     string
		unborn   bool
		modify   func(*testing.T, string)
		wantText string
	}{
		{
			name:   "clean repository",
			modify: func(t *testing.T, dir string) {},
		},
		{
			name: "modified tracked file",
			modify: func(t *testing.T, dir string) {
				writeTest(t, dir, "tracked.txt", "updated")
			},
			wantText: "+updated",
		},
		{
			name:   "unborn repository with untracked file",
			unborn: true,
			modify: func(t *testing.T, dir string) {
				writeTest(t, dir, "new.txt", "hello")
			},
			wantText: "+hello",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := repoTest(t)
			if !tc.unborn {
				writeTest(t, dir, "tracked.txt", "initial")
				gitTest(t, dir, "add", "tracked.txt")
				gitTest(t, dir, "commit", "-qm", "baseline")
			}
			tc.modify(t, dir)
			w, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			diff, err := w.DiffFromHead(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantText == "" && diff != "" {
				t.Fatalf("got diff %q, want empty", diff)
			}
			if tc.wantText != "" && !strings.Contains(diff, tc.wantText) {
				t.Fatalf("got diff %q, want substring %q", diff, tc.wantText)
			}
		})
	}
}

func TestCaptureRacySameSizeTrackedEdit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		split bool
	}{
		{name: "normal index", split: false},
		{name: "split index", split: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := repoTest(t)
			trackedPath := filepath.Join(dir, "tracked.txt")
			writeTest(t, dir, "tracked.txt", "initial")
			info, err := os.Stat(trackedPath)
			if err != nil {
				t.Fatal(err)
			}
			t0 := info.ModTime()
			time.Sleep(10 * time.Millisecond)

			gitTest(t, dir, "add", "tracked.txt")
			gitTest(t, dir, "commit", "-qm", "baseline")

			indexPath := strings.TrimSpace(gitTest(t, dir, "rev-parse", "--path-format=absolute", "--git-path", "index"))
			if tc.split {
				gitTest(t, dir, "update-index", "--split-index")
				sharedPath := strings.TrimSpace(gitTest(t, dir, "rev-parse", "--path-format=absolute", "--shared-index-path"))
				if err := os.Chtimes(sharedPath, t0, t0); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chtimes(indexPath, t0, t0); err != nil {
				t.Fatal(err)
			}

			gitTest(t, dir, "config", "core.trustctime", "false")
			if err := os.WriteFile(trackedPath, []byte("updated"), 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(trackedPath, t0, t0); err != nil {
				t.Fatal(err)
			}
			time.Sleep(10 * time.Millisecond)

			w, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			diff, err := w.DiffFromHead(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(diff, "+updated") {
				t.Fatalf("got diff %q, want substring %q", diff, "+updated")
			}
		})
	}
}

func TestAssumeUnchangedSnapshotRestore(t *testing.T) {
	cases := []struct {
		name  string
		split bool
		sub   bool
		dirty bool
	}{
		{name: "normal_root_clean"},
		{name: "normal_root_dirty", dirty: true},
		{name: "split_root_clean", split: true},
		{name: "split_root_dirty", split: true, dirty: true},
		{name: "normal_sub_clean", sub: true},
		{name: "split_sub_dirty", split: true, sub: true, dirty: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			gitTest(t, dir, "init", "-q")
			gitTest(t, dir, "config", "user.name", "Test")
			gitTest(t, dir, "config", "user.email", "test@example.com")

			prefix := ""
			workDir := dir
			if tc.sub {
				prefix = "scope/"
				workDir = filepath.Join(dir, "scope")
			}

			writeTest(t, dir, prefix+"a.txt", "committed-a\n")
			writeTest(t, dir, prefix+"b.txt", "committed-b\n")
			gitTest(t, dir, "add", prefix+"a.txt", prefix+"b.txt")
			gitTest(t, dir, "commit", "-qm", "baseline")

			gitTest(t, dir, "config", "core.ignoreStat", "true")
			if tc.split {
				gitTest(t, dir, "update-index", "--split-index")
			}

			baseA := "committed-a\n"
			baseB := "committed-b\n"
			if tc.dirty {
				baseA = "dirty-a\n"
				baseB = "dirty-b\n"
				writeTest(t, dir, prefix+"a.txt", baseA)
				writeTest(t, dir, prefix+"b.txt", baseB)
			}

			gitTest(t, dir, "update-index", "--assume-unchanged", prefix+"a.txt", prefix+"b.txt")

			indexPath := strings.TrimSpace(gitTest(t, dir, "rev-parse", "--path-format=absolute", "--git-path", "index"))
			indexBefore, err := os.ReadFile(indexPath)
			if err != nil {
				t.Fatal(err)
			}
			var sharedPath string
			var sharedBefore []byte
			if tc.split {
				sharedPath = strings.TrimSpace(gitTest(t, dir, "rev-parse", "--path-format=absolute", "--shared-index-path"))
				sharedBefore, err = os.ReadFile(sharedPath)
				if err != nil {
					t.Fatal(err)
				}
			}
			lsBefore := gitTest(t, dir, "ls-files", "-v")

			w, err := Open(ctx, workDir)
			if err != nil {
				t.Fatal(err)
			}
			base, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}

			writeTest(t, dir, prefix+"a.txt", "edited-a\n")
			if err := os.Remove(filepath.Join(dir, prefix+"b.txt")); err != nil {
				t.Fatal(err)
			}

			after, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}
			changes, err := w.Changes(ctx, base, after)
			if err != nil {
				t.Fatal(err)
			}
			wantChanges := []string{prefix + "a.txt", prefix + "b.txt"}
			if !reflect.DeepEqual(changes, wantChanges) {
				t.Fatalf("got changes %v, want %v", changes, wantChanges)
			}

			diff, err := w.Diff(ctx, base, after)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(diff, "+edited-a") {
				t.Fatalf("got diff %q, want substring %q", diff, "+edited-a")
			}
			if !strings.Contains(diff, "-"+strings.TrimSuffix(baseB, "\n")) {
				t.Fatalf("got diff %q, want deleted baseline %q", diff, baseB)
			}

			if err := w.Restore(ctx, base); err != nil {
				t.Fatal(err)
			}

			gotA, err := os.ReadFile(filepath.Join(dir, prefix+"a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(gotA) != baseA {
				t.Fatalf("got a.txt %q, want %q", string(gotA), baseA)
			}
			gotB, err := os.ReadFile(filepath.Join(dir, prefix+"b.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(gotB) != baseB {
				t.Fatalf("got b.txt %q, want %q", string(gotB), baseB)
			}

			indexAfter, err := os.ReadFile(indexPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(indexBefore, indexAfter) {
				t.Fatalf("real .git/index was modified")
			}
			if tc.split {
				sharedAfter, err := os.ReadFile(sharedPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(sharedBefore, sharedAfter) {
					t.Fatalf("real shared index was modified")
				}
			}
			lsAfter := gitTest(t, dir, "ls-files", "-v")
			if lsBefore != lsAfter {
				t.Fatalf("git ls-files -v changed:\nbefore:\n%s\nafter:\n%s", lsBefore, lsAfter)
			}
			if !strings.Contains(lsAfter, "h "+prefix+"a.txt") || !strings.Contains(lsAfter, "h "+prefix+"b.txt") {
				t.Fatalf("expected lowercase h assume-unchanged tags in %q", lsAfter)
			}
		})
	}
}

func TestSkipWorktreeSnapshotRestore(t *testing.T) {
	cases := []struct {
		name  string
		split bool
		sub   bool
		dirty bool
	}{
		{name: "normal_root_clean"},
		{name: "normal_root_dirty", dirty: true},
		{name: "split_root_clean", split: true},
		{name: "split_root_dirty", split: true, dirty: true},
		{name: "normal_sub_clean", sub: true},
		{name: "split_sub_dirty", split: true, sub: true, dirty: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			gitTest(t, dir, "init", "-q")
			gitTest(t, dir, "config", "user.name", "Test")
			gitTest(t, dir, "config", "user.email", "test@example.com")

			prefix := ""
			workDir := dir
			if tc.sub {
				prefix = "scope/"
				workDir = filepath.Join(dir, "scope")
			}

			writeTest(t, dir, prefix+"a.txt", "committed-a\n")
			writeTest(t, dir, prefix+"b.txt", "committed-b\n")
			if err := os.Chmod(filepath.Join(dir, prefix+"b.txt"), 0o755); err != nil {
				t.Fatal(err)
			}
			gitTest(t, dir, "add", prefix+"a.txt", prefix+"b.txt")
			gitTest(t, dir, "commit", "-qm", "baseline")

			if tc.split {
				gitTest(t, dir, "update-index", "--split-index")
			}

			baseA := "committed-a\n"
			baseB := "committed-b\n"
			if tc.dirty {
				baseA = "dirty-a\n"
				baseB = "dirty-b\n"
				writeTest(t, dir, prefix+"a.txt", baseA)
				writeTest(t, dir, prefix+"b.txt", baseB)
				if err := os.Chmod(filepath.Join(dir, prefix+"b.txt"), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			gitTest(t, dir, "update-index", "--skip-worktree", prefix+"a.txt", prefix+"b.txt")

			indexPath := strings.TrimSpace(gitTest(t, dir, "rev-parse", "--path-format=absolute", "--git-path", "index"))
			indexBefore, err := os.ReadFile(indexPath)
			if err != nil {
				t.Fatal(err)
			}
			var sharedPath string
			var sharedBefore []byte
			if tc.split {
				sharedPath = strings.TrimSpace(gitTest(t, dir, "rev-parse", "--path-format=absolute", "--shared-index-path"))
				sharedBefore, err = os.ReadFile(sharedPath)
				if err != nil {
					t.Fatal(err)
				}
			}
			lsBefore := gitTest(t, dir, "ls-files", "-v")

			w, err := Open(ctx, workDir)
			if err != nil {
				t.Fatal(err)
			}
			if tc.dirty {
				headDiff, err := w.DiffFromHead(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(headDiff, "+dirty-a") {
					t.Fatalf("got DiffFromHead %q, want substring %q", headDiff, "+dirty-a")
				}
			}

			base, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}

			writeTest(t, dir, prefix+"a.txt", "edited-a\n")
			if err := os.Remove(filepath.Join(dir, prefix+"b.txt")); err != nil {
				t.Fatal(err)
			}

			after, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}
			changes, err := w.Changes(ctx, base, after)
			if err != nil {
				t.Fatal(err)
			}
			wantChanges := []string{prefix + "a.txt", prefix + "b.txt"}
			if !reflect.DeepEqual(changes, wantChanges) {
				t.Fatalf("got changes %v, want %v", changes, wantChanges)
			}

			diff, err := w.Diff(ctx, base, after)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(diff, "+edited-a") {
				t.Fatalf("got diff %q, want substring %q", diff, "+edited-a")
			}
			if !strings.Contains(diff, "-"+strings.TrimSuffix(baseB, "\n")) {
				t.Fatalf("got diff %q, want deleted baseline %q", diff, baseB)
			}

			if err := w.Restore(ctx, base); err != nil {
				t.Fatal(err)
			}

			gotA, err := os.ReadFile(filepath.Join(dir, prefix+"a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(gotA) != baseA {
				t.Fatalf("got a.txt %q, want %q", string(gotA), baseA)
			}
			gotB, err := os.ReadFile(filepath.Join(dir, prefix+"b.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if string(gotB) != baseB {
				t.Fatalf("got b.txt %q, want %q", string(gotB), baseB)
			}
			infoB, err := os.Stat(filepath.Join(dir, prefix+"b.txt"))
			if err != nil {
				t.Fatal(err)
			}
			if infoB.Mode().Perm() != 0o755 {
				t.Fatalf("got b.txt mode %v, want 0755", infoB.Mode().Perm())
			}

			indexAfter, err := os.ReadFile(indexPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(indexBefore, indexAfter) {
				t.Fatalf("real .git/index was modified")
			}
			if tc.split {
				sharedAfter, err := os.ReadFile(sharedPath)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(sharedBefore, sharedAfter) {
					t.Fatalf("real shared index was modified")
				}
			}
			lsAfter := gitTest(t, dir, "ls-files", "-v")
			if lsBefore != lsAfter {
				t.Fatalf("git ls-files -v changed:\nbefore:\n%s\nafter:\n%s", lsBefore, lsAfter)
			}
			if !strings.Contains(lsAfter, "S "+prefix+"a.txt") || !strings.Contains(lsAfter, "S "+prefix+"b.txt") {
				t.Fatalf("expected uppercase S skip-worktree tags in %q", lsAfter)
			}
		})
	}
}

func TestSparseCheckoutAbsentFiles(t *testing.T) {
	cases := []struct {
		name        string
		sparseIndex bool
	}{
		{name: "sparse_checkout"},
		{name: "sparse_index", sparseIndex: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			gitTest(t, dir, "init", "-q")
			gitTest(t, dir, "config", "user.name", "Test")
			gitTest(t, dir, "config", "user.email", "test@example.com")

			writeTest(t, dir, "app/main.go", "package main\n")
			writeTest(t, dir, "docs/guide.md", "# guide\n")
			gitTest(t, dir, "add", "app/main.go", "docs/guide.md")
			gitTest(t, dir, "commit", "-qm", "baseline")

			if tc.sparseIndex {
				gitTest(t, dir, "sparse-checkout", "set", "--sparse-index", "app")
			} else {
				gitTest(t, dir, "sparse-checkout", "set", "app")
			}

			if _, err := os.Stat(filepath.Join(dir, "docs", "guide.md")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected docs/guide.md to be absent after sparse-checkout, got err=%v", err)
			}

			indexPath := strings.TrimSpace(gitTest(t, dir, "rev-parse", "--path-format=absolute", "--git-path", "index"))
			indexBefore, err := os.ReadFile(indexPath)
			if err != nil {
				t.Fatal(err)
			}

			w, err := Open(ctx, dir)
			if err != nil {
				t.Fatal(err)
			}
			headDiff, err := w.DiffFromHead(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if headDiff != "" {
				t.Fatalf("got DiffFromHead %q, want empty", headDiff)
			}

			base, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}
			noop, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}
			noopChanges, err := w.Changes(ctx, base, noop)
			if err != nil {
				t.Fatal(err)
			}
			if len(noopChanges) != 0 {
				t.Fatalf("got noop changes %v, want empty", noopChanges)
			}
			noopDiff, err := w.Diff(ctx, base, noop)
			if err != nil {
				t.Fatal(err)
			}
			if noopDiff != "" {
				t.Fatalf("got noop diff %q, want empty", noopDiff)
			}

			writeTest(t, dir, "docs/guide.md", "new-guide\n")
			if err := os.Remove(filepath.Join(dir, "app", "main.go")); err != nil {
				t.Fatal(err)
			}

			after, err := w.Capture(ctx)
			if err != nil {
				t.Fatal(err)
			}
			changes, err := w.Changes(ctx, base, after)
			if err != nil {
				t.Fatal(err)
			}
			wantChanges := []string{"app/main.go", "docs/guide.md"}
			if !reflect.DeepEqual(changes, wantChanges) {
				t.Fatalf("got changes %v, want %v", changes, wantChanges)
			}

			if err := w.Restore(ctx, base); err != nil {
				t.Fatal(err)
			}

			if _, err := os.Stat(filepath.Join(dir, "docs", "guide.md")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected docs/guide.md to be removed on restore, got err=%v", err)
			}
			gotMain, err := os.ReadFile(filepath.Join(dir, "app", "main.go"))
			if err != nil {
				t.Fatal(err)
			}
			if string(gotMain) != "package main\n" {
				t.Fatalf("got app/main.go %q, want %q", string(gotMain), "package main\n")
			}

			indexAfter, err := os.ReadFile(indexPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(indexBefore, indexAfter) {
				t.Fatalf("real .git/index was modified")
			}
		})
	}
}

func TestDiffExcludesGitignoredProtectedWhileCaptureProtects(t *testing.T) {
	ctx := context.Background()
	dir := repoTest(t)
	writeTest(t, dir, ".gitignore", ".claude/\n.codex/\n.gemini/\n.agent/\n")
	writeTest(t, dir, "app.txt", "v1\n")
	gitTest(t, dir, "add", ".gitignore", "app.txt")
	gitTest(t, dir, "commit", "-qm", "init")

	protected := []string{".claude/settings.json", ".codex/config.toml", ".gemini/rules.md", ".agent/config.yaml"}
	for _, rel := range protected {
		writeTest(t, dir, rel, "original-"+rel+"\n")
	}

	w, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}

	snap, err := w.Capture(ctx)
	if err != nil {
		t.Fatal(err)
	}

	writeTest(t, dir, "app.txt", "v2\n")
	for _, rel := range protected {
		writeTest(t, dir, rel, "tampered-"+rel+"\n")
	}

	for _, tc := range []struct {
		name string
		fn   func() (string, error)
	}{
		{name: "DiffFromHead", fn: func() (string, error) { return w.DiffFromHead(ctx) }},
		{name: "PromptDiffFromHead", fn: func() (string, error) { return w.PromptDiffFromHead(ctx, PromptDiffOptions{}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diff, diffErr := tc.fn()
			if diffErr != nil {
				t.Fatal(diffErr)
			}
			if !strings.Contains(diff, "app.txt") {
				t.Fatalf("expected app.txt in diff, got %q", diff)
			}
			for _, forbidden := range protected {
				if strings.Contains(diff, forbidden) {
					t.Fatalf("expected %s to be excluded from %s, got:\n%s", forbidden, tc.name, diff)
				}
			}
		})
	}

	if err := w.Restore(ctx, snap); err != nil {
		t.Fatal(err)
	}
	for _, rel := range protected {
		got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		want := "original-" + rel + "\n"
		if string(got) != want {
			t.Fatalf("expected %s to be restored to %q, got %q", rel, want, string(got))
		}
	}
}

func TestPromptDiff(t *testing.T) {
	ctx := context.Background()

	t.Run("omits binary patch payload", func(t *testing.T) {
		dir := repoTest(t)
		writeTest(t, dir, "bin.dat", "a\x00b\x00c")
		gitTest(t, dir, "add", "bin.dat")
		gitTest(t, dir, "commit", "-qm", "init")

		w, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		base, err := w.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		writeTest(t, dir, "bin.dat", "x\x00y\x00z")
		cur, err := w.Capture(ctx)
		if err != nil {
			t.Fatal(err)
		}
		diff, err := w.PromptDiff(ctx, base, cur, PromptDiffOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(diff, "Binary files") || !strings.Contains(diff, "differ") {
			t.Fatalf("expected compact binary diff notice, got %q", diff)
		}
		if strings.Contains(diff, "GIT binary patch") {
			t.Fatalf("expected binary patch payload to be omitted, got %q", diff)
		}
	})

	t.Run("uses relative paths for subdir", func(t *testing.T) {
		dir := repoTest(t)
		writeTest(t, dir, "sub/file.txt", "one\n")
		gitTest(t, dir, "add", "sub/file.txt")
		gitTest(t, dir, "commit", "-qm", "init")

		w, err := Open(ctx, filepath.Join(dir, "sub"))
		if err != nil {
			t.Fatal(err)
		}
		base, err := w.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		writeTest(t, dir, "sub/file.txt", "two\n")
		cur, err := w.Capture(ctx)
		if err != nil {
			t.Fatal(err)
		}
		diff, err := w.PromptDiff(ctx, base, cur, PromptDiffOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(diff, "a/file.txt") || strings.Contains(diff, "a/sub/file.txt") {
			t.Fatalf("expected --relative diff paths, got %q", diff)
		}
	})

	t.Run("summarizes large lockfiles", func(t *testing.T) {
		dir := repoTest(t)
		writeTest(t, dir, "go.sum", "mod v1.0.0 h1:aaa\n")
		writeTest(t, dir, "main.go", "package main\n")
		gitTest(t, dir, "add", "go.sum", "main.go")
		gitTest(t, dir, "commit", "-qm", "init")

		w, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		base, err := w.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		for i := 0; i < 200; i++ {
			sb.WriteString("example.com/pkg/mod v1.0.0/go.mod h1:abcdefghijklmnopqrstuvwxyz0123456789=\n")
		}
		writeTest(t, dir, "go.sum", sb.String())
		writeTest(t, dir, "main.go", "package main\n\nfunc main() {}\n")
		cur, err := w.Capture(ctx)
		if err != nil {
			t.Fatal(err)
		}
		diff, err := w.PromptDiff(ctx, base, cur, PromptDiffOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(diff, "go.sum") || !strings.Contains(diff, "|") {
			t.Fatalf("expected go.sum stat summary line, got %q", diff)
		}
		if strings.Contains(diff, "abcdefghijklmnopqrstuvwxyz0123456789=") {
			t.Fatalf("expected large go.sum diff body to be omitted, got %q", diff)
		}
		if !strings.Contains(diff, "func main() {}") {
			t.Fatalf("expected main.go diff to remain, got %q", diff)
		}
	})

	t.Run("truncates oversized diffs with stat header", func(t *testing.T) {
		dir := repoTest(t)
		writeTest(t, dir, "big.txt", "start\n")
		gitTest(t, dir, "add", "big.txt")
		gitTest(t, dir, "commit", "-qm", "init")

		w, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		base, err := w.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		writeTest(t, dir, "big.txt", strings.Repeat("line of text in big file\n", 100))
		cur, err := w.Capture(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, tc := range []struct {
			name       string
			opts       PromptDiffOptions
			wantStat   bool
			wantNotice string
		}{
			{
				name:       "total limit with header overhead",
				opts:       PromptDiffOptions{MaxTotalBytes: 300, MaxFileBytes: 500},
				wantStat:   true,
				wantNotice: "truncated",
			},
			{
				name:       "per-file truncation exceeds total with header",
				opts:       PromptDiffOptions{MaxTotalBytes: 250, MaxFileBytes: 200},
				wantStat:   true,
				wantNotice: "truncated",
			},
			{
				name:       "per-file-only truncation fits with header",
				opts:       PromptDiffOptions{MaxTotalBytes: 1000, MaxFileBytes: 200},
				wantStat:   true,
				wantNotice: "[file diff truncated]",
			},
			{
				name:       "limit smaller than stat header preserves notice",
				opts:       PromptDiffOptions{MaxTotalBytes: 60, MaxFileBytes: 500},
				wantStat:   false,
				wantNotice: "diff truncated due to size limit",
			},
			{
				name:     "tiny limit smaller than notice stays bounded",
				opts:     PromptDiffOptions{MaxTotalBytes: 20, MaxFileBytes: 500},
				wantStat: false,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				diff, diffErr := w.PromptDiff(ctx, base, cur, tc.opts)
				if diffErr != nil {
					t.Fatal(diffErr)
				}
				if len(diff) > tc.opts.MaxTotalBytes {
					t.Fatalf("expected diff length <= %d, got %d:\n%s", tc.opts.MaxTotalBytes, len(diff), diff)
				}
				if tc.wantStat && !strings.Contains(diff, "big.txt |") {
					t.Fatalf("expected --stat header in diff, got %q", diff)
				}
				if tc.wantNotice != "" && !strings.Contains(diff, tc.wantNotice) {
					t.Fatalf("expected %q in diff, got %q", tc.wantNotice, diff)
				}
			})
		}
	})

	t.Run("caps individual file diffs within MaxFileBytes", func(t *testing.T) {
		dir := repoTest(t)
		writeTest(t, dir, "a.txt", "start\n")
		writeTest(t, dir, "b.txt", "start\n")
		gitTest(t, dir, "add", "a.txt", "b.txt")
		gitTest(t, dir, "commit", "-qm", "init")

		w, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		base, err := w.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}

		writeTest(t, dir, "a.txt", strings.Repeat("aaaa\n", 80))
		writeTest(t, dir, "b.txt", strings.Repeat("bbbb\n", 80))
		cur, err := w.Capture(ctx)
		if err != nil {
			t.Fatal(err)
		}

		fullDiff, err := w.PromptDiff(ctx, base, cur, PromptDiffOptions{MaxTotalBytes: 100000, MaxFileBytes: 100000})
		if err != nil {
			t.Fatal(err)
		}
		fullSections := splitDiffSections(fullDiff)
		if len(fullSections) != 2 {
			t.Fatalf("expected 2 diff sections, got %d", len(fullSections))
		}
		exactLimit := len(fullSections[0])
		if len(fullSections[1]) != exactLimit {
			t.Fatalf("expected equal section lengths, got %d and %d", exactLimit, len(fullSections[1]))
		}

		t.Run("exact boundary does not truncate", func(t *testing.T) {
			diff, diffErr := w.PromptDiff(ctx, base, cur, PromptDiffOptions{MaxTotalBytes: 100000, MaxFileBytes: exactLimit})
			if diffErr != nil {
				t.Fatal(diffErr)
			}
			if strings.Contains(diff, "[file diff truncated]") {
				t.Fatalf("did not expect per-file truncation at exact boundary %d", exactLimit)
			}
			sections := splitDiffSections(diff)
			if len(sections) != 2 {
				t.Fatalf("expected 2 diff sections, got %d", len(sections))
			}
			for i, sec := range sections {
				if len(sec) != exactLimit {
					t.Fatalf("section %d length = %d, want %d", i, len(sec), exactLimit)
				}
			}
		})

		t.Run("one byte below boundary truncates within MaxFileBytes", func(t *testing.T) {
			limit := exactLimit - 1
			diff, diffErr := w.PromptDiff(ctx, base, cur, PromptDiffOptions{MaxTotalBytes: 100000, MaxFileBytes: limit})
			if diffErr != nil {
				t.Fatal(diffErr)
			}
			if !strings.Contains(diff, "[file diff truncated]") {
				t.Fatalf("expected per-file truncation notice")
			}
			idx := strings.Index(diff, "diff --git ")
			if idx < 0 {
				t.Fatalf("expected diff body after stat header, got %q", diff)
			}
			sections := splitDiffSections(diff[idx:])
			if len(sections) != 2 {
				t.Fatalf("expected 2 diff sections, got %d", len(sections))
			}
			for i, sec := range sections {
				if len(sec) > limit {
					t.Fatalf("section %d length = %d > MaxFileBytes (%d):\n%s", i, len(sec), limit, sec)
				}
			}
		})

		t.Run("tiny MaxFileBytes smaller than notice stays bounded", func(t *testing.T) {
			for _, limit := range []int{1, 10, 26} {
				diff, diffErr := w.PromptDiff(ctx, base, cur, PromptDiffOptions{MaxTotalBytes: 10000, MaxFileBytes: limit})
				if diffErr != nil {
					t.Fatal(diffErr)
				}
				statOut, statErr := w.git(ctx, "", "diff", "--stat", "--no-ext-diff", "--no-textconv", base.Tree, cur.Tree, "--", ".")
				if statErr != nil {
					t.Fatal(statErr)
				}
				header := statOut + "\n"
				if !strings.HasPrefix(diff, header) {
					t.Fatalf("limit=%d: expected stat header prefix, got %q", limit, diff)
				}
				body := strings.TrimPrefix(diff, header)
				if len(body) > 2*limit {
					t.Fatalf("limit=%d: body length = %d > 2*%d (%q)", limit, len(body), limit, body)
				}
			}
		})

		t.Run("default MaxFileBytes 32KiB is never exceeded", func(t *testing.T) {
			// Use 5-byte lines so newline trimming saves at most 5 bytes (< 26-byte notice).
			writeTest(t, dir, "a.txt", strings.Repeat("1234\n", 7000))
			writeTest(t, dir, "b.txt", "small\n")
			curLarge, capErr := w.Capture(ctx)
			if capErr != nil {
				t.Fatal(capErr)
			}
			diff, diffErr := w.PromptDiff(ctx, base, curLarge, PromptDiffOptions{})
			if diffErr != nil {
				t.Fatal(diffErr)
			}
			if !strings.Contains(diff, "[file diff truncated]") {
				t.Fatalf("expected per-file truncation notice for >32KiB file diff")
			}
			idx := strings.Index(diff, "diff --git ")
			if idx < 0 {
				t.Fatalf("expected diff body after stat header, got %q", diff)
			}
			sections := splitDiffSections(diff[idx:])
			if len(sections) != 2 {
				t.Fatalf("expected 2 diff sections, got %d", len(sections))
			}
			const defaultMaxFileBytes = 32 * 1024
			for i, sec := range sections {
				if len(sec) > defaultMaxFileBytes {
					t.Fatalf("section %d length = %d > default MaxFileBytes (%d)", i, len(sec), defaultMaxFileBytes)
				}
			}
		})
	})

	t.Run("summarizes large lockfiles under quoted paths and custom prefixes", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			relPath string
			cfgKey  string
			cfgVal  string
		}{
			{name: "tab in directory", relPath: "dir\tname/go.sum"},
			{name: "non-ascii in directory", relPath: "café/go.sum"},
			{name: "diff.noprefix enabled", relPath: "sub/go.sum", cfgKey: "diff.noprefix", cfgVal: "true"},
			{name: "diff.mnemonicPrefix enabled", relPath: "sub/go.sum", cfgKey: "diff.mnemonicPrefix", cfgVal: "true"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := repoTest(t)
				if tc.cfgKey != "" {
					gitTest(t, dir, "config", tc.cfgKey, tc.cfgVal)
				}
				writeTest(t, dir, tc.relPath, "mod v1.0.0 h1:aaa\n")
				writeTest(t, dir, "main.go", "package main\n")
				gitTest(t, dir, "add", tc.relPath, "main.go")
				gitTest(t, dir, "commit", "-qm", "init")

				w, err := Open(ctx, dir)
				if err != nil {
					t.Fatal(err)
				}
				base, err := w.Head(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var sb strings.Builder
				for i := 0; i < 200; i++ {
					sb.WriteString("example.com/pkg/mod v1.0.0/go.mod h1:abcdefghijklmnopqrstuvwxyz0123456789=\n")
				}
				writeTest(t, dir, tc.relPath, sb.String())
				writeTest(t, dir, "main.go", "package main\n\nfunc main() {}\n")
				cur, err := w.Capture(ctx)
				if err != nil {
					t.Fatal(err)
				}
				diff, err := w.PromptDiff(ctx, base, cur, PromptDiffOptions{})
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(diff, "abcdefghijklmnopqrstuvwxyz0123456789=") {
					t.Fatalf("expected large %s diff body to be omitted, got %q", tc.relPath, diff)
				}
				if !strings.Contains(diff, "go.sum") || !strings.Contains(diff, "|") {
					t.Fatalf("expected go.sum stat summary line, got %q", diff)
				}
				if !strings.Contains(diff, "func main() {}") {
					t.Fatalf("expected main.go diff to remain, got %q", diff)
				}
			})
		}
	})

	t.Run("summarizes large lockfile with small localized edit", func(t *testing.T) {
		dir := repoTest(t)
		var baseSum strings.Builder
		for i := 0; i < 100; i++ {
			baseSum.WriteString(fmt.Sprintf("example.com/pkg/mod%03d v1.0.0/go.mod h1:abcdefghijklmnopqrstuvwxyz0123456789=\n", i))
		}
		writeTest(t, dir, "go.sum", baseSum.String())
		writeTest(t, dir, "main.go", "package main\n")
		gitTest(t, dir, "add", "go.sum", "main.go")
		gitTest(t, dir, "commit", "-qm", "init")

		w, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		base, err := w.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Edit a single line so the patch is well under 4 KiB while the blob exceeds 4 KiB.
		curSum := strings.Replace(baseSum.String(), "mod050 v1.0.0", "mod050 v1.0.1", 1)
		writeTest(t, dir, "go.sum", curSum)
		writeTest(t, dir, "main.go", "package main\n\nfunc main() {}\n")
		cur, err := w.Capture(ctx)
		if err != nil {
			t.Fatal(err)
		}
		diff, err := w.PromptDiff(ctx, base, cur, PromptDiffOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(diff, "go.sum") || !strings.Contains(diff, "|") {
			t.Fatalf("expected go.sum stat summary line, got %q", diff)
		}
		if strings.Contains(diff, "mod050 v1.0.1") {
			t.Fatalf("expected large go.sum localized diff body to be omitted, got %q", diff)
		}
		if !strings.Contains(diff, "func main() {}") {
			t.Fatalf("expected main.go diff to remain, got %q", diff)
		}
	})

	t.Run("caps summarized generated-file output within MaxFileBytes", func(t *testing.T) {
		dir := repoTest(t)
		writeTest(t, dir, "api/generated_service.pb.go", "// init\n")
		gitTest(t, dir, "add", "api/generated_service.pb.go")
		gitTest(t, dir, "commit", "-qm", "init")

		w, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		base, err := w.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		writeTest(t, dir, "api/generated_service.pb.go", strings.Repeat("// generated line\n", 300))
		cur, err := w.Capture(ctx)
		if err != nil {
			t.Fatal(err)
		}
		const maxFile = 35
		diff, err := w.PromptDiff(ctx, base, cur, PromptDiffOptions{
			MaxTotalBytes: 10000,
			MaxFileBytes:  maxFile,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(diff, "[file diff truncated]") {
			t.Fatalf("expected per-file truncation notice for oversized summary, got %q", diff)
		}
		statOut, err := w.git(ctx, "", "diff", "--stat", "--no-ext-diff", "--no-textconv", base.Tree, cur.Tree, "--", ".")
		if err != nil {
			t.Fatal(err)
		}
		header := statOut + "\n"
		if !strings.HasPrefix(diff, header) {
			t.Fatalf("expected stat header prefix, got %q", diff)
		}
		body := strings.TrimPrefix(diff, header)
		if len(body) > maxFile {
			t.Fatalf("expected summarized body length <= %d, got %d (%q)", maxFile, len(body), body)
		}
	})

	t.Run("summarizes renamed generated file when base blob exceeds 4KiB", func(t *testing.T) {
		dir := repoTest(t)
		var basePB, curPB strings.Builder
		for i := 0; i < 120; i++ {
			line := fmt.Sprintf("// generated protobuf line %03d abcdefghij\n", i)
			basePB.WriteString(line)
			if i < 75 {
				curPB.WriteString(line)
			}
		}
		if basePB.Len() <= 4*1024 {
			t.Fatalf("test setup: expected base blob > 4096 bytes, got %d", basePB.Len())
		}
		if curPB.Len() >= 4*1024 {
			t.Fatalf("test setup: expected current blob < 4096 bytes, got %d", curPB.Len())
		}
		writeTest(t, dir, "old.pb.go", basePB.String())
		writeTest(t, dir, "main.go", "package main\n")
		gitTest(t, dir, "add", "old.pb.go", "main.go")
		gitTest(t, dir, "commit", "-qm", "init")

		w, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		base, err := w.Head(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "old.pb.go")); err != nil {
			t.Fatal(err)
		}
		writeTest(t, dir, "new.pb.go", curPB.String())
		writeTest(t, dir, "main.go", "package main\n\nfunc main() {}\n")
		cur, err := w.Capture(ctx)
		if err != nil {
			t.Fatal(err)
		}
		rawPatch, err := w.git(ctx, "", "diff", "--src-prefix=a/", "--dst-prefix=b/", "--no-ext-diff", "--no-textconv", base.Tree, cur.Tree, "--", "old.pb.go", "new.pb.go")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rawPatch, "rename from old.pb.go") {
			t.Fatalf("test setup: expected git rename detection, got:\n%s", rawPatch)
		}
		if len(rawPatch) >= 4*1024 {
			t.Fatalf("test setup: expected patch < 4096 bytes, got %d", len(rawPatch))
		}

		diff, err := w.PromptDiff(ctx, base, cur, PromptDiffOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(diff, "generated protobuf line") {
			t.Fatalf("expected renamed oversized generated file diff body to be omitted, got:\n%s", diff)
		}
		if !strings.Contains(diff, "new.pb.go") || !strings.Contains(diff, "|") {
			t.Fatalf("expected new.pb.go summary line, got:\n%s", diff)
		}
		if !strings.Contains(diff, "func main() {}") {
			t.Fatalf("expected main.go diff to remain, got:\n%s", diff)
		}
	})
}

func TestTestFiles(t *testing.T) {
	paths := []string{
		"src/app.go",
		"src/app_test.go",
		"scripts/test_runner.py",
		"web/button.test.ts",
		"web/modal.spec.tsx",
		"web/__tests__/index.js",
		"pkg/tests/helper.go",
		"integration_test/robots.dart",
		"test_driver/app.dart",
		"lib/main.dart",
	}
	got := TestFiles(paths)
	want := []string{
		"src/app_test.go",
		"scripts/test_runner.py",
		"web/button.test.ts",
		"web/modal.spec.tsx",
		"web/__tests__/index.js",
		"pkg/tests/helper.go",
		"integration_test/robots.dart",
		"test_driver/app.dart",
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestPromptDiffFromRef(t *testing.T) {
	ctx := context.Background()
	dir := repoTest(t)
	writeTest(t, dir, "app.txt", "initial\n")
	writeTest(t, dir, "subdir/file.txt", "tracked in a subtree\n")
	gitTest(t, dir, "add", "app.txt", "subdir")
	gitTest(t, dir, "commit", "-m", "initial commit")
	baseCommit := strings.TrimSpace(gitTest(t, dir, "rev-parse", "HEAD"))

	writeTest(t, dir, "committed.txt", "committed change\n")
	gitTest(t, dir, "add", "committed.txt")
	gitTest(t, dir, "commit", "-m", "second commit")

	writeTest(t, dir, "app.txt", "modified in working tree\n")
	writeTest(t, dir, "untracked.txt", "new untracked file\n")

	w, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}

	diff, err := w.PromptDiffFromRef(ctx, baseCommit, PromptDiffOptions{})
	if err != nil {
		t.Fatalf("PromptDiffFromRef() error = %v", err)
	}
	for _, want := range []string{"committed.txt", "committed change", "app.txt", "modified in working tree", "untracked.txt", "new untracked file"} {
		if !strings.Contains(diff, want) {
			t.Fatalf("expected %q in PromptDiffFromRef output, got:\n%s", want, diff)
		}
	}

	for _, tc := range []struct {
		name      string
		ref       string
		wantError string
	}{
		{name: "empty", ref: "   "},
		{name: "double dash flag", ref: "--all"},
		{name: "single dash flag", ref: "-HEAD"},
		{name: "whitespace in ref", ref: "HEAD main"},
		{name: "newline in ref", ref: "HEAD\nmain"},
		{name: "nul in ref", ref: "HEAD\x00"},
		{name: "path-scoped tree", ref: "HEAD:subdir", wantError: "invalid git ref"},
		{name: "unknown ref", ref: "refs/heads/does-not-exist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, refErr := w.PromptDiffFromRef(ctx, tc.ref, PromptDiffOptions{})
			if refErr == nil {
				t.Fatalf("expected error for ref %q, got nil", tc.ref)
			}
			if tc.wantError != "" && !strings.Contains(refErr.Error(), tc.wantError) {
				t.Errorf("error for ref %q = %v, want %q", tc.ref, refErr, tc.wantError)
			}
		})
	}
}

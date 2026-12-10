package eval

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/rjerrems/omni/internal/verify"
	"github.com/rjerrems/omni/internal/workspace"
)

// Sandbox represents an isolated git-archive workspace for a single evaluation run.
type Sandbox struct {
	Dir     string
	BaseRef string

	protectedBaseline map[string]protectedFile
}

type protectedFile struct {
	mode os.FileMode
	hash [sha256.Size]byte
}

// PrepareWorkspace exports baseSHA from repo via git archive into a fresh
// temporary directory, initializes a single-commit git repository with no
// upstream history, and optionally runs prewarmCmd untimed.
func PrepareWorkspace(ctx context.Context, repo, baseSHA, prewarmCmd string) (*Sandbox, error) {
	if strings.TrimSpace(repo) == "" {
		return nil, fmt.Errorf("repo is required")
	}
	if strings.TrimSpace(baseSHA) == "" {
		return nil, fmt.Errorf("base_sha is required")
	}

	wsDir, err := os.MkdirTemp("", "omni-eval-ws-*")
	if err != nil {
		return nil, fmt.Errorf("create temp workspace: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(wsDir)
		}
	}()

	if err := exportArchive(ctx, repo, baseSHA, wsDir); err != nil {
		return nil, err
	}

	initSteps := [][]string{
		{"init", "-q"},
		{"config", "user.name", "omni-eval"},
		{"config", "user.email", "omni-eval@local"},
		{"add", "-A"},
		{"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "baseline"},
	}
	for _, args := range initSteps {
		if err := runGit(ctx, wsDir, args...); err != nil {
			return nil, fmt.Errorf("init workspace git %v: %w", args, err)
		}
	}

	if strings.TrimSpace(prewarmCmd) != "" {
		res, err := verify.Run(ctx, wsDir, prewarmCmd)
		if err != nil || res.ReturnCode != 0 {
			return nil, fmt.Errorf("prewarm command failed (rc=%d): %v: %s", res.ReturnCode, err, strings.TrimSpace(res.Stderr))
		}
		statusOut, err := gitOutput(ctx, wsDir, "status", "--porcelain")
		if err != nil {
			return nil, fmt.Errorf("check workspace status after prewarm: %w", err)
		}
		if strings.TrimSpace(statusOut) != "" {
			if err := runGit(ctx, wsDir, "add", "-A"); err != nil {
				return nil, fmt.Errorf("stage prewarm changes: %w", err)
			}
			if err := runGit(ctx, wsDir, "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "prewarm"); err != nil {
				return nil, fmt.Errorf("commit prewarm changes: %w", err)
			}
		}
	}

	baseRef, err := gitOutput(ctx, wsDir, "rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("resolve baseline HEAD: %w", err)
	}
	protectedBaseline, err := scanProtectedFiles(ctx, wsDir)
	if err != nil {
		return nil, fmt.Errorf("record baseline policy files: %w", err)
	}

	cleanup = false
	return &Sandbox{Dir: wsDir, BaseRef: strings.TrimSpace(baseRef), protectedBaseline: protectedBaseline}, nil
}

// Close removes the temporary workspace directory.
func (s *Sandbox) Close() error {
	if s == nil || s.Dir == "" {
		return nil
	}
	return os.RemoveAll(s.Dir)
}

// ApplyUncommittedPatch applies a patch file to the sandbox working tree without committing.
func (s *Sandbox) ApplyUncommittedPatch(ctx context.Context, patchPath string) error {
	if strings.TrimSpace(patchPath) == "" {
		return fmt.Errorf("patch path is required")
	}
	absPatch, err := filepath.Abs(patchPath)
	if err != nil {
		return fmt.Errorf("resolve patch path: %w", err)
	}
	if err := runGit(ctx, s.Dir, "apply", absPatch); err != nil {
		return fmt.Errorf("apply patch %q: %w", patchPath, err)
	}
	return nil
}

// DiffFromHead returns the unified git diff against the prepared baseline
// commit, including untracked files. The sorted list of changed paths also
// includes changes to ignored policy files.
func (s *Sandbox) DiffFromHead(ctx context.Context) (string, []string, error) {
	base := s.BaseRef
	if base == "" {
		base = "HEAD"
	}
	diffText, err := gitOutput(ctx, s.Dir, "diff", "--no-renames", "--no-ext-diff", "--no-textconv", "--binary", base, "--")
	if err != nil {
		return "", nil, fmt.Errorf("git diff %s: %w", base, err)
	}
	trackedOut, err := gitOutput(ctx, s.Dir, "diff", "--no-renames", "--name-only", "-z", base, "--")
	if err != nil {
		return "", nil, fmt.Errorf("git diff --name-only: %w", err)
	}
	untrackedOut, err := gitOutput(ctx, s.Dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", nil, fmt.Errorf("git ls-files --others: %w", err)
	}

	changed := make(map[string]struct{})
	for _, name := range splitNull(trackedOut) {
		changed[filepath.ToSlash(name)] = struct{}{}
	}
	var diff strings.Builder
	diff.WriteString(diffText)
	for _, name := range splitNull(untrackedOut) {
		rel := filepath.ToSlash(name)
		// A baseline file removed from the index can also appear as untracked.
		if _, ok := changed[rel]; !ok {
			patch, err := untrackedDiff(ctx, s.Dir, name)
			if err != nil {
				return "", nil, err
			}
			diff.WriteString(patch)
		}
		changed[rel] = struct{}{}
	}

	current, err := scanProtectedFiles(ctx, s.Dir)
	if err != nil {
		return "", nil, fmt.Errorf("inspect policy files: %w", err)
	}
	for name, file := range current {
		if baseline, ok := s.protectedBaseline[name]; !ok || file != baseline {
			changed[name] = struct{}{}
		}
	}
	for name := range s.protectedBaseline {
		if _, ok := current[name]; !ok {
			changed[name] = struct{}{}
		}
	}
	var files []string
	for name := range changed {
		files = append(files, name)
	}
	slices.Sort(files)
	return diff.String(), files, nil
}

func untrackedDiff(ctx context.Context, dir, name string) (string, error) {
	info, err := os.Lstat(filepath.Join(dir, name))
	if err != nil {
		return "", fmt.Errorf("stat untracked file %q: %w", name, err)
	}
	if !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
		return "", nil
	}
	if name == "-" {
		name = "./-"
	}

	cmd := gitCommand(ctx, dir, "diff", "--no-index", "--no-ext-diff", "--no-textconv", "--binary", "--", os.DevNull, name)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exitErr *exec.ExitError
	if err != nil && !(errors.As(err, &exitErr) && exitErr.ExitCode() == 1) {
		return "", fmt.Errorf("diff untracked file %q: %w: %s", name, err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func scanProtectedFiles(ctx context.Context, dir string) (map[string]protectedFile, error) {
	files := make(map[string]protectedFile)
	err := filepath.WalkDir(dir, func(name string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if entry.IsDir() && entry.Name() == ".git" {
			return filepath.SkipDir
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, name)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !workspace.Protected(rel) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		file := protectedFile{mode: info.Mode()}
		switch {
		case file.mode.IsRegular():
			f, err := os.Open(name)
			if err != nil {
				return err
			}
			hash := sha256.New()
			_, err = io.Copy(hash, f)
			if err := errors.Join(err, f.Close()); err != nil {
				return err
			}
			copy(file.hash[:], hash.Sum(nil))
		case file.mode&os.ModeSymlink != 0:
			target, err := os.Readlink(name)
			if err != nil {
				return err
			}
			file.hash = sha256.Sum256([]byte(target))
		}
		files[rel] = file
		return nil
	})
	return files, err
}

// InjectHoldoutFiles copies holdout files from manifestDir into the sandbox
// workspace using root-confined filesystem operations, rejecting symlinks,
// path traversal, and any pre-existing destination entry.
func (s *Sandbox) InjectHoldoutFiles(manifestDir string, files []HoldoutFile) error {
	if len(files) == 0 {
		return nil
	}
	srcRoot, err := os.OpenRoot(manifestDir)
	if err != nil {
		return fmt.Errorf("open manifest root %q: %w", manifestDir, err)
	}
	defer func() { _ = srcRoot.Close() }()

	destRoot, err := os.OpenRoot(s.Dir)
	if err != nil {
		return fmt.Errorf("open workspace root %q: %w", s.Dir, err)
	}
	defer func() { _ = destRoot.Close() }()

	for _, hf := range files {
		relDest, err := cleanRelPath(hf.Path)
		if err != nil {
			return fmt.Errorf("invalid holdout destination %q: %w", hf.Path, err)
		}
		relSrc, err := cleanRelPath(hf.Source)
		if err != nil {
			return fmt.Errorf("invalid holdout source %q: %w", hf.Source, err)
		}

		data, err := readRootFile(srcRoot, relSrc)
		if err != nil {
			return fmt.Errorf("read holdout source %q: %w", relSrc, err)
		}
		if err := mkdirAllRoot(destRoot, path.Dir(relDest)); err != nil {
			return fmt.Errorf("create holdout parent dir for %q: %w", relDest, err)
		}
		destFile, err := destRoot.OpenFile(relDest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("holdout destination %q already exists", relDest)
			}
			return fmt.Errorf("create holdout file %q: %w", relDest, err)
		}
		if _, wErr := destFile.Write(data); wErr != nil {
			_ = destFile.Close()
			return fmt.Errorf("write holdout file %q: %w", relDest, wErr)
		}
		if cErr := destFile.Close(); cErr != nil {
			return fmt.Errorf("close holdout file %q: %w", relDest, cErr)
		}
	}
	return nil
}

func readRootFile(root *os.Root, rel string) ([]byte, error) {
	f, err := root.Open(rel)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

func mkdirAllRoot(root *os.Root, relDir string) error {
	if relDir == "." || relDir == "" {
		return nil
	}
	parts := strings.Split(relDir, "/")
	cur := ""
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if cur == "" {
			cur = part
		} else {
			cur += "/" + part
		}
		err := root.Mkdir(cur, 0o755)
		if err == nil {
			continue
		}
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		info, statErr := root.Lstat(cur)
		if statErr != nil {
			return statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%q is a symlink", cur)
		}
		if !info.IsDir() {
			return fmt.Errorf("%q exists and is not a directory", cur)
		}
	}
	return nil
}

// CheckScope returns any changed files that either touch a protected policy path
// or fall outside allowedPaths (when allowedPaths is non-empty).
func CheckScope(changedFiles, allowedPaths []string) []string {
	var normalizedAllowed []string
	for _, a := range allowedPaths {
		norm := filepath.ToSlash(filepath.Clean(a))
		if norm == "" || norm == "." {
			continue
		}
		if strings.HasSuffix(filepath.ToSlash(a), "/") && !strings.HasSuffix(norm, "/") {
			norm += "/"
		}
		normalizedAllowed = append(normalizedAllowed, norm)
	}

	var violations []string
	for _, f := range changedFiles {
		norm := filepath.ToSlash(filepath.Clean(f))
		if workspace.Protected(norm) {
			violations = append(violations, norm)
			continue
		}
		if len(normalizedAllowed) > 0 && !matchesAllowed(norm, normalizedAllowed) {
			violations = append(violations, norm)
		}
	}
	return violations
}

func matchesAllowed(path string, allowed []string) bool {
	for _, rule := range allowed {
		if strings.HasSuffix(rule, "/") {
			if strings.HasPrefix(path, rule) {
				return true
			}
		} else if path == rule {
			return true
		}
	}
	return false
}

func cleanRelPath(p string) (string, error) {
	if strings.TrimSpace(p) == "" {
		return "", fmt.Errorf("empty path")
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("absolute path not allowed")
	}
	clean := filepath.ToSlash(filepath.Clean(p))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("path escapes root")
	}
	return clean, nil
}

func splitNull(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "\x00")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func exportArchive(ctx context.Context, repo, baseSHA, wsDir string) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("create git archive pipe: %w", err)
	}
	closePipe := func() {
		if pr != nil {
			_ = pr.Close()
			pr = nil
		}
		if pw != nil {
			_ = pw.Close()
			pw = nil
		}
	}
	defer closePipe()

	gitCmd := gitCommand(ctx, repo, "archive", baseSHA)
	gitCmd.Stdout = pw
	var gitStderr bytes.Buffer
	gitCmd.Stderr = &gitStderr

	tarCmd := exec.CommandContext(ctx, "tar", "-xf", "-", "-C", wsDir)
	tarCmd.Stdin = pr
	var tarStderr bytes.Buffer
	tarCmd.Stderr = &tarStderr

	if err := tarCmd.Start(); err != nil {
		return fmt.Errorf("start tar extract: %w", err)
	}
	if err := gitCmd.Start(); err != nil {
		closePipe()
		if tarCmd.Process != nil {
			_ = tarCmd.Process.Kill()
		}
		_ = tarCmd.Wait()
		return fmt.Errorf("start git archive: %w", err)
	}

	closePipe()

	tarErr := tarCmd.Wait()
	gitErr := gitCmd.Wait()
	if tarErr != nil && gitErr != nil {
		return fmt.Errorf("tar extract: %w: %s; git archive %s: %w: %s",
			tarErr, strings.TrimSpace(tarStderr.String()),
			baseSHA, gitErr, strings.TrimSpace(gitStderr.String()))
	}
	if gitErr != nil {
		return fmt.Errorf("git archive %s: %w: %s", baseSHA, gitErr, strings.TrimSpace(gitStderr.String()))
	}
	if tarErr != nil {
		return fmt.Errorf("tar extract: %w: %s", tarErr, strings.TrimSpace(tarStderr.String()))
	}
	return nil
}

func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	fullArgs := append([]string{"-C", dir}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	env := os.Environ()
	cmd.Env = append(slices.DeleteFunc(env, func(entry string) bool {
		return strings.HasPrefix(entry, "GIT_")
	}), "GIT_TERMINAL_PROMPT=0")
	return cmd
}

func runGit(ctx context.Context, dir string, args ...string) error {
	cmd := gitCommand(ctx, dir, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := gitCommand(ctx, dir, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

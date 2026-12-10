// Package workspace snapshots working trees without changing the user's index.
package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rjerrems/omni/internal/proc"
)

// Error preserves the cause of a workspace operation failure.
type Error struct {
	Op  string
	Err error
}

// Error returns a formatted workspace error message.
func (e *Error) Error() string { return "workspace " + e.Op + ": " + e.Err.Error() }

// Unwrap returns the underlying error.
func (e *Error) Unwrap() error { return e.Err }

// Workspace is scoped to Dir, which may be a subdirectory of Root.
// Paths in Snapshot.modes and Changes are repo-root-relative (slash-separated),
// whereas git commands execute with Dir as their working directory.
type Workspace struct{ Root, Dir string }

// Snapshot records a git tree hash and regular-file permissions for a workspace state.
type Snapshot struct {
	Tree  string `json:"tree"`
	modes map[string]os.FileMode
}

// GitState records the repository's HEAD ref/commit and staged index state.
type GitState struct {
	HeadRef    string
	HeadCommit string
	Index      string
}

// GitState captures the current HEAD ref, HEAD commit, and staged index entries
// without modifying the repository or index.
func (w *Workspace) GitState(ctx context.Context) (GitState, error) {
	if ctx.Err() != nil {
		return GitState{}, ctx.Err()
	}
	var state GitState
	if ref, err := w.git(ctx, "", "symbolic-ref", "-q", "HEAD"); err == nil {
		state.HeadRef = strings.TrimSpace(ref)
	} else if ctx.Err() != nil {
		return GitState{}, ctx.Err()
	}
	if commit, err := w.git(ctx, "", "rev-parse", "--verify", "-q", "HEAD"); err == nil {
		state.HeadCommit = strings.TrimSpace(commit)
	} else if ctx.Err() != nil {
		return GitState{}, ctx.Err()
	}
	index, err := w.git(ctx, "", "ls-files", "--stage", "--full-name", "-z")
	if err != nil {
		return GitState{}, err
	}
	state.Index = index
	return state, nil
}

// Open resolves dir to a canonical path and discovers its git repository root.
func Open(ctx context.Context, dir string) (*Workspace, error) {
	if dir == "" {
		dir = "."
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return nil, &Error{"open", err}
	}
	absolute, err = filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, &Error{"open", err}
	}
	w := &Workspace{Dir: absolute}
	root, err := w.git(ctx, "", "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	w.Root = strings.TrimSpace(root)
	return w, nil
}

func (w *Workspace) git(ctx context.Context, index string, args ...string) (string, error) {
	return w.gitInput(ctx, index, "", args...)
}

func (w *Workspace) gitInput(ctx context.Context, index, stdin string, args ...string) (string, error) {
	// Strip inherited GIT_* variables so caller index/worktree overrides cannot leak in.
	env := make([]string, 0, len(os.Environ())+4)
	for _, item := range os.Environ() {
		key, _, _ := strings.Cut(item, "=")
		if strings.HasPrefix(key, "GIT_") {
			continue
		}
		env = append(env, item)
	}
	env = append(env, "GIT_OPTIONAL_LOCKS=0", "GIT_LITERAL_PATHSPECS=1", "GIT_TERMINAL_PROMPT=0")
	cfgArgs := []string{
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "core.ignoreStat=false",
	}
	if index != "" {
		env = append(env, "GIT_INDEX_FILE="+index)
		cfgArgs = append(cfgArgs,
			"-c", "core.splitIndex=false",
			"-c", "core.sparseCheckout=false",
			"-c", "index.sparse=false",
		)
	}
	args = append(cfgArgs, args...)
	result, err := proc.Run(ctx, proc.Spec{Path: "git", Args: args, Env: env, Dir: w.Dir, Stdin: stdin})
	if err != nil {
		if stderr := strings.TrimSpace(result.Stderr); stderr != "" {
			return "", &Error{"git", fmt.Errorf("%w: %s", err, stderr)}
		}
		return "", &Error{"git", err}
	}
	return result.Stdout, nil
}

func copyIndexFile(src, dst, label string, allowMissing bool) (time.Time, bool, error) {
	f, err := os.Open(src)
	if err != nil {
		if allowMissing && errors.Is(err, os.ErrNotExist) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, &Error{"read " + label, err}
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return time.Time{}, false, &Error{"read " + label, err}
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return time.Time{}, false, &Error{"read " + label, err}
	}
	if err = os.WriteFile(dst, data, 0600); err != nil {
		return time.Time{}, false, &Error{"copy " + label, err}
	}
	modTime := info.ModTime()
	if err = os.Chtimes(dst, modTime, modTime); err != nil {
		return time.Time{}, false, &Error{"copy " + label, err}
	}
	return modTime, true, nil
}

// Capture snapshots the current working tree, including untracked and policy files, without mutating git's real index.
func (w *Workspace) Capture(ctx context.Context) (Snapshot, error) {
	return w.capture(ctx, false, true)
}

func (w *Workspace) capture(ctx context.Context, preserveAbsentSkipWorktree, includeIgnoredProtected bool) (snapshot Snapshot, err error) {
	temp, err := os.MkdirTemp("", "agent-runner-index-*")
	if err != nil {
		return snapshot, &Error{"capture", err}
	}
	defer func() { err = errors.Join(err, os.RemoveAll(temp)) }()
	index := filepath.Join(temp, "index")
	source, err := w.git(ctx, "", "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return snapshot, err
	}
	indexModTime, hasIndex, err := copyIndexFile(strings.TrimSpace(source), index, "index", true)
	if err != nil {
		return snapshot, err
	}
	// Split-index references are relative to the index file's directory.
	shared, sharedErr := w.git(ctx, "", "rev-parse", "--path-format=absolute", "--shared-index-path")
	if sharedErr != nil {
		return snapshot, sharedErr
	}
	if shared = strings.TrimSpace(shared); shared != "" {
		sharedDst := filepath.Join(temp, filepath.Base(shared))
		sharedModTime, _, copyErr := copyIndexFile(shared, sharedDst, "shared index", false)
		if copyErr != nil {
			return snapshot, copyErr
		}
		if !hasIndex || sharedModTime.Before(indexModTime) {
			indexModTime = sharedModTime
			hasIndex = true
		}
	}
	// Disable split indexes in the private copy before adding any paths.
	if _, err = w.git(ctx, index, "update-index", "--no-split-index"); err != nil {
		return snapshot, err
	}
	if hasIndex {
		statusOut, statusErr := w.git(ctx, index, "ls-files", "-v", "-z", "--", ".")
		if statusErr != nil {
			return snapshot, statusErr
		}
		var assumed []string
		var skipWorktree []string
		for _, entry := range splitPaths(statusOut) {
			if len(entry) <= 2 || entry[1] != ' ' {
				continue
			}
			tag, relPath := entry[0], entry[2:]
			if tag >= 'a' && tag <= 'z' {
				assumed = append(assumed, relPath)
			}
			if tag == 'S' || tag == 's' {
				if preserveAbsentSkipWorktree {
					_, statErr := os.Lstat(filepath.Join(w.Dir, filepath.FromSlash(relPath)))
					if errors.Is(statErr, os.ErrNotExist) {
						continue
					}
					if statErr != nil {
						return snapshot, &Error{"stat skip-worktree path", statErr}
					}
				}
				skipWorktree = append(skipWorktree, relPath)
			}
		}
		if len(assumed) > 0 {
			if _, err = w.gitInput(ctx, index, strings.Join(assumed, "\x00")+"\x00", "update-index", "--no-assume-unchanged", "-z", "--stdin"); err != nil {
				return snapshot, err
			}
		}
		if len(skipWorktree) > 0 {
			if _, err = w.gitInput(ctx, index, strings.Join(skipWorktree, "\x00")+"\x00", "update-index", "--no-skip-worktree", "-z", "--stdin"); err != nil {
				return snapshot, err
			}
		}
		if err = os.Chtimes(index, indexModTime, indexModTime); err != nil {
			return snapshot, &Error{"copy index", err}
		}
	}
	if _, err = w.git(ctx, index, "add", "--sparse", "-A", "--", "."); err != nil {
		return snapshot, err
	}
	snapshot.modes = map[string]os.FileMode{}
	var protected []string
	err = filepath.WalkDir(w.Dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Name() == ".git" {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(w.Dir, path)
		if relErr != nil {
			return relErr
		}
		if entry.Type().IsRegular() {
			info, infoErr := entry.Info()
			if infoErr != nil {
				return infoErr
			}
			rootRelative, rootErr := filepath.Rel(w.Root, path)
			if rootErr != nil {
				return rootErr
			}
			snapshot.modes[filepath.ToSlash(rootRelative)] = info.Mode().Perm()
		}
		if includeIgnoredProtected && !entry.IsDir() && Protected(filepath.ToSlash(rel)) {
			protected = append(protected, rel)
		}
		return nil
	})
	if err != nil {
		return snapshot, &Error{"scan protected paths", err}
	}
	// Bound argv even for repositories with many policy files.
	for _, path := range protected {
		if _, err = w.git(ctx, index, "add", "--sparse", "-f", "--", path); err != nil {
			return snapshot, err
		}
	}
	staged, stageErr := w.git(ctx, index, "ls-files", "--stage", "--full-name", "-z", "--", ".")
	if stageErr != nil {
		return snapshot, stageErr
	}
	capturedModes := map[string]os.FileMode{}
	for _, entry := range splitPaths(staged) {
		if strings.HasPrefix(entry, "160000 ") {
			return snapshot, &Error{"capture", fmt.Errorf("submodules and nested repositories are not supported in snapshot scope")}
		}
		_, path, hasPath := strings.Cut(entry, "\t")
		if mode, ok := snapshot.modes[path]; hasPath && ok {
			capturedModes[path] = mode
		}
	}
	snapshot.modes = capturedModes
	tree, err := w.git(ctx, index, "write-tree")
	if err != nil {
		return snapshot, err
	}
	snapshot.Tree = strings.TrimSpace(tree)
	return snapshot, nil
}

// Head returns a Snapshot representing HEAD's tree, or an empty tree on an unborn branch.
func (w *Workspace) Head(ctx context.Context) (Snapshot, error) {
	tree, err := w.git(ctx, "", "rev-parse", "--verify", "HEAD^{tree}")
	if err == nil {
		return Snapshot{Tree: strings.TrimSpace(tree)}, nil
	}
	// An unborn branch has no HEAD; an empty tree is its baseline. Do not mask
	// cancellation or other repository errors as an empty repository.
	if ctx.Err() != nil {
		return Snapshot{}, err
	}
	branch, branchErr := w.git(ctx, "", "symbolic-ref", "-q", "HEAD")
	if branchErr != nil {
		return Snapshot{}, err
	}
	_, refErr := w.git(ctx, "", "show-ref", "--verify", strings.TrimSpace(branch))
	if refErr == nil {
		return Snapshot{}, err
	}
	result, emptyErr := w.git(ctx, "", "hash-object", "-t", "tree", "-w", "--stdin")
	return Snapshot{Tree: strings.TrimSpace(result)}, emptyErr
}

// Diff returns the unified binary diff between base and current within Dir.
func (w *Workspace) Diff(ctx context.Context, base, current Snapshot) (string, error) {
	return w.git(ctx, "", "diff", "--binary", "--no-ext-diff", "--no-textconv", base.Tree, current.Tree, "--", ".")
}

// DiffFromHead returns the unified binary diff from HEAD to the current working tree.
func (w *Workspace) DiffFromHead(ctx context.Context) (string, error) {
	head, err := w.Head(ctx)
	if err != nil {
		return "", err
	}
	current, err := w.capture(ctx, true, false)
	if err != nil {
		return "", err
	}
	return w.Diff(ctx, head, current)
}

// PromptDiffOptions configures size limits for prompt-safe diffs.
type PromptDiffOptions struct {
	MaxTotalBytes int
	MaxFileBytes  int
}

// PromptDiff returns a prompt-safe unified diff between base and current.
// It omits binary patch payloads, uses --relative when Dir != Root, summarizes
// large lockfiles/generated files, and caps per-file and total output sizes.
func (w *Workspace) PromptDiff(ctx context.Context, base, current Snapshot, opts PromptDiffOptions) (string, error) {
	if opts.MaxTotalBytes <= 0 {
		opts.MaxTotalBytes = 256 * 1024
	}
	if opts.MaxFileBytes <= 0 {
		opts.MaxFileBytes = 32 * 1024
	}
	args := []string{"diff", "--src-prefix=a/", "--dst-prefix=b/", "--no-ext-diff", "--no-textconv"}
	if w.Dir != w.Root {
		args = append(args, "--relative")
	}
	args = append(args, base.Tree, current.Tree, "--", ".")
	raw, err := w.git(ctx, "", args...)
	if err != nil {
		return "", err
	}
	if raw == "" {
		return "", nil
	}

	sections := splitDiffSections(raw)
	var statMap map[string]string
	var statHeader string
	loadStat := func() error {
		if statHeader != "" {
			return nil
		}
		statArgs := []string{"diff", "--stat", "--no-ext-diff", "--no-textconv"}
		if w.Dir != w.Root {
			statArgs = append(statArgs, "--relative")
		}
		statArgs = append(statArgs, base.Tree, current.Tree, "--", ".")
		out, statErr := w.git(ctx, "", statArgs...)
		if statErr != nil {
			return statErr
		}
		statHeader = out
		statMap = parseDiffStatLines(out)
		return nil
	}

	var b strings.Builder
	truncated := false
	for _, sec := range sections {
		srcPath, dstPath := diffSectionPaths(sec)
		filePath := dstPath
		if filePath == "" {
			filePath = srcPath
		}
		if (isLockOrGenerated(srcPath) || isLockOrGenerated(dstPath)) &&
			(len(sec) > 4*1024 || w.maxBlobSize(ctx, base.Tree, srcPath, current.Tree, dstPath) > 4*1024) {
			if statErr := loadStat(); statErr != nil {
				return "", statErr
			}
			if line, ok := statMap[filePath]; ok {
				sec = line + "\n"
			} else {
				sec = fmt.Sprintf(" %s | (generated/lockfile diff omitted, %d bytes)\n", filePath, len(sec))
			}
		}
		if len(sec) > opts.MaxFileBytes {
			truncated = true
			const fileNotice = "... [file diff truncated]\n"
			if opts.MaxFileBytes <= len(fileNotice) {
				b.WriteString(fileNotice[:opts.MaxFileBytes])
				continue
			}
			avail := opts.MaxFileBytes - len(fileNotice)
			cut := sec[:avail]
			if idx := strings.LastIndexByte(cut, '\n'); idx >= 0 {
				cut = cut[:idx+1]
			}
			b.WriteString(cut)
			b.WriteString(fileNotice)
			continue
		}
		b.WriteString(sec)
	}

	out := b.String()
	if len(out) <= opts.MaxTotalBytes && !truncated {
		return out, nil
	}

	if statErr := loadStat(); statErr != nil {
		return "", statErr
	}
	header := statHeader + "\n"
	if truncated && len(header)+len(out) <= opts.MaxTotalBytes {
		return header + out, nil
	}

	const notice = "\n... [diff truncated due to size limit]\n"
	if opts.MaxTotalBytes <= len(notice) {
		return notice[:opts.MaxTotalBytes], nil
	}
	avail := opts.MaxTotalBytes - len(notice)
	if len(header) < avail {
		budget := avail - len(header)
		body := out
		if len(body) > budget {
			body = body[:budget]
			if idx := strings.LastIndexByte(body, '\n'); idx > 0 {
				body = body[:idx+1]
			}
		}
		return header + body + notice, nil
	}
	hdr := statHeader
	if len(hdr) > avail {
		hdr = hdr[:avail]
		if idx := strings.LastIndexByte(hdr, '\n'); idx > 0 {
			hdr = hdr[:idx+1]
		}
	}
	return hdr + notice, nil
}

// Ref resolves a git ref, tag, or commit to a tree Snapshot.
func (w *Workspace) Ref(ctx context.Context, ref string) (Snapshot, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return Snapshot{}, &Error{"ref", fmt.Errorf("empty git ref")}
	}
	if strings.HasPrefix(trimmed, "-") || strings.ContainsAny(trimmed, ":\x00") || strings.IndexFunc(trimmed, unicode.IsSpace) >= 0 {
		return Snapshot{}, &Error{"ref", fmt.Errorf("invalid git ref %q", trimmed)}
	}
	tree, err := w.git(ctx, "", "rev-parse", "--verify", trimmed+"^{tree}")
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Tree: strings.TrimSpace(tree)}, nil
}

// PromptDiffFromRef returns a prompt-safe unified diff from baseRef to the current working tree.
func (w *Workspace) PromptDiffFromRef(ctx context.Context, baseRef string, opts PromptDiffOptions) (string, error) {
	base, err := w.Ref(ctx, baseRef)
	if err != nil {
		return "", err
	}
	current, err := w.capture(ctx, true, false)
	if err != nil {
		return "", err
	}
	return w.PromptDiff(ctx, base, current, opts)
}

// PromptDiffFromHead returns a prompt-safe unified diff from HEAD to the current working tree.
func (w *Workspace) PromptDiffFromHead(ctx context.Context, opts PromptDiffOptions) (string, error) {
	head, err := w.Head(ctx)
	if err != nil {
		return "", err
	}
	current, err := w.capture(ctx, true, false)
	if err != nil {
		return "", err
	}
	return w.PromptDiff(ctx, head, current, opts)
}

func splitDiffSections(raw string) []string {
	var sections []string
	const marker = "\ndiff --git "
	start := 0
	for {
		idx := strings.Index(raw[start:], marker)
		if idx < 0 {
			sections = append(sections, raw[start:])
			break
		}
		end := start + idx + 1
		if end > start {
			sections = append(sections, raw[start:end])
		}
		start = end
	}
	return sections
}

func diffSectionPaths(sec string) (src, dst string) {
	line, _, _ := strings.Cut(sec, "\n")
	rest, ok := strings.CutPrefix(line, "diff --git ")
	if !ok {
		return "", ""
	}
	if strings.HasPrefix(rest, "\"") {
		end := findClosingQuote(rest)
		if end < 0 {
			return "", ""
		}
		src, _ = decodePrefixedPath(rest[:end+1], "a/")
		after := strings.TrimPrefix(rest[end+1:], " ")
		dst, _ = decodePrefixedPath(after, "b/")
		return src, dst
	}
	if p, d, ok := strings.Cut(rest, " b/"); ok {
		src, _ = decodePrefixedPath(p, "a/")
		dst, _ = decodePrefixedPath("b/"+d, "b/")
		return src, dst
	}
	if p, d, ok := strings.Cut(rest, " \"b/"); ok {
		src, _ = decodePrefixedPath(p, "a/")
		dst, _ = decodePrefixedPath("\"b/"+d, "b/")
		return src, dst
	}
	return "", ""
}

func findClosingQuote(s string) int {
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			return i
		}
	}
	return -1
}

func decodePrefixedPath(token, prefix string) (string, bool) {
	if unquoted, ok := unquoteGitPath(token); ok {
		token = unquoted
	}
	return strings.CutPrefix(token, prefix)
}

func unquoteGitPath(s string) (string, bool) {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return s, false
	}
	var out []byte
	for i := 1; i < len(s)-1; i++ {
		if s[i] != '\\' {
			out = append(out, s[i])
			continue
		}
		i++
		if i >= len(s)-1 {
			return s, false
		}
		switch s[i] {
		case 'a':
			out = append(out, '\a')
		case 'b':
			out = append(out, '\b')
		case 'f':
			out = append(out, '\f')
		case 'n':
			out = append(out, '\n')
		case 'r':
			out = append(out, '\r')
		case 't':
			out = append(out, '\t')
		case 'v':
			out = append(out, '\v')
		case '\\', '"':
			out = append(out, s[i])
		default:
			if s[i] >= '0' && s[i] <= '3' && i+2 < len(s)-1 &&
				s[i+1] >= '0' && s[i+1] <= '7' &&
				s[i+2] >= '0' && s[i+2] <= '7' {
				v := (s[i]-'0')<<6 | (s[i+1]-'0')<<3 | (s[i+2] - '0')
				out = append(out, v)
				i += 2
			} else {
				out = append(out, '\\', s[i])
			}
		}
	}
	return string(out), true
}

func isLockOrGenerated(p string) bool {
	base := filepath.Base(p)
	switch base {
	case "go.sum", "package-lock.json", "pnpm-lock.yaml", "yarn.lock", "Cargo.lock":
		return true
	}
	return strings.HasSuffix(base, ".min.js") || strings.HasSuffix(base, ".min.css") || strings.HasSuffix(base, ".pb.go")
}

func (w *Workspace) maxBlobSize(ctx context.Context, baseTree, srcPath, currentTree, dstPath string) int64 {
	var maxSize int64
	if baseTree != "" && srcPath != "" {
		if sz := w.blobSize(ctx, baseTree, srcPath); sz > maxSize {
			maxSize = sz
		}
	}
	if currentTree != "" && dstPath != "" {
		if sz := w.blobSize(ctx, currentTree, dstPath); sz > maxSize {
			maxSize = sz
		}
	}
	return maxSize
}

func (w *Workspace) blobSize(ctx context.Context, tree, filePath string) int64 {
	out, err := w.git(ctx, "", "ls-tree", "-l", tree, "--", filePath)
	if err != nil || out == "" {
		return 0
	}
	fields := strings.Fields(out)
	if len(fields) < 4 || fields[1] != "blob" {
		return 0
	}
	sz, err := strconv.ParseInt(fields[3], 10, 64)
	if err != nil {
		return 0
	}
	return sz
}

func parseDiffStatLines(statOut string) map[string]string {
	m := map[string]string{}
	for _, line := range strings.Split(statOut, "\n") {
		left, _, ok := strings.Cut(line, " | ")
		if !ok {
			continue
		}
		p := strings.TrimSpace(left)
		if unquoted, ok := unquoteGitPath(p); ok {
			p = unquoted
		}
		if p != "" {
			m[p] = line
		}
	}
	return m
}

// Changes returns sorted repo-root-relative paths whose content or mode differs between base and current.
func (w *Workspace) Changes(ctx context.Context, base, current Snapshot) ([]string, error) {
	output, err := w.git(ctx, "", "diff", "--name-only", "-z", "--no-renames", base.Tree, current.Tree, "--", ".")
	if err != nil {
		return nil, err
	}
	paths := splitPaths(output)
	seen := map[string]bool{}
	for _, path := range paths {
		seen[path] = true
	}
	for path, mode := range base.modes {
		if currentMode, ok := current.modes[path]; ok && mode != currentMode && !seen[path] {
			paths = append(paths, path)
		}
	}
	sort.Strings(paths)
	return paths, nil
}
func splitPaths(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\x00"), "\x00")
}

// Restore touches only changed paths. Never use git reset/clean: the real index,
// pre-existing untracked files, ignored build products, and other scopes survive.
func (w *Workspace) Restore(ctx context.Context, base Snapshot) (err error) {
	current, err := w.Capture(ctx)
	if err != nil {
		return err
	}
	paths, err := w.Changes(ctx, base, current)
	if err != nil || len(paths) == 0 {
		return err
	}
	temp, err := os.MkdirTemp("", "agent-runner-restore-*")
	if err != nil {
		return &Error{"restore", err}
	}
	defer func() { err = errors.Join(err, os.RemoveAll(temp)) }()
	index := filepath.Join(temp, "index")
	if _, err = w.git(ctx, index, "read-tree", base.Tree); err != nil {
		return err
	}
	entries, err := w.git(ctx, index, "ls-files", "-z", "--full-name")
	if err != nil {
		return err
	}
	exists := map[string]bool{}
	for _, path := range splitPaths(entries) {
		exists[path] = true
	}
	// Changes returns paths in lexicographical order, ensuring parent paths are
	// cleaned up before their children.
	for _, path := range paths {
		absolute := filepath.Join(w.Root, filepath.FromSlash(path))
		if err = safeParents(w.Root, absolute); err != nil {
			return err
		}
		info, statErr := os.Lstat(absolute)
		if errors.Is(statErr, os.ErrNotExist) {
			continue
		}
		if statErr != nil {
			return &Error{"stat restore path", statErr}
		}
		if info.IsDir() {
			continue
		}
		if err = os.Remove(absolute); err != nil {
			return &Error{"remove changed path", err}
		}
	}
	for _, path := range paths {
		if !exists[path] {
			continue
		}
		absolute := filepath.Join(w.Root, filepath.FromSlash(path))
		if err = safeParents(w.Root, absolute); err != nil {
			return err
		}
		info, statErr := os.Lstat(absolute)
		if statErr == nil && info.IsDir() {
			// Remove only empty directories, preserving unrelated ignored contents.
			if err = removeEmpty(absolute); err != nil {
				return &Error{"restore directory transition", err}
			}
		} else if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return &Error{"stat restore path", statErr}
		}
		rel, relErr := filepath.Rel(w.Dir, absolute)
		if relErr != nil {
			return &Error{"restore path", relErr}
		}
		if _, err = w.git(ctx, index, "checkout-index", "--force", "--", rel); err != nil {
			return err
		}
		if mode, ok := base.modes[path]; ok {
			if err = os.Chmod(absolute, mode); err != nil {
				return &Error{"restore permissions", err}
			}
		}
	}
	return nil
}

func safeParents(root, path string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return &Error{"restore path", err}
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return &Error{"restore path", fmt.Errorf("path escapes repository")}
	}
	parent := root
	parts := strings.Split(rel, string(filepath.Separator))
	for _, part := range parts[:len(parts)-1] {
		parent = filepath.Join(parent, part)
		info, statErr := os.Lstat(parent)
		if errors.Is(statErr, os.ErrNotExist) {
			return nil
		}
		if statErr != nil {
			return &Error{"restore parent", statErr}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return &Error{"restore parent", fmt.Errorf("symlink parent %q", parent)}
		}
	}
	return nil
}
func removeEmpty(path string) error {
	entries, err := os.ReadDir(path)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			return fmt.Errorf("refusing to remove unrelated file %q", filepath.Join(path, entry.Name()))
		}
		if err = removeEmpty(filepath.Join(path, entry.Name())); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

// Protected reports whether path references a policy or agent-configuration file or directory.
func Protected(path string) bool {
	for _, part := range strings.Split(filepath.ToSlash(path), "/") {
		if part == "AGENTS.md" || part == "CLAUDE.md" || part == "GEMINI.md" || part == ".claude" || part == ".codex" || part == ".gemini" || strings.HasPrefix(part, ".agent") {
			return true
		}
	}
	return false
}

// TestFiles filters paths to those matching common test-file naming conventions.
func TestFiles(paths []string) []string {
	result := []string{}
	for _, p := range paths {
		if isTestPath(filepath.ToSlash(p)) {
			result = append(result, p)
		}
	}
	return result
}

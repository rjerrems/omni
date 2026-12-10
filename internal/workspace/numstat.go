package workspace

import (
	"context"
	"path"
	"strconv"
	"strings"
)

// DiffStat summarizes a diff without retaining file names or content.
type DiffStat struct {
	Files, Added, Removed, TestFiles int
}

// NumStat counts changed files and lines between two snapshots.
func (w *Workspace) NumStat(ctx context.Context, base, current Snapshot) (DiffStat, error) {
	out, err := w.git(ctx, "", "diff", "--numstat", "-z", "--no-renames", "--no-ext-diff", "--no-textconv", base.Tree, current.Tree, "--", ".")
	if err != nil {
		return DiffStat{}, err
	}
	var stat DiffStat
	for _, record := range strings.Split(out, "\x00") {
		fields := strings.SplitN(record, "\t", 3)
		if len(fields) != 3 {
			continue
		}
		stat.Files++
		if n, convErr := strconv.Atoi(fields[0]); convErr == nil {
			stat.Added += n
		}
		if n, convErr := strconv.Atoi(fields[1]); convErr == nil {
			stat.Removed += n
		}
		if isTestPath(fields[2]) {
			stat.TestFiles++
		}
	}
	return stat, nil
}

func isTestPath(p string) bool {
	lower := strings.ToLower(p)
	base := path.Base(lower)
	if strings.Contains(base, "_test.") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") || strings.HasPrefix(base, "test_") {
		return true
	}
	for _, seg := range strings.Split(path.Dir(lower), "/") {
		if seg == "test" || seg == "tests" || seg == "__tests__" || seg == "integration_test" || seg == "test_driver" {
			return true
		}
	}
	return false
}

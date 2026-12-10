## Summary

<!-- Describe what this PR changes and why. -->

## Verification Checklist

- [ ] `make check` (`gofmt`, `go vet ./...`, `go test -race ./...`) passes locally
- [ ] Cross-compilation succeeds (`GOOS=linux go build ./...` and `GOOS=darwin go build ./...`)
- [ ] Added or updated table-driven tests (using `t.TempDir()`, without touching `$HOME`)
- [ ] Updated `README.md`, `docs/reference.md`, `CHANGELOG.md`, or `plugins/omni/` if CLI flags, defaults, or contracts changed
- [ ] Verified no external Go dependencies, host-specific paths, or secrets are included

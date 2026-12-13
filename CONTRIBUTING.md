# Contributing to Omni

Thank you for your interest in contributing to `omni`.

## Prerequisites

- Go 1.24 or newer (pure standard library — zero external Go dependencies).
- Linux or macOS (Windows is currently unsupported).
- Git.

## Development Workflow

```sh
# Format, vet, and run the full race-enabled test suite
make check

# Build bin/omni and bin/omni-eval
make build

# Install into ~/.local/bin (override with PREFIX or BINDIR)
make install
```

## Code Standards

- **Standard library only:** Avoid adding third-party Go module dependencies unless there is a compelling, discussed reason.
- **Formatting & linting:** All Go code must pass `gofmt` and `go vet ./...`.
- **Tests:** Add table-driven unit tests for every behavior change or bug fix. Tests must not read or write the developer's real `$HOME` directory—use `t.TempDir()`, `--quota-file`, or `t.Setenv("OMNI_HOME", t.TempDir())`.
- **Cross-platform:** Keep Linux and macOS builds green (`GOOS=darwin GOARCH=arm64 go build ./...` and `GOOS=linux GOARCH=amd64 go build ./...`).

## Pull Requests

1. Review [AGENTS.md](AGENTS.md) for the complexity budget, admission test, and experimentation lane before proposing new behavior on `main`.
2. Keep PRs focused on a single concern.
3. Run `make check` locally before opening a PR.
4. Update `README.md`, `docs/reference.md`, or `plugins/omni/` if CLI flags, defaults, or contracts change.

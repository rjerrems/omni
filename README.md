# Omni

A zero-dependency Go CLI and agent orchestration plugin for **Claude**, **OpenAI Codex**, and **Antigravity (`agy`)**.

Omni routes prompts across independent model families with persistent quota/cooldown circuit breakers, non-destructive Git workspace snapshots and rollback, deterministic `--verify` loops, and cross-family adversarial review.

- **Pure Go 1.24 standard library** — zero external Go module dependencies.
- **Platforms:** Linux and macOS (Windows is not supported).

## Key Workflows

- **`omni refine`** — Iterative build → verify (`--verify`) → orthogonal critic → remediate loop inside a Git repository, with automatic snapshot rollback on failure, timeout, or protected-path violations.
- **`omni review`** — Read-only single or `--dual` cross-family code review over `--git-diff` or `--git-diff-base <ref>` with severity gating (`--min-severity`).
- **`omni dual`** — Run two independent model families in parallel (read-only) or serially (write), with optional 3rd-family `--synthesize`.
- **`omni research`** — Grounded live-web primary discovery + strictly orthogonal verification audit + deterministic Go assembly and canonical source deduplication.
- **`omni run`** (and `claude`, `codex`, `agy`) — Single-prompt execution with automatic cross-provider failover, optional JSON `--schema` validation, and `--max-tokens` spend caps.

## Quickstart

### 1. Prerequisites

- Go 1.24+ (if building from source)
- Git
- One or more supported provider CLIs installed and authenticated on your `PATH`:
  - `claude` (Claude Code CLI — supports subscription login, `ANTHROPIC_API_KEY`, Bedrock, Vertex, Foundry, or custom `ANTHROPIC_BASE_URL`). Note: `omni` does not scrape shell rc files such as `~/.bashrc`, so headless or non-interactive callers should authenticate via `claude auth login` or export `CLAUDE_CODE_OAUTH_TOKEN` / `ANTHROPIC_API_KEY` in the session environment.
  - `codex` (OpenAI Codex CLI)
  - `agy` (Antigravity CLI)

### 2. Install

```sh
go install github.com/rjerrems/omni/cmd/omni@latest
```

Or build from source:

```sh
git clone https://github.com/rjerrems/omni.git
cd omni
make install             # installs omni and omni-eval to ~/.local/bin
# Or override destination:
make install BINDIR=/usr/local/bin
```

### 3. Verify Local Setup

```sh
omni version
omni status
omni models status
omni route --role builder --tier balanced -p "add unit tests for parser"
```

If you only use a subset of providers (for example, `claude` and `codex` without `agy`), disable the unused ones in `<StateDir>/models.json` via `disabled_providers`:

```json
{
  "disabled_providers": ["agy"]
}
```

Ready-to-copy starter configurations are provided in [`examples/models.json`](examples/models.json) (2-family `claude` + `codex` setup with `agy` disabled) and [`examples/models-single-provider.json`](examples/models-single-provider.json) (single-provider setup). Copy either file to `~/.config/omni/models.json` (or your `OMNI_HOME`) to customize active providers without editing Go code. `omni status` reports resolved CLI paths, `--version` slugs, and missing-CLI hints under `clis`, while skipping probes for `disabled_providers`.

### 4. Run Your First Workflow

```sh
# Single prompt with failover
omni run --format report -p "Explain Go's sync.Once semantics."

# Read-only cross-family review of uncommitted Git changes
omni review -C /path/to/repo --git-diff --format report -p "Review for correctness and edge cases."

# Build + verify + orthogonal critic loop
omni refine -C /path/to/repo \
  --verify "gofmt -w ./pkg && go vet ./pkg/... && go test -race ./pkg/..." \
  --format report -p "Implement rate limiter backoff with table-driven tests."
```

**Codex `--speed` default:** When `--speed` is omitted, the `codex` adapter defaults `service_tier="ultrafast"` on `gpt-6.2-sol` and `gpt-6.2-astra`. Pass `--speed standard` to override with `service_tier="default"` (see [docs/reference.md](docs/reference.md#speed-tiers--model-validation) for per-model support).

## Agent Plugin (`/omni`)

The companion agent plugin and skill live in [`plugins/omni/`](plugins/omni/README.md). By default, [`plugins/omni/rules/AGENTS.md`](plugins/omni/rules/AGENTS.md) is **opt-in** (activates when you invoke `/omni` or explicitly request multi-model orchestration). See [`plugins/omni/README.md`](plugins/omni/README.md) for installation and an optional always-on snippet.

## Configuration & Environment Variables

State files (`models.json`, `quota.json`, `experiments.json`, `runs/`, `telemetry/v1/events.jsonl`) are stored in a single state root resolved in this order:

1. `OMNI_HOME` (or legacy `AGENT_RUNNER_HOME`)
2. Existing `~/.gemini/config/agent-runner` (reused automatically if present for backward compatibility)
3. `os.UserConfigDir()/omni` (e.g. `~/.config/omni` on Linux, `~/Library/Application Support/omni` on macOS)

| Variable | Purpose |
|---|---|
| `OMNI_HOME` | Override state directory root (`AGENT_RUNNER_HOME` also supported) |
| `OMNI_MODELS_FILE` | Override `models.json` path (`AGENT_RUNNER_MODELS_FILE` also supported) |
| `OMNI_EXPERIMENTS_FILE` | Override `experiments.json` path (`AGENT_RUNNER_EXPERIMENTS_FILE` also supported) |
| `OMNI_RUNS_DIR` | Override persisted `runs/` directory; `off` / `none` disables persistence (`AGENT_RUNNER_RUNS_DIR` also supported) |
| `OMNI_LOCK_DIR` | Override per-repo advisory `Flock` directory |
| `OMNI_EXPERIMENT` | Select or disable (`off` / `none` / `disabled`) `refine` A/B experiments |
| `OMNI_TELEMETRY` | Set to `off` / `none` / `false` / `0` to disable local telemetry and `telemetry.key` creation |
| `OMNI_TELEMETRY_PATH` / `OMNI_TELEMETRY_KEY_PATH` | Override local telemetry JSONL path / anonymization HMAC key path |
| `OMNI_CLAUDE_SUBSCRIPTION_ONLY` | Set to `1` to strip Bedrock/Vertex/Foundry/`ANTHROPIC_BASE_URL` vars when invoking `claude` (`AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY` also supported) |
| `OMNI_CALLER` | Outer harness label recorded in local telemetry |
| `TOKEN_LEDGER_EVENTS_PATH` / `TOKEN_LEDGER_DISABLE` | Opt-in external token-ledger JSONL spool (`TOKEN_LEDGER_DISABLE=1` disables both ledger and telemetry) |

## Data, Privacy & Trust Model

- **Local-only telemetry:** Telemetry stays strictly on disk (`<StateDir>/telemetry/v1/events.jsonl`) and is never transmitted externally. Workspace paths are HMAC-hashed using a local key. Set `OMNI_TELEMETRY=off` to disable telemetry and avoid creating `telemetry.key`.
- **Saved runs:** By default, the last 50 run envelopes are saved in `<StateDir>/runs/` (including responses, working directory paths, and `--verify` output). Set `OMNI_RUNS_DIR=off` to disable.
- **`--verify` is not a security sandbox:** Verification commands execute via `/bin/sh -c` as the invoking user with `CI=1` and a filtered environment (`*_TOKEN`, `*_KEY`, `*_SECRET`, and major cloud/provider prefixes are stripped, though allowed build settings such as `GOPROXY` or `NPM_*` can still carry credentials). Only pass trusted commands.
- **Automatic failover:** Unless `--no-fallback` is passed, `omni` may send your prompt, `--context-file` contents, and `--git-diff` output to any enabled fallback provider when the primary provider fails or is in cooldown. Note: in `omni refine`, an unpinned Round-0 Critic still allows cross-family failover even with `--no-fallback`; pin `--critic-model` or set `disabled_providers` in `models.json` to strictly constrain which families receive diffs.
- **Outbound URL resolution in `research`:** `omni research` resolves Google grounding redirect links (`vertexaisearch.cloud.google.com`) via bounded HTTP HEAD/GET requests to canonicalize citation URLs.
- **`omni-eval`:** Live citation URL probing is off by default; enable it explicitly with `--check-urls`.

## Documentation

- [docs/reference.md](docs/reference.md) — Complete CLI flags, JSON envelopes, exit codes, workspace snapshot/rollback invariants, and known limitations.
- [plugins/omni/README.md](plugins/omni/README.md) — Agent plugin layout, installation, and skill reference.
- [SECURITY.md](SECURITY.md) — Vulnerability disclosure and security boundaries.
- [CONTRIBUTING.md](CONTRIBUTING.md) — Development setup, `make check`, and PR standards.

## Build & Verify

```sh
make build    # go build ./... + bin/omni + bin/omni-eval
make test     # go test -v ./...
make check    # test + go vet ./... + go test -race ./...
make install  # install bin/omni and bin/omni-eval into $(BINDIR) (default ~/.local/bin)
```

## License

Apache License 2.0 — see [LICENSE](LICENSE).

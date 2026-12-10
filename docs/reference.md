# Omni CLI & Architecture Reference

## Package Architecture

| Package | Responsibility |
| --- | --- |
| `cmd/omni` | CLI entrypoint, flag parsing, prompt/stdin resolution, atomic `-o` output, `quota`/`status`/`models`/`runs`/`experiment`/`telemetry` admin commands |
| `cmd/omni-eval` | Regression and benchmark harness comparing Omni builds or native AGY |
| `internal/paths` | Unified state-directory resolution (`OMNI_HOME` → legacy `~/.gemini/config/agent-runner` → `os.UserConfigDir()/omni`) and env fallbacks |
| `internal/proc` | Process-group isolation, cancellation/signal exit codes (`124`/`130`/`143`), `SIGTERM` → `SIGKILL` cleanup |
| `internal/verify` | Deterministic shell verification runner for `refine` |
| `internal/schema` | JSON schema loading/validation and structured output extraction |
| `internal/ledger` | Opt-in append-only JSONL execution/workflow event spool |
| `internal/telemetry` | Local privacy-preserving JSONL telemetry, HMAC workspace hashing, and `telemetry report` analytics |
| `internal/workspace` | Non-destructive Git working-tree snapshot and rollback (`Capture`, `Restore`, `Changes`) + per-repo advisory `Flock` |
| `internal/quota` | Persistent quota/cooldown circuit-breaker ledger and error classification |
| `internal/provider` | Provider CLI adapters (`claude`, `codex`, `agy` resolved via `PATH`) and token-usage parsing |
| `internal/router` | Task classification, model-tier resolution, `disabled_providers`, and orthogonal family routing |
| `internal/runner` | Orchestration for `run`, `review`, `refine`, `dual`, `research`, failover, and workspace guards |
| `internal/runs` | Best-effort persisted run envelopes (capped at 50) and report formatting |
| `internal/experiment` | Durable `refine`-only A/B experiment config, assignment, and ledgers |

## Subcommands

```sh
omni <command> [options] [prompt]
```

- `run` — Route and execute a prompt with automatic cross-provider failover (`--role` supported).
- `claude`, `codex`, `agy` — Prefer the named provider with failover unless `--no-fallback` is set.
- `review` — Read-only review with one or two orthogonal provider families.
- `refine` — Build, verify (`--verify`), and remediate with an orthogonal critic.
- `research` — Web research with grounded primary discovery, surgical cross-family verification (skip with `--no-audit`), and deterministic Go assembly/source canonicalization.
- `dual` — Execute with two providers concurrently (read-only) or serially (write), with optional `--synthesize`.
- `route` — Show task classification and ranked candidates (`--role`, `--author`).
- `quota` — Show or reset persistent quota state (`status|reset`).
- `status` — Show active quota state, model configuration, and experiment status.
- `models` — Show or sync active model configuration (`status|sync`).
- `runs` — List or inspect saved execution runs (`list|show`).
- `experiment` — Manage durable `refine`-only A/B experiments (`status|start|stop`).
- `telemetry` — Summarize local telemetry (`report [--since 24h]`).
- `version` / `--version` / `-version` — Print `omni <version>`.

## Prompt & Output Rules

- **Prompt sources:** Pass inline via `-p`/`--prompt`, from a file via `-f`/`--prompt-file` (`-` for stdin), or as positional arguments (after `--` if flag-like). Missing prompt or `-` reads stdin. Combining prompt sources exits `2` (`contract_error`); empty redirected stdin does not conflict with `-f` or positional arguments.
- **Output & `--output-file` (`-o`):** JSON envelopes are enabled by default for `review`, `refine`, `dual`, `research`, `route`, `quota`, `status`, and `models`. For `run`, `claude`, `codex`, and `agy`, enable them with `--json`. Execution commands accept `-o` and publish files using a temporary file and atomic rename.
- **Formats:** All execution commands except `route` support `--format auto|report|json|summary`. With `-o` and JSON enabled, the file receives the full JSON envelope while stdout prints a compact summary (`auto`/`summary`) or human-readable report (`report`).

## Flags

- **Common flags:** `--json`, `--provider`, `-m`/`--model`, `--tier` (`auto`, `fast`, `balanced`, `deep`), `-e`/`--effort` (`low`, `medium`, `high`, `xhigh`, `max`), `-s`/`--sandbox` (`read-only` default; `workspace-write` default on `refine`; `danger-full-access`), `--strict-sandbox`, `--no-fallback`, `-C`/`--cwd`, `--schema`, `--quota-file`, `--models-file`, `--experiments-file`, `--experiment`, `--caller`, `-t`/`--timeout` (`30m0s` default, `0` disables), `-f`/`--prompt-file`, `-p`/`--prompt`, `-o`/`--output-file`, `--context-file` (repeatable), `--git-diff`, `-w`/`--web-search` (`live`, `cached`, `disabled`), `--max-tokens` (`0` disables), `--phase-timeout` (`10m0s` default on `refine`, `5m0s` on `research`, `0` otherwise), `--progress` (`none` or `ndjson` on stderr), `--speed` (`standard`, `fast`, `ultrafast`).
- **`refine`-only flags:** `--verify` (repeatable), `-r`/`--max-rounds`/`--max-iterations` (default `2`), `--critic-model`, `--critic-tier` (default `auto`; valid: `auto`, `fast`, `balanced`, `deep`), `--builder-effort`, `--critic-effort`.
- **`review` flags:** `--dual`, `--author`, `--git-diff-base <ref>`.
- **`review` & `refine` shared flags:** `--min-severity` (`critical`, `high`, `medium`, `low`, `nit`; default `medium`).
- **`research` flags:** `--no-audit`.
- **`dual` flags:** `--synthesize`.
- **`route` flags:** `--role`, `--author`.

## Routing, Effort & Quota

- **Models:** `omni models status` reads `models.json`. `omni models sync` writes only minimal overrides differing from built-in defaults (`{}` when none). `omni models sync --force` resets `providers`, `roles`, `tiers`, and `provider_models` while preserving `disabled_providers`, `routing_priors`, `pairing_preference`, `balance_roles`, and `role_fallback_providers`.
- **Tier-aware effort & `refine` escalation:** Default effort follows `--tier` (`fast` → `low`, `balanced` → `medium`, `deep` → `high`). In `refine`, `balanced` Builder starts at `medium` on Round 0 `build`, Round 0 `self_repair`, and Round 1 `remediate` (`fast` starts at `low`), escalating to `high` on Round 2+ `remediate` and remediation `self_repair` (`deep` starts at `high`).
- **Workspace locking:** `refine` and writable Git `run`/`dual` acquire an exclusive per-repo `Flock` (`LOCK_EX`) across the full lifecycle including rollback; `review` and read-only Git `dual --git-diff` acquire a shared lock (`LOCK_SH`).

## Exit Codes & JSON Envelopes

| Exit | `stop_reason` | Meaning |
|:---:|---|---|
| `0` | `ok`, `converged` | Success (inspect `degraded`, `rollback_failed`, and `warnings` independently). |
| `1` | `provider_error` | Provider failed after allowed failover; `refine` restores last verified snapshot/baseline. |
| `2` | `contract_error`, `rollback_failed`, `critic_mutation`, `protected_path_violation` | Invalid flags/schema, guard violation, or rollback failure. |
| `3` | `verify_failed` | `refine` `--verify` failed; restores prior verified snapshot (or baseline on R0). |
| `4` | `unresolved_findings`, `max_rounds`, `max_tokens` | Findings-gated `review` completion, `refine` round cap reached (verified unconverged edits remain), or token budget exceeded. |
| `5` | `no_orthogonal_provider` | No eligible provider available (disabled or in cooldown). |
| `124` / `130` / `143` | `timeout`, `cancelled`, `rollback_failed` | Timeout / SIGINT / SIGTERM. `Run` and `Dual` preserve `rollback_failed: true` with `124`/`130`/`143`; `Review` and `Refine` normalize `rollback_failed` to exit `2`. |

## Workspace Snapshot Guard & Rollback Safety

- `GuardWorkspace` is enabled automatically for `review` (inside a Git repo) and `refine` critic passes. Any mutation inside `--cwd` triggers `critic_mutation` (exit `2`) and restores the temporary Git index snapshot without mutating the user's Git index.
- Write-mode runs inside a supported Git working tree enforce `protected_path_violation` checks (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.claude/**`, `.codex/**`, `.gemini/**`, `.agent*/**` at any path depth) and roll back partial edits on failure, cancellation, or guard violations.
- Snapshots cover tracked files, ordinary untracked files, and ignored protected policy files within `--cwd` (excluding ordinary ignored artifacts and `.git` metadata).

## Known Limitations

- Linux and macOS only (Windows is unsupported due to POSIX process-group and `flock` primitives).
- Concurrent read-only `dual` branches share the outer context and do not cross-cancel an in-flight sibling when one branch's `Progress` callback fails.
- Write-mode and `GuardWorkspace` snapshots assume exclusive `--cwd` access during an attempt.
- Workspace snapshots and `--git-diff` support standard Git repositories and linked worktrees, and reject submodules or nested `.git` directories inside `--cwd`.

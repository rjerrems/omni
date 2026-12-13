---
name: omni
description: >-
  Quota-aware multi-model orchestrator (`omni`) for cross-family development workflows:
  `refine` (Builder + orthogonal Critic + `--verify`), `review` (read-only cross-family audit),
  `dual` (2 orthogonal families), `research` (multi-perspective live-web research + verification),
  and `run` (single prompt).
---

# Omni Multi-Model Orchestrator (`/omni`)

Drives `omni` (resolved on `PATH`) across enabled provider families (`claude`, `codex`, `agy`). See [recipes-and-verify.md](references/recipes-and-verify.md) for invocation recipes, Go `--verify` patterns, and operational traps, and [routing-and-failover.md](references/routing-and-failover.md) for routing, cooldowns, and admin/parsing contracts.

## 1. Guardrails (G1–G9)

- **G1. Route implementation to `refine` (with preflight).** Before invoking `refine`, confirm `-C` is a Git repo with no submodules/nested `.git` dirs and requires no edits to protected paths (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.claude/**`, `.codex/**`, `.gemini/**`, `.agent*/**` at any depth). On failure, inspect the saved result and fix the root cause before retrying; ask the user before hand-editing if blocked.
- **G2. Scope, rounds, holistic review & locks.** Keep each `refine` slice focused (~2–3 files, explicit acceptance criteria, ≥1 `--verify`, default `--max-rounds=2`; pass `--critic-tier deep` on high-stakes slices). After `max_rounds`, inspect the remaining findings and narrow the objective before retrying; never repeat an unchanged failing invocation. After multi-slice `refine` chains (≥2 slices) and **before committing**, run one holistic `review --git-diff --tier deep --author <dominant-builder>`. Cap follow-up `refine` remediation passes per slice at **2**; pause and check in with the user if findings expand complexity. **Locking:** `refine` and writable `run`/`dual` hold exclusive `LOCK_EX` per Git repo; `review` and read-only `dual --git-diff` hold shared `LOCK_SH`. Never invoke `omni` inside a `refine` Builder or `--verify` (deadlocks on `LOCK_EX`).
- **G3. Prompt hygiene & scope fence.** Write plain engineering briefs without routing boilerplate. In `refine`, state observable behavior, invariants, edge cases, and **`Invariants / Non-goals`**; pass plans via `--context-file`; include local test/build results in `review` briefs. Never ask `refine` to revert out-of-scope dirty files to `HEAD` (Critic diffs against invocation baseline).
- **G4. Output format & run recovery.** Use `--format report` for prose/findings or `--format summary` for low-token gating, and `-f - << 'EOF'` for multi-line prompts. Persisted runs are capped at 50 (`OMNI_RUNS_DIR=off` disables); capture `Run ID` and inspect sections via `omni runs show <run_id> --section response|synthesis|results|findings|verification|claims|attempts` or `--json`.
- **G5. Don't poll & don't edit during active jobs.** Wait for host completion notifications on async runs; never edit the worktree while `omni` runs (triggers `critic_mutation` `rc=2` + revert, or gets discarded on rollback).
- **G6. Report ground truth only.** Always inspect `Exit`, `Stop`, `Degraded`, `Rollback Failed`, and `Warning`. Never report non-zero `refine` exits as complete or commit after rollback or with `Unresolved Findings` (`review` `rc=4` `unresolved_findings` is valid findings-gated completion; triage `low`/`nit` findings when `review` exits `0` with `Verdict: REJECT` below `--min-severity`).
- **G7. Badges come from the report.** Copy provider/model names, stop reasons, rounds, actionable counts, and tokens verbatim from the report or `runs show`.
- **G8. Deterministic, offline, target-scoped `--verify`.** `--verify` runs via `/bin/sh -c` (`NullStdin`, `CI=1`, filtered env, shared `--phase-timeout`) and is **not** a security sandbox. Scope checks to modified packages/tests, confirm unfamiliar verification commands work on the baseline before invoking `refine`, treat `(cached)` test output after edits as a scope bug, run heavy setup host-side before `refine`, and verify any `Test Files Modified` / `Unverified Areas` after convergence (see [recipes-and-verify.md](references/recipes-and-verify.md) §2 for Go patterns).
- **G9. Automatic pairing & `models.json` policy.** Omit `--model`/`--critic-model`/`--builder-effort` on routine `refine` so automatic pairing, tier defaults, and A/B experiments apply. Check `omni status` / `omni models status` for active config and `disabled_providers`; never run `omni quota reset` to bypass real cooldowns.

## 2. Subcommand Overview

- `refine`: Build → `--verify` → orthogonal Critic → remediate inside a Git repo.
- `review`: Read-only single or `--dual` review over `--git-diff` or `--git-diff-base <ref>` (`--author <family>`).
- `dual`: Two orthogonal families concurrently (read-only) or serially (write), optional `--synthesize`.
- `research`: 2-stage grounded live-web primary pass + orthogonal audit (`--no-audit` skips Stage 2; rejects `-C`, `--context-file`, `--git-diff`, `--model`, `--provider`, `--effort`, `--speed`, `--schema`, `--no-fallback`).
- `run` (`claude`, `codex`, `agy`): Single prompt with failover, optional `--schema` and `--max-tokens`.
- `route` / admin: `route --role ...`, `status`, `models status|sync`, `quota status|reset`, `runs list|show|tag`, `experiment status|start|stop`, `telemetry report`, `version`.

### Workflow & Tier Decision Matrix

| Task Shape | Recommended Invocation | Notes |
|---|---|---|
| Mechanical / single-file edit (typo, rename, small doc/config tweak, trivial test) | `refine --tier fast` | Omit `--model`/`--builder-effort`. |
| Routine feature, bug fix, or scoped refactor (1–3 files, clear tests) | `refine` | Omit `--tier`, `--model`, `--builder-effort` (default `balanced`, auto-pairing, A/B per G9). |
| High-stakes slice (concurrency, auth/security, public API/contract, persistence/rollback, multi-package) | `refine --critic-tier deep` | Add `--tier deep` only if implementation needs deep reasoning; omit `--model`/`--builder-effort`. |
| Architecture decision, trade-off analysis, or live external lookup | `dual --synthesize` or `research` | `dual --synthesize` for design/trade-offs; `research` for live web (`--tier deep` for high stakes). |
| Holistic diff audit (multi-slice chain ≥2 slices, or pre-commit check) | `review --git-diff --tier deep --author <dominant-builder>` | Add `--dual` for highest-stakes audits. |

> **Optional decider:** `OMNI_DECISION_MODEL` (or `decision_model` in `models.json`) optionally enables a fail-open lite CLI decider (`codex/gpt-6-luna` → `claude/claude-haiku-5-5`) for in-flight `review --dual` semantic deduplication and `refine` stall detection (off by default).

## 3. Core Flags Summary

Boolean flags require `--flag=false`. Full parsing rules live in [routing-and-failover.md](references/routing-and-failover.md) §8.

| Flag | Applies to | Notes / Default |
|---|---|---|
| `-p`/`--prompt`, `-f`/`--prompt-file` | exec | Inline, file (`-` stdin, parent cwd), or positional/`--`. Combining exits `2`. |
| `-o`/`--output-file` | exec | Atomic write (parent cwd); rejects overlapping input/config files (`rc=2`). |
| `-C`/`--cwd` | exec | Base for `--context-file`, `--git-diff`, `--verify`, and Git snapshot/rollback scope. |
| `-m`/`--model`, `--provider`, `--tier` | exec | `--tier`: `auto\|fast\|balanced\|deep` (`refine` auto caps at `balanced`; `research` defaults `balanced`). |
| `-e`/`--effort`, `-s`/`--sandbox`, `--speed` | exec | `--effort`: `low\|medium\|high\|xhigh\|max`; `--sandbox`: `read-only\|workspace-write\|danger-full-access`; `--speed`: `standard\|fast\|ultrafast` (Codex defaults `ultrafast` on supported models; pass `--speed standard` to override). |
| `--builder-effort`, `--critic-effort`, `--critic-model`, `--critic-tier` | `refine` | Independent role overrides without pinning both roles (`--critic-tier` default `auto`). |
| `--verify`, `-r`/`--max-rounds`, `--min-severity` | `refine`, `review` | `--verify` repeatable; `--max-rounds` default `2`; `--min-severity` default `medium`. |
| `--dual`, `--author`, `--git-diff-base`, `--synthesize`, `--no-audit` | `review`/`dual`/`research` | `--dual` runs 2 families; `--author` excludes writer family; `--synthesize` adds 3rd-family synthesis; `--no-audit` skips Stage 2 `research` audit. |
| `--format`, `--json`, `--progress`, `--context-file`, `--git-diff` | exec | `--format`: `auto\|report\|json\|summary`; `--progress`: `none\|ndjson` (stderr); `--context-file` ≤128 KiB; `--git-diff` bounded `PromptDiff`. |
| `--schema`, `--max-tokens`, `--strict-sandbox`, `-w`, `--no-fallback` | exec | `--schema` (`run`/`dual` only); `-w`: `live\|cached\|disabled`; `--strict-sandbox` Codex-only. |
| `-t`/`--timeout`, `--phase-timeout`, `--experiment*`, `--*file`, `--caller` | exec | `-t` default `30m`; `--phase-timeout` `10m` (`refine`), `5m` (`research`); `--experiment=off` opts out. |

## 4. Exit Codes, `stop_reason` & Worktree State

| Exit | `stop_reason` | Worktree State (`refine`) & Required Action |
|:---:|---|---|
| `0` | `ok`, `converged` | Verified/converged edits on disk. Inspect `Degraded`, `Rollback Failed`, `Warning`. |
| `1` | `provider_error` | Restored to last verified snapshot (or baseline if R0). Check `attempts[]` / `quota status`. |
| `2` | `contract_error`, `protected_path_violation`, `critic_mutation`, `rollback_failed` | Invalid invocation/schema or guard triggered and rolled back (unless `rollback_failed: true` → run `git status`). |
| `3` | `verify_failed` (`refine`) | **R0 restores baseline (zero edits)**; remediation restores prior round's verified snapshot. Fix failing check before retrying. |
| `4` | `unresolved_findings` (`review`), `max_rounds` (`refine`), `max_tokens` | `review`: findings-gated completion. `refine max_rounds`: verified unconverged edits remain (do not commit). `max_tokens`: overshooting attempt rolled back. |
| `5` | `no_orthogonal_provider` | Provider disabled/in cooldown, or `<2` eligible families on `research`. Run `status` / `quota status`. |
| `124`/`130`/`143` | `timeout`, `cancelled`, `rollback_failed` | Restores last verified snapshot/baseline. `Refine`/`Review` normalize `rollback_failed` to `2`; `Run`/`Dual` preserve `124`/`130`/`143`. |

Always inspect `Rollback Failed` / `rollback_failed` and `Stop` / `stop_reason` independently of exit code.

## 5. Key Operational Invariants

- **Path split:** `-f`, `--schema`, `-o`, and config files resolve from parent cwd; `--context-file`, `--git-diff`, and `--verify` resolve from `-C` (always pass `-C <repo root>`).
- **Effort & sandbox:** `refine -e X` pins both Builder and Critic (use `--builder-effort` / `--critic-effort`); `--strict-sandbox` is Codex-only (use only on `run` or single `review`).
- **Missing prompt:** Omitting prompt with open stdin hangs until `-t` (`30m`); non-empty stdin with `-p`/`-f`/positional fails (`rc=2`). See [recipes-and-verify.md](references/recipes-and-verify.md) §3 for all traps.

## 6. Result Badges

Copy directly from `--format report` (or `omni runs show <run_id>`), appending `(degraded)` or `(degraded: {first Warning})` if `Degraded: true`:
- `run`: **Omni Execution** (`{Provider}` | `{Tokens}` tokens | `{Duration}`)
- `dual`: **Omni Dual** (`{Branches}` | `{Tokens}` tokens | `{Duration}`; `→ synth {Synthesis}` if present)
- `review`: **Omni Review** (`{Reviewers}` | verdict `{Verdict}` | `{Actionable}` actionable)
- `refine`: **Omni Refine** (Builder `{Builder}` ↔ Critic `{Critic}` | `{Stop}` | rounds `{Rounds}` | actionable `{Actionable}` | `{Tokens}` tokens)
- `research`: **Omni Research** (`{Families}` | `audit {Auditor}` | `{Sources}` sources | `{Tokens}` tokens | `{Duration}`)

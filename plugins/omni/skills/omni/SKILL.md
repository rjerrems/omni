---
name: omni
description: >-
  Quota-aware multi-model orchestrator (`omni`) for cross-family development workflows:
  `refine` (Builder + orthogonal Critic + `--verify`), `review` (read-only cross-family audit),
  `dual` (2 orthogonal families), `research` (multi-perspective live-web research + verification),
  and `run` (single prompt).
---

# Omni Multi-Model Orchestrator (`/omni`)

`omni` is an agent-driven CLI designed to be paired with this skill. It runs from `PATH` and orchestrates enabled provider families (`claude`, `codex`, `agy`).

1. Preflight with `omni status` (G1/G9).
2. Select the workflow and tier using §2.
3. Execute with `--format report` for detail or `--format summary` for gating. Capture the run ID.
4. Inspect the result and verify the worktree and checks for the task. Recover from non-zero exits using §4.
5. Attach `Omni-Workflow: wf-<hex16>` trailers (from `omni runs list --json`) on commits produced by `omni refine`, and record or prompt for blind outcome tags per §7.

See [recipes-and-verify.md](references/recipes-and-verify.md) for commands, recovery, and Go `--verify` patterns, and [routing-and-failover.md](references/routing-and-failover.md) for provider policy, the optional decider, and experiment reporting.

## 1. Guardrails (G1–G9)

- **G1. Route implementation to `refine` and check readiness.** Run `omni status` and inspect `clis.<provider>.{available,disabled,path,version,hint}` (fields may be omitted). A successful status can still report a missing CLI. For headless Claude, use `claude auth login` or export `CLAUDE_CODE_OAUTH_TOKEN` or `ANTHROPIC_API_KEY` in the invoking environment. `omni` does not source shell rc files. Before `refine`, confirm `-C` is a Git repo without submodules or nested `.git` dirs and that the task leaves protected paths alone (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.claude/**`, `.codex/**`, `.gemini/**`, `.agent*/**` at any depth). Inspect failed results before retrying and ask before hand-editing if blocked.
- **G2. Scope, rounds, holistic review & locks.** Keep each `refine` slice focused (~2–3 files, explicit acceptance criteria, ≥1 `--verify`, default `--max-rounds=2`; pass `--critic-tier deep` on high-stakes slices). After `max_rounds`, inspect the remaining findings and narrow the objective before retrying; never repeat an unchanged failing invocation. After multi-slice `refine` chains (≥2 slices) and **before committing**, run one holistic `review --git-diff --tier deep --author <dominant-builder>`. Cap follow-up `refine` remediation passes per slice at **2**; pause and check in with the user if findings expand complexity. **Locking:** `refine` and writable `run`/`dual` hold exclusive `LOCK_EX` per Git repo; `review` and read-only `dual --git-diff` hold shared `LOCK_SH`. Never invoke `omni` inside a `refine` Builder or `--verify` (deadlocks on `LOCK_EX`).
- **G3. Prompt hygiene & scope fence.** Write plain engineering briefs without routing boilerplate. In `refine`, state observable behavior, invariants, edge cases, and **`Invariants / Non-goals`**; pass plans via `--context-file`; include local test/build results in `review` briefs. Never ask `refine` to revert out-of-scope dirty files to `HEAD` (Critic diffs against invocation baseline).
- **G4. Output format & run recovery.** Use `--format report` for prose/findings or `--format summary` for low-token gating, and `-f - << 'EOF'` for multi-line prompts. Persisted runs are capped at 50 (`OMNI_RUNS_DIR=off` disables); capture `Run ID` and inspect sections via `omni runs show <run_id> --section response|synthesis|results|findings|verification|claims|attempts` or `--json`.
- **G5. Don't poll & don't edit during active jobs.** Wait for host completion notifications on async runs; never edit the worktree while `omni` runs (triggers `critic_mutation` `rc=2` + revert, or gets discarded on rollback).
- **G6. Report ground truth only.** Always inspect `Exit`, `Stop`, `Degraded`, `Rollback Failed`, and `Warning`. Never report non-zero `refine` exits as complete or commit after rollback or with `Unresolved Findings` (`review` `rc=4` `unresolved_findings` is valid findings-gated completion; triage `low`/`nit` findings when `review` exits `0` with `Verdict: REJECT` below `--min-severity`).
- **G7. Badges come from the report.** Copy provider/model names, stop reasons, rounds, actionable counts, and tokens verbatim from the report or `runs show`.
- **G8. Deterministic, offline, target-scoped `--verify`.** `--verify` runs via `/bin/sh -c` (`NullStdin`, `CI=1`, filtered env, shared `--phase-timeout`) and is **not** a security sandbox. Scope checks to modified packages/tests, confirm unfamiliar verification commands work on the baseline before invoking `refine`, treat `(cached)` test output after edits as a scope bug, run heavy setup host-side before `refine`, and verify any `Test Files Modified` / `Unverified Areas` after convergence (see [recipes-and-verify.md](references/recipes-and-verify.md) §2 for Go patterns).
- **G9. Automatic pairing & `models.json` policy.** Check `disabled_providers`, active cooldowns (`entries`), and active `experiment` status in `omni status`. Use `omni models status` for effective model policy and `omni experiment status` for `expired`, `capped`, and `config_hash_match`. Expiry stops both new enrollments and retries. Omit `--model`/`--critic-model`/`--builder-effort` on routine `refine` so pairing, tier defaults, and eligible A/B experiments apply. Never bypass cooldowns with `omni quota reset`.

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
| Routine feature, bug fix, or scoped refactor (1–3 files, clear tests) | `refine` | Omit `--tier`, `--model`, `--builder-effort` (auto-tier caps at `balanced`, auto-pairing, A/B per G9). |
| High-stakes slice (concurrency, auth/security, public API/contract, persistence/rollback, multi-package) | `refine --critic-tier deep` | Add `--tier deep` only if implementation needs deep reasoning; omit `--model`/`--builder-effort`. |
| Architecture decision, trade-off analysis, or live external lookup | `dual --synthesize` or `research` | `dual --synthesize` for design/trade-offs; `research` for live web (`--tier deep` for high stakes). |
| Single prompt or structured response | `run` | Use `--schema` for validated JSON output. |
| Holistic diff audit (multi-slice chain ≥2 slices, or pre-commit check) | `review --git-diff --tier deep --author <dominant-builder>` | Add `--dual` for highest-stakes audits. |

**Optional decision model.** `OMNI_DECISION_MODEL` overrides `decision_model` in `models.json` (off by default). It enables fail-open `review --dual` semantic deduplication and `refine` inter-round stall detection (`codex/gpt-6-luna` → `claude/claude-haiku-5-5` by default). Including `"vertex"` (Gemini Decision 2) also enables semantic task/risk classification (escalating unpinned non-simple `refine` critics to `deep` at `risk_tier == "high"` confidence ≥ 0.85), diff policy signals, finding calibration, degraded-output detection (excluding `self_repair`), and `research` audit materiality. Decision calls emit `decision_evaluated` telemetry surfaced under `Decisions` in `omni telemetry report`.

If the decider stops `refine` early, expect `rc=4` and `stop_reason: max_rounds`: `Warning: decision model stopped stalled remediation: ...` appears in every report/section header, whereas `Error: remediation stalled: ...` appears in the original `--format report` output, `omni runs show <run_id>` (section `all`), or the `error` field of `--json` (not in `--section findings` or `--section verification` views alone). Inspect the findings and `--verify` coverage, then narrow the scope before retrying. Avoid an unchanged retry.

## 3. Core Flags Summary

To turn off a boolean flag, use `--flag=false`. See [routing-and-failover.md](references/routing-and-failover.md) §8 for parsing rules.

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
| `1` | `provider_error` | Restores last verified snapshot or baseline. Inspect `attempts` and run `omni status` / `omni quota status` before retrying. |
| `2` | `contract_error`, `protected_path_violation`, `critic_mutation`, `rollback_failed` | Correct the invocation or guard violation. If `rollback_failed: true`, run `git status` in the target repo before further writes. |
| `3` | `verify_failed` (`refine`) | R0 restores baseline. Remediation restores the prior verified snapshot. Inspect `verification` and address the failed check. |
| `4` | `unresolved_findings` (`review`), `max_rounds` (`refine`), `max_tokens` | Inspect `findings`. Triage gated review results. A stalled or capped `refine` leaves verified, unconverged edits. Check coverage and narrow the scope before retrying. For `max_tokens`, inspect `attempts` and reduce scope or raise the budget if allowed. |
| `5` | `no_orthogonal_provider` | Routing lacked enough eligible families. Run `omni status` / `omni quota status` and check role, tier, and exclusions. |
| `124`/`130`/`143` | `timeout`, `cancelled`, `rollback_failed` | Inspect `attempts` and `verification` to identify the interrupted phase. `refine` restores the last verified snapshot or baseline. `refine`/`review` normalize rollback failure to `2`. `run`/`dual` preserve the interrupt exit. |

Always inspect `Rollback Failed` / `rollback_failed` and `Stop` / `stop_reason` independently of exit code. Use `omni runs show <run_id> --section attempts|verification|findings` with one section at a time. If rollback failed, preserve user edits and resolve the worktree state before any retry or commit.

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

## 7. Blind Outcome Tagging

```text
omni runs tag <run_id|last|wf-<hex16>> --outcome shipped|reverted|checked_clean|silent_bug|critic_ok|critic_noise
```

- `omni runs tag` records **human ground-truth outcomes** (`human_outcome`) for experiment ship/kill decisions over a consistent follow-up window. Agents must **not** self-tag `checked_clean` or `critic_ok` on their own in-session work (no follow-up window, biases rates).
- **Commit trailers (`Omni-Workflow:`):** After `omni refine` converges, fetch its `workflow_id` (`wf-<hex16>`) via `omni runs list --limit N --json` (which never reveals experiment arms) and include an `Omni-Workflow: wf-<hex16>` Git trailer on the commit message (one per slice for multi-slice commits). Using `wf-<hex16>` keeps runs taggable even after the 50-run file cap rotates out.
- **Disposition (`shipped` / `reverted`):** On user-confirmed commits, merges, or reverts, ensure the workflow IDs are tagged (`shipped` or `reverted`). When a `post-commit` Git hook is installed to parse `Omni-Workflow:` trailers and `git revert` targets, disposition tags are emitted automatically; otherwise run `omni runs tag <wf-id> --outcome shipped|reverted` once the user confirms the commit or revert.
- **High-signal 1-click triage prompts (no nagging):** Only offer a quick 1-click confirmation prompt when the user is already making a judgment:
  1. **`critic_ok` vs. `critic_noise`:** When `refine` hits `max_rounds` or the user triages `review` findings.
  2. **`silent_bug`:** When a holistic `omni review --git-diff --tier deep` surfaces a real bug on an already-converged `refine` slice that the user confirms to fix, or when fixing a bug introduced by a commit with an `Omni-Workflow:` trailer.
- **Blindness & symmetric denominator:** Record clean outcomes (`checked_clean`) as consistently as failures over the same follow-up window (e.g., via a periodic blind audit of 3–10 day old `Omni-Workflow:` commits), and never inspect or disclose experiment arms before tagging. Tag each independent dimension when known: disposition (`shipped|reverted`), correctness (`checked_clean|silent_bug`), and critic quality (`critic_ok|critic_noise`); the latest tag per dimension wins.
- Prefer an explicit `wf-<hex16>` or `run_id` when sessions overlap. `last` is accepted and `latest` is rejected. A known `wf-<hex16>` works without a saved run. Tagging requires telemetry enabled and a non-empty `workflow_id`, accepts only the six labels, and leaves saved run files untouched.

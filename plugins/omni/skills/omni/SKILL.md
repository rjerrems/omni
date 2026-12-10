---
name: omni
description: >-
  Quota-aware multi-model orchestrator (`omni`) for cross-family development workflows:
  `refine` (Builder + orthogonal Critic + `--verify`), `review` (read-only cross-family audit),
  `dual` (2 orthogonal families), `research` (multi-perspective live-web research + verification),
  and `run` (single prompt).
---

# Omni Multi-Model Orchestrator (`/omni`)

Drives `omni` (resolved on `PATH`) across **Claude**, **OpenAI Codex**, and **Antigravity (`agy`)**. Full internals and admin/parsing contracts live in [routing-and-failover.md](references/routing-and-failover.md).

## 1. Guardrails (G1–G9)

- **G1. Route implementation to `refine` (with preflight).** Delegate implementation and bug fixes through `refine` when orchestrating with Omni. Before invoking `refine`, confirm the target is a Git repository with no submodules/nested Git repos in `-C` and requires no edits to protected paths (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.claude/**`, `.codex/**`, `.gemini/**`, `.agent*/**` at any path depth — handle protected files via user-authorized host workflow). On failure, inspect the saved result and fix the root cause before retrying; ask the user before hand-editing if blocked.
- **G2. Scope each `refine` slice, rounds, holistic review & locks.** Heuristic: ~2–3 files, explicit acceptance criteria, ≥1 `--verify`. Omit `--max-rounds` so the default of `2` applies (Round 2 costs nothing when R0/R1 converges and unlocks `high` builder effort on R2 remediation). Pass `--critic-tier deep` on high-stakes slices (auth, concurrency, migrations). After multi-slice `refine` chains (≥2 slices) and **before committing any slice**, run one holistic `review --git-diff --tier deep --author <dominant-builder>` on the combined diff (watch the 256 KiB diff cap on long chains). Cap chained follow-up `refine` remediation passes per slice at **2**; if critic findings expand complexity rather than converging, pause and check in with the user. Use `-t 45m` for large phases and `--phase-timeout 15m` for deep critics on large diffs. **Locking:** `refine` and writable `run`/`dual` take exclusive `LOCK_EX` per Git repo; `review` and read-only `dual --git-diff` take shared `LOCK_SH` (concurrent readers allowed); plain read-only `run`/`dual` take no lock. Lock waits are silent and consume `-t`; never invoke `omni` inside a `refine` Builder or `--verify` (deadlocks on `LOCK_EX`).
- **G3. Prompt hygiene, scope fence & context.** Keep Omni orchestration directives and routing boilerplate out of leaf prompts; write plain engineering briefs (product-level CLI flags that are part of acceptance criteria are fine). In `refine` briefs, specify observable behavior, invariants, edge cases, and explicit **`Invariants / Non-goals`** rather than over-prescribing line-by-line code mechanics (reserve exact signatures/schemas for external API/DB contracts)—the Critic receives the full brief as its objective, so Non-goals double as scope checks. Pass written plans/specs via `--context-file` instead of lossy prose summaries, and include local test/build results in `review` briefs so read-only reviewers don't fill `Unverified Areas` with generic "tests not run" noise. Never ask `refine` to revert an out-of-scope dirty file to `HEAD` (Critic diffs against invocation baseline, not `HEAD`)—preserve unrelated user edits and exclude them from the task (use a separate Git worktree if a clean checkout is needed, and discard edits only when the user explicitly requests it).
- **G4. Output format & run recovery.** Pass `--format report` when you immediately need prose/synthesis/findings, or `--format summary` for low-token gating (`ok`/`returncode`/`stop_reason`/`run_id`). Use `-f - << 'EOF'` for multi-line prompts instead of `mktemp`. Run persistence is best-effort, capped at 50 global runs across repos (`OMNI_RUNS_DIR=off|none` disables; `route`/admin/parse errors are not saved). Capture the explicit `Run ID` (avoid `last` when concurrent sessions exist) and inspect omitted/detail sections with `omni runs show <run_id> --section response|synthesis|results|findings|verification|claims|attempts` or `--json` (`synthesis` works on both `dual` and `research`; `runs show` exits `0` on retrieval even if the saved run failed, and `--json` ignores `--section`).
- **G5. Don't poll & don't edit during active jobs.** If an `omni` command runs asynchronously, wait for the host completion notification—never poll in a loop and **never edit the worktree while it runs** (host edits trigger `critic_mutation` `rc=2` + revert during `review`/Critic, or are discarded on `refine` rollback). Collect the final exit and output (or recover via `runs list`/`runs show`) before declaring done.
- **G6. Report ground truth only.** Check `Exit`, `Stop`, `Degraded`, `Rollback Failed`, and `Warning`. Never report non-zero `refine` exits as complete or `git commit` after rollback or with `Unresolved Findings`. (`review` `rc=4` `unresolved_findings` is valid findings-gated completion, not a tool failure.) When `review` exits `0` with `Verdict: PASS (<N> below <min> gate)` (or legacy `REJECT` with `0` actionable), briefly triage the `low`/`nit` findings (worth fixing vs. skip) alongside the badge.
- **G7. Badges come from the report.** Copy provider/model names, stop reasons, rounds, actionable counts, and tokens verbatim from the `omni` report (or `runs show`); never guess them.
- **G8. Deterministic, offline, target-scoped `--verify` & test coverage.** `--verify` executes via `/bin/sh -c` as the invoking user (`NullStdin`, `CI=1`, filtered env, shared `--phase-timeout`) **outside** provider allowlists — it is a verification hook, not a security sandbox (build settings such as `GOPROXY` can still carry credentials). Pass Go **package directories** to `gofmt -w` (e.g., `gofmt -w ./pkg/foo`, which walks only `.go` files and avoids crashing on `.md`/`.json`), and scope `-race` to touched packages rather than `./...`. If `go test` prints `(cached)` right after Builder edits, treat it as a verify-scope bug (the edited package wasn't covered). Include affected sibling/integration tests in `--verify`, and after convergence inspect `Test Files Modified` and `Unverified Areas` in the `refine` report and run any modified test file omitted from `--verify`. Run heavy/networked setup (`go mod tidy`, `go generate`, `npm`) host-side before `refine`.
- **G9. Automatic pairing, `models.json` policy & experiments.** Omit `--model`/`--critic-model`/`--builder-effort` on routine `refine` (`balanced` defaults to `medium` builder effort; explicit effort overrides disable A/B experiment eligibility). Check `omni models status` for active routing. Plain `omni models sync` writes only minimal overrides differing from defaults; `--force` resets `providers`/`roles`/`tiers`/`provider_models` to built-in defaults. Never `quota reset` real cooldowns. Durable `refine`-only A/B experiments (`experiments.json`, `experiment status|start|stop`) accept `--experiment=off` when deterministic default pairing is required.

## 2. Subcommands & High-Leverage Recipes

- **`refine`** (Builder edits Git repo; `--context-file` is frozen at start; pass `--git-diff` to include bounded pre-existing uncommitted diffs; Critic reviews only Builder's delta from baseline; `balanced` defaults to `medium` builder effort — omit `--builder-effort` unless explicitly requesting `low` or `high`):
  ```sh
  omni refine -C /path/to/repo \
    --verify "gofmt -w ./pkg && go vet ./pkg/... && go test -race -timeout 180s ./pkg/..." \
    -t 25m --format report -f - << 'EOF'
  Objective: ...
  Target files: pkg/file.go:10-40
  Invariants / Non-goals: Do NOT modify files outside Target files; ...
  Acceptance: ...
  EOF
  ```
- **`review`** (read-only; always pass `--git-diff` for uncommitted edits—diffs from `HEAD`—or `--git-diff-base <ref>` to diff from an earlier commit/branch/tag across incrementally committed slices; `--author <dominant-builder>` protects fallback from landing on the writer family; `--dual` runs 2 non-author families; `--min-severity high|low` tunes the finding gate):
  ```sh
  omni review -C /path/to/repo --tier deep --author <family> \
    --git-diff --context-file PLAN.md --format report -p "Verify implementation against plan."
  ```
- **`dual`** (2 orthogonal families in parallel; add `--tier deep` with `--synthesize` so a 3rd family is eligible; `--synthesize` is accepted at any tier but degrades when no 3rd family is available; `--format report` shows synthesis and saves branches to `Run ID`):
  ```sh
  omni dual -C /path/to/repo --tier deep --synthesize \
    --format report -f - << 'EOF'
  Compare architecture options...
  EOF
  ```
- **`research`** (Asymmetric 2-stage plain-Markdown pipeline + deterministic Go assembly: Stage 1 grounded live-web primary pass → Stage 2 strictly orthogonal delta-only live-web surgical audit on `balanced`/`deep` [skipped on `--tier fast` or `--no-audit`] → deterministic Go assembly with top `Verdict Impact` callout banner and unified `[S1..SN]` canonical sources; runs in isolated `0700` temp dirs with `NoFileTools`; default `--tier balanced`, `--phase-timeout 5m`, `--json=true`; inspect primary/audit with `omni runs show <run_id> --section results`):
  ```sh
  omni research --tier balanced --format report -t 30m \
    -p "Research question..."
  ```
- **`run`** (single prompt; supports `--web-search live|cached|disabled`, `--schema`, `--max-tokens`):
  ```sh
  omni run --web-search live --format report -p "Query..."
  ```
- **Routing dry-run & low-token patterns**:
  - `omni route --role builder --tier balanced -p "Prompt"` — zero-cost classifier + candidate check (pass explicit `--tier` when previewing `refine`, since `route` itself can auto-escalate >8 KiB/keywords to `deep`).
  - `--format summary` + `omni runs show <run_id> --section findings|verification|results|synthesis|claims|attempts` (or `--json` for reviewer `summary`/`unverified_areas` and dual `synthesis_attempts`).
  - `--schema <file|json>` on `run`/`dual` for validated JSON (`1m` `AdapterError` cooldown on schema mismatch; rejected on `review`/`refine`/`research`); `--max-tokens N` for aggregate spend bounds.
- **Run recovery & Admin**: `runs list [--limit N]`, `runs show [run_id|last] [--section ...] [--format report|json] [--json]`, `status`, `models status|sync`, `quota status|reset`, `experiment status|start|stop`, `telemetry report [--since 24h]`, `version`.

## 3. Top Operational Traps

1. **Missing prompt hangs until `-t` (30m)** if stdin stays open; non-empty stdin with `-p`/`-f`/positional fails (`rc=2`).
2. **Path split & `-C` boundary:** `-f`, `--schema`, `-o`, and config overrides resolve from **parent cwd**; only `--context-file`, `--git-diff`, and `--verify` resolve from `-C`. `-C` defines snapshot/rollback scope—always pass `-C <repo root>`.
3. **Auto-tier & `research` surprises:** Only `refine` caps auto-tier at `balanced`, and `research` defaults `--tier auto`/empty to `balanced` (with `--phase-timeout 5m` and pre-I/O `rc=2` rejection of `-C`, `--context-file`, `--git-diff`, `--schema`, `--strict-sandbox`, `--no-fallback`, `--provider`, `--model`, `--effort`, `--sandbox` ≠ `read-only`, and `-w` ≠ `live`). `run`/`review`/`dual`/`route` auto-escalate >8,000B or `complex`/`prove`/`distributed`/`security audit` to `deep`. Short `refine` prompts (`<300B`/`<600B`) containing `rename`/`typo`/`quick`/`simple`/`trivial`/`boilerplate`/`summarize`/`translate`/`extract` drop to `fast`. Passing `-m opus` on `refine` does **not** set `--tier deep`.
4. **`refine -e X` pins both Builder & Critic** (disabling escalation & experiments); use `--builder-effort` / `--critic-effort`.
5. **`--strict-sandbox` is Codex-only:** fails `rc=5` on `refine`/`dual` and degrades `review --dual` to 1 reviewer—use only on `run` or single `review`.
6. **`--quota-file` relocates sibling state** (`models.json`, `experiments.json`, `runs/` resolve next to it).
7. **`-o` / `--output-file` rules:** rejects overlapping input/config files (`rc=2`); stdout emits compact JSON summary (`auto`/`json`) or formatted `report`/`summary` (plain `run` writes response text to `-o` and nothing to stdout); post-parse JSON errors overwrite `-o`.
8. **Context & diff caps:** `--context-file` freezes at start, rejects binary/dir (`rc=2`), and truncates >128 KiB (64 KiB head + 64 KiB tail); `--git-diff` uses bounded `PromptDiff` (32 KiB/file, 256 KiB total, lockfiles >4 KiB summarized, binaries omitted, untracked non-ignored included).

## 4. Core Flags Summary

Boolean flags require `--flag=false`. Full admin & parsing rules live in [routing-and-failover.md](references/routing-and-failover.md) §8.

| Flag | Applies to | Notes / Default |
|---|---|---|
| `-p`, `--prompt` / `-f`, `--prompt-file` | exec | Inline, file (`-` stdin, parent cwd), or positional/`--`. Combining sources exits `2`. |
| `-o`, `--output-file` | exec | Atomic write (parent cwd); rejects overlapping input/config files (`rc=2`). |
| `-C`, `--cwd` | exec | Base for `--context-file`, `--git-diff`, `--verify`, and Git snapshot/rollback scope (rejected on `research`). |
| `-m`, `--model` / `--provider` / `--tier` | exec | `tier`: `auto`, `fast`, `balanced`, `deep` (default `auto`, mapped to `balanced` on `research`; `--model`/`--provider` rejected on `research`). |
| `-e`, `--effort` / `-s`, `--sandbox` / `--speed` | exec | `effort`: `low\|medium\|high\|xhigh\|max`; `sandbox`: `read-only` (`workspace-write` on `refine`; `review`/`research` require `read-only`); `speed`: `standard\|fast\|ultrafast` (Codex-only for `fast`/`ultrafast`; rejected on `research`). |
| `--builder-effort`, `--critic-effort` | `refine` | Independent effort overrides without disabling each other's defaults. |
| `--critic-model`, `--critic-tier` | `refine` | `--critic-tier` default `auto` (`balanced`, or `deep` under `pair-routing-ab` when Claude ineligible). |
| `--verify`, `-r`/`--max-rounds`/`--max-iterations` | `refine` | `--verify` repeatable (`/bin/sh -c`); `--max-rounds` default `2`. |
| `--min-severity` | `review`, `refine` | `critical`, `high`, `medium`, `low`, `nit` (default `medium`). |
| `--dual` / `--author` / `--synthesize` | `review` / `review`,`route` / `dual` | `--dual` runs 2 families; `--author` excludes author family; `--synthesize` adds 3rd-family synthesis. |
| `--format` / `--json` / `--progress` | exec | `--format`: `auto\|report\|json\|summary`; `--json` default `true` on `review`/`refine`/`dual`/`research`/`route`, `false` on `run`/aliases; `route` always emits JSON. `--progress`: `none\|ndjson` (stderr). |
| `--context-file` / `--git-diff` | exec | Context files (≤128 KiB each) + bounded `PromptDiff` from HEAD (incl. untracked; rejected on `research`). |
| `--schema` / `--max-tokens` / `--strict-sandbox` | exec | `--schema` on `run`/`dual` only; `--max-tokens` aggregate budget (`0` off); `--strict-sandbox` Codex-only (rejected on `research`). |
| `-w`, `--web-search` / `--no-fallback` | exec | `-w`: `live\|cached\|disabled` (rejected on AGY; `research` requires `live`/omitted); `--no-fallback` keeps unpinned R0 Critic failover enabled unless pinned (rejected on `research`). |
| `-t`, `--timeout` / `--phase-timeout` | exec | `-t` default `30m` (incl. lock/stdin wait); `--phase-timeout` default `10m0s` on `refine`, `5m0s` on `research`, `0` elsewhere. |
| `--no-audit` | `research` | Skip Stage 2 cross-family verification and return the primary grounded report with canonicalized `[S#]` sources (default `false`). |
| `--experiment` / `--experiments-file` / `--models-file` / `--quota-file` / `--caller` | exec | `--experiment=off` opts out (`refine`-only); `--quota-file` relocates sibling `models.json`/`experiments.json`/`runs/`. |

## 5. Exit Codes, `stop_reason` & Worktree State

| Exit | `stop_reason` | Worktree State (`refine`) & Required Action |
|:---:|---|---|
| `0` | `ok`, `converged` | Verified/converged edits on disk. Inspect `Degraded`, `Rollback Failed`, `Warning`. For `review`, `Verdict: REJECT` can still exit `0` if all findings are below `--min-severity`. |
| `1` | `provider_error` | Restored to last verified snapshot (or baseline if R0). Check `attempts[]` / `quota status`. On `research`, total synthesis failure emits a discovery-fallback report in `response` with `Degraded: true`. |
| `2` | `contract_error`, `protected_path_violation`, `critic_mutation`, `rollback_failed` | Invalid invocation/schema or guard triggered. Protected-path & critic mutations roll back (unless `rollback_failed: true` → run `git status`). |
| `3` | `verify_failed` (`refine`) | **R0 verify failure restores baseline (zero edits left on disk)**; remediation failure restores prior round's verified snapshot. Fix failing check from report before retrying. |
| `4` | `unresolved_findings` (`review`), `max_rounds` (`refine`), `max_tokens` (any) | `review`: valid findings-gated completion. `refine max_rounds`: **last verified unconverged edits remain on disk**. `max_tokens`: overshooting attempt rolled back. Do not commit unresolved `refine`. |
| `5` | `no_orthogonal_provider` | Provider disabled or in cooldown (no edits), or `<2` eligible families on `research`. Run `status` / `quota status`. |
| `124` / `130` / `143` | `timeout`, `cancelled`, `rollback_failed` | Interrupted/timed out; restores last verified snapshot (or baseline). `Refine`/`Review` normalize `rollback_failed` to exit `2`; `Run`/`Dual` preserve `124`/`130`/`143` with `rollback_failed: true`. Publication errors can also override exit codes. |

Always inspect `Rollback Failed` / `rollback_failed` and `Stop` / `stop_reason` independently of exit code.

## 6. Result Badges

Copy directly from the `--format report` header (or `omni runs show <run_id>`):
- `run`: **Omni Execution** (`{Provider}` | `{Tokens}` tokens | `{Duration}`)
- `dual`: **Omni Dual** (`{Branches}` | `{Tokens}` tokens | `{Duration}`; `→ synth {Synthesis}` if present)
- `review`: **Omni Review** (`{Reviewers}` | verdict `{Verdict}` | `{Actionable}` actionable)
- `refine`: **Omni Refine** (Builder `{Builder}` ↔ Critic `{Critic}` | `{Stop}` | rounds `{Rounds}` | actionable `{Actionable}` | `{Tokens}` tokens)
- `research`: **Omni Research** (`{Families}` | `audit {Auditor}` [or `synth {Synthesizer}` on legacy runs] | `{Sources}` sources | `{Tokens}` tokens | `{Duration}`)

If `Degraded: true`, append `(degraded)` — or `(degraded: {first Warning})` when a `Warning:` line is present.

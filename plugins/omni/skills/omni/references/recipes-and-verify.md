# Omni Invocation Recipes, `--verify` Patterns & Traps

Detailed command recipes, Go-specific verification patterns, multi-slice `refine` + `review` workflows, and operational traps for `omni`. See [SKILL.md](../SKILL.md) for core guardrails and [routing-and-failover.md](routing-and-failover.md) for routing policy, cooldowns, and parsing rules.

---

## 1. Subcommand Invocation Recipes

### Autonomous Preflight & Environment Check

```sh
omni status | jq 'del(.experiment.state, .state)'
omni models status
omni experiment status | jq 'del(.experiment.state, .state)'
omni route --role builder --tier balanced -p "Describe the implementation objective"
```

1. Read the filtered JSON from `omni status | jq 'del(.experiment.state, .state)'` (filter before reading the output). Each `clis.<provider>` entry reports `available` and can include `disabled`, `path`, `version`, and `hint`. The probe checks `PATH` and runs a bounded `--version`; confirm readiness from the fields even if `status` exits `0`. Inspect active cooldowns in `entries` and check `omni quota status` when diagnosing provider failures.
2. Check `omni models status` for the effective model, tier, and role configuration. In one- or two-provider setups, list unused families in `disabled_providers` in the active `models.json` to exclude them from routing and CLI probes. `refine` and `dual` need two eligible families. With one eligible family, use `run` for a single prompt or single `review` if an eligible reviewer remains after author exclusion.
3. For headless Claude, authenticate with `claude auth login` or export `CLAUDE_CODE_OAUTH_TOKEN` or `ANTHROPIC_API_KEY` in the invoking environment. `omni` does not source shell rc files, and its binary probe does not verify authentication.
4. Read the filtered JSON from `omni experiment status | jq 'del(.experiment.state, .state)'` (filter before reading the output) for active configuration, expiry, caps, and config hash match. Preview candidate ranking with `omni route` using the task prompt and intended role and tier. Keep any `--quota-file`, `--models-file`, and `--experiments-file` overrides consistent across preflight and execution where supported.

### `refine` (Build → Verify → Orthogonal Critic → Remediate)
Builder edits the Git repo; `--context-file` freezes at invocation; pass `--git-diff` to include bounded pre-existing uncommitted diffs; Critic reviews only Builder's delta from the invocation baseline. `balanced` defaults to `medium` builder effort (omit `--builder-effort` unless requesting `low` or `high`).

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

### Multi-Slice `refine` + Holistic `review` Workflow
1. **Slice sizing:** Aim for ~2–3 files per slice with explicit acceptance criteria and at least one deterministic `--verify` command.
2. **Rounds & critic tier:** Omit `--max-rounds` so the default of `2` applies (Round 2 costs nothing if R0/R1 converges and unlocks `high` builder effort on R2 remediation). Pass `--critic-tier deep` on high-stakes slices (auth, concurrency, schema/migrations).
3. **Follow-up cap:** Cap chained follow-up `refine` remediation passes per slice at **2**. If critic findings expand complexity rather than converging, stop and check in with the user.
4. **Timeouts:** Use `-t 45m` for large phases and `--phase-timeout 15m` for deep critics on large diffs.
5. **Holistic review before commit:** After multi-slice `refine` chains (≥2 slices) and **before committing any slice**, run one holistic `review` on the combined diff (watch the 256 KiB diff cap on long chains; use `--git-diff-base <ref>` when comparing across incrementally committed slices):

```sh
omni review -C /path/to/repo --tier deep --author <dominant-builder> \
  --git-diff --context-file PLAN.md --format report \
  -p "Verify implementation against plan. Local checks: go test -race ./pkg/... passed."
```

### `review` (Read-Only Adversarial Review)
Always pass `--git-diff` for uncommitted edits (diffs from `HEAD`) or `--git-diff-base <ref>` to diff from an earlier commit/branch/tag. Pass `--author <dominant-builder>` so fallback cannot land on the writer family, `--dual` for two non-author families, and `--min-severity high|low` to tune the finding gate. Include local test/build results in the brief so reviewers do not fill `Unverified Areas` with generic "tests not run" noise.

```sh
omni review -C /path/to/repo --dual --tier deep --author codex \
  --git-diff --min-severity medium --format report \
  -p "Review concurrency and error-handling edge cases. Local checks: make check passed."
```

### `dual` (Two Orthogonal Families)
Runs two orthogonal families concurrently (read-only) or serially (write). Add `--tier deep` with `--synthesize` so a 3rd family is eligible (`--synthesize` is accepted at any tier but degrades when no 3rd family is eligible). `--format report` prints synthesis and saves per-branch results under `Run ID`.

```sh
omni dual -C /path/to/repo --tier deep --synthesize \
  --format report -f - << 'EOF'
Compare architecture options for...
EOF
```

### `research` (2-Stage Grounded Live-Web Pipeline)
Runs Stage 1 grounded live-web primary discovery → Stage 2 strictly orthogonal delta-only live-web surgical audit on `balanced`/`deep` (skipped on `--tier fast` or `--no-audit`) → deterministic Go assembly with top `Verdict Impact` callout banner and unified `[S1..SN]` canonical sources. Executes in isolated `0700` temp dirs with `NoFileTools` (default `--tier balanced`, `--phase-timeout 5m`, `--json=true`). Inspect raw primary/audit passes with `omni runs show <run_id> --section results`.

```sh
omni research --tier balanced --format report -t 30m \
  -p "Research question..."
```

### `run` (Single Prompt with Failover)
Supports `--web-search live|cached|disabled`, `--schema <file|json>`, `--max-tokens N`, and `--speed standard|fast|ultrafast`.

```sh
omni run --web-search live --format report -p "Query..."
```

### Routing Dry-Run, Low-Token Output & Run Recovery
- **Dry-run routing:** `omni route --role builder --tier balanced -p "Prompt"` performs classification and candidate ranking without provider calls. Pass an explicit tier when previewing `refine` because `route` can auto-escalate to `deep` for prompts longer than 8,000 bytes or with complexity keywords.
- **Structured JSON output:** `--schema <file|json>` on `run`/`dual` validates JSON (`1m` `AdapterError` cooldown on schema mismatch; rejected on `review`/`refine`/`research`). `--max-tokens N` enforces an aggregate reported-token budget.
- **Low-token gating & recovery:** Pass `--format summary` (`ok`/`returncode`/`stop_reason`/`run_id`), capture the explicit `Run ID` (avoid `last` when concurrent sessions exist), and inspect sections on demand:
  - `omni runs list [--limit N]`
  - `omni runs show <run_id> --section response|synthesis|results|findings|verification|claims|attempts` (or `--json` for full payload; `runs show` exits `0` on retrieval even if the saved run failed; `--json` ignores `--section`).
- **Admin:** `omni status`, `omni models status|sync [--force]`, `omni quota status|reset`, `omni experiment status|start|stop`, `omni telemetry report [--since 24h] [--experiments-dir PATH] [--json]`, `omni version`.

### Enable or Override the Optional Lite Decider

Set `OMNI_DECISION_MODEL=1` or `OMNI_DECISION_MODEL=auto` for an invocation to enable the configured policy or the default Codex → Claude order. Use `OMNI_DECISION_MODEL=off` to disable it, `OMNI_DECISION_MODEL=<provider>` to pin that provider's built-in lite model, or `OMNI_DECISION_MODEL=<provider>/<model>` to pin a model, such as `OMNI_DECISION_MODEL=codex/luna`. For a persistent policy, set `decision_model.enabled` in `models.json` and leave the environment override unset. See [routing-and-failover.md](routing-and-failover.md) §4 for settings and budget behavior.

---

## 2. Deterministic `--verify` & Go Verification Tips

`--verify` runs via `/bin/sh -c` as the invoking user (`NullStdin`, `CI=1`, filtered env, shared `--phase-timeout`) **outside** provider allowlists. It is a verification hook, not a security sandbox (build settings such as `GOPROXY` or `NPM_*` can still carry credentials).

- **Pass Go package directories to `gofmt -w`:** Use `gofmt -w ./pkg/foo` (walks only `.go` files), avoiding `gofmt -w .` across large trees or passing `.md`/`.json` paths directly to `gofmt`.
- **Scope `-race` to touched packages:** Run `go test -race -timeout 180s ./pkg/foo/... ./pkg/bar/...` (including affected sibling and integration packages) rather than `./...` on large repos.
- **Catch stale `(cached)` test output:** If `go test` prints `(cached)` right after Builder edits, treat it as a `--verify` scope bug (the edited package was not covered by the test target).
- **Post-convergence coverage check:** Inspect `Test Files Modified` and `Unverified Areas` in the `refine` report and run any modified test file omitted from `--verify`.
- **Critic coverage guidance:** With `--verify` configured, `refine` instructs the Critic to disclose uncovered modified tests in `unverified_areas` or `low` informational notes and to reserve `medium` or higher for issues beyond missing coverage alone. With no verification commands, the Critic is instructed to disclose that in `unverified_areas`.
- **Host-side heavy setup:** Run networked or heavy generators (`go mod tidy`, `go generate`, `npm install`) on the host before invoking `refine`.
- **No recursive `omni` calls:** Never invoke `omni` inside a `refine` Builder prompt or `--verify` command (deadlocks on exclusive `LOCK_EX`).

---

## 3. Operational Traps

1. **Missing prompt hangs until `-t` (`30m`)** if stdin stays open; non-empty stdin combined with `-p`/`-f`/positional fails (`rc=2`). Use `-f - << 'EOF'` for multi-line prompts instead of `mktemp`.
2. **Path resolution split & `-C` boundary:** `-f`, `--schema`, `-o`, and config overrides resolve from **parent cwd**; only `--context-file`, `--git-diff`, and `--verify` resolve from `-C`. `-C` defines snapshot/rollback scope—always pass `-C <repo root>`.
3. **Auto-tier & `research` constraints:** Only `refine` caps auto-tier at `balanced`. `research` maps `--tier auto`/empty to `balanced` (with `--phase-timeout 5m`) and rejects `-C`, `--context-file`, `--git-diff`, `--schema`, `--strict-sandbox`, `--no-fallback`, `--provider`, `--model`, `--effort`, `--speed`, `--sandbox` ≠ `read-only`, and `-w` ≠ `live` (`rc=2`). `run`/`review`/`dual`/`route` auto-escalate `>8,000B` or `complex`/`prove`/`distributed`/`security audit` to `deep`. Passing `-m opus` on `refine` does **not** set `--tier deep`.
4. **`refine -e X` pins both Builder & Critic** (disabling escalation & experiments); use `--builder-effort` / `--critic-effort`.
5. **`--strict-sandbox` is Codex-only:** fails `rc=5` on `refine`/`dual` and degrades `review --dual` to 1 reviewer—use only on `run` or single `review`.
6. **`--quota-file` relocates sibling state** (`models.json`, `experiments.json`, `runs/` resolve next to it).
7. **`-o` / `--output-file` rules:** rejects overlapping input/config files (`rc=2`); stdout emits compact JSON summary (`auto`/`json`) or formatted `report`/`summary` (plain `run` writes response text to `-o` and nothing to stdout); post-parse JSON errors overwrite `-o`.
8. **Context & diff caps:** `--context-file` freezes at start, rejects binary/dir (`rc=2`), and truncates `>128 KiB` (64 KiB head + 64 KiB tail); `--git-diff` uses bounded `PromptDiff` (32 KiB/file, 256 KiB total, lockfiles `>4 KiB` summarized, binaries omitted, untracked non-ignored included).
9. **Never revert out-of-scope dirty files inside `refine`:** Critic diffs against the invocation baseline, not `HEAD`. Preserve unrelated user edits and exclude them from the task (use a separate Git worktree if a clean checkout is needed).

---

## 4. Failure Recovery Playbook

Capture the exit code, run ID, `stop_reason`, and `rollback_failed` from the execution. When a saved run is available, use the matching section below and pass the same `--quota-file` override if used. Otherwise inspect the original report or JSON envelope. `runs show` reports retrieval success separately from the saved workflow's exit.

| Exit or flag | Diagnose and act |
|---|---|
| `rollback_failed: true` (any exit) | Run `git -C /path/to/repo status` and inspect `git -C /path/to/repo diff` and `git -C /path/to/repo diff --cached`. Compare against the invocation baseline, preserve user edits, and resolve the worktree state before retrying or committing. |
| `1` (`provider_error`) | Run `omni runs show <run_id> --section attempts`, `omni status \| jq 'del(.experiment.state, .state)'` (filter before reading the output), and `omni quota status`. Fix binary or auth failures, honor cooldowns, and retry once the cause is addressed. |
| `2` | Read the original error or `omni runs show <run_id> --json`. Correct invalid flags or schema. For `protected_path_violation` or `critic_mutation`, inspect `git -C /path/to/repo status` and address the scope or mutation before retrying. Handle rollback failure first. |
| `3` (`verify_failed`) | Run `omni runs show <run_id> --section verification`. Check the failing command in the target repo and distinguish a broken check or prerequisite from a defect in the attempted edits. R0 restores the baseline. Remediation restores the prior verified snapshot. |
| `4` (`unresolved_findings`) | Run `omni runs show <run_id> --section findings` and triage the gated `review` findings against the diff and local checks. |
| `4` (`max_rounds`) | Run `omni runs show <run_id> --section findings` and `omni runs show <run_id> --section verification`. On a stall, `Warning: decision model stopped stalled remediation: ...` appears in every report/section header, whereas `Error: remediation stalled: ...` appears in the original `--format report` output, `omni runs show <run_id>` (section `all`), or the `error` field of `--json` (not in `--section findings` or `--section verification` views alone). Inspect the remaining findings and adjust caller-owned `--verify` coverage where needed. Narrow the next pass to fixable changes. A stall or round cap leaves verified, unconverged edits on disk. Resolve outstanding findings before committing. |
| `4` (`max_tokens`) | Run `omni runs show <run_id> --section attempts`. Reduce scope or raise `--max-tokens` if the task allows it. |
| `5` (`no_orthogonal_provider`) | Run `omni status \| jq 'del(.experiment.state, .state)'` (filter before reading the output) and `omni quota status`. Use `omni route` with the relevant role and tier to check candidate eligibility. Correct provider availability, tier, or exclusions while preserving required orthogonality. |
| `124` / `130` / `143` | Run `omni runs show <run_id> --section attempts` and `omni runs show <run_id> --section verification` to locate the interrupted phase. For a timeout, narrow the task or adjust `-t` / `--phase-timeout` as appropriate. For SIGINT or SIGTERM, identify the cancellation cause before restarting. |

---

## 5. Blind Outcome Tagging & Telemetry Review

```text
omni runs tag <run_id|last|wf-<hex16>> --outcome shipped|reverted|checked_clean|silent_bug|critic_ok|critic_noise
omni telemetry report [--since 24h] [--experiments-dir PATH] [--json]
```

1. `omni runs tag` records **human ground-truth outcomes** (`human_outcome`) used for experiment ship/kill decisions. The host agent keeps track of each run's `Run ID` and runs the command itself when the user's natural-language reply or a confirmed action supplies the outcome. Do not print tag commands for the user to run unless they explicitly ask. Never tag at the end of a run without a clear user signal or confirmed commit/revert (in-session self-grading biases rates). Use an explicit run ID when runs overlap. `last` is accepted and `latest` is rejected. You can also pass a known `wf-<hex16>` directly. Tagging requires enabled telemetry and a non-empty `workflow_id`. Each command appends one `human_outcome` event with a fixed label and leaves the saved run file untouched.
2. Tag each dimension independently, including every one a single reply implies:
   - `disposition`: defer `shipped` / `reverted` until the requested commit, merge, or revert actually succeeds (or the user confirms it already occurred), rather than tagging immediately upon approval or request.
   - `correctness`: tag `checked_clean` immediately when the user explicitly confirms it is clean/working after review or testing; tag `silent_bug` immediately when they report a bug or regression that slipped through.
   - `critic_quality`: tag `critic_ok` immediately when the user confirms findings were useful/valid; tag `critic_noise` immediately when they call them false positives, nitpicky, or unhelpful.

   For example, "tested it, works great — commit it" tags `checked_clean` immediately and tags `shipped` once the commit succeeds. The latest tag in each dimension wins. Apply the same follow-up window and record clean audits as consistently as failures. Keep experiment arms hidden until tagging is complete.
   - **Blind-trial status hygiene:** during an active experiment, raw `omni status` and `omni experiment status` output includes `seen_task_keys`, `enrolled_by_arm`, and `unique_tasks_by_arm` nested under `.experiment.state` and `.state`, respectively. Filter those fields before the output reaches you (for example, `omni status | jq 'del(.experiment.state, .state)'` and `omni experiment status | jq 'del(.experiment.state, .state)'`, or project only CLI/cooldown/expiry/cap fields) until earlier runs are tagged.
3. Read `omni telemetry report` after tagging. Use `--experiments-dir PATH` for an isolated trial ledger and `--json` to inspect per-experiment `srm_p_value`, `srm_warning`, `srm_stop`, and `config_hash_drift` under `experiment_summaries[]`, plus joined `human_outcomes` at the top level and per arm under `experiment_summaries[].arms[]` (where available). Check sample ratio mismatch (SRM) on assigned task counts, model-config drift, unfinished work, and tag coverage before comparing arms.

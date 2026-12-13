# Omni Invocation Recipes, `--verify` Patterns & Traps

Detailed command recipes, Go-specific verification patterns, multi-slice `refine` + `review` workflows, and operational traps for `omni`. See [SKILL.md](../SKILL.md) for core guardrails and [routing-and-failover.md](routing-and-failover.md) for routing policy, cooldowns, and parsing rules.

---

## 1. Subcommand Invocation Recipes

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
- **Dry-run routing:** `omni route --role builder --tier balanced -p "Prompt"` performs zero-cost classification and candidate ranking (pass explicit `--tier` when previewing `refine`, because `route` auto-escalates `>8 KiB` or complex keywords to `deep`).
- **Structured JSON output:** `--schema <file|json>` on `run`/`dual` validates JSON (`1m` `AdapterError` cooldown on schema mismatch; rejected on `review`/`refine`/`research`). `--max-tokens N` enforces an aggregate spend budget.
- **Low-token gating & recovery:** Pass `--format summary` (`ok`/`returncode`/`stop_reason`/`run_id`), capture the explicit `Run ID` (avoid `last` when concurrent sessions exist), and inspect sections on demand:
  - `omni runs list [--limit N]`
  - `omni runs show <run_id> --section response|synthesis|results|findings|verification|claims|attempts` (or `--json` for full payload; `runs show` exits `0` on retrieval even if the saved run failed; `--json` ignores `--section`).
  - `omni runs tag <run_id|last|wf-<hex16>> --outcome shipped|reverted|checked_clean|silent_bug|critic_ok|critic_noise`
- **Admin:** `omni status`, `omni models status|sync [--force]`, `omni quota status|reset`, `omni experiment status|start|stop`, `omni telemetry report [--since 24h]`, `omni version`.

---

## 2. Deterministic `--verify` & Go Verification Tips

`--verify` runs via `/bin/sh -c` as the invoking user (`NullStdin`, `CI=1`, filtered env, shared `--phase-timeout`) **outside** provider allowlists. It is a verification hook, not a security sandbox (build settings such as `GOPROXY` or `NPM_*` can still carry credentials).

- **Pass Go package directories to `gofmt -w`:** Use `gofmt -w ./pkg/foo` (walks only `.go` files), avoiding `gofmt -w .` across large trees or passing `.md`/`.json` paths directly to `gofmt`.
- **Scope `-race` to touched packages:** Run `go test -race -timeout 180s ./pkg/foo/... ./pkg/bar/...` (including affected sibling and integration packages) rather than `./...` on large repos.
- **Catch stale `(cached)` test output:** If `go test` prints `(cached)` right after Builder edits, treat it as a `--verify` scope bug (the edited package was not covered by the test target).
- **Post-convergence coverage check:** Inspect `Test Files Modified` and `Unverified Areas` in the `refine` report and run any modified test file omitted from `--verify`.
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

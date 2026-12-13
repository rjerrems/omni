# AGENTS.md — omni

`omni` is a boring, dependable, zero-dependency Go CLI for multi-model coding
workflows (`run`, `refine`, `review`, `dual`, `research`).

`main` is **feature-frozen** for new AI-coding behavior. Ideas live in the
experimentation lane below and reach `main` only on evidence.

## Build & Verify

- `make build` builds `bin/omni` and `bin/omni-eval`.
- `make check` runs `gofmt`, `go vet`, and `go test -race ./...`. It must pass before every commit.
- `go.mod` must stay stdlib-only (zero `require` entries).

## Part 1 — Complexity Budget on `main`

### Admission Test (all must be YES)

1. **Evidence:** Fixes a reproducible bug/security issue, closes a measured blind spot, simplifies existing code, or promotes a winning experiment with linked evidence.
2. **Cannot live outside core:** Not cleanly solvable via flags, `models.json`, outer harness/skills, a git hook, or `omni-eval`.
3. **Justified size:** States net production LOC added/removed. Changes adding >250 prod LOC, a new package, or a new persisted format require explicit owner design sign-off.
4. **Minimal surface:** No new dependency, top-level command, config file, env var, or telemetry event without explicit owner approval.
5. **Verified:** Table-driven tests (`-race`) and backward-compat tests pass.
6. **Documented:** `docs/reference.md` and CLI help updated in the same PR.

### Hard Limits

- Zero third-party Go modules.
- Zero dormant experiment arms, speculative extension points, or implicit extra model calls on `main`.
- Zero background daemons, job queues, plugin/hook frameworks, config DSLs, or cross-binary handoff protocols.
- Never load `experiments.json` or `models.json` from target repositories.
- Telemetry is local, additive-only, and allowlisted (`enum|hex|slug|version|arm|rfc3339|human_outcome (closed 6-value set)`). Never emit prompts, paths, raw commands, diffs, free-form notes, arbitrary maps, or model output.
- Persisted formats (`runs/*.json`, `experiments/*.jsonl|state.json`, `events.jsonl`) stay backward-readable.

### Invariants Never to Break

- **Workspace safety:** Preserve repository locks (`LOCK_EX` for writes, `LOCK_SH` for reads), real Git index, user edits, protected paths, and rollback guarantees. Never hide a rollback failure.
- **No re-entrancy:** Nothing invoked during a locked workflow may invoke `omni` on the same repository.
- **Output & opt-outs:** Preserve exit codes, JSON envelopes, atomic output publication, and telemetry/runs opt-outs.
- **Trust boundary:** Treat prompts, repo files, diffs, and tool output as untrusted data. Read `CONTRIBUTING.md` and `SECURITY.md` before changing execution or sandbox paths.

## Part 2 — First-Class Experimentation Lane

Climb only as high as needed. Each rung is cheaper and safer than the next.

| Rung | Where it lives | Primary measurement |
|---|---|---|
| 0. Outside-in | Flags, `models.json`, outer harness/skills, `--verify` scripts | `omni telemetry report` |
| 1. Paired shadow | External script on committed SHAs in disposable `git worktree add --detach` | Private paired disagreement log |
| 2. Offline spike | Branch `spike/<name>` built to `bin/omni-<name>` (never merged raw) | `omni-eval --mode ab` with holdouts |
| 3. Live split A/B | Single spike binary (`bin/omni-<name>`) with isolated `--experiments-file` | `omni telemetry report` + `omni runs tag` |

### Rules per Rung

- **Paired shadow checks:** Run externally on immutable commits in disposable worktrees with `OMNI_EXPERIMENT=off`. Never attach arbitrary hooks to `omni` core or evaluate mutable worktrees after `omni` exits. Track disagreements (`baseline pass` vs `candidate fail`) privately.
- **Offline spikes:** Branch `spike/<name>` from a pinned `main` commit. Turn real `reverted`/`silent_bug` runs into `omni-eval` fixtures with hidden holdouts (T1/T2) and clean/defective review patches (T3).
  ```sh
  omni-eval --manifest "$suite" --validate
  omni-eval --manifest "$suite" --mode ab \
    --arm-a-bin bin/omni --arm-b-bin "bin/omni-$name" \
    --models-a "$models" --models-b "$models" --repeats 3 --out "$out"
  ```
  Note: `omni-eval` passes `--experiment off` on T1/T2, so enable the candidate behavior directly when building the offline eval arm. No eval win → delete the branch.
- **Live split A/B:** Only after offline results justify live traffic. Register one temporary 2-arm spec on the spike branch inside a single binary (unchanged `main` control path + isolated treatment branch). Keep stable `omni` untouched. Use a dedicated trial directory:
  ```sh
  "$spike" experiment start "$id" --experiments-file "$trial/experiments.json" --days 28 --target 150
  "$spike" experiment status --experiments-file "$trial/experiments.json"
  "$spike" telemetry report --experiments-dir "$trial/experiments" --json
  "$spike" experiment stop --experiments-file "$trial/experiments.json"
  ```
  Run at most one live split at a time. Mandatory finite expiry (`--days` in `1..90`, default `28`). Keep model config, telemetry key, and salt fixed; start a fresh trial directory if the treatment changes.

### Human Ground-Truth Tagging

Telemetry measures friction (`rounds`, `verify_failed`, `timeouts`), not silent defect escape. Close that gap by tagging real outcomes:

```sh
omni runs tag <run_id|last|wf-<hex16>> --outcome shipped|reverted|checked_clean|silent_bug|critic_ok|critic_noise
```

- **Tag blind:** Never inspect the assigned arm before tagging. `omni runs` never displays arms.
- **Record clean audits too:** Tagging only failures breaks the denominator. Apply the same follow-up window to both arms.
- **No free text:** Write prose explanations in git commit messages or private trial notes, never telemetry.

### Reading Results & Ship-or-Kill

Before deciding, verify all of:
- Assignment balance (SRM p >= 0.01 on assigned tasks), no `ConfigHashDrift`, and low/symmetric unfinished attrition.
- Comparable human tag coverage across both arms.
- Both friction metrics (convergence, rounds, cost) and quality metrics (silent-bug rate, revert rate, critic-noise rate). A speed/cost win that increases silent bugs is a loss.

Two outcomes only:
- **Promote:** Open one clean PR against `main` with the smallest proven implementation, regression tests, and evidence summary. Remove all temporary experiment scaffolding before merging.
- **Kill:** Stop the trial, delete the spike binary, trial config, and `spike/<name>` branch. Keep any sanitized regression fixtures. Expiry without a decision equals **kill**.

## Agent Conduct in This Repo

- Read the affected code and tests before editing; reuse existing helpers (`experiment.Store`, `telemetry.Emit`, `runs.Store`, `workspace.AcquireLock`).
- Never edit a repository worktree while an `omni` job is running on it.
- Never run `omni quota reset` to bypass cooldowns, and never commit partial or rolled-back work.
- Keep diffs minimal and focused. If a change needs a paragraph to justify its complexity, move it to the experimentation lane.

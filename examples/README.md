# Omni Configuration & Eval Examples

This directory contains schema-validated starter and reference files for Omni's configuration, runtime state, and evaluation harness.

## File Index

| File | Purpose | Authored By | Target Location / Usage |
|---|---|---|---|
| [`models.json`](models.json) | 2-family starter (`claude` + `codex`, `agy` disabled) | User | `<StateDir>/models.json` |
| [`models-single-provider.json`](models-single-provider.json) | Single-provider starter (`codex` only) | User | `<StateDir>/models.json` |
| [`models-full.json`](models-full.json) | Full `models.json` reference with all routing, tier, and allowlist keys | User | `<StateDir>/models.json` (or `--models-file`) |
| [`experiments.json`](experiments.json) | Active `refine` A/B experiment config (`builder-effort-ab`) | CLI-managed (`omni experiment start\|stop`) | `<StateDir>/experiments.json` (or `--experiments-file`) |
| [`quota.json`](quota.json) | Illustrative quota/cooldown ledger and prompt-cache prefix affinity | CLI-managed (automatic) | `<StateDir>/quota.json` (or `--quota-file`) |
| [`eval/manifest.json`](eval/manifest.json) | Sample `omni-eval` task manifest | User | Passed via `omni-eval --manifest` |

## `<StateDir>` Resolution

Omni resolves `<StateDir>` in the following order:

1. `OMNI_HOME` (or legacy `AGENT_RUNNER_HOME`)
2. Existing `~/.gemini/config/agent-runner` (reused automatically if present)
3. `os.UserConfigDir()/omni` (`~/.config/omni` on Linux, `~/Library/Application Support/omni` on macOS)

## User-Authored vs CLI-Managed Files

- **`models.json` (user-authored):** Copy `models.json`, `models-single-provider.json`, or `models-full.json` to `<StateDir>/models.json`, or pass `--models-file <path>` / `OMNI_MODELS_FILE`. You can also run `omni models sync` to write minimal overrides relative to built-in defaults.
- **`experiments.json` (CLI-managed):** Normally managed via `omni experiment start <id>` and `omni experiment stop`, and inspected with `omni experiment status`. `examples/experiments.json` shows the on-disk schema for an active `builder-effort-ab` experiment.
- **`quota.json` (CLI-managed):** Written and locked automatically by `omni` when provider failures or prompt-cache affinities are recorded. Inspect with `omni quota status` and clear with `omni quota reset`. `examples/quota.json` is an illustrative snapshot of provider (`<provider>/*`) and model (`<provider>/<model>`) cooldowns plus `prefixes` affinity entries.

## Validation & Inspection Commands

```sh
# Validate all example configs strictly against Go structs & loaders
go test -count=1 ./cmd/omni ./cmd/omni-eval -run '^TestExamples'

# Validate an omni-eval manifest
omni-eval --manifest examples/eval/manifest.json --validate

# Inspect a models.json file without modifying <StateDir>
omni models status --models-file examples/models-full.json

# Inspect an experiments.json file
omni experiment status --experiments-file examples/experiments.json

# Inspect a copy because quota status creates an adjacent .lock file
quota_dir=$(mktemp -d) && cp examples/quota.json "$quota_dir/quota.json" &&
  omni quota status --quota-file "$quota_dir/quota.json"

# Run full local environment & CLI probe check
omni status
```

# Omni Plugin (`/omni`)

Companion agent skill and plugin for the `omni` CLI (`github.com/rjerrems/omni`).

`omni` is designed to be driven autonomously by a host coding agent rather than typed directly by a human. This plugin/skill and the `omni` CLI are designed to be installed and used together: the CLI provides deterministic execution contracts (routing, cooldown circuit breakers, Git snapshots/rollback, advisory locking, `--verify` loops, and structured envelopes), while `skills/omni/SKILL.md` gives the host agent the operating manual to choose workflows and tiers, fence task scopes, recover from failures, and report `Run ID`s for human blind outcome tagging (running `omni runs tag` only when the user requests or confirms the ground-truth outcome, never self-tagging `checked_clean` or `critic_ok`).

Check live flags anytime with `omni <command> --help`.

## Directory Layout

- `plugin.json` — Plugin manifest (`name: "omni"`).
- `rules/AGENTS.md` — Concise opt-in orchestration policy (triggers on `/omni` or explicit multi-model orchestration requests).
- `skills/omni/SKILL.md` — Concise agent execution manual, guardrails (`G1–G9`), core flags, exit/worktree invariants, failure recovery, result badges, and blind outcome tagging (`omni runs tag`).
- `skills/omni/references/recipes-and-verify.md` — Subcommand invocation recipes, multi-slice `refine` + `review` workflows, Go `--verify` patterns, failure recovery, and operational traps.
- `skills/omni/references/routing-and-failover.md` — Full technical reference (model config, classifier, scoring weights, failover, 6-class cooldowns, locks/rollback, optional lite decider, experiments, and admin/parsing contracts).

## Installation & Verification

1. **Install the `omni` binary on your `PATH`**:
   ```sh
   go install github.com/rjerrems/omni/cmd/omni@latest
   ```
2. **Install this plugin directory** into your agent harness's plugin directory. `plugins/omni/` uses Antigravity's native plugin bundle format (`plugin.json` + `rules/AGENTS.md` + `skills/omni/SKILL.md` + `skills/omni/references/`; standalone Agent Skills harnesses should load `skills/omni/references/` alongside `skills/omni/SKILL.md`). From a local checkout, keep `~/.gemini/config/plugins/omni` in sync with:
   ```sh
   make install-plugin
   # Or override destination:
   make install-plugin AGY_PLUGIN_DIR=/path/to/plugins/omni
   ```
3. **Offline CLI configuration & routing readiness** *(verifies local config and routing policy only — makes no model calls; `omni status` runs each enabled CLI's `--version` probe)*:
   ```sh
   omni version
   omni status          # reports quota, models, disabled_providers, and clis probes (path/version/hint)
   omni models status
   omni experiment status
   omni route --role builder --tier balanced -p "smoke check"
   omni route --role research --tier balanced -w live -p "smoke check"
   ```

## Opting Into Always-On Orchestration

By default, `rules/AGENTS.md` activates Omni only when the user invokes `/omni` or explicitly requests multi-model orchestration. If you want Omni to handle all development work automatically (with opt-out), add this snippet to your global agent rules:

```markdown
Route development work (implementation, bug fixes, refactoring, review, and multi-model comparison) through `omni` by default unless I opt out. Read `skills/omni/SKILL.md` before the first orchestration call.
```

## State Layout & Environment Variables

Default state directory: `<UserConfigDir>/omni/` (or `~/.gemini/config/agent-runner/` if that legacy directory already exists; override with `OMNI_HOME`):
- `models.json` — Model IDs, aliases, tiers, `disabled_providers`, `routing_priors`, `pairing_preference`, `balance_roles`, `role_fallback_providers`, `role_min_remaining_quota`, `decision_model`, and role allowlists.
- `quota.json` — Cooldown circuits, prompt-cache prefix affinities, and observed rate-limit `windows`. `omni status` and `omni quota status` show unexpired windows.
- `experiments.json` & `experiments/` — Durable `refine`-only A/B config and outcome ledgers.
- `runs/` — Best-effort persisted run envelopes (capped at 50 global records).
- `telemetry/v1/events.jsonl` — Default local structured telemetry log (never transmitted externally).

Set `role_min_remaining_quota` by role, provider, and window, with a minimum remaining fraction in `(0, 1]`. Unpinned routing excludes a provider with reason `quota_reserve` when an active window's remaining fraction (`1 - utilization`) falls below the configured minimum. The reserve expires at `resets_at`. Explicit provider/model pins and unconfigured roles are unaffected.

`omni models sync --force` resets `providers`, `roles`, `tiers`, and `provider_models` while preserving `disabled_providers`, `routing_priors`, `pairing_preference`, `balance_roles`, `role_fallback_providers`, `role_min_remaining_quota`, and `decision_model`.

| Variable | Purpose |
|---|---|
| `OMNI_HOME` | Override state directory root (`AGENT_RUNNER_HOME` also supported) |
| `OMNI_MODELS_FILE` | Override `models.json` path (`AGENT_RUNNER_MODELS_FILE` also supported) |
| `OMNI_EXPERIMENTS_FILE` | Override `experiments.json` path (`AGENT_RUNNER_EXPERIMENTS_FILE` also supported) |
| `OMNI_RUNS_DIR` | Override persisted `runs/` dir (`off` / `none` disables persistence; `AGENT_RUNNER_RUNS_DIR` also supported) |
| `OMNI_LOCK_DIR` | Override per-repo `Flock` directory |
| `OMNI_EXPERIMENT` | Override active experiment (`off` / `none` / `disabled` opts out) |
| `OMNI_DECISION_MODEL` | Opt-in decider (`1`/`true`/`on`/`auto`, `0`/`false`/`off`/`none`, `<provider>`, `<provider>/<model>`, or `vertex`) supporting CLI deciders and Gemini Decision 2 on Vertex AI for `review --dual` semantic dedup, `refine` stall detection, and Vertex semantic hooks (off by default) |
| `VERTEX_DECISION_PROJECT` | GCP project ID/number for opt-in Vertex AI Decisions (falls back to `GOOGLE_CLOUD_PROJECT` / `GCLOUD_PROJECT`; overridden by `decision_model.vertex_project`) |
| `OMNI_CALLER` | Outer harness label recorded in telemetry |
| `OMNI_TELEMETRY` | Set to `off` / `none` / `false` / `0` to disable local telemetry and key creation |
| `OMNI_TELEMETRY_PATH` / `OMNI_TELEMETRY_KEY_PATH` | Override telemetry JSONL path / anonymization HMAC key path |
| `OMNI_CLAUDE_SUBSCRIPTION_ONLY` | Set to `1` to strip Bedrock/Vertex/Foundry/proxy vars when invoking `claude` |
| `TOKEN_LEDGER_EVENTS_PATH` / `TOKEN_LEDGER_DISABLE` | Opt-in external token-ledger JSONL spool (`TOKEN_LEDGER_DISABLE=1` disables both ledger and telemetry) |

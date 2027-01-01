# Omni Routing, CLI Contract & Failover Reference

Authoritative source reference for `omni`: model configuration, default provider policies, classification, scoring, failover, cooldown durations, workspace/env guards, durable experiments, and full admin/parsing behavior. For invocation recipes, `--verify` tips, and operational traps, see [recipes-and-verify.md](recipes-and-verify.md).

---

## 1. Providers & Model Config (`models.json`)

`omni` routes across three provider families (resolved from `PATH` as `claude`, `codex`, and `agy`):
- **Claude (`claude`)**: built-in default `claude-sonnet-5-6`, aliases `sonnet`/`opus`/`haiku`, and `allowed_prefixes: ["claude-"]` (any valid `claude-*` model identifier matching `^[a-z0-9][a-z0-9.-]*$` is accepted unless narrowed in `models.json`). Existing `models.json` files that restrict `allowed_models` to Claude 5.5 models while inheriting the default `balanced`/`deep` tiers still load (and pass `omni models sync`), but model validation rejects the inherited `claude-sonnet-5-6` / `claude-opus-5-6` selections when a workflow tries to use them. To avoid runtime rejection, either add those 5.6 models to `allowed_models` (or switch to `allowed_prefixes: ["claude-"]`) or explicitly pin 5.5 in `tiers`, `default_model`, and `aliases`.
- **OpenAI Codex (`codex`)**: built-in default `gpt-6.2-sol`, aliases `astra`/`sol`/`terra`/`luna`, and `allowed_prefixes: ["gpt-", "o3", "o4"]`. When `--speed` is omitted, Codex defaults `service_tier="ultrafast"` on `gpt-6.2-sol` and `gpt-6.3-astra` (`--speed standard` sends `service_tier="default"`; `gpt-6.1-terra`, `gpt-6-luna`, `gpt-6-sol`, and `gpt-5.6-*` reject `ultrafast`).
- **Antigravity Gemini (`agy`)**: built-in default `gemini-helium-medium`, aliases `helium*`/`neon*`, and `allowed_prefixes: ["gemini-helium-", "gemini-4-neon-"]`.

Models, tier defaults, `disabled_providers`, `routing_priors`, `pairing_preference`, `balance_roles`, `role_tiers`, `role_fallback_providers`, `role_min_remaining_quota`, `decision_model`, and role allowlists live in `<StateDir>/models.json` (default `<UserConfigDir>/omni/models.json`, or `~/.gemini/config/agent-runner/models.json` if that legacy directory exists; overridable via `--models-file`, `OMNI_MODELS_FILE`, `AGENT_RUNNER_MODELS_FILE`, or resolved sibling to `--quota-file`).
- `omni models status`: inspect active live configuration (authoritative over built-in defaults).
- Plain `omni models sync` validates `models.json` and writes only overrides differing from built-in defaults (`{}` if none), so future default updates take effect. `omni models sync --force` resets `providers`, `roles`, `tiers`, and `provider_models` to built-in defaults, preserving `disabled_providers`, `routing_priors`, `pairing_preference`, `balance_roles`, `role_fallback_providers`, `role_min_remaining_quota`, and `decision_model`. Both forms write atomically under `Flock` and print the effective config.
- `omni status`: always-JSON output showing active quota state, configured/disabled providers, `clis` binary probes (`available`, `disabled`, `path`, `version`, `hint`), tiers, resolved `models_file`, `experiments_file`, and active `experiment` progress.

---

## 2. Built-In Default Policy & Tier Matrix (Check `omni models status` for Live Overrides)

| Tier | `claude` | `codex` | `agy` (`builder` / `run` only unless `deep`) |
|---|---|---|---|
| `fast` | `claude-haiku-5-5` | `gpt-6-luna` | `gemini-helium-low` (`helium` alias → `-low`) |
| `balanced` | `claude-sonnet-5-6` | `gpt-6.2-sol` | `gemini-helium-medium` |
| `deep` | `claude-opus-5-6` | `gpt-6.3-astra` | `gemini-4-neon-high` (`neon` alias → `-high`; **all roles** incl. `critic`, `review`, `dual`) |

- Any provider in `disabled_providers` is excluded from all tiers and roles.
- Users who only have 1 or 2 provider CLIs installed can disable unused providers in `models.json` via `"disabled_providers": ["agy"]` (for example).

---

## 3. Classification, Scoring, Tiers & Effort Precedence

### Role Allowlists
`omni route --role <role> [--author <family>] -p "<prompt>"` dry-runs classification and scoring with zero provider calls. Valid `--role`: `builder`, `critic`, `review`, `dual`, `research` (aliases: `reviewer`→`review`, `synthesis`→`dual`, `runner`→empty; any other non-empty value fails `rc=2` `contract_error`).
- `builder` (or empty), `research`: `claude`, `codex`, `agy`.
- `critic`, `review`, `dual`: `claude`, `codex` at `fast`/`balanced`; `claude`, `codex`, `agy` (`gemini-4-neon-high` or explicit `neon*`) at `deep`.

### Task Classifier (`router.Classify`)
- **Kind** uses the first matching group in this case-insensitive order.
  1. High-intent coding (`debug`, `implement`, `refactor`, `fix`, `wire`, `unit test`) → `coding`.
  2. Research (`research`, `sources`, `investigate`, `survey`) → `research`.
  3. Structural coding (`code`, `repository`, `function`, `package`, `method`, `struct`, `widget`) → `coding`.
  4. Reasoning (`prove`, `reason`, `architecture`, `design`, `analyze`) → `reasoning`.
  5. Otherwise → `general`.
- **Complexity**:
  - `complex`: `len(prompt) > 8000` or whole-word match for `complex`, `prove`, `distributed`, `security audit` (overrides `simple`).
  - `simple`: `len(prompt) < 300` with `summarize`, `translate`, `extract`, `simple`, `quick`, `trivial`, `typo`, `rename`; or `len(prompt) < 600` with `trivial`, `boilerplate`, `typo`, `rename`.
  - Otherwise `medium`.
- **Tier selection**:
  - `run` / `review` / `dual` / `route` with `--tier auto`: `simple`→`fast`, `medium`→`balanced`, `complex`→`deep`.
  - **`refine` auto-tier capping**: `--tier auto` caps at `balanced` (`simple`→`fast`, `medium`/`complex`→`balanced`).

### Effort Precedence & `refine` Escalation Ladder
- **Non-`refine` (`RoleTierEffort` / `DefaultTierEffort`)** when `--effort` omitted: when an unpinned model comes from `role_tiers` with an explicit thinking-level suffix (`-low`, `-medium`, `-high`, `-xhigh`), that suffix takes precedence over generic tier defaults (`fast`→`low`, `balanced`→`medium`, `deep`→`high`).
- **`refine` Builder**: `balanced` starts at `medium` on R0 `build` and R1 `remediate` (`fast` starts at `low`, `deep` starts at `high`, or the configured `role_tiers.builder` suffix when present), escalating to at least `high` on every `self_repair` (including R0) and R2+ `remediate` without lowering a stronger configured suffix.
- **`-e X` pins BOTH Builder and Critic** (disabling escalation and effort experiments); prefer `--builder-effort` / `--critic-effort`.
- **`refine` Critic**: `--critic-tier` defaults to `auto` (`balanced`, or `deep` for non-simple high-risk tasks or `assess_diff` risk signals when Vertex decisions are enabled and critic tier/model are unpinned, or under `pair-routing-ab` when Claude is ineligible). Unsuffixed critic effort: `fast`→`low`, `balanced`→`medium`, `deep`→`high`.

---

## 4. Phase Failover & Timeouts

| Subcommand / Phase | `--no-fallback` unset | `--no-fallback` set / Fixed |
|---|---|---|
| `run` / `claude` / `codex` / `agy` | Fails over across eligible families | Single attempt (primary only) |
| `review` | Fails over across eligible non-`--author` families | Single family (up to 1 schema-repair retry) |
| `review --dual` | Runs **2** families (2nd excludes 1st winner). Degrades only if 2nd fails `rc=5` | No failover |
| `dual` | Reserves 2 distinct families; fails over only to a **3rd** eligible unreserved family | No branch failover |
| `dual --synthesize` | Uses an eligible 3rd family for synthesis; degrades if unavailable | Same |
| `refine` R0 Builder | Pre-reserves orthogonal Critic family; fails over across remaining Builder families | Single Builder family |
| `refine` R0 Critic | Unpinned always enables cross-family failover even with `--no-fallback` | Pin with `--critic-model` |
| `refine` `self_repair` / R1+ | Always sets `NoFallback=true` | Fixed |
| `research` Stage 1 + Stage 2 | Grounded live-web primary pass → strictly orthogonal delta-only audit on `balanced`/`deep` → deterministic Go assembly | `--no-audit` or `--tier fast` skips Stage 2 |

- **`-t` / `--timeout`** (`30m` default, `0` disables): outer deadline covering lock waits, stdin read, failover, verification, and all rounds.
- **`--phase-timeout`** (`10m0s` on `refine`, `5m0s` on `research`, `0` elsewhere): per-attempt timeout; in `refine`, bounds the entire ordered `--verify` command sequence.

### Optional Decision Model (CLI & Vertex Decision 2)

The decider is off by default. In `models.json`, set `decision_model.enabled` to `true` and optionally set `providers` (ordered), `models` (provider-to-model map), `vertex_project`, and `timeout_seconds` (defaults to 15s for CLI deciders and 3s for Vertex when omitted or zero; positive values apply to both). The default order is `codex/gpt-6-luna` → `claude/claude-haiku-5-5`. `"vertex"` (default `gemini-decision-2`, resolving project via `decision_model.vertex_project` -> `VERTEX_DECISION_PROJECT` -> `GOOGLE_CLOUD_PROJECT` -> `GCLOUD_PROJECT` and failing open if unset) and `"agy"` (default `gemini-helium-low`) can be included explicitly. Model aliases resolve through the active `models.json`.

`OMNI_DECISION_MODEL` takes precedence. A blank value defers to `decision_model`. Values `1`, `true`, `on`, and `auto` enable it with the configured or default settings. Values `0`, `false`, `off`, and `none` disable it. `<provider>` pins that provider's built-in lite model, and `<provider>/<model>` pins the specified model. Invalid override syntax disables the decider and adds `decision model ignored: invalid OMNI_DECISION_MODEL`.

- `review --dual` uses semantic deduplication when both reviewers return findings. Matches must be one-to-one and in the same file.
- `refine` checks for stalls on `round > 0` when actionable findings remain and another remediation round is available. It compares prior findings, current findings, and the caller's `--verify` commands. A confirmed stall with a reason stops early with exit `4`, `max_rounds`, `Error: remediation stalled: ...`, and warning `decision model stopped stalled remediation: ...`.
- When `"vertex"` is enabled, semantic hooks also run fail-open for `classify_semantic`, `assess_diff`, degraded-output detection (excluding `refine` `self_repair`), and `research` audit materiality.
  - `classify_semantic` is escalation-only (complexity never drops; `refine`/`review` keep their task kind). `risk_tier == "high"` at confidence ≥ 0.75 with non-simple complexity makes an unpinned `refine` critic `deep`.
  - `assess_diff` runs before each `refine` critic pass on up to 96 KiB of diff (8 KiB per file). Signals ≥ 0.80 reach the critic as `<DiffFocusSignals>`; risk signals (not the public-contract/weakened-test/untested-branch focus signals) also raise an unpinned `balanced` critic to `deep`, staying in the family that already reviewed. If no deep critic is routable, it warns and keeps the current one.
- Providers must be configured, enabled, eligible, and outside cooldown. If the decider cannot obtain a usable result, it fails open to deterministic Go behavior (normal finding merge or remediation), with a `decision model fallback: ...` warning on CLI/stall/merge fallbacks. It skips calls when the context is already cancelled or the token budget is exhausted.
- Reported decider tokens count toward `--max-tokens`, including failed/invalid attempts, and every executed decision call emits a privacy-safe `decision_evaluated` telemetry event surfaced under `Decisions` in `omni telemetry report`. A decider call can exceed the remaining budget; an overrun exits `4` with `max_tokens`.

---

## 5. Quota Cooldowns (All 6 Error Classes)

Inspect with `omni quota status`. Never run `omni quota reset` to bypass real rate/usage limits.

| Error Class | Circuit Scope | Default Cooldown | Notes |
|---|---|---|---|
| `quota_exhausted` | Provider (`<prov>/*`) | `1h` | Also promoted from `transient_exec_error` if parsed reset `> 5m` |
| `auth_or_binary_error` | Provider (`<prov>/*`) | `5m` (`5m * 2^(failures-1)`, cap `24h`) | Auth failures or missing CLI binary |
| `rate_limited` | Model (`<prov>/<model>`) | `1m` | Cleared on provider/model success |
| `adapter_error` | Model (`<prov>/<model>`) | `1m` | Empty/malformed output, schema mismatch; bypassed by `IgnoreAdapterCooldown` |
| `transient_exec_error` | Model (`<prov>/<model>`) | `10s` | Promoted to `quota_exhausted` if parsed reset `> 5m` |
| `contract_error` | None | None | Invalid user args/schema; never triggers cooldown |

Parsed provider reset timestamps override defaults up to a **24h cap**.

### Role Quota Reserves

Set `role_min_remaining_quota` in `models.json` by role, provider, and window. Each minimum remaining fraction must be in `(0, 1]`, for example `{"builder": {"claude": {"seven_day": 0.20}}}`.

`omni` stores reported rate-limit windows under `windows` in `quota.json`, including observations from Claude `stream-json` `rate_limit_event` frames. `omni status` and `omni quota status` show unexpired windows. During unpinned routing for a configured role, a provider is excluded with reason `quota_reserve` if an active window's remaining fraction (`1 - utilization`) is below the threshold. That window's reserve stops excluding the provider at `resets_at`. Explicit provider/model pins and unconfigured roles are unaffected.

---

## 6. Workspace Guards, Locks, Provider Sandbox & Rollback

- **Protected paths**: Applied to **all writable Git runs** (`run`, `dual`, `refine`), matching any path component: `AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.claude/**`, `.codex/**`, `.gemini/**`, `.agent*/**` (`rc=2` `protected_path_violation`).
- **Full `refine` rollback invariant**: On every unsuccessful exit (`!OK`), `refine` restores the last verified snapshot (or baseline if nothing ever passed `--verify`).
- **Advisory `Flock`**: Lock directory defaults to `OMNI_LOCK_DIR`, else `<UserCacheDir>/agent-runner/locks`. Exclusive `LOCK_EX` for `refine` and writable Git `run`/`dual`; shared `LOCK_SH` for `review` and read-only Git `dual --git-diff`.
- **Claude environment handling.** `omni` always strips `ANTHROPIC_MODEL`, `ANTHROPIC_SMALL_FAST_MODEL`, `ANTHROPIC_DEFAULT_*`, and `CLAUDE_CODE_SUBAGENT_MODEL`. With `OMNI_CLAUDE_SUBSCRIPTION_ONLY=1` (legacy `AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY=1`), it also strips `*VERTEX*`, `*BEDROCK*`, `*FOUNDRY*`, names prefixed with `AWS_`, `GOOGLE_`, `GCLOUD_`, `AZURE_`, or `CLOUD_ML_`, and the exact names `ANTHROPIC_BASE_URL` and `ANTHROPIC_AUTH_TOKEN` from the Claude child environment. Name matching is case-insensitive. Headless callers can use `claude auth login` or export `CLAUDE_CODE_OAUTH_TOKEN` or `ANTHROPIC_API_KEY` in the invoking environment. `omni` does not source shell rc files.
- **`--verify`**: Runs via `/bin/sh -c` as the invoking user with `NullStdin`, `CI=1`, `NO_COLOR=1`, `TERM=dumb`, and a filtered environment (not a security sandbox), 64 KiB stream limit (12 KiB forwarded to `self_repair`).

---

## 7. Durable `refine`-Only A/B Experiments & Telemetry

Config: `<StateDir>/experiments.json` (adjacent to `quota.json`, untouched by `models sync`, overridable via `--experiments-file` / `OMNI_EXPERIMENTS_FILE`).
- **Precedence.** `--experiment` > `OMNI_EXPERIMENT` > `experiments.json` `active` > none (`off`/`none`/`disabled` opt out).
- **Start and expiry.** `omni experiment start <id>` accepts `builder-effort-ab`, `pair-routing-ab`, or `critic-effort-ab`. Every start sets a finite expiry with `--days` in `1..90` (default `28`). `--target` defaults to `150` unique tasks per arm (`0` disables the cap). Expiry stops enrollment of new tasks and retries. Legacy zero `expires_at` remains non-expiring. `omni experiment stop` clears the active configuration.
- **Status.** `omni experiment status` prints `available_experiments`, `expired`, and `capped`. For an active config it includes `active` and ledger `state`, `days_remaining` when expiry is set (floored at zero), and `config_hash_match` when both model-config hashes are present. `capped` means all registered arms reached a positive target. `omni status` includes the same report under `experiment` when an active config exists.
- **Blind tags.** `omni runs tag <run_id|last|wf-<hex16>> --outcome <value>` appends one `human_outcome` telemetry event. The three independent dimensions are `disposition` (`shipped` or `reverted`), `correctness` (`checked_clean` or `silent_bug`), and `critic_quality` (`critic_ok` or `critic_noise`). Use only these labels, tag clean outcomes as consistently as failures, and keep experiment arms hidden until tagging is complete. Tagging requires enabled telemetry and a non-empty `workflow_id`; saved run files are untouched and `latest` is rejected.
- **Telemetry.** The local JSONL log defaults to `<StateDir>/telemetry/v1/events.jsonl` (or legacy `~/.local/share/token-ledger/telemetry/v1/events.jsonl` if present). `OMNI_TELEMETRY=off` disables logging and key creation. `omni telemetry report [--since 24h] [--experiments-dir PATH] [--json]` joins the latest `human_outcome` tag per dimension to overall and per-arm `human_outcomes` without creating workflows from tags alone. For experiment arms, retries collapse to unique tasks. The report flags `config_hash_drift` when multiple recorded config hashes occur and computes SRM from assigned task counts, including arms with assignments and no outcomes. Legacy ledgers without assignments use unique outcome task counts. SRM warns at `p < 0.01` and flags a stop at `p < 0.001`.

---

## 8. Complete Admin, Output & Parsing Contract

- **Argument parsing.** Execution flags may be interspersed before or after positionals. Everything after `--` is positional. Use `--flag=false` to turn off a boolean flag. Put admin actions such as `runs tag` and `experiment start` before their flags.
- **Cwd vs `-C`**: `-f`/`--prompt-file`, `--schema`, `-o`/`--output-file`, `--quota-file`, `--models-file`, `--experiments-file` resolve relative to parent cwd; `--context-file`, `--git-diff`, `--verify` resolve relative to `-C`.
- **Admin subcommands**:
  - `status [--quota-file PATH] [--models-file PATH] [--experiments-file PATH] [--json]`
  - `quota [status|reset] [--quota-file PATH] [--json]`
  - `models [status|sync] [--force] [--models-file PATH] [--quota-file PATH] [--json]` (`--force` applies only to `sync`)
  - `experiment [status|start <id>|stop] [--experiments-file PATH] [--quota-file PATH] [--models-file PATH] [--target N] [--days 1..90] [--salt S] [--json]`
  - `runs [list|show [run_id|last]] [--limit N] [--section all|summary|response|synthesis|results|findings|verification|claims|attempts] [--format report|json] [--json] [--quota-file PATH]`
  - `runs tag <run_id|last|wf-<hex16>> --outcome shipped|reverted|checked_clean|silent_bug|critic_ok|critic_noise [--json] [--quota-file PATH]`
  - `telemetry report [--telemetry-file PATH] [--experiments-dir PATH] [--quota-file PATH] [--since DURATION] [--json]`
  - `version`

# Omni Routing, CLI Contract & Failover Reference

Authoritative source reference for `omni`: model configuration, default provider policies, classification, scoring, failover, cooldown durations, workspace/env guards, durable experiments, and full admin/parsing behavior. For invocation recipes, `--verify` tips, and operational traps, see [recipes-and-verify.md](recipes-and-verify.md).

---

## 1. Providers & Model Config (`models.json`)

`omni` routes across three provider families (resolved from `PATH` as `claude`, `codex`, and `agy`):
- **Claude (`claude`)**: built-in default `claude-sonnet-5-5`, aliases `sonnet`/`opus`/`haiku`, and `allowed_prefixes: ["claude-"]` (any valid `claude-*` model identifier matching `^[a-z0-9][a-z0-9.-]*$` is accepted unless narrowed in `models.json`).
- **OpenAI Codex (`codex`)**: built-in default `gpt-6.2-sol`, aliases `astra`/`sol`/`terra`/`luna`, and `allowed_prefixes: ["gpt-", "o3", "o4"]`. When `--speed` is omitted, Codex defaults `service_tier="ultrafast"` on `gpt-6.2-sol` and `gpt-6.3-astra` (`--speed standard` sends `service_tier="default"`; `gpt-6.1-terra`, `gpt-6-luna`, `gpt-6-sol`, and `gpt-5.6-*` reject `ultrafast`).
- **Antigravity Gemini (`agy`)**: built-in default `gemini-4-hydrogen-medium`, aliases `hydrogen*`/`neon*`, and `allowed_prefixes: ["gemini-4-hydrogen-", "gemini-4-neon-"]`.

Models, tier defaults, `disabled_providers`, `routing_priors`, `pairing_preference`, `balance_roles`, `role_tiers`, `role_fallback_providers`, and role allowlists live in `<StateDir>/models.json` (default `<UserConfigDir>/omni/models.json`, or `~/.gemini/config/agent-runner/models.json` if that legacy directory exists; overridable via `--models-file`, `OMNI_MODELS_FILE`, `AGENT_RUNNER_MODELS_FILE`, or resolved sibling to `--quota-file`).
- `omni models status`: inspect active live configuration (authoritative over built-in defaults).
- `omni models sync [--force]`: plain `models sync` validates `models.json` and atomically writes only minimal overrides differing from built-in defaults (`{}` if none; prints effective merged config to stdout) so future default updates take effect; `--force` resets `providers`, `roles`, `tiers`, and `provider_models` to built-in defaults while preserving **`disabled_providers`, `routing_priors`, `pairing_preference`, `balance_roles`, and `role_fallback_providers`** (`Flock`-serialized). Does not touch `experiments.json`.
- `omni status`: always-JSON output showing active quota state, configured/disabled providers, `clis` binary probes (`available`, `disabled`, `path`, `version`, `hint`), tiers, resolved `models_file`, `experiments_file`, and active `experiment` progress.

---

## 2. Built-In Default Policy & Tier Matrix (Check `omni models status` for Live Overrides)

| Tier | `claude` | `codex` | `agy` (`builder` / `run` only unless `deep`) |
|---|---|---|---|
| `fast` | `claude-haiku-5-5` | `gpt-6-luna` | `gemini-4-hydrogen-low` (`hydrogen` alias → `-low`) |
| `balanced` | `claude-sonnet-5-5` | `gpt-6.2-sol` | `gemini-4-hydrogen-medium` |
| `deep` | `claude-opus-5-5` | `gpt-6.3-astra` | `gemini-4-neon-high` (`neon` alias → `-high`; **all roles** incl. `critic`, `review`, `dual`) |

- Any provider in `disabled_providers` is excluded from all tiers and roles.
- Users who only have 1 or 2 provider CLIs installed can disable unused providers in `models.json` via `"disabled_providers": ["agy"]` (for example).

---

## 3. Classification, Scoring, Tiers & Effort Precedence

### Role Allowlists
`omni route --role <role> [--author <family>] -p "<prompt>"` dry-runs classification and scoring with zero provider calls. Valid `--role`: `builder`, `critic`, `review`, `dual`, `research` (aliases: `reviewer`→`review`, `synthesis`→`dual`, `runner`→empty; any other non-empty value fails `rc=2` `contract_error`).
- `builder` (or empty), `research`: `claude`, `codex`, `agy`.
- `critic`, `review`, `dual`: `claude`, `codex` at `fast`/`balanced`; `claude`, `codex`, `agy` (`gemini-4-neon-high` or explicit `neon*`) at `deep`.

### Task Classifier (`router.Classify`)
- **Kind**: `coding` (`code`, `debug`, `implement`, `refactor`, `fix`, `wire`, `unit test`, `repository`, `function`, `package`, `method`, `struct`, `widget`); else `research` (`research`, `sources`, `investigate`, `survey`); else `reasoning` (`prove`, `reason`, `architecture`, `design`, `analyze`); else `general`.
- **Complexity**:
  - `complex`: `len(prompt) > 8000` or whole-word match for `complex`, `prove`, `distributed`, `security audit` (overrides `simple`).
  - `simple`: `len(prompt) < 300` with `summarize`, `translate`, `extract`, `simple`, `quick`, `trivial`, `typo`, `rename`; or `len(prompt) < 600` with `trivial`, `boilerplate`, `typo`, `rename`.
  - Otherwise `medium`.
- **Tier selection**:
  - `run` / `review` / `dual` / `route` with `--tier auto`: `simple`→`fast`, `medium`→`balanced`, `complex`→`deep`.
  - **`refine` auto-tier capping**: `--tier auto` caps at `balanced` (`simple`→`fast`, `medium`/`complex`→`balanced`).

### Effort Precedence & `refine` Escalation Ladder
- **Non-`refine` (`DefaultTierEffort`)** when `--effort` omitted: checks tier before model-name defaults (`fast`→`low`, `balanced`→`medium`, `deep`→`high`).
- **`refine` Builder**: `balanced` starts at `medium` on R0 `build`, R0 `self_repair`, and R1 `remediate` (`fast` starts at `low`), escalating to `high` on R2+ `remediate` and remediation `self_repair` (`deep` starts at `high`).
- **`-e X` pins BOTH Builder and Critic** (disabling escalation and effort experiments); prefer `--builder-effort` / `--critic-effort`.
- **`refine` Critic**: `--critic-tier` defaults to `auto` (`balanced`, or `deep` under `pair-routing-ab` when Claude is ineligible).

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

---

## 6. Workspace Guards, Locks, Provider Sandbox & Rollback

- **Protected paths**: Applied to **all writable Git runs** (`run`, `dual`, `refine`), matching any path component: `AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.claude/**`, `.codex/**`, `.gemini/**`, `.agent*/**` (`rc=2` `protected_path_violation`).
- **Full `refine` rollback invariant**: On every unsuccessful exit (`!OK`), `refine` restores the last verified snapshot (or baseline if nothing ever passed `--verify`).
- **Advisory `Flock`**: Lock directory defaults to `OMNI_LOCK_DIR`, else `<UserCacheDir>/agent-runner/locks`. Exclusive `LOCK_EX` for `refine` and writable Git `run`/`dual`; shared `LOCK_SH` for `review` and read-only Git `dual --git-diff`.
- **Claude environment handling**: Always strips model-override env vars (`ANTHROPIC_MODEL`, `ANTHROPIC_SMALL_FAST_MODEL`, `ANTHROPIC_DEFAULT_*`, `CLAUDE_CODE_SUBAGENT_MODEL`). Cloud-backend and proxy vars (`ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN`, `AWS_*`, `GOOGLE_*`, `*BEDROCK*`, `*VERTEX*`, `*FOUNDRY*`) pass through by default unless `OMNI_CLAUDE_SUBSCRIPTION_ONLY=1` is set.
- **`--verify`**: Runs via `/bin/sh -c` as the invoking user with `NullStdin`, `CI=1`, `NO_COLOR=1`, `TERM=dumb`, and a filtered environment (not a security sandbox), 64 KiB stream limit (12 KiB forwarded to `self_repair`).

---

## 7. Durable `refine`-Only A/B Experiments & Telemetry

Config: `<StateDir>/experiments.json` (adjacent to `quota.json`, untouched by `models sync`, overridable via `--experiments-file` / `OMNI_EXPERIMENTS_FILE`).
- **Precedence**: `--experiment` > `OMNI_EXPERIMENT` > `experiments.json` `active` > none (`off`/`none`/`disabled` opt out).
- **Registered IDs**: `builder-effort-ab`, `pair-routing-ab`, `critic-effort-ab`.
- **Telemetry**: Local-only JSONL under `<StateDir>/telemetry/v1/events.jsonl` (or legacy `~/.local/share/token-ledger/telemetry/v1/events.jsonl` if present). Disable with `OMNI_TELEMETRY=off` (also suppresses `telemetry.key` creation). Summarize with `omni telemetry report [--since 24h]`.

---

## 8. Complete Admin, Output & Parsing Contract

- **Argument parsing**: Flags may be interspersed before/after positionals; everything after `--` is positional. Boolean flags require `--flag=false`. `runs` (`list`/`show`/`tag`) and `experiment` (`status`/`start`/`stop`) require their action before flags.
- **Cwd vs `-C`**: `-f`/`--prompt-file`, `--schema`, `-o`/`--output-file`, `--quota-file`, `--models-file`, `--experiments-file` resolve relative to parent cwd; `--context-file`, `--git-diff`, `--verify` resolve relative to `-C`.
- **Admin subcommands**:
  - `status [--quota-file PATH] [--models-file PATH] [--experiments-file PATH] [--json]`
  - `quota [status|reset] [--quota-file PATH] [--json]`
  - `models [status|sync] [--models-file PATH] [--quota-file PATH] [--json]`
  - `experiment [status|start <id>|stop] [--experiments-file PATH] [--quota-file PATH] [--models-file PATH] [--target N] [--days 1..90] [--salt S] [--json]`
  - `runs [list|show [run_id|last]] [--limit N] [--section all|summary|response|synthesis|results|findings|verification|claims|attempts] [--format report|json] [--json] [--quota-file PATH]`
  - `runs tag <run_id|last|wf-<hex16>> --outcome shipped|reverted|checked_clean|silent_bug|critic_ok|critic_noise [--json] [--quota-file PATH]`
  - `telemetry report [--telemetry-file PATH] [--experiments-dir PATH] [--quota-file PATH] [--since DURATION] [--json]`
  - `version`

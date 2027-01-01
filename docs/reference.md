# Omni CLI & Architecture Reference

## Package Architecture

| Package | Responsibility |
| --- | --- |
| `cmd/omni` | CLI entrypoint, flag parsing, prompt/stdin resolution, atomic `-o` output, `quota`/`status`/`models`/`runs`/`experiment`/`telemetry` admin commands |
| `cmd/omni-eval` | Regression and benchmark harness comparing Omni builds or native AGY |
| `internal/paths` | Unified state-directory resolution (`OMNI_HOME` → legacy `~/.gemini/config/agent-runner` → `os.UserConfigDir()/omni`) and env fallbacks |
| `internal/proc` | Process-group isolation, cancellation/signal exit codes (`124`/`130`/`143`), `SIGTERM` → `SIGKILL` cleanup |
| `internal/verify` | Deterministic shell verification runner for `refine` |
| `internal/schema` | JSON schema loading/validation and structured output extraction |
| `internal/ledger` | Opt-in append-only JSONL execution/workflow event spool |
| `internal/telemetry` | Local privacy-preserving JSONL telemetry, HMAC workspace hashing, and `telemetry report` analytics |
| `internal/workspace` | Non-destructive Git working-tree snapshot and rollback (`Capture`, `Restore`, `Changes`) + per-repo advisory `Flock` |
| `internal/quota` | Persistent quota/cooldown circuit-breaker ledger and error classification |
| `internal/provider` | Provider CLI adapters (`claude`, `codex`, `agy` resolved via `PATH`) and token-usage parsing |
| `internal/router` | Task classification, model-tier resolution, `disabled_providers`, and orthogonal family routing |
| `internal/runner` | Orchestration for `run`, `review`, `refine`, `dual`, `research`, failover, and workspace guards |
| `internal/runs` | Best-effort persisted run envelopes (capped at 50) and report formatting |
| `internal/experiment` | Durable `refine`-only A/B experiment config, assignment, and ledgers |

## Subcommands

```sh
omni <command> [options] [prompt]
```

- `run` — Route and execute a prompt with automatic cross-provider failover (`--role` supported).
- `claude`, `codex`, `agy` — Prefer the named provider with failover unless `--no-fallback` is set.
- `review` — Read-only review with one or two orthogonal provider families.
- `refine` — Build, verify (`--verify`), and remediate with an orthogonal critic.
- `research` — Web research with grounded primary discovery, surgical cross-family verification (skip with `--no-audit`), and deterministic Go assembly/source canonicalization.
- `dual` — Execute with two providers concurrently (read-only) or serially (write), with optional `--synthesize`.
- `route` — Show task classification and ranked candidates (`--role`, `--author`).
- `quota` — Show or reset persistent quota state (`status|reset`).
- `status` — Always-JSON report of active quota state, model configuration, `clis` binary/version probes, and experiment status (`--json` controls error formatting only). Each provider entry under `clis` reports `available` (`bool`), `disabled` (`bool`, when listed in `disabled_providers`, skipping probe execution), `path` (resolved via `exec.LookPath`; only the built-in `claude`, `codex`, and `agy` CLIs are looked up or executed, and other active names report an unknown-provider `hint`), `version` (bounded 2s `--version` slug), and `hint` (install/remediation guidance when unavailable; missing CLIs do not cause a non-zero exit).
- `models` — Show or sync active model configuration (`status|sync`).
- `runs` — List, inspect, or blind-tag saved execution runs (`list|show|tag`). `omni runs tag <run_id|last|wf-<hex16>> --outcome shipped|reverted|checked_clean|silent_bug|critic_ok|critic_noise [--json] [--quota-file PATH]` emits a privacy-safe `human_outcome` telemetry event without disclosing experiment arms or modifying saved run files (requires telemetry to be enabled and the saved run to have a valid `wf-<hex16>` `workflow_id`).
- `experiment` — Manage durable `refine`-only A/B experiments (`status|start|stop`). `start` enforces a finite `--days` expiry in `1..90` (default `28`), and expired experiments stop enrolling both new tasks and retries (legacy `experiments.json` files with zero `expires_at` remain non-expiring unless stopped/restarted).
- `telemetry` — Summarize local telemetry (`report [--since 24h]`), joining `human_outcome` tags (latest per dimension) to overall and per-arm experiment summaries without creating phantom unfinished workflows, and computing experiment SRM from assigned task counts.
- `version` / `--version` / `-version` — Print `omni <version>`.

## Prompt & Output Rules

- **Prompt sources:** Pass inline via `-p`/`--prompt`, from a file via `-f`/`--prompt-file` (`-` for stdin), or as positional arguments (after `--` if flag-like). Missing prompt or `-` reads stdin. Combining prompt sources exits `2` (`contract_error`); empty redirected stdin does not conflict with `-f` or positional arguments.
- **Output & `--output-file` (`-o`):** JSON envelopes are enabled by default for `review`, `refine`, `dual`, `research`, `route`, `quota`, `status`, and `models`. For `run`, `claude`, `codex`, and `agy`, enable them with `--json`. Execution commands accept `-o` and publish files using a temporary file and atomic rename.
- **Formats:** All execution commands except `route` support `--format auto|report|json|summary`. With `-o` and JSON enabled, the file receives the full JSON envelope while stdout prints a compact summary (`auto`/`summary`) or human-readable report (`report`).

## Flags

- **Common flags:** `--json`, `--provider`, `-m`/`--model`, `--tier` (`auto`, `fast`, `balanced`, `deep`), `-e`/`--effort` (`low`, `medium`, `high`, `xhigh`, `max`), `-s`/`--sandbox` (`read-only` default; `workspace-write` default on `refine`; `danger-full-access`), `--strict-sandbox`, `--no-fallback`, `-C`/`--cwd`, `--schema`, `--quota-file`, `--models-file`, `--experiments-file`, `--experiment`, `--caller`, `-t`/`--timeout` (`30m0s` default, `0` disables), `-f`/`--prompt-file`, `-p`/`--prompt`, `-o`/`--output-file`, `--context-file` (repeatable), `--git-diff`, `-w`/`--web-search` (`live`, `cached`, `disabled`), `--max-tokens` (`0` disables), `--phase-timeout` (`10m0s` default on `refine`, `5m0s` on `research`, `0` otherwise), `--progress` (`none` or `ndjson` on stderr), `--speed` (`standard`, `fast`, `ultrafast`).
- **`refine`-only flags:** `--verify` (repeatable), `-r`/`--max-rounds`/`--max-iterations` (default `2`), `--critic-model`, `--critic-tier` (default `auto`; valid: `auto`, `fast`, `balanced`, `deep`), `--builder-effort`, `--critic-effort`.
- **`review` flags:** `--dual`, `--author`, `--git-diff-base <ref>`.
- **`review` & `refine` shared flags:** `--min-severity` (`critical`, `high`, `medium`, `low`, `nit`; default `medium`).
- **`research` flags:** `--no-audit`.
- **`dual` flags:** `--synthesize`.
- **`route` flags:** `--role`, `--author`.

## Routing, Effort & Quota

- **Models & `disabled_providers`:** `omni models status` reads `models.json`. `disabled_providers` excludes named providers from all tiers, roles, routing, and `omni status` CLI probing—allowing 1-provider or 2-family setups without editing Go code (see [`examples/README.md`](../examples/README.md) for [`models.json`](../examples/models.json), [`models-single-provider.json`](../examples/models-single-provider.json), [`models-full.json`](../examples/models-full.json), [`experiments.json`](../examples/experiments.json), and [`quota.json`](../examples/quota.json)). `omni models sync` writes only minimal overrides differing from built-in defaults (`{}` when none). `omni models sync --force` resets `providers`, `roles`, `tiers`, and `provider_models` while preserving `disabled_providers`, `routing_priors`, `pairing_preference`, `balance_roles`, `role_fallback_providers`, `role_min_remaining_quota`, and `decision_model`.
- **Role quota reserves (`role_min_remaining_quota` & `quota.json` `windows`):** `models.json` accepts `role_min_remaining_quota` (`role -> provider -> window -> min_remaining` in `(0, 1]`, e.g. `{"builder": {"claude": {"seven_day": 0.20}}}`). When a provider reports active rate-limit window utilization (such as Claude `stream-json` `rate_limit_event` frames), `omni` persists unexpired windows under `windows` in `quota.json` (surfaced by `omni status` and `omni quota status`). During unpinned routing for a configured role, any provider whose remaining window fraction (`1 - utilization`) is below the threshold before `resets_at` is excluded with reason `quota_reserve` and automatically re-enters rotation once `resets_at` passes; explicit provider/model pins and unconfigured roles are unaffected.
- **Tier-aware effort, `role_tiers` thinking levels & `refine` escalation:** Default effort follows `--tier` (`fast` → `low`, `balanced` → `medium`, `deep` → `high`), except when an unpinned model resolved from `role_tiers` carries an explicit thinking-level suffix (`-low`, `-medium`, `-high`, `-xhigh`), which takes precedence over generic tier defaults (while explicit `-e` / `--builder-effort` / `--critic-effort` still override). In `refine`, `balanced` Builder starts at `medium` on Round 0 `build` and Round 1 `remediate` (`fast` starts at `low`, `deep` starts at `high`, or the configured `role_tiers.builder` suffix when present), escalating to at least `high` on every `self_repair` (including Round 0) and Round 2+ `remediate` without lowering a stronger configured suffix. An unsuffixed `balanced` Critic defaults to `medium` (`fast` stays `low`, `deep` is `high`).
- **Workspace locking:** `refine` and writable Git `run`/`dual` acquire an exclusive per-repo `Flock` (`LOCK_EX`) across the full lifecycle including rollback; `review` and read-only Git `dual --git-diff` acquire a shared lock (`LOCK_SH`).
- **Optional `decision_model` and `OMNI_DECISION_MODEL`** enable semantic finding deduplication in `review --dual` and inter-round stall detection in `refine`. Decisions are off by default. Setting `OMNI_DECISION_MODEL` to `1`, `true`, `on`, or `auto` enables the configured order, which defaults to `codex/gpt-6-luna` followed by `claude/claude-haiku-5-5`. Use `0`, `false`, `off`, or `none` to disable decisions, or pin a `<provider>` or `<provider>/<model>`. Failed or timed-out calls advance to the next eligible provider or the deterministic fallback. `omni models sync --force` preserves `decision_model`.
- Set `OMNI_DECISION_MODEL=vertex` or include `"vertex"` in an enabled `decision_model.providers` list to send decision evidence to Gemini Decision 2 on Vertex AI. The global endpoint resolves the GCP project in order: `decision_model.vertex_project`, then `VERTEX_DECISION_PROJECT`, then `GOOGLE_CLOUD_PROJECT`, then `GCLOUD_PROJECT` (failing open with a config error if none is set). Authentication uses direct non-proxied GCE metadata or `gcloud auth print-access-token`. Vertex defaults to a three-second timeout when `decision_model.timeout_seconds` is unset or zero, and honors positive `timeout_seconds` across all Vertex decision calls.
- The Vertex decision model sends bounded prompt, diff, finding, and output excerpts to Vertex AI. During `refine` stall detection, it also sends full `--verify` command strings. Do not embed secrets or tokens inline in `--verify` commands.
- With Vertex enabled, `classify_semantic` can classify task kind, complexity, and risk. It only escalates: complexity is never lowered, and `refine` and `review` never change the task kind. Non-simple high-risk `refine` tasks (`risk_tier == "high"` at confidence ≥ 0.75 and `complexity != "simple"`) use the deep critic tier when both critic tier and model are unpinned.
- After each `refine` build or remediation, `assess_diff` reviews the diff (up to 96 KiB, 8 KiB per file) before the critic runs. Signals scoring ≥ 0.80 are passed to the critic as advisory `<DiffFocusSignals>` keys. Risk signals (auth/security, concurrency, persistence/rollback, error recovery/resources) also escalate an unpinned `balanced` critic to `deep` for the rest of the run, within the same critic family once one has reviewed; if no deep critic is routable, the critic is unchanged and a warning is recorded. Public-contract, weakened-test, and untested-branch signals are focus-only.
- Vertex can also detect short non-answers in phases that reject degraded output (excluding `refine` `self_repair`), and assess the materiality of research audits. These checks use bounded prompt, diff, or output excerpts, count reported usage (including failed/invalid responses) toward the token budget, emit privacy-safe `decision_evaluated` telemetry events surfaced under `Decisions` in `omni telemetry report`, and fall back to deterministic behavior on failure.
- Project overrides accept a GCP project ID, project number, or legacy domain-scoped project ID without whitespace. The project ID must begin with a lowercase letter, including after the colon in a domain-scoped ID. The process caches successful `gcloud` tokens and metadata unavailability for five minutes. An HTTP 401 evicts the rejected token from the cache.
- `assess_diff` is skipped for an empty diff. Audit classification requires confidence of at least 0.70, with at least 0.80 required to suppress audit prose as a clean pass.

## Speed Tiers & Model Validation

- **`--speed` (`standard`, `fast`, `ultrafast`):**
  - **Codex (`internal/provider/codex.go`):** When `--speed` is omitted (`""`), Codex automatically sets `-c service_tier="ultrafast"` for `gpt-6.2-sol` and `gpt-6.3-astra`. Passing `--speed standard` overrides this with `-c service_tier="default"`. Models `gpt-6.1-terra`, `gpt-6-luna`, `gpt-6-sol`, and `gpt-5.6-*` reject `--speed ultrafast` with a contract error (exit `2`). `--speed fast` passes `-c service_tier="fast"`.
  - **Claude & AGY:** Accept omitted or `--speed standard`; `--speed fast` and `--speed ultrafast` return a contract error (exit `2`).
- **Claude `claude-*` prefix validation (`internal/provider/models.go`, `claude.go`):** Built-in defaults configure Claude with `default_model: "claude-sonnet-5-6"`, shorthand aliases (`sonnet`, `opus`, `haiku`), and `allowed_prefixes: ["claude-"]` (instead of an exact allowlist). Any valid `claude-*` identifier matching `^[a-z0-9][a-z0-9.-]*$` is accepted unless narrowed in `models.json`; error messages are derived from the active allowlist (e.g., `only claude-* models are allowed`). `approvedUsageModel` audits `modelUsage` keys against the active allowlist/prefixes, stripping one optional trailing `-YYYYMMDD` date suffix. Existing `models.json` files that restrict `allowed_models` to Claude 5.5 models while inheriting the default `balanced`/`deep` tiers still load (and pass `omni models sync`), but model validation rejects the inherited `claude-sonnet-5-6` / `claude-opus-5-6` selections when a workflow tries to use them. To avoid runtime rejection, either add those 5.6 models to `allowed_models` (or switch to `allowed_prefixes: ["claude-"]`) or explicitly pin 5.5 in `tiers`, `default_model`, and `aliases`.

## CLI Adapter Contracts & Tested Upstream Behavior

Omni shells out to installed provider CLIs resolved on `PATH`. Live upstream CLI binaries vary by user installation and are not bundled with `omni`; run `omni status` to inspect resolved paths and live `--version` slugs for your environment. The `internal/provider` offline contract test suite validates adapter argument construction, output parsing, usage accounting, and error classification against recorded synthetic stdout/stderr fixtures:

- **Claude (`claude`, `internal/provider/claude.go`):**
  - **Command:** `claude -p --output-format stream-json --model <model> --disable-slash-commands --setting-sources "" --no-session-persistence --strict-mcp-config --verbose` plus `--effort` (when set), `--system-prompt` (when `SystemPrompt` is set), sandbox/tool flags (`--permission-prompts none`, `--permission-mode plan|acceptEdits`, `--tools` / `--allowedTools`, or `--dangerously-skip-permissions` for `danger-full-access`), and `--json-schema <raw>` (when `<= 64 KiB`; larger schemas are appended to the stdin prompt). Prompt is sent on stdin.
  - **Output contract:** NDJSON `stream-json` on stdout: captures `rate_limit_event` window utilization/resets (`unifiedWindows` or top-level `rateLimitType` fallback) and decodes the final `"type": "result"` line via `decodeEnvelope` (`result`/`response`, `session_id`/`conversation_id`, `is_error`, `error`, `errors`, `total_cost_usd`, `structured_output`, `usage`, `modelUsage`), falling back to single-object JSON envelopes for compatibility. Requires non-empty `modelUsage` entries passing `approvedUsageModel`.
  - **Env scrubbing.** Omni always strips `ANTHROPIC_MODEL`, `ANTHROPIC_SMALL_FAST_MODEL`, `ANTHROPIC_DEFAULT_*`, and `CLAUDE_CODE_SUBAGENT_MODEL`. `OMNI_CLAUDE_SUBSCRIPTION_ONLY=1` also strips the cloud-backend and proxy variables listed under [Cloud Backends & GCP Setup](#cloud-backends--gcp-setup).
- **OpenAI Codex (`codex`, `internal/provider/codex.go`):**
  - **Command:** `codex exec --ephemeral --skip-git-repo-check --ignore-user-config --ignore-rules --json --color never -o <temp_response_file> --model <model>`, plus `-C <abs_dir>`, `-c web_search="..."`, `-c service_tier="..."`, `-c model_reasoning_effort="..."` (`max` maps to `xhigh`), `--sandbox <policy>`, `--output-schema <path>`, `--disable <feature>` flags in `NoFileTools` mode, and trailing `-` stdin sentinel. Prompt is sent on stdin.
  - **Output contract:** JSONL lifecycle events on stdout (`thread.started`, `turn.completed`, `turn.failed`, `error` — item events are ignored so generated text cannot forge metadata) paired with final response text read from the `-o` response file. If stdout contains no JSONL lifecycle events, falls back to `ParseCodexStderr` (`session id:` / `tokens used`) and `ParseCodexTokenUsage` (`token_count` JSONL on stderr).
- **Antigravity Gemini (`agy`, `internal/provider/agy.go`):**
  - **Command:** `agy --output-format <json|stream-json> --model <model>`, adding `--input-format stream-json` when `len(prompt) > 64 KiB` (to stay below Linux single-argv limits), `--effort` (when the canonical model lacks an effort suffix), sandbox/permission flags (`--mode plan --sandbox` and `--settings` for `NoFileTools`; `--disable-slash-commands --sandbox --mode auto` for `workspace-write`; `--disable-slash-commands --dangerously-skip-permissions` for `danger-full-access`), `--json-schema <path>`, and `-p <prompt>` (or `-p ""` when streaming). Rejects `--web-search disabled`.
  - **Output contract:** Single JSON object (`decodeEnvelope`) for prompts `<= 64 KiB`; `stream-json` sends `{"event":"user","message":{"content":[{"type":"text","text":...}]}}` on stdin and extracts the last `{"event":"result","result":...}` envelope on stdout for `decodeEnvelope`.

## Cloud Backends & GCP Setup

Core `omni` has zero external Go module or cloud-SDK dependencies and defaults to invoking installed local provider CLIs on `PATH`.

- **Opt-in Vertex AI Decisions API (`internal/decision2`):** Off by default; active only when opting into `OMNI_DECISION_MODEL=vertex`, including `"vertex"` in an enabled `decision_model.providers` list, or running `omni-eval -semantic-judge`. Makes direct HTTPS calls to `aiplatform.googleapis.com`. Core `omni` resolves the GCP project in order (`decision_model.vertex_project` → `VERTEX_DECISION_PROJECT` → `GOOGLE_CLOUD_PROJECT` → `GCLOUD_PROJECT`), whereas `omni-eval -semantic-judge` does not read `models.json` and resolves only `VERTEX_DECISION_PROJECT` → `GOOGLE_CLOUD_PROJECT` → `GCLOUD_PROJECT` (falling back to deterministic grading if unset). Both require `aiplatform.googleapis.com` enabled on the target project and authenticate via direct (non-proxied) GCE metadata or `gcloud auth print-access-token` (not `GOOGLE_APPLICATION_CREDENTIALS` JSON key files directly).

- **Claude Code on Google Cloud Vertex AI (`CLAUDE_CODE_USE_VERTEX=1`):**
  - **One-time project setup.** Enable billing on the project. Use an identity with `serviceusage.services.enable` (for example, through `roles/serviceusage.serviceUsageAdmin`) to enable `aiplatform.googleapis.com` with `gcloud services enable aiplatform.googleapis.com --project YOUR_PROJECT_ID`. Activating Anthropic Claude partner models in Vertex AI Model Garden requires `roles/consumerprocurement.entitlementManager` or equivalent permissions. Any organization policy restricting service usage must allow the Cloud Commerce Consumer Procurement API (`cloudcommerceconsumerprocurement.googleapis.com`). See [Google Cloud's partner model setup](https://docs.cloud.google.com/gemini/platform/models/partner-models/use-partner-models).
  - **Runtime inference.** Set `ANTHROPIC_VERTEX_PROJECT_ID` to the project ID and set `CLOUD_ML_REGION` explicitly to a region that serves the enabled Claude model. Claude Code defaults to `us-east5` if it is omitted. Configure Application Default Credentials (ADC) via `gcloud auth application-default login` or `GOOGLE_APPLICATION_CREDENTIALS`. Grant the ADC principal `roles/aiplatform.user` on the Vertex project, which includes `aiplatform.endpoints.predict`. See [Claude Code's Vertex AI setup](https://code.claude.com/docs/en/google-vertex-ai).
  - **Env pass-through and scrubbing (`internal/provider/claude.go`, `internal/provider/provider.go`).** By default, Omni passes `CLAUDE_CODE_USE_VERTEX`, `ANTHROPIC_VERTEX_PROJECT_ID`, `CLOUD_ML_REGION`, `GOOGLE_*`, `GCLOUD_*`, and `CLOUD_ML_*` through to `claude`, including under `ScrubResearchEnv` when `CLAUDE_CODE_USE_VERTEX` is `1`, `true`, or `yes`. With `OMNI_CLAUDE_SUBSCRIPTION_ONLY=1` (or `AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY=1`), Omni strips variables whose names contain `VERTEX`, `BEDROCK`, or `FOUNDRY`, variables with prefixes `AWS_`, `GOOGLE_`, `GCLOUD_`, `AZURE_`, or `CLOUD_ML_`, and `ANTHROPIC_BASE_URL` and `ANTHROPIC_AUTH_TOKEN` from the `claude` child environment. Name matching is case-insensitive.
- **Sibling optional Claude backends:**
  - **AWS Bedrock:** `CLAUDE_CODE_USE_BEDROCK=1` with `AWS_*` variables (passed through by default; stripped when `OMNI_CLAUDE_SUBSCRIPTION_ONLY=1`).
  - **Azure AI Foundry:** `CLAUDE_CODE_USE_FOUNDRY=1` with `AZURE_*` variables (passed through by default; stripped when `OMNI_CLAUDE_SUBSCRIPTION_ONLY=1`).
- **`omni research` URL resolution (`internal/router/policy.go`, `internal/runner/research_urls.go`).** The router prefers `agy` for native Google Search grounding (while `codex` and `claude` use their own native web search tools), which emits `https://vertexaisearch.cloud.google.com/grounding-api-redirect/...` links during research discovery. Omni does not call Vertex AI Search / Discovery Engine APIs directly; `internal/runner/research_urls.go` resolves those links deterministically via plain outbound HTTPS `HEAD`/`GET` requests without a GCP project, ADC, or enabled GCP APIs.
- **`agy` authentication.** Standard `agy` sign-in requires no Omni-managed GCP project or API setup. Cloud-backed modes such as `AGY_ADC_AUTH=true` have their own GCP project and API prerequisites managed by `agy`. `ScrubResearchEnv` preserves `GOOGLE_*`, `GEMINI_*`, `AGY_*`, and `ANTIGRAVITY_*` for `agy`.

## Environment Variables & Eval Canary

- `omni-eval` semantic judging is opt-in and disabled by default. Enable it by setting `OMNI_EVAL_SEMANTIC_JUDGE` to `1`, `true`, `yes`, or `on` (case-insensitive, with surrounding whitespace ignored). An explicit `-semantic-judge=true` or `-semantic-judge=false` overrides the environment. Semantic judging sends T3 defect metadata (IDs, file names, keywords, and descriptions) and truncated eligible findings to Vertex AI. It also sends T5 task prompts, reports, and full checklist criteria, including `must_match` and `must_not_match` patterns.
- **Primary & legacy state variables:** `OMNI_HOME` (`AGENT_RUNNER_HOME`), `OMNI_MODELS_FILE` (`AGENT_RUNNER_MODELS_FILE`), `OMNI_EXPERIMENTS_FILE` (`AGENT_RUNNER_EXPERIMENTS_FILE`), `OMNI_RUNS_DIR` (`AGENT_RUNNER_RUNS_DIR`), `OMNI_LOCK_DIR`, `OMNI_EXPERIMENT`, `OMNI_DECISION_MODEL`, `VERTEX_DECISION_PROJECT` (with `GOOGLE_CLOUD_PROJECT` / `GCLOUD_PROJECT` fallbacks), `OMNI_TELEMETRY` (`AGENT_RUNNER_TELEMETRY`), `OMNI_TELEMETRY_PATH`, `OMNI_TELEMETRY_KEY_PATH`, `OMNI_CLAUDE_SUBSCRIPTION_ONLY` (`AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY`), `OMNI_CALLER`, `TOKEN_LEDGER_EVENTS_PATH`, and `TOKEN_LEDGER_DISABLE`.
- **`OMNI_EVAL_CANARY` (fallback `AGENT_RUNNER_EVAL_CANARY`):** Opt-in eval-harness invocation canary path, disabled by default. Used by `omni-eval` (`vs-native` mode) to append telemetry/canary lines (`BLOCKED_MAIN: ...`) when `omni` is invoked, allowing the harness to detect unintended nested `omni` calls. Only **absolute paths** (`filepath.IsAbs`) are accepted (relative paths are ignored), and the file is opened with `O_WRONLY|O_CREATE|O_APPEND|O_NOFOLLOW` (`0600`) so symlink targets are refused.

## Exit Codes & JSON Envelopes

| Exit | `stop_reason` | Meaning |
|:---:|---|---|
| `0` | `ok`, `converged` | Success (inspect `degraded`, `rollback_failed`, and `warnings` independently). |
| `1` | `provider_error` | Provider failed after allowed failover; `refine` restores last verified snapshot/baseline. |
| `2` | `contract_error`, `rollback_failed`, `critic_mutation`, `protected_path_violation` | Invalid flags/schema, guard violation, or rollback failure. |
| `3` | `verify_failed` | `refine` `--verify` failed; restores prior verified snapshot (or baseline on R0). |
| `4` | `unresolved_findings`, `max_rounds`, `max_tokens` | Findings-gated `review` completion, `refine` round cap reached (verified unconverged edits remain), or token budget exceeded. |
| `5` | `no_orthogonal_provider` | No eligible provider available (disabled or in cooldown). |
| `124` / `130` / `143` | `timeout`, `cancelled`, `rollback_failed` | Timeout / SIGINT / SIGTERM. `Run` and `Dual` preserve `rollback_failed: true` with `124`/`130`/`143`; `Review` and `Refine` normalize `rollback_failed` to exit `2`. |

## Workspace Snapshot Guard & Rollback Safety

- `GuardWorkspace` is enabled automatically for `review` (inside a Git repo) and `refine` critic passes. Any mutation inside `--cwd` triggers `critic_mutation` (exit `2`) and restores the temporary Git index snapshot without mutating the user's Git index.
- Write-mode runs inside a supported Git working tree enforce `protected_path_violation` checks (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`, `.claude/**`, `.codex/**`, `.gemini/**`, `.agent*/**` at any path depth) and roll back partial edits on failure, cancellation, or guard violations.
- Snapshots cover tracked files, ordinary untracked files, and ignored protected policy files within `--cwd` (excluding ordinary ignored artifacts and `.git` metadata).

## Known Limitations

- Linux and macOS only (Windows is unsupported due to POSIX process-group and `flock` primitives).
- Concurrent read-only `dual` branches share the outer context and do not cross-cancel an in-flight sibling when one branch's `Progress` callback fails.
- Write-mode and `GuardWorkspace` snapshots assume exclusive `--cwd` access during an attempt.
- Workspace snapshots and `--git-diff` support standard Git repositories and linked worktrees, and reject submodules or nested `.git` directories inside `--cwd`.

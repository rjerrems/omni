<p align="center">
  <img src="docs/assets/banner.jpg" alt="Omni — Build. Verify. Critique. Pure Go, zero-dependency multi-model coding CLI" width="100%">
</p>

<p align="center">
  <a href="https://github.com/rjerrems/omni/actions/workflows/ci.yml"><img src="https://github.com/rjerrems/omni/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI"></a>
  <a href="https://pkg.go.dev/github.com/rjerrems/omni"><img src="https://pkg.go.dev/badge/github.com/rjerrems/omni.svg" alt="Go Reference"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/rjerrems/omni" alt="Go Version"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-Apache_2.0-blue.svg" alt="License: Apache 2.0"></a>
  <img src="https://img.shields.io/badge/dependencies-0_external-brightgreen" alt="Zero External Dependencies">
  <img src="https://img.shields.io/badge/platform-Linux%20%7C%20macOS-lightgrey" alt="Platforms: Linux | macOS">
</p>

# Omni

A zero-dependency Go CLI and companion agent skill for **Claude**, **OpenAI Codex**, and **Antigravity (`agy`)**.

> **Designed for coding agents, not humans:** `omni` is a machine-first orchestration CLI meant to be invoked autonomously by a host coding agent (such as Antigravity, Claude Code, Codex, or any Agent Skills harness), not typed directly by a human as a day-to-day interactive tool.
>
> **CLI + Skill are designed to be used together:** Install both the `omni` binary and the companion skill ([`plugins/omni/skills/omni/SKILL.md`](plugins/omni/skills/omni/SKILL.md)).
> - **The CLI (`omni`)** enforces deterministic execution contracts: cross-family routing, persistent quota/cooldown circuit breakers, non-destructive Git workspace snapshots and rollback, advisory per-repo locking, `--verify` loops, structured envelopes, and local telemetry/outcome tagging.
> - **The skill (`SKILL.md`)** is the host agent's operating manual: how to select workflows and tiers, fence task scopes, interpret exit codes and worktree state, recover from failures, and tag blind outcomes (`omni runs tag`) from your natural-language responses and confirmed actions.

Omni routes prompts across independent model families with persistent quota/cooldown circuit breakers, non-destructive Git workspace snapshots and rollback, deterministic `--verify` loops, and cross-family adversarial review.

- **Pure Go 1.24 standard library** — zero external Go module or cloud-SDK dependencies; core `omni` defaults to local provider CLIs on `PATH`, and direct HTTPS calls to Google Cloud Vertex AI (`aiplatform.googleapis.com`) occur only when opting into the Vertex decision model (`OMNI_DECISION_MODEL=vertex` / `decision_model.providers`) or `omni-eval -semantic-judge`.
- **Platforms:** Linux and macOS (Windows is not supported).

## Key Workflows

- **`omni refine`** — Iterative build → verify (`--verify`) → orthogonal critic → remediate loop inside a Git repository, with automatic snapshot rollback on failure, timeout, or protected-path violations.
- **`omni review`** — Read-only single or `--dual` cross-family code review over `--git-diff` or `--git-diff-base <ref>` with severity gating (`--min-severity`).
- **`omni dual`** — Run two independent model families in parallel (read-only) or serially (write), with optional 3rd-family `--synthesize`.
- **`omni research`** — Grounded live-web primary discovery + strictly orthogonal verification audit + deterministic Go assembly and canonical source deduplication.
- **`omni run`** (and `claude`, `codex`, `agy`) — Single-prompt execution with automatic cross-provider failover, optional JSON `--schema` validation, and `--max-tokens` spend caps.

## Quickstart

### 1. Prerequisites

- Go 1.24+ (if building from source)
- Git
- One or more supported provider CLIs installed and authenticated on your `PATH`:
  - `claude` (Claude Code CLI — supports subscription login, `ANTHROPIC_API_KEY`, Bedrock, Vertex, Foundry, or custom `ANTHROPIC_BASE_URL`). Note: `omni` does not scrape shell rc files such as `~/.bashrc`, so headless or non-interactive callers should authenticate via `claude auth login` or export `CLAUDE_CODE_OAUTH_TOKEN` / `ANTHROPIC_API_KEY` in the session environment.
  - `codex` (OpenAI Codex CLI)
  - `agy` (Antigravity CLI)

### 2. Install the CLI and Companion Skill

Install **both** the `omni` binary and its companion skill/plugin so your host coding agent knows how to drive it:

1. **Install the `omni` binary on your `PATH`:**

   ```sh
   go install github.com/rjerrems/omni/cmd/omni@latest
   ```

   Or build from source:

   ```sh
   git clone https://github.com/rjerrems/omni.git
   cd omni
   make install             # installs omni and omni-eval to ~/.local/bin
   # Or override destination:
   make install BINDIR=/usr/local/bin
   ```

2. **Install the companion skill / plugin:**

   - **Antigravity:** From a local checkout, install the plugin bundle (`plugin.json` + `rules/AGENTS.md` + `skills/omni/SKILL.md` + `references/`) into `$(AGY_PLUGIN_DIR)` (default `~/.gemini/config/plugins/omni`):

     ```sh
     make install-plugin
     ```

   - **Other Agent Skills harnesses (Claude Code, Codex, etc.):** Load [`plugins/omni/skills/omni/SKILL.md`](plugins/omni/skills/omni/SKILL.md) (and its sibling `references/` directory) in your harness's skills configuration. See [`plugins/omni/README.md`](plugins/omni/README.md) for details and an optional always-on rule snippet.

### 3. Verify Local Setup

```sh
omni version
omni status
omni models status
omni route --role builder --tier balanced -p "add unit tests for parser"
```

If you only use a subset of providers (for example, `claude` and `codex` without `agy`), disable the unused ones in `<StateDir>/models.json` via `disabled_providers`:

```json
{
  "disabled_providers": ["agy"]
}
```

The [example index](examples/README.md) includes a [Claude and Codex starter](examples/models.json) with `agy` disabled, a [single-provider starter](examples/models-single-provider.json), and a [full schema reference](examples/models-full.json). Copy a model config to `<StateDir>/models.json` to customize active providers. See the [state directory resolution order](#configuration--environment-variables). To inspect the full example directly, run `omni models status --models-file examples/models-full.json`. `omni status` reports resolved CLI paths, `--version` slugs, and missing-CLI hints under `clis`, while skipping probes for `disabled_providers`.

### 4. Drive `omni` Through Your Coding Agent

In normal use, you prompt your host coding agent (for example, with `/omni ...` in Antigravity or via the opt-in always-on rule in [`plugins/omni/README.md`](plugins/omni/README.md#opting-into-always-on-orchestration)), and the agent reads `SKILL.md` to construct, run, and recover `omni` invocations autonomously. It also records blind outcomes for you: say "tested it, works great — commit it" and it runs `omni runs tag` for that `Run ID` (tagging `checked_clean` immediately and `shipped` once the commit succeeds), with no command to copy and paste (it never self-grades without your signal).

The direct CLI commands below illustrate what the agent invokes under the hood (`omni run` and `omni review` are safe read-only manual smoke tests; `omni refine` is a write-capable example—use a disposable Git checkout if running it manually):

```sh
# Read-only smoke test: single prompt with failover
omni run --format report -p "Explain Go's sync.Once semantics."

# Read-only smoke test: cross-family review of uncommitted Git changes
omni review -C /path/to/repo --git-diff --format report -p "Review for correctness and edge cases."

# Write-capable example (modifies the target worktree; use a disposable Git checkout if testing manually):
# build + verify + orthogonal critic loop
omni refine -C /path/to/disposable-repo \
  --verify "gofmt -w ./pkg && go vet ./pkg/... && go test -race ./pkg/..." \
  --format report -p "Implement rate limiter backoff with table-driven tests."
```

**Codex `--speed` default:** When `--speed` is omitted, the `codex` adapter defaults `service_tier="ultrafast"` on `gpt-6.2-sol` and `gpt-6.3-astra`. Pass `--speed standard` to override with `service_tier="default"` (see [docs/reference.md](docs/reference.md#speed-tiers--model-validation) for per-model support).

## Cloud Backends & GCP Setup

Core `omni` has **zero external Go module or cloud-SDK dependencies** and defaults to local provider CLIs on `PATH`. Direct HTTPS calls to Google Cloud Vertex AI (`aiplatform.googleapis.com`) by `omni` or `omni-eval` occur only when opting into the Vertex decision model (`OMNI_DECISION_MODEL=vertex` / `decision_model.providers`) or `omni-eval -semantic-judge`. Separately, you can configure a provider CLI (such as `claude`) to route its own model requests through a cloud backend:

- **Vertex AI Decisions (`OMNI_DECISION_MODEL=vertex` / `omni-eval -semantic-judge`):** Opt-in and disabled by default. Core `omni` resolves the target GCP project in order (`decision_model.vertex_project`, `VERTEX_DECISION_PROJECT`, `GOOGLE_CLOUD_PROJECT`, `GCLOUD_PROJECT`); `omni-eval -semantic-judge` does not read `models.json` and resolves only `VERTEX_DECISION_PROJECT`, `GOOGLE_CLOUD_PROJECT`, and `GCLOUD_PROJECT` in that order. Both require `aiplatform.googleapis.com` enabled on that project and authenticate via direct (non-proxied) GCE metadata or `gcloud auth print-access-token`.

- **Claude Code on Google Cloud Vertex AI (`CLAUDE_CODE_USE_VERTEX=1`):**
  - **One-time project setup.** Enable billing and use an identity with Service Usage permission `serviceusage.services.enable` to enable the Vertex AI API:
    ```sh
    gcloud services enable aiplatform.googleapis.com --project YOUR_PROJECT_ID
    ```
    Activate the desired Anthropic Claude partner models in Vertex AI Model Garden. The identity doing the activation needs `roles/consumerprocurement.entitlementManager` or equivalent permissions, and any organization policy restricting service usage must allow the Cloud Commerce Consumer Procurement API (`cloudcommerceconsumerprocurement.googleapis.com`).
  - **Runtime inference.** Set `ANTHROPIC_VERTEX_PROJECT_ID` to the project ID. Set `CLOUD_ML_REGION` explicitly to a region that serves the enabled Claude model. Claude Code defaults to `us-east5` if it is omitted. Configure Application Default Credentials (ADC) via `gcloud auth application-default login` or `GOOGLE_APPLICATION_CREDENTIALS`. Grant the ADC principal `roles/aiplatform.user` on the Vertex project for `aiplatform.endpoints.predict`.
- **Claude backend environment variables.** Omni passes through settings for Vertex AI, AWS Bedrock (`CLAUDE_CODE_USE_BEDROCK=1`), and Azure AI Foundry (`CLAUDE_CODE_USE_FOUNDRY=1`) by default. With `OMNI_CLAUDE_SUBSCRIPTION_ONLY=1`, Omni strips variables whose names contain `VERTEX`, `BEDROCK`, or `FOUNDRY`, variables with prefixes `AWS_`, `GOOGLE_`, `GCLOUD_`, `AZURE_`, or `CLOUD_ML_`, and `ANTHROPIC_BASE_URL` and `ANTHROPIC_AUTH_TOKEN` from the `claude` child environment.
- **`omni research` redirect resolution.** `vertexaisearch.cloud.google.com/grounding-api-redirect/...` links are emitted by `agy`'s built-in Google Search grounding when `agy` runs research discovery (whereas `codex` and `claude` use their own native web search tools). Omni itself does not call Vertex AI Search / Discovery Engine APIs; it only resolves those redirect links via plain outbound HTTPS `HEAD`/`GET` requests without needing a GCP project, ADC, or enabled GCP APIs. Provider calls during research use the selected backend's authentication.
- **`agy` authentication.** Standard `agy` sign-in requires no Omni-managed GCP project or API setup. Cloud-backed modes such as `AGY_ADC_AUTH=true` have their own GCP project and API prerequisites managed by `agy`.

See [docs/reference.md](docs/reference.md#cloud-backends--gcp-setup) for the full environment pass-through and scrubbing contract.

## Companion Skill & Agent Plugin (`/omni`)

The companion skill and Antigravity plugin bundle live in [`plugins/omni/`](plugins/omni/README.md); the `omni` CLI itself is built from `cmd/omni` (see [Install](#2-install-the-cli-and-companion-skill)):

- **Antigravity:** Run `make install-plugin` from a local checkout to keep `$(AGY_PLUGIN_DIR)` (default `~/.gemini/config/plugins/omni`) in sync. By default, [`plugins/omni/rules/AGENTS.md`](plugins/omni/rules/AGENTS.md) is **opt-in**—it activates when you invoke `/omni` or explicitly request multi-model orchestration.
- **Standalone Agent Skills harnesses:** Point your harness at [`plugins/omni/skills/omni/SKILL.md`](plugins/omni/skills/omni/SKILL.md) (with its sibling [`references/`](plugins/omni/skills/omni/references/) directory) so the agent follows the same guardrails, workflow/tier selection, exit-code recovery, and human blind outcome tagging policy.

See [`plugins/omni/README.md`](plugins/omni/README.md) for the full directory layout, state files, and an optional always-on rule snippet.

## Configuration & Environment Variables

State files (`models.json`, `quota.json`, `experiments.json`, `runs/`, `telemetry/v1/events.jsonl`) are stored in a single state root resolved in this order:

1. `OMNI_HOME` (or legacy `AGENT_RUNNER_HOME`)
2. Existing `~/.gemini/config/agent-runner` (reused automatically if present for backward compatibility)
3. `os.UserConfigDir()/omni` (e.g. `~/.config/omni` on Linux, `~/Library/Application Support/omni` on macOS)

| Variable | Purpose |
|---|---|
| `OMNI_HOME` | Override state directory root (`AGENT_RUNNER_HOME` also supported) |
| `OMNI_MODELS_FILE` | Override `models.json` path (`AGENT_RUNNER_MODELS_FILE` also supported) |
| `OMNI_EXPERIMENTS_FILE` | Override `experiments.json` path (`AGENT_RUNNER_EXPERIMENTS_FILE` also supported) |
| `OMNI_RUNS_DIR` | Override persisted `runs/` directory; `off` / `none` disables persistence (`AGENT_RUNNER_RUNS_DIR` also supported) |
| `OMNI_LOCK_DIR` | Override per-repo advisory `Flock` directory |
| `OMNI_EXPERIMENT` | Select or disable (`off` / `none` / `disabled`) `refine` A/B experiments |
| `OMNI_DECISION_MODEL` | Opt-in decider (`1`/`true`/`on`/`auto`, `0`/`false`/`off`/`none`, `<provider>`, `<provider>/<model>`, or `vertex`) supporting CLI deciders and Gemini Decision 2 on Vertex AI for `review --dual` semantic dedup, `refine` stall detection, and Vertex semantic hooks (off by default) |
| `VERTEX_DECISION_PROJECT` | GCP project ID/number for opt-in Vertex AI Decisions (overrides `GOOGLE_CLOUD_PROJECT` and `GCLOUD_PROJECT`; overridden by `decision_model.vertex_project` in core `omni`) |
| `OMNI_EVAL_SEMANTIC_JUDGE` | Set to `1`/`true`/`yes`/`on` to enable Vertex AI semantic judging in `omni-eval` (off by default; overridden by `-semantic-judge`) |
| `OMNI_TELEMETRY` | Set to `off` / `none` / `false` / `0` to disable local telemetry and `telemetry.key` creation |
| `OMNI_TELEMETRY_PATH` / `OMNI_TELEMETRY_KEY_PATH` | Override local telemetry JSONL path / anonymization HMAC key path |
| `OMNI_CLAUDE_SUBSCRIPTION_ONLY` | Set to `1` to strip the [cloud-backend and proxy variables listed above](#cloud-backends--gcp-setup) from the `claude` child environment (`AGENT_RUNNER_CLAUDE_SUBSCRIPTION_ONLY` also supported) |
| `OMNI_CALLER` | Outer harness label recorded in local telemetry |
| `TOKEN_LEDGER_EVENTS_PATH` / `TOKEN_LEDGER_DISABLE` | Opt-in external token-ledger JSONL spool (`TOKEN_LEDGER_DISABLE=1` disables both ledger and telemetry) |

## Data, Privacy & Trust Model

- **Local-only telemetry:** Telemetry stays strictly on disk (`<StateDir>/telemetry/v1/events.jsonl`) and is never transmitted externally. Workspace paths are HMAC-hashed using a local key. Set `OMNI_TELEMETRY=off` to disable telemetry and avoid creating `telemetry.key`.
- **Saved runs:** By default, the last 50 run envelopes are saved in `<StateDir>/runs/` (including responses, working directory paths, and `--verify` output). Set `OMNI_RUNS_DIR=off` to disable.
- **`--verify` is not a security sandbox:** Verification commands execute via `/bin/sh -c` as the invoking user with `CI=1` and a filtered environment (`*_TOKEN`, `*_KEY`, `*_SECRET`, and major cloud/provider prefixes are stripped, though allowed build settings such as `GOPROXY` or `NPM_*` can still carry credentials). Only pass trusted commands.
- **Automatic failover:** Unless `--no-fallback` is passed, `omni` may send your prompt, `--context-file` contents, and `--git-diff` output to any enabled fallback provider when the primary provider fails or is in cooldown. Note: in `omni refine`, an unpinned Round-0 Critic still allows cross-family failover even with `--no-fallback`; pin `--critic-model` or set `disabled_providers` in `models.json` to strictly constrain which families receive diffs.
- **Outbound URL resolution in `research`:** `omni research` resolves Google grounding redirect links (`vertexaisearch.cloud.google.com`) via bounded HTTP HEAD/GET requests to canonicalize citation URLs.
- **Opt-in Vertex AI decision model.** Setting `OMNI_DECISION_MODEL=vertex` or including `"vertex"` in an enabled `decision_model.providers` list sends bounded prompt, diff, finding, and output excerpts to Vertex AI (`aiplatform.googleapis.com`). During `refine` stall detection, it also sends full `--verify` command strings. Do not embed secrets or tokens inline in `--verify` commands.
- **Opt-in Vertex AI semantic judging.** Enabling `omni-eval -semantic-judge` or `OMNI_EVAL_SEMANTIC_JUDGE` sends T3 defect metadata (IDs, file names, keywords, and descriptions) and truncated eligible findings to Vertex AI. It also sends T5 task prompts, reports, and full checklist criteria, including `must_match` and `must_not_match` patterns.
- **`omni-eval`:** Live citation URL probing is off by default; enable it explicitly with `--check-urls`.

## Documentation

- [docs/reference.md](docs/reference.md) — Complete CLI flags, JSON envelopes, exit codes, workspace snapshot/rollback invariants, and known limitations.
- [examples/README.md](examples/README.md) — Config and state file index (`models*.json`, `experiments.json`, `quota.json`, `eval/manifest.json`).
- [plugins/omni/README.md](plugins/omni/README.md) — Agent plugin layout, installation, and skill reference.
- [SECURITY.md](SECURITY.md) — Vulnerability disclosure and security boundaries.
- [CONTRIBUTING.md](CONTRIBUTING.md) — Development setup, `make check`, and PR standards.

## Build & Verify

```sh
make build           # go build ./... + bin/omni + bin/omni-eval
make test            # go test -v ./...
make check           # test + go vet ./... + go test -race ./...
make install         # install bin/omni and bin/omni-eval into $(BINDIR) (default ~/.local/bin)
make install-plugin  # install Antigravity plugin bundle into $(AGY_PLUGIN_DIR) (default ~/.gemini/config/plugins/omni)
```

## License

Apache License 2.0 — see [LICENSE](LICENSE).

# Security Policy

## Supported Versions

Security fixes are provided for the latest tagged release on the `main` branch.

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues.

Instead, report them privately via GitHub Security Advisories on `github.com/rjerrems/omni` (Security → Advisories → Report a vulnerability). Include:

- A clear description of the issue and affected component (`cmd/omni`, `internal/workspace`, `internal/provider`, `internal/verify`, etc.).
- Steps to reproduce or a minimal proof of concept.
- Any suggested mitigation if known.

You should receive an acknowledgment within 72 hours.

## Security Model & Non-Goals

- **`--verify` is not a sandbox:** Verification commands run via `/bin/sh -c` as the invoking user with a filtered environment (`CI=1`, stripping `*_TOKEN`/`*_KEY`/`*_SECRET` and major cloud/provider prefixes; allowed build settings such as `GOPROXY` or `NPM_*` can still contain credentials). Only pass trusted verification commands.
- **Provider sandboxes:** `omni` enforces workspace snapshot guards (`critic_mutation`, `protected_path_violation`) and passes provider sandbox flags, but relies on the underlying provider CLIs (`claude`, `codex`, `agy`) for OS-level sandboxing.
- **Cross-provider failover:** Unless `--no-fallback` is set, `omni` may route prompts, `--context-file` contents, and `--git-diff` output to any enabled fallback provider. In `omni refine`, an unpinned Round-0 Critic still allows cross-family failover even with `--no-fallback`; pin `--critic-model` or configure `disabled_providers` in `models.json` to restrict which families receive workspace diffs.
- **Local persistence:** Saved runs (`runs/`) and local telemetry (`telemetry/v1/events.jsonl`) stay on disk and are never transmitted externally. Disable them with `OMNI_RUNS_DIR=off` and `OMNI_TELEMETRY=off`.
- **Opt-in Vertex AI Decisions API.** Both integrations are off by default and send requests to `aiplatform.googleapis.com`. They authenticate via direct (non-proxied) GCE metadata or `gcloud auth print-access-token` and redact credentials and tokens from error messages.
  - Enabling the Vertex decision model with `OMNI_DECISION_MODEL=vertex` or an enabled `decision_model.providers` list that includes `"vertex"` sends bounded prompt, diff, finding, and output excerpts. During `refine` stall detection, it also sends full `--verify` command strings. Do not embed secrets or tokens inline in `--verify` commands.
  - Enabling `omni-eval -semantic-judge` or `OMNI_EVAL_SEMANTIC_JUDGE` sends T3 defect metadata (IDs, file names, keywords, and descriptions) and truncated eligible findings. It also sends T5 task prompts, reports, and full checklist criteria, including `must_match` and `must_not_match` patterns.

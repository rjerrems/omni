# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Starter model configuration examples (`examples/models.json` for 2-family `claude` + `codex` and `examples/models-single-provider.json` for 1-provider `codex`-only) with strict schema validation tests.
- Redistributable `omni-eval` Track `T5` fixture (`examples/eval/manifest.json`) and documentation (`examples/eval/README.md`) covering validation and `OMNI_EVAL_CANARY` / `AGENT_RUNNER_EVAL_CANARY`.
- `omni status` `clis` diagnostic reporting resolved binary paths, versions, disabled state, and actionable missing-CLI hints without failing non-zero when a CLI is absent.
- Recorded CLI stdout/stderr contract test fixtures for `claude`, `codex`, and `agy`, plus `v0.1.0` schema upgrade compatibility fixtures for `quota`, `runs`, and `telemetry`.
- `OMNI_EVAL_CANARY` environment variable precedence (with `AGENT_RUNNER_EVAL_CANARY` fallback) hardened with absolute-path and `O_NOFOLLOW` checks.
- Community templates (`.github/ISSUE_TEMPLATE/`, `.github/PULL_REQUEST_TEMPLATE.md`) and CI cross-compile plus tracked-file path hygiene checks.

### Changed

- Changed default Claude model validation from a fixed 5.5 allowlist to prefix matching (`allowed_prefixes: ["claude-"]`) with config-derived error messages and updated help text.
- Retried `cmd.Start()` on transient `ETXTBSY` errors in `internal/proc` during concurrent subprocess launches.
- Trimmed `plugins/omni/skills/omni/SKILL.md` by moving `--verify` tips and long invocation recipes into `plugins/omni/skills/omni/references/recipes-and-verify.md`.
- Standardized remaining internal temporary file prefixes and diagnostics from `agent-runner` to `omni` while preserving `AGENT_RUNNER_*` environment variable fallbacks.

## [0.1.0] - 2026-12-10

### Added

- Initial open-source release of `omni` and `omni-eval` built on pure Go 1.24 standard library with zero external module dependencies (Linux and macOS).
- Multi-provider execution and orchestration subcommands: `run` (`claude`, `codex`, `agy`), `refine`, `review`, `dual`, `research`, `route`, `quota`, `status`, `models`, `runs`, `experiment`, `telemetry`, and `version`.
- Persistent quota/cooldown circuit breakers, non-destructive Git workspace snapshots and rollback (`critic_mutation`, `protected_path_violation`), deterministic `--verify` loops, and local HMAC-hashed telemetry.
- Companion `/omni` agent plugin and skill under `plugins/omni/`.

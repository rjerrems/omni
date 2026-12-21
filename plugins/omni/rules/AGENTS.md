# Omni Multi-Model Orchestration Rule

When the user invokes `/omni` or explicitly requests multi-model orchestration via `omni`:

1. **Skill & Subagent Boundary**: Read `skills/omni/SKILL.md` before the first orchestration call. Coordinating subagents inherit this rule; leaf `omni` prompts must be plain engineering briefs and must never recursively invoke `omni` inside a running job.
2. **Worktree Isolation**: Never edit the repository worktree while an `omni` job is running on it (concurrent edits can trigger `critic_mutation` or be discarded on rollback).
3. **Automatic Pairing & Quota Respect**: Omit `--model`/`--critic-model` on routine `refine` calls so Builder/Critic pairing and failover run automatically. Never run `omni quota reset` to bypass an active cooldown.
4. **Holistic Multi-Slice Review**: After multi-slice `refine` chains (≥2 slices) and **before committing any slice**, run one holistic `omni review --git-diff --tier deep --author <dominant-builder>` over the combined uncommitted diff.
5. **Ground-Truth Completion**: Only exit `0` is success—inspect `Degraded`, `Warning`, `Rollback Failed`, and `Stop` even on exit `0`. Never commit partial/rolled-back work or unresolved actionable findings.
6. **Outcome Tagging & Commit Trailers**: Include `Omni-Workflow: wf-<hex16>` trailers (retrieved from `omni runs list --json`) on commits produced by `omni refine` so `shipped`/`reverted` disposition tags stay automated and durable. Never self-tag `checked_clean` or `critic_ok` without user confirmation; offer 1-click tagging only on high-signal triage events (`max_rounds`, confirmed deep-review catches, or regression fixes).

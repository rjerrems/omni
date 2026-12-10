# Example `omni-eval` Fixture

`manifest.json` is a minimal, self-contained, redistributable benchmark manifest using a Track `T5` research task so you can validate and test `omni-eval` without external Git repositories or proprietary fixtures.

## Validate the Manifest

Check manifest syntax, schema invariants, and task definitions offline:

```sh
omni-eval --manifest examples/eval/manifest.json --validate
```

## Run an Evaluation

Run an A/B comparison across two `omni` binaries or `models.json` configurations (requires at least one configured provider CLI on `PATH`):

```sh
omni-eval \
  --manifest examples/eval/manifest.json \
  --mode ab \
  --arm-a-bin omni \
  --arm-b-bin omni \
  --models-a examples/models.json \
  --models-b examples/models-single-provider.json \
  --out /tmp/omni-eval-example
```

Compare `omni` against native `agy` (`vs-native` mode):

```sh
omni-eval \
  --manifest examples/eval/manifest.json \
  --mode vs-native \
  --track T5 \
  --out /tmp/omni-eval-vs-native
```

Live citation HTTP checks are disabled by default (`omni-eval` only grades checklist terms unless `--check-urls` is passed).

## How `OMNI_EVAL_CANARY` / `AGENT_RUNNER_EVAL_CANARY` Work

During `vs-native` benchmarks, `omni-eval` verifies that the native baseline arm does not shell out to `omni` (native delegation leakage):

1. `omni-eval` creates a per-attempt temporary canary log file, sets `AGENT_RUNNER_EVAL_CANARY` to that path, and prepends `omni` / `agent-runner` `PATH` shims.
2. When `omni` starts, it checks `OMNI_EVAL_CANARY` first and falls back to `AGENT_RUNNER_EVAL_CANARY`. If set to a non-empty, absolute, non-symlink file path, `omni` appends a `BLOCKED_MAIN:` entry to the canary log.
3. After the arm exits, `omni-eval` inspects the canary and shim logs; any recorded entry marks `native_leak_detected: true` (`InvariantFailure`) and exits `1`.

In normal CLI usage, `OMNI_EVAL_CANARY` and `AGENT_RUNNER_EVAL_CANARY` are unset and disabled.

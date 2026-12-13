# Coordinator benchmark runner

Operator runbook for the coordinator benchmark and the other `eval:tool-usage` actions. What the benchmark measures, how it grades and why: [docs/coordinator-benchmark.md](../../docs/coordinator-benchmark.md). Every action prints its full options with `--help`.

Paid model calls happen only with `--allow-live`, and only when the person running it has authorized the spend. CI and the normal test targets never pass it.

## Actions

`./task eval:tool-usage BENCHMARK=<action> -- <options>` runs `<action>.py` here through the pinned Python runtime (`python_runtime.py`).

| Action | Use |
|---|---|
| `test` | Runner unit tests and deterministic grader controls. No model calls. |
| `smoke` | Pre-spend check of the assembled application; add `--oracles` to run the fixture oracles. No model calls. |
| `prepare` | Resolve the application, freeze the evaluator, build, seal and run deterministic preflight. Reads no credentials. |
| `run` | Execute the operation bank against a preparation or a selected application. |
| `service` | `start`, `status`, `stop`, `resume` or `adopt` an OS-supervised run. |
| `report` | Grade or `--regrade` retained evidence into a new report. |
| `analyze` | Offline analysis of a partial or complete run, including cost by scenario. |
| `providers` | Bounded cloud provider integration suite against the reference models in `provider-checks.json`. |

Run from the repository root with Docker available. Put output directories where the Docker daemon can see them: graders mount retained candidate files.

## Prepare, then run

```bash
./task eval:tool-usage BENCHMARK=prepare -- \
  --application-ref v1.1.0 --out /absolute/path/prepared-1.1.0
./task eval:tool-usage BENCHMARK=run -- --allow-live --mode release \
  --prepared /absolute/path/prepared-1.1.0 \
  --source-config /path/to/private/config --out /absolute/path/results-1.1.0
```

- `--application-ref` takes a tag or full commit; `--application-worktree` selects the development tree and never produces a release score. `--benchmark-ref` pins a published evaluator revision; `--harness-ref` selects a compatible evaluation-only harness correction.
- A preparation is reusable and holds no credentials; keep the whole directory. Resume an interrupted one with `--resume --out DIR`. If the checkout has changed since, run the preparation's retained `source/scripts/coordinator-benchmark/prepare.py` instead.
- The private configuration must contain the roster's providers and credentials.
- `--mode exploration` (default), `release` or `calibration`. `--tier`, `--cases`, `--models` and `--repetitions` narrow a diagnostic run; a narrowed run cannot produce a release score.
- `--concurrency`, `--cloud-concurrency` and `--provider-limit PROVIDER=N` are frozen into the run; resume cannot change them.
- `--cadence major-minor` skips targets that are not `X.Y.0`. A skipped target builds nothing and reads no credentials. Check the decision alone with `python3 scripts/coordinator-benchmark/release_policy.py --version 1.1.0 --cadence major-minor`.

Run release evaluations on an otherwise idle host with the same resources for every candidate.

## Supervised runs

```bash
./task eval:tool-usage BENCHMARK=service -- start --allow-live \
  --prepared DIR --source-config CONFIG --out RUN -- --roster ROSTER --tier all
```

The job uses launchd on macOS and a user systemd service on Linux, restarts a failed controller after a cooldown and resumes the frozen plan. Unattended Linux runs past logout need user lingering. `stop` unloads only that job; `resume --allow-live` restarts a stopped job; `adopt` supervises a run whose controller has exited.

## Interruption and resume

Send SIGTERM to the runner PID to stop new admissions and drain admitted work. `--resume` with the same output directory and configuration finishes an interrupted matrix; completed outcomes are never resampled. `status.json` and `attempts/` hold the durable receipts.

## Repair and regrade

Repair a run against the same application into a new directory, with a reason; the original run is unchanged:

```bash
./task eval:tool-usage BENCHMARK=prepare -- --repair-from RESULTS \
  --reason "Correct worker evidence collection" --out NEW_PREPARED
```

The repair keeps product source from the retained run and replaces only the evaluator and fixtures. `--harness-worktree` tests an uncommitted harness correction. `report.py --regrade --out NEW_REPORT` applies compatible scoring corrections without model calls and never overwrites the original report.

## Analysis and publication

```bash
./task eval:tool-usage BENCHMARK=analyze -- --run RUN [--rates RATES.json]
```

Writes `analysis.json` and `analysis.html`. `--rates` prices calls missing from the ledger and is disclosed separately. Release mode writes `public.json`, the only file to import into the website; other modes write a private `preview.json`. No benchmark command publishes to GitHub or deploys the website.

## Local models

Use a roster provider of kind `ollama`. The runner checks the local runtime identity before and after each episode.

## Tool-use evaluation

With no `BENCHMARK`, `./task eval:tool-usage` builds `lycaon-debug` and runs its tool-usage driver.

```bash
./task eval:tool-usage -- --from /path/to/capture --table   # replay, no model calls
./task eval:tool-usage -- --refresh /path/to/report.json
./task eval:tool-usage -- --compare BASELINE/report.json --from CANDIDATE/report.json
```

The baseline profile is `lycaon/test/fixtures/eval/tool-usage-profile.baseline.json`; `--corpus` selects a targeted corpus under `lycaon/test/fixtures/eval/`. Tool selection is diagnostic, not a correctness score: read the captured requests, evidence and final claims, not only token counts. Comparison is offline and refuses different suites, fixtures, case sets or repetition counts.

### Release outcome suite

`release-suite.yaml` checks useful answers and working changes first; tool preferences and extra reads are diagnostics. Run it only with authorization to spend real tokens:

```bash
bash scripts/eval-agent-live.sh --allow-live --source-config CONFIG \
  --provider PROVIDER --model MODEL --label NAME --wait-for-input
```

Use a provider and model configured on the device; neither is baked into the suite. The launcher copies credentials into a private scratch config, starts its own sidecar on a free port and uses fresh project copies, so it never touches the person's engine or settings. Retained captures may hold sensitive test data. `--cases`, `--runs`, `--config-root`, `--engine` and `--timeout` are in the script's usage text.

The runner does not approve permission requests: an unattended case records the request as `blocked`, while `--wait-for-input` leaves it for the operator. A completed answer stays `review_required` until a reviewer adds a `review` object (`passed`, `partial`, `blocked` or `failed`) to the case in `report.json`. Refresh the report after the engine stops, then compare.

# Turn decisions: engine, data, and evaluation

The design is in [`docs/decision-engine.md`](../../docs/decision-engine.md);
this is the operator's loop for the decision heads. The questions and
thresholds live in `lycaon/config/packs/painted-wolf/platform/host/decisions.yaml`,
and the shipped heads in `decision-release.json` beside it. A training campaign
runs these scripts from the [bialy](https://github.com/paintedwolf-ai/bialy)
factory; this directory is what it calls.

Everything here is a bespoke experiment: it runs outside the verification
queue, never during automated tests, and its fixtures use no providers or
pretrained downloads. Python is training-side only. The
[custom coordinator pipeline](custom_model/README.md) trains the Small, Medium
and Large local models from the same collection.

## Engine

The host launches `bialy` (`lycaon/internal/decide/native`) as a stdio
subprocess speaking line-delimited JSON (`hello`, `decide`, `rank`). One
backbone stays resident and each request names its head:

- `turn-load`, trained by `train.py --families tools,kind`: tool preload.
- `unit-rank`, trained by `train.py --families skills,requests`: skills and
  `request_tools` ranking.
- `code-rank`, trained by `rerank/train_rerank.py`: code reranking
  ([rerank](rerank/README.md)).

Every head shares one backbone, `convaiinnovations/laya-multilingual`. A head
is a safetensors file whose header names it (`headfile.py`); the engine refuses
a head trained over another, so changing the backbone means retraining every
head. A request for a head that did not load answers with the checkpoint's own.

Pointing a checkout at a build:

- `./task build:decide` builds the engine; `pw decide ensure` provisions the
  pinned checkpoint.
- `LYCAON_DECIDE_BINARY` and `LYCAON_DECIDE_MODEL_DIR` name a binary and a
  checkpoint; `LYCAON_DECIDE_HEADS="turn-load=PATH,unit-rank=PATH,code-rank=PATH"`
  names heads outright.
- `BIALY_HEADS_DIR` stages a head set when building; the build verifies it
  against `decision-release.json` and refuses a partial or different set.
- `LYCAON_DECIDE_DEVICE` pins a device; `LYCAON_DECIDE_DISABLED=1` turns the
  engine off.

The engine has three runtimes for one model: candle on the CPU, MLX on Apple
silicon, and Burn on Vulkan GPUs. The MLX and Vulkan ports mirror the candle
port op for op, and parity tests check it on a tiny checkpoint. Building on a
Mac compiles MLX from pinned source with Xcode's Metal toolchain; run
`xcodebuild -downloadComponent MetalToolchain` if the build cannot execute
`metal`.

The training environment:

```bash
python3 -m venv .venv-decide && .venv-decide/bin/pip install laya
```

## Corpus

The host exports the corpus the heads answer over; nothing here parses packs.
Artifacts live in the checkout's build directory, never in the checkout:

```bash
DECIDE="$(python3 scripts/artifact_paths.py build .)/decide"
BUILD_ONLY=true ./task eval:tool-usage   # builds lycaon-debug
scripts/bialy/corpus.py --out "$DECIDE/corpus.json"
```

`corpus.json` (`pw-decide-corpus/3`) carries every coordinator surface's floor
and loadable tools, each tool's option text and request card, every skill
card, the question templates, and the catalog revision receipts record.
Third-party packs contribute through the same catalog. Training, calibration,
replay and parity reject candidates, labels or rows the corpus does not
contain, before any model work. Command operations are execution vocabulary,
not preload or `request_tools` labels.

## Data

Every decided turn leaves a receipt, including one whose engine was off or
abstained. `lycaon-debug decide export` turns receipts into `pw-decide-row/2`
rows ([`row.schema.json`](row.schema.json), loaded through `rows.py`): the
state the engine read, the candidates offered, what the engine answered, and
what the session then did.

```bash
lycaon-debug decide export --db <store.db> --out rows.jsonl [--roots roots.txt]
```

A called tool is weak evidence of need: driving models call tools from habit.
When two judges scored the turn's tools (`labels.tool_scores`,
`labels.second_scores`), a tool is needed when both scored it likely or
certain, unneeded when both scored it at most unlikely, and unlabelled
otherwise; a tool the model asked for by name is always needed. `--tool-truth`
chooses the rule and `--rank-levels` the skill and need levels. A row the
engine answered carried its own choices, so turn families train only on rows
it did not answer.

Open data comes from the bialy factory: `lycaon-debug decide generate` drives
a task file through a sandboxed sidecar with open-weights models on pinned
public repositories, and judges of another family score the cards 0..4. A
task that selects a workflow names both `workflow` and `workflow_version`.
Rows from your own stores train the same way and stay on the machine that
exported them.

## Train, calibrate, evaluate

Hold out whole repositories, and split the rest by prompt group, so
validation is prompts the head never saw.

```bash
# turn-load answers the turn questions; unit-rank ranks skill and tool cards.
# Rank pairs stay out of turn-load: they outnumber its rows and would pull it.
# On a GPU host, set LYCAON_DECIDE_DEVICE=cuda.
scripts/bialy/train.py --corpus corpus.json --train train.jsonl --val val.jsonl \
  --families tools,kind --tool-weight sqrt-inverse --seed 11 --out heads/turn-load.safetensors
scripts/bialy/train.py --corpus corpus.json --train train.jsonl --val val.jsonl \
  --families skills,requests --skill-scored 4 --skill-zeros 3 --out heads/unit-rank.safetensors

# The launcher execs: bialy serve --model <checkpoint dir> --model-id <id> --device mlx
#   --head-max-len <state.head_tokens> --head turn-load=<head> --head unit-rank=<head>
export LYCAON_DECIDE_ENGINE=<launcher>
scripts/bialy/replay_eval.py --corpus corpus.json --examples holdout.jsonl --json replay-holdout.json
scripts/bialy/calibrate.py --corpus corpus.json --examples val.jsonl
scripts/bialy/bench_latency.py --corpus corpus.json
scripts/bialy/parity_probe.py --model ID --head FILE --examples FILE --engine <launcher>
```

The launcher runs the binary with the host's arguments, so replay measures the
shipped engine. `train.py` trains over the frozen backbone's features and
selects the checkpoint by the tools family's validation loss. `replay_eval.py`
reports tool precision and recall, loads per turn, skill top-1, need ranking
and latency, overall and by host, surface, language, project and driving
model. `calibrate.py` picks thresholds and prints the `decisions.yaml`
fragment. `bench_latency.py` times the turn set on this machine against the
catalog's `deadline_ms` (10 s for turn, request, lookup and tool-event
decisions). `parity_probe.py` compares the trainer's own forward with
`bialy`: report the actual probability gaps and threshold crossings, because
matching metadata does not prove numerical parity.

## Acceptance

A campaign freezes the three heads and every threshold together as one
selector policy (`p0.json`). It qualifies whole: each head must meet fixed
minimum scores, measured through the engine on the development split, or the
run ends `selector_unqualified` and nothing is published. The bars are in the
factory's `config/campaign/selector.yaml`. Comparison with the shipped heads is
reported and gates nothing.

## Adopting a selector policy

Adopt the policy as it stands:

```sh
scripts/bialy/adopt_heads.py --policy p0.json --heads HEADS_DIR --release NAME \
  --heads-revision SHA --dataset-tag TAG --dataset-revision SHA \
  --factory-tag TAG --factory-commit SHA
```

It checks each head against the policy's digest, that the policy was frozen
against this `decisions.yaml` version and the pinned backbone, and that
turn-load was trained under the policy's `preload` vocabulary
(`preload.py` derives it from the corpus). It then writes the pins, the
vocabulary and `source` into `decision-release.json` and the thresholds into
`decisions.yaml`, keeping comments and order. Retune nothing: the campaign's
student segment refuses a host whose pins, vocabulary or thresholds differ
from the policy. CI downloads the heads from `source.heads`.

## Factory contract

The factory runs `train.py`, `rerank/train_rerank.py`, `calibrate.py`,
`replay_eval.py`, `parity_probe.py`, `preload.py` and the custom-model scripts
from a pinned checkout, and refuses one that no longer declares a flag it
records. Keep flag names as string literals in `add_argument` calls.

## Diagnosing a miss

Every decision writes `turn_load_receipts` in the store: `trigger` is `turn`,
`request`, `lookup` or `tool_event`; `state_json` is what the engine read and
`decisions_json` its scores. Provider calls, with their offered tools, are in
`debug/sessions/*/llm-requests.jsonl`.

- `lycaon-debug decide probe --request TEXT --surface NAME` shows what a
  request would load, so a pack author can check a tool's description.
- `request_probe.py` scores `request_tools` needs against a surface and takes
  a description override, so a schema edit can be tried first. The ranker
  reads only the start of a description: write the operation first.
- A missed tool shows as a `request` receipt without the tool the model then
  asked for again. A missed skill shows as a `turn` receipt with no
  `preloaded_skill` whose top rank cleared the bar.

A threshold is never fixed by hand: a miss is evidence for the next
campaign's data, and only a new policy changes a number.

## Compaction observation contract

The optional retention head ranks inline detail within a host-owned context budget. It does not delete canonical observations, widen recall scope, establish authority, or decide whether chat can continue. Missing heads use the deterministic compaction policy.

Compaction rows retain the captured request, receiver and summarizer budgets, source identities, selected representations, and recovery outcomes. A later successful canonical recovery is positive observational evidence of need. An unreferenced observation has unknown need; repeated calls and path mutations do not establish a negative label or justify omission. Training negatives require explicit scenario truth or an independent judge with recorded provenance.

Qualification compares against the deterministic policy across context windows, repeated compactions, slow and failed summaries, and recovery of necessary material. Every held-out label must have verified provenance. Successful recall is part of the design and its cost belongs in the evaluation objective.

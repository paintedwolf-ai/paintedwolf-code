# Custom coordinator training

The offline pipeline for the Small, Medium and Large local models: LoRA SFT
students of Gemma 4 E4B, Gemma 4 12B and Meta Muse Glimmer 30B, trained from
one collection. The [bialy](https://github.com/paintedwolf-ai/bialy) factory
runs it. These scripts do not install models, upload artifacts, launch
teachers or start provider-backed collection. Decision-head training is in
[the parent directory](../README.md).

## Capture

A training row pairs the request a student will be served with the response
it should emit; every rule below follows from that.

Capture runs only when `PW_TRAINING_CAPTURE_DIR` (an existing private absolute
directory), `PW_TRAINING_EPOCH` and `PW_TRAINING_STUDENTS` are set on an
isolated host. Each student entry names its provider, model, serving controls
and `context_length`, and each student uses its tier's reasoning setting: off
for the Gemma tiers, high for Large. Collections render every student from the
same host state without dispatching student calls. Teacher servers run with
thinking disabled (llama-server `--reasoning-budget 0`) and without context
shift, so a recorded prompt is one the model saw.

`pw-training-turn/1` records, per student and settled output:

- the exact teacher dispatch, as provenance;
- the request rendered offline through the student's provider entry, after
  every host projection and screen, as training input. A request the student
  could not be served is excluded as `student_cannot_be_served`;
- the target: the settled message when the host changed only what a student
  never emits (listed in `normalized`). A change to content, a call name or its
  arguments excludes the turn and names the field in `modified_fields`;
- its `prompt_surface`: the offered tools, the procedures they attached, the
  skill read and the decision in effect, read from host state.

Requests the transcript policy would change, and failed, scripted, unsettled
or retried attempts, are excluded by name. A committed tool-free reply writes a
`pw-training-fact/1` `turn_committed` fact. Files are mode 0600 and atomic.

## Bundles and admission

The host exports each closed episode with `lycaon-debug eval training-bundle`
and states its contract with `lycaon-debug eval training-contract`; the schemas
in `contracts/` define both and check every read and write. `collect.py` reads
bundles, never host storage, and writes one `pw-training-candidate/1` per
capture, decoded into the chat-template input the student's server builds
(`openai-compatible` only). A candidate makes no admission decision: the
factory decides eligibility, and a qualified reviewer judges quality. Training
reads only eligible, reviewed `pw-training-row/1` rows, in nonempty train,
validation and held-out splits whose `split_group` spans workers and epochs.

## Training

Use the locked environment: `uv run --project scripts/bialy/custom_model
--locked python ...`. Training takes materialized local checkpoint directories,
with no symlinks, downloads or remote code, pinned by complete file
inventories.

First run `prepare.py --model MODEL --train TRAIN --validation VALIDATION
--holdout HOLDOUT --out NEW_DIRECTORY --max-length LIMIT` with the training
tokenizer and limit. It checks admission and split separation and encodes every
complete row. A row that is over the limit, refused by the template, or not
preserved exactly is excluded whole and recorded; nothing is truncated or
rewritten. Train from its output. A bounded pilot for Small:

```sh
uv run --project scripts/bialy/custom_model --locked python scripts/bialy/custom_model/train.py \
  --mode sft --model /scratch/models/student \
  --train /scratch/data/train.jsonl --validation /scratch/data/val.jsonl \
  --holdout /scratch/data/holdout.jsonl --out /scratch/runs/student-sft \
  --device cuda:0 --max-length 8192 \
  --targets 're:model\.language_model\.layers\.\d+\.self_attn\.(q_proj|k_proj|v_proj|o_proj)' \
  --adapted-modules 132 --rank 16 --lora-alpha 32 --lora-dropout 0.05 \
  --epochs 3 --seed 7 --learning-rate 1e-4 --warmup-ratio 0.05 \
  --final-learning-rate-ratio 0.1 --accumulation 8 --weight-decay 0.01 \
  --max-grad-norm 1.0 --max-updates 20 --max-seconds 3600 --checkpoint-every 10
```

The recipe has no defaults: the caller passes every value, and each is recorded
in `inputs.json`. The rate warms up linearly, then follows a cosine as a
function of the update index, so a resumed run continues it. `--targets` takes
module names or `re:<regex>` over full paths; anchor it to the language model,
because a multimodal checkpoint has vision and audio projections of the same
names. Training refuses targets that do not adapt exactly `--adapted-modules`
language-model modules. Prompt tokens are masked, and logits are computed only
where a completion token is predicted.

Resume with the same arguments and `--resume`; only the wall-time, update and
checkpoint settings may change. A process lock prevents two writers.
Checkpoints are atomic, at least two are kept, and a corrupt newest one falls
back to the previous verified one. SIGINT and SIGTERM pause after the current
update. A run is complete only when `result.json` exists and its adapter hashes
verify. Copy completed checkpoints off the training host between sessions.

## Export

`export.py --model BASE --run TRAINING_RUN --out NEW_DIRECTORY` verifies
sources, merges the adapter, checks logits across the merge, and reloads the
saved checkpoint. It writes `behavior.json`, the merged checkpoint's greedy
continuation of every served conversation fixture with each step's logit
margin; every later artifact is held to it.

`gguf_export.py --merge MERGED --llama-cpp CHECKOUT --revision COMMIT
--quantizer BINARY --server BINARY --out NEW_DIRECTORY` converts to F16 and
Q4_K_M with tools built at that revision. Each artifact must render every
fixture into exactly the prompt training rendered, and may leave
`behavior.json`'s tokens only where the checkpoint itself decided by less than
the artifact's tolerance. `base_checkpoint.py` stages an untrained checkpoint
the same way, so a base arm is served exactly as a student is, and
`serving_check.py` runs the rendering check against any llama.cpp server of
that commit. Stages resume with `--resume`; completed exports are immutable.

These checks prove an artifact behaves like its checkpoint, not that it is
good: qualify it on held-out tasks and target hardware first.

## Signed application bundles

The app loads an authenticated bundle per backend: `mlx` on macOS, `vulkan` on
Linux. The tiers each backend loads are in
`scripts/generation/native_tiers.json`; a revision names an immutable export.

```sh
model-bundle prepare -bundle /release/model -model MODEL_ID \
  -revision RELEASE_REVISION -device mlx -artifact model.safetensors:safetensors \
  -file config.json:config -file tokenizer.json:tokenizer \
  -file tokenizer_config.json:tokenizer_config -file chat_template.jinja:chat_template \
  -file generation_config.json:generation_config > /release/export.json
model-bundle sign -bundle /release/model -manifest /release/export.json \
  -authority /release/release-keys.json -key-id RELEASE_KEY_ID \
  -private-key /private/release-key.pem > /release/model/manifest.json
```

`prepare` hashes only the files you name; for Vulkan use `-device vulkan
-artifact model.gguf:gguf`. `sign` audits every payload again and writes the
Ed25519 signature inside `manifest.json`; there is no separate signature file.
The key must already be in the release authority registry packaged with the
app. Private keys stay outside model and application resources.

`scripts/generation/load_probe.py` loads a signed bundle in the native runtime
on the device at hand and holds its greedy output to `behavior.json`. Every
model and device pair needs its own passing `pw-load-probe/1` receipt before it
is published. `scripts/generation/publish_bundle.py` takes the receipt with
`--load-probe`, verifies the bundle and
uploads it under `models/<model>/<device>/<revision>/`, `manifest.json` last;
the bucket refuses different bytes, so a revision is never replaced.

## Templates

Small and Medium train and serve in `gemma4-code-v1`
(`lycaon/internal/generation/templates/`) with thinking off. Large uses
Glimmer's native template with reasoning high, in its stock and tuned
evaluations alike. The template's identity is recorded in the training inputs
and tokenizer, survives merge and export, and is verified byte for byte by the
native runner. `gemma4-code-v1` keeps tool results in transcript order and
names each by its call, so training, the native runtime and llama.cpp render
one request from the same input.

## Tests

```sh
./task scripts:coverage:changes
./task generation:test -- --backend native
```

The fixtures use SQLite, a tiny randomly initialized model and fake export
commands, and never download weights or contact a provider. Production memory,
speed and GGUF conversion are live gates.

## Nix seed and Linux drivers

The release factory supplies `generationRelease` to
`packaging/nix/resources.nix` from pinned public release files.
`generation-seed.nix` authenticates the copied payloads against the signed
manifest before publishing the seed; `./task nix:build -- --component
generation-seed-check` checks this with a test-only fixture key.

On Linux, generation and Bialy share one driver adapter. NixOS supplies
drivers through its graphics configuration. Elsewhere, NVIDIA needs a loaded
580-series or newer driver with matching root-owned EGL and Vulkan libraries;
the host writes an ephemeral EGL Vulkan ICD for the inference child and never
installs a driver or changes the global library path.

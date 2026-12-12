"""Offline LoRA SFT over materialized local checkpoints."""
import argparse
import importlib.metadata
import json
from pathlib import Path
import random
import time
import uuid
import os

from common import digest, file_digest, inventory
from data import assert_disjoint, encode, load_split
from checkpoint import atomic_json, sync_directory, exclusive_run
from training_loop import run_loop
from terminal import execute
from rendering import configure_training_renderer, template_sha256


def train(args):
    with exclusive_run(args.out, args.resume):
        return execute(args, train_owned)


def confined_adapters(modules, adapted, expected):
    """The adapted module names, refused unless they are exactly the expected number of
    modules and, in a multimodal checkpoint, all inside its language model."""
    if not adapted:
        raise ValueError("LoRA targets match no module")
    multimodal = any("language_model" in name.split(".") for name in modules)
    outside = [name for name in adapted if multimodal and "language_model" not in name.split(".")]
    if outside:
        raise ValueError("LoRA targets reach outside the language model: " + outside[0])
    if len(adapted) != expected:
        raise ValueError("LoRA targets match %d modules, not the declared %d" % (len(adapted), expected))
    return sorted(adapted)


def attention_kernels(device):
    """On CUDA, refuse the attention kernel that materializes a full attention matrix:
    at the declared sequence length it cannot fit, and failing at the first update is cheaper."""
    import contextlib
    import torch
    if not device.startswith("cuda"):
        return contextlib.nullcontext()
    backends = torch.nn.attention.SDPBackend
    return torch.nn.attention.sdpa_kernel([backends.FLASH_ATTENTION, backends.EFFICIENT_ATTENTION])


def train_owned(args):
    started = time.monotonic()
    import torch
    from transformers import AutoModelForCausalLM, AutoTokenizer
    from peft import LoraConfig, get_peft_model
    from peft.tuners.lora import LoraLayer
    from objective import scores

    if args.checkpoint_every < 1 or args.max_updates < 0 or args.max_seconds < 0 or args.keep_checkpoints < 2:
        raise ValueError("invalid recovery or budget settings")
    if (args.epochs < 1 or args.learning_rate <= 0 or args.max_length < 2 or args.rank < 1 or args.lora_alpha <= 0
            or not 0 <= args.lora_dropout < 1 or args.accumulation < 1 or not 0 <= args.warmup_ratio < 1
            or not 0 <= args.final_learning_rate_ratio <= 1 or args.weight_decay < 0 or args.max_grad_norm <= 0
            or args.adapted_modules < 1):
        raise ValueError("invalid training parameters")
    source = inventory(args.model)
    train_rows, validation_rows = load_split(args.train, "train"), load_split(args.validation, "validation")
    holdout_rows = load_split(args.holdout, "system_test")
    assert_disjoint(train_rows, validation_rows)
    assert_disjoint(train_rows, holdout_rows)
    assert_disjoint(validation_rows, holdout_rows)
    if any(r["schema"] != "pw-training-row/1" for r in train_rows + validation_rows):
        raise ValueError("split schema does not match objective")
    random.seed(args.seed)
    torch.manual_seed(args.seed)
    tokenizer = AutoTokenizer.from_pretrained(args.model, local_files_only=True, trust_remote_code=False)
    rendering_profile = configure_training_renderer(tokenizer, args.model)
    if not tokenizer.chat_template:
        raise ValueError("checkpoint has no pinned chat template")
    def prepare(rows):
        return [encode(tokenizer, row, row["target"], args.max_length) for row in rows]
    training, validation = prepare(train_rows), prepare(validation_rows)
    config = {k:v for k,v in vars(args).items() if k not in {"resume","max_seconds","max_updates","checkpoint_every","keep_checkpoints","checkpoint_mirror"}}
    config = {k:str(v) if isinstance(v, Path) else v for k,v in config.items()}
    manifest = {"schema":"pw-custom-training/1", "config":config, "model":source,
                "template_sha256":template_sha256(tokenizer.chat_template),
                "rendering_profile":rendering_profile,
                "train_sha256":file_digest(args.train), "validation_sha256":file_digest(args.validation),
                "holdout_sha256":file_digest(args.holdout),
                "packages":{k:importlib.metadata.version(k) for k in ("torch", "transformers", "peft", "safetensors")},
                "implementation":{p.name:file_digest(p) for p in sorted(Path(__file__).parent.glob("*.py"))}}
    if args.resume and (args.out / "inputs.json").exists():
        if json.loads((args.out / "inputs.json").read_text()) != manifest:
            raise ValueError("resume inputs changed; model, data, tokenizer, code, and optimizer settings must match")
        if (args.out / "result.json").exists():
            completed = json.loads((args.out / "result.json").read_text())
            if completed["inputs_sha256"] != digest(manifest) or completed["adapter"] != inventory(args.out / "adapter"):
                raise ValueError("completed run artifacts changed")
            return completed
    else:
        if (args.out / "checkpoints").exists() or (args.out / "adapter").exists():
            raise ValueError("run artifacts have no input manifest")
        atomic_json(args.out / "inputs.json", manifest)
    dtype = torch.float32 if args.device == "cpu" else torch.bfloat16
    model = AutoModelForCausalLM.from_pretrained(args.model, local_files_only=True, trust_remote_code=False, dtype=dtype).to(args.device)
    # A regex (re:...) matches full module paths and confines LoRA to the language
    # model of a multimodal checkpoint; a list matches module names anywhere.
    targets = args.targets[3:] if args.targets.startswith("re:") else [t for t in args.targets.split(",") if t]
    if not targets:
        raise ValueError("no LoRA target modules")
    modules = [name for name, _ in model.named_modules()]
    model = get_peft_model(model, LoraConfig(r=args.rank, lora_alpha=args.lora_alpha, lora_dropout=args.lora_dropout,
                                           target_modules=targets, task_type="CAUSAL_LM"))
    confined_adapters(modules, [name for name, module in model.base_model.model.named_modules()
                                if isinstance(module, LoraLayer)], args.adapted_modules)
    model.config.use_cache = False
    model.gradient_checkpointing_enable(gradient_checkpointing_kwargs={"use_reentrant":False})
    model.enable_input_require_grads()
    optimizer = torch.optim.AdamW([p for p in model.parameters() if p.requires_grad], lr=args.learning_rate,
                                  weight_decay=args.weight_decay)
    def loss(sample):
        return scores(model, sample, args.device)[1]
    with attention_kernels(args.device):
        progress = run_loop(model, optimizer, training, validation, loss, args, manifest, started)
    if progress["status"] != "complete":
        return progress
    if source != inventory(args.model):
        raise ValueError("checkpoint changed during training")
    if manifest["train_sha256"] != file_digest(args.train) or manifest["validation_sha256"] != file_digest(args.validation) or manifest["holdout_sha256"] != file_digest(args.holdout):
        raise ValueError("dataset changed during training")
    staged = args.out / (".adapter-" + uuid.uuid4().hex)
    model.save_pretrained(staged, safe_serialization=True)
    tokenizer.save_pretrained(staged)
    for path in staged.rglob("*"):
        if path.is_file():
            with path.open("rb") as stream:
                os.fsync(stream.fileno())
    sync_directory(staged)
    if (args.out / "adapter").exists():
        os.rename(args.out / "adapter", args.out / (".interrupted-adapter-" + uuid.uuid4().hex))
    os.rename(staged, args.out / "adapter")
    sync_directory(args.out)
    result = {"inputs_sha256":digest(manifest),"history":progress["history"],
              "adapter":inventory(args.out / "adapter"),"resources":progress}
    atomic_json(args.out / "result.json", result)
    return result


def parser():
    p = argparse.ArgumentParser(description=__doc__)
    for name in ("model", "train", "validation", "holdout", "out"):
        p.add_argument("--"+name, type=Path, required=True)
    p.add_argument("--mode", choices=("sft",), required=True)
    p.add_argument("--device", default="cpu")
    p.add_argument("--targets", required=True, help="Comma-separated LoRA module names, or re:<regex> over full module paths")
    p.add_argument("--adapted-modules", type=int, required=True, help="Exact number of modules the targets adapt")
    p.add_argument("--max-length", type=int, required=True)
    # The recipe has one owner, the caller: none of its values has a default here.
    p.add_argument("--rank", type=int, required=True)
    p.add_argument("--lora-alpha", type=int, required=True)
    p.add_argument("--lora-dropout", type=float, required=True)
    p.add_argument("--epochs", type=int, required=True)
    p.add_argument("--seed", type=int, required=True)
    p.add_argument("--learning-rate", type=float, required=True, help="Peak rate, reached after warmup")
    p.add_argument("--warmup-ratio", type=float, required=True, help="Share of all updates spent warming up linearly")
    p.add_argument("--final-learning-rate-ratio", type=float, required=True, help="Share of the peak the cosine decay ends at")
    p.add_argument("--accumulation", type=int, required=True, help="Rows whose mean gradient makes one update")
    p.add_argument("--weight-decay", type=float, required=True)
    p.add_argument("--max-grad-norm", type=float, required=True)
    p.add_argument("--resume", action="store_true")
    p.add_argument("--max-seconds", type=float, default=0, help="Pause between operations after this wall-time budget; zero disables")
    p.add_argument("--max-updates", type=int, default=0, help="Bounded pilot updates per invocation; resume continues")
    p.add_argument("--checkpoint-every", type=int, default=10)
    p.add_argument("--keep-checkpoints", type=int, default=3)
    p.add_argument("--checkpoint-mirror", type=Path, help="Independent durable filesystem for verified checkpoint generations")
    return p


if __name__ == "__main__":
    print(json.dumps(train(parser().parse_args()), indent=2))

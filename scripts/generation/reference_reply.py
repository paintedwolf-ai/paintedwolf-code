"""Sample reference continuations for a captured assistant text boundary."""

import argparse
import copy
import json
import struct
import subprocess
import hashlib
from pathlib import Path

import mlx.core as mx
from mlx_lm.models.cache import make_prompt_cache
import numpy as np
from mlx_lm.utils import load_model
from tokenizers import Tokenizer

from native_reply import periodic_tail
from reference_logits import evaluate


def frame(stream, payload):
    stream.write(struct.pack("<I", len(payload)) + payload)
    stream.flush()


def sample(model, cache, logits, tokenizer, bench, directory, contract, settings, seed, allowance):
    result = []
    stop = "max_tokens"
    params = {"contract": contract, "seed": seed, "temperature": settings["temperature"],
              "top_k": settings["top_k"], "top_p": settings["top_p"],
              "eos": settings["eos_token_id"], "suppressed": settings.get("suppress_tokens", [])}
    with subprocess.Popen([bench, "--sample-reference-rows", directory],
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE) as sampler:
        try:
            frame(sampler.stdin, json.dumps(params).encode())
            for _ in range(allowance):
                frame(sampler.stdin, np.asarray(logits.astype(mx.float32)).astype("<f4").tobytes())
                if sampler.stdout.read(4) != struct.pack("<I", 4):
                    raise RuntimeError("invalid sampler reply")
                token, = struct.unpack("<I", sampler.stdout.read(4))
                result.append(token)
                if token in settings["eos_token_id"]:
                    stop = "eos"
                    break
                if periodic_tail(result):
                    stop = "harness_periodic_tail"
                    break
                logits = model(mx.array([[token]]), cache=cache)
                mx.eval(logits, [layer.state for layer in cache])
        finally:
            sampler.stdin.close()
        if sampler.wait():
            raise RuntimeError("reference sampler failed")
    raw = struct.pack("<" + "I" * len(result), *result)
    return dict(tokens=result, token_sha256=hashlib.sha256(raw).hexdigest(),
                text=tokenizer.decode(result, skip_special_tokens=False), stop=stop)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("model", type=Path)
    parser.add_argument("fixtures", type=Path, nargs="+")
    parser.add_argument("--seeds", type=int, nargs="+", required=True)
    parser.add_argument("--sampler", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--memory-limit", type=int, required=True)
    parser.add_argument("--modes", choices=("cold", "cached"), nargs="+", default=["cold", "cached"])
    parser.add_argument("--masking", choices=("on", "off", "both"), default="both")
    args = parser.parse_args()
    mx.set_memory_limit(args.memory_limit)
    mx.set_wired_limit(0)
    mx.set_cache_limit(128 << 20)
    model, _ = load_model(args.model, lazy=True)
    mx.eval(model.parameters())
    settings = json.loads((args.model / "generation_config.json").read_text())
    tokenizer = Tokenizer.from_file(str(args.model / "tokenizer.json"))
    with args.output.open("w") as out:
        for file in args.fixtures:
            fixture = json.loads(file.read_text())
            tokens = fixture["prompt_tokens"]
            boundary = fixture["checkpoint_tokens"]
            cache = make_prompt_cache(model)
            evaluate(model, cache, tokens[:boundary], 128)
            saved = copy.deepcopy(cache) if "cached" in args.modes else None
            for mode in args.modes:
                active = cache if mode == "cold" else saved
                logits = evaluate(model, active, tokens[boundary:], 128)
                mx.eval(logits)
                for masked in {"on": (True,), "off": (False,), "both": (True, False)}[args.masking]:
                    for seed in args.seeds:
                        contract = dict(fixture["output_contract"], allow_thought=not masked)
                        trial = sample(model, copy.deepcopy(active), logits, tokenizer, args.sampler,
                                       args.model, contract, settings, seed, 16384)
                        print(json.dumps(dict(case=file.stem, mode=mode, seed=seed, masked=masked,
                                              **trial)), file=out, flush=True)
            mx.clear_cache()


if __name__ == "__main__":
    main()

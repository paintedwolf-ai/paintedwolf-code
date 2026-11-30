"""Sample reference continuations for a captured assistant text boundary."""

import argparse
import copy
import json
import struct
import hashlib
from pathlib import Path

import mlx.core as mx
from mlx_lm.models.cache import make_prompt_cache
from mlx_lm.sample_utils import make_sampler
from mlx_lm.utils import load_model
from tokenizers import Tokenizer

from reference_logits import evaluate


def cycle(tokens):
    if len(tokens) < 64:
        return False
    tail = tokens[-64:]
    return any(tail[size:] == tail[:-size] for size in range(1, 17))


def sample(model, cache, logits, tokenizer, masked, seed, allowance):
    mx.random.seed(seed)
    sampler = make_sampler(temp=1, top_k=64, top_p=0.95)
    result = []
    stop = "max_tokens"
    for _ in range(allowance):
        scores = logits.reshape(-1)
        if masked:
            scores = mx.where(mx.arange(scores.size) == 100, -mx.inf, scores)
        token = sampler(scores - mx.logsumexp(scores)).item()
        result.append(token)
        if token in (1, 106):
            stop = "eos"
            break
        if cycle(result):
            stop = "harness_periodic_tail"
            break
        logits = model(mx.array([[token]]), cache=cache)
        mx.eval(logits, [layer.state for layer in cache])
    raw = struct.pack("<" + "I" * len(result), *result)
    return dict(tokens=result, token_sha256=hashlib.sha256(raw).hexdigest(),
                text=tokenizer.decode(result, skip_special_tokens=False), stop=stop)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("model", type=Path)
    parser.add_argument("fixtures", type=Path, nargs="+")
    parser.add_argument("--seeds", type=int, nargs="+", required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--memory-limit", type=int, required=True)
    args = parser.parse_args()
    mx.set_memory_limit(args.memory_limit)
    mx.set_wired_limit(0)
    mx.set_cache_limit(128 << 20)
    model, _ = load_model(args.model, lazy=True)
    mx.eval(model.parameters())
    tokenizer = Tokenizer.from_file(str(args.model / "tokenizer.json"))
    with args.output.open("w") as out:
        for file in args.fixtures:
            fixture = json.loads(file.read_text())
            tokens = fixture["prompt_tokens"]
            boundary = fixture["checkpoint_tokens"]
            cache = make_prompt_cache(model)
            evaluate(model, cache, tokens[:boundary], 128)
            logits = evaluate(model, cache, tokens[boundary:], 128)
            mx.eval(logits)
            for masked in (True, False):
                for seed in args.seeds:
                    trial = sample(model, copy.deepcopy(cache), logits, tokenizer, masked, seed, 16384)
                    print(json.dumps(dict(case=file.stem, seed=seed, masked=masked, **trial)), file=out, flush=True)
            mx.clear_cache()


if __name__ == "__main__":
    main()

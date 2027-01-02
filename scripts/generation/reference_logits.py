"""Evaluate a captured native prompt in the pinned independent MLX implementation."""

import argparse
import copy
import json
from pathlib import Path

import mlx.core as mx
import numpy as np
from mlx_lm.models.cache import make_prompt_cache
from mlx_lm.utils import load_model


def evaluate(model, cache, tokens, step):
    logits = None
    for offset in range(0, len(tokens), step):
        logits = model(mx.array([tokens[offset:offset + step]]), cache=cache)
        mx.eval([layer.state for layer in cache])
    return logits[:, -1, :].astype(mx.float32)


def capture(model, spec, target):
    tokens = spec["prompt_tokens"]
    checkpoint = spec["checkpoint_tokens"]
    if not 0 < checkpoint < len(tokens) <= 65536:
        raise ValueError("expected a valid native cache boundary")
    cache = make_prompt_cache(model)
    evaluate(model, cache, tokens[:checkpoint], 128)
    saved = copy.deepcopy(cache)
    for mode, prefix in [("cold", cache), ("cached", saved)]:
        logits = np.asarray(evaluate(model, prefix, tokens[checkpoint:], 128)).reshape(-1)
        if not np.isfinite(logits).all():
            raise ValueError("non-finite reference logits")
        logits.astype("<f4").tofile(target.with_name(f"{target.name}.{mode}.f32"))
        top = np.argsort(-logits, kind="stable")[:8]
        print(json.dumps(dict(case=target.name, mode=mode, top=top.tolist(),
                              logits=logits[top].tolist(), peak=mx.get_peak_memory())), flush=True)


def fixture_targets(fixtures, output):
    targets = []
    seen = set()
    for file in fixtures:
        name = file.stem
        if name in seen:
            raise ValueError("duplicate fixture name: " + name)
        seen.add(name)
        targets.append((file, output / name))
    return targets


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("model", type=Path)
    parser.add_argument("fixtures", type=Path, nargs="+")
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--memory-limit", type=int, required=True)
    args = parser.parse_args()
    targets = fixture_targets(args.fixtures, args.output)
    mx.set_memory_limit(args.memory_limit)
    mx.set_wired_limit(0)
    mx.set_cache_limit(128 << 20)
    model, _ = load_model(args.model, lazy=True)
    mx.eval(model.parameters())
    for file, target in targets:
        capture(model, json.loads(file.read_text()), target)
        mx.clear_cache()


if __name__ == "__main__":
    main()

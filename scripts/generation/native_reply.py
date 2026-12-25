"""Replay captured decision tokens through the production executor and sampler."""

import argparse
import hashlib
import json
from pathlib import Path
import struct
import subprocess
import time

from native_bench import Client
from tokenizers import Tokenizer


MASKING_MODES = {"on": (True,), "off": (False,), "both": (True, False)}


def periodic_tail(tokens):
    for window, start, end in ((64, 1, 16), (512, 17, 128)):
        if len(tokens) < window or len(tokens) % 32:
            continue
        tail = tokens[-window:]
        if any(tail[size:] == tail[:-size] for size in range(start, end + 1)):
            return True
    return False


def replay(client, fixture, request_id, settings, seed, masked):
    started = time.monotonic()
    response = client.call("begin", request=dict(
        fixture, request_id=request_id, max_new_tokens=16384, seed=seed,
        output_contract=dict(fixture["output_contract"], allow_thought=not masked),
        **{key: settings[key] for key in ("temperature", "top_p", "top_k")},
    ))
    tokens = []
    first = None
    while True:
        progress = client.call("advance", request_id=request_id)["progress"]
        if progress["token"] is not None:
            if first is None:
                first = time.monotonic() - started
            tokens.append(progress["token"])
        stop = progress["stop_reason"]
        if stop:
            break
        if periodic_tail(tokens):
            client.call("cancel", request_id=request_id)
            stop = "harness_periodic_tail"
            break
    raw = struct.pack("<" + "I" * len(tokens), *tokens)
    return dict(tokens=tokens, token_sha256=hashlib.sha256(raw).hexdigest(),
                stop=stop, first_token_seconds=first, elapsed_seconds=time.monotonic()-started,
                reused_prefix_tokens=response["reused_prefix_tokens"])


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("binary", type=Path)
    parser.add_argument("model", type=Path)
    parser.add_argument("fixtures", type=Path, nargs="+")
    parser.add_argument("--metallib", type=Path, required=True)
    parser.add_argument("--artifact-id", required=True)
    parser.add_argument("--seeds", type=int, nargs="+", required=True)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--masking", choices=tuple(MASKING_MODES), default="both")
    args = parser.parse_args()
    settings = json.loads((args.model / "generation_config.json").read_text())
    tokenizer = Tokenizer.from_file(str(args.model / "tokenizer.json"))
    command = [args.binary, "--model", args.model, "--artifact-id", args.artifact_id,
               "--metallib", args.metallib]
    fixtures = [(f.stem, json.loads(f.read_text())) for f in args.fixtures]
    context = max(len(f["prompt_tokens"]) for _, f in fixtures) + 16384
    process = subprocess.Popen(command, stdin=subprocess.PIPE, stdout=subprocess.PIPE, bufsize=0)
    try:
        client = Client(process)
        client.call("hello")
        plan = client.call("inspect", context_tokens=context, prefill_chunk=128)["plan"]
        client.call("load", context_tokens=context, prefill_chunk=128,
                    device_budget_bytes=plan["device_reservation_bytes"],
                    host_budget_bytes=plan["host_reservation_bytes"])
        request_id = 0
        with args.output.open("x") as output:
            for seed in args.seeds:
                for name, fixture in fixtures:
                    for masked in MASKING_MODES[args.masking]:
                        client.call("clear_prefix")
                        for mode in ("cold", "cached"):
                            request_id += 1
                            result = replay(client, fixture, request_id, settings, seed, masked)
                            row = dict(case=name, seed=seed, mode=mode, masked=masked, **result,
                                       text=tokenizer.decode(result["tokens"], skip_special_tokens=False))
                            print(json.dumps(row), file=output, flush=True)
        client.call("unload")
        client.call("shutdown")
        if process.wait(timeout=30):
            raise RuntimeError("runner exited unsuccessfully")
    finally:
        if process.poll() is None:
            process.kill()
        process.wait()


if __name__ == "__main__":
    main()

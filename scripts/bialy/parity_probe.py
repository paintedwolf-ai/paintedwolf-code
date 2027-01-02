#!/usr/bin/env python3
"""Compare trainer and native-engine predictions on identical turn inputs.

The head must record the encoding settings it trained with, and they must be the
ones the engine serves at. The trainer's side encodes the tools question as the
corpus declares it, each option on its own row for an independent head, the way
the head was trained and the engine asks it. Exit 0 when they match and the engine agrees within
--tolerance, 1 on a mismatch or a larger gap, 2 when the head records no settings
or nothing was compared (no --engine, or no complete turns).

Usage: parity_probe.py --model ID --head FILE --examples FILE [--engine LAUNCHER] [--n 6]
                       [--corpus <decide dir>/corpus.json] [--tolerance 0.001]
"""
import argparse
import json
import math
import os
import subprocess
import sys

os.environ.setdefault("TRANSFORMERS_OFFLINE", "1")
os.environ.setdefault("TOKENIZERS_PARALLELISM", "false")

import torch  # noqa: E402
import laya  # noqa: E402
from safetensors.torch import load_file  # noqa: E402

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
from replay_eval import decide_request  # noqa: E402
import headfile  # noqa: E402
import rows as rowfile  # noqa: E402
from corpus import Corpus, decide_dir  # noqa: E402
from train import forward_head, independent_items, multi_item, precompute, state_text  # noqa: E402


def probe_items(tok, corpus, ex, context, head_max_len):
    """The tools question of one turn as the trainer encodes it, and the option names each
    item answers: one item per option for an independent head, one item for a joint one."""
    tools_q = corpus.tools_question(ex["offered"]["loadable"])
    unlabelled = {k: 0 for k in tools_q["options"]}
    if tools_q.get("independent"):
        return [[name] for name in tools_q["options"]], independent_items(
            tok, state_text(ex["state"]), tools_q, unlabelled, context, head_max_len, "tools", ex["host"])
    item = multi_item(tok, state_text(ex["state"]), tools_q, unlabelled, context, head_max_len, "tools")
    return [list(tools_q["options"].keys())[: len(item["markers"])]], [item]


def torch_probs(agent, model, corpus, ex, device):
    context = int(agent.cfg.get("max_len", 512))
    head_max_len = min(int(corpus.state_spec.get("head_tokens", 512)), context - 64)
    rows, items = probe_items(agent.tok, corpus, ex, context, head_max_len)
    probabilities = {}
    for names, item, f in zip(rows, items, precompute(agent, items, device)):
        with torch.no_grad():
            logits = forward_head(model, f["h"][None].to(device), f["att"][None].to(device), f["marker_pos"][None].to(device),
                                  f["marker_mask"][None].to(device), torch.tensor([item["qtype"]], device=device))[0].cpu()
        probabilities.update(zip(names, torch.sigmoid(logits[: len(names)]).tolist()))
    return probabilities


def engine_probs(proc, corpus, ex):
    req = decide_request(ex["state"], corpus.row_questions(ex))
    proc.stdin.write(json.dumps(req) + "\n")
    proc.stdin.flush()
    return json.loads(proc.stdout.readline())["answers"]["tools"]["probabilities"]


def compare_probs(trainer_probs, engine_probs):
    """Compare trainer and engine probability maps; require identical keys and finite values."""
    trainer_keys = set(trainer_probs)
    engine_keys = set(engine_probs)
    if trainer_keys != engine_keys:
        missing = sorted(trainer_keys - engine_keys)
        extra = sorted(engine_keys - trainer_keys)
        raise ValueError(f"answer key mismatch: missing={missing} extra={extra}")
    worst = 0.0
    for key, t_val in trainer_probs.items():
        e_val = engine_probs[key]
        if not (isinstance(t_val, (int, float)) and math.isfinite(t_val)):
            raise ValueError(f"non-finite trainer probability for {key!r}: {t_val!r}")
        if not (isinstance(e_val, (int, float)) and math.isfinite(e_val)):
            raise ValueError(f"non-finite engine probability for {key!r}: {e_val!r}")
        worst = max(worst, abs(e_val - t_val))
    return worst


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--model", required=True)
    ap.add_argument("--head", required=True)
    ap.add_argument("--examples", required=True)
    ap.add_argument("--engine", default=os.environ.get("LYCAON_DECIDE_ENGINE"))
    ap.add_argument("--corpus", default=str(decide_dir() / "corpus.json"))
    ap.add_argument("--n", type=int, default=6)
    ap.add_argument("--tolerance", type=float, default=1e-3, help="the largest engine-trainer probability gap that passes")
    args = ap.parse_args()
    corpus = Corpus.load(args.corpus)
    examples = [ex for ex in rowfile.load(args.examples, corpus=corpus) if not ex["partial"]][: args.n]
    device = os.environ.get("LYCAON_DECIDE_DEVICE") or ("mps" if torch.backends.mps.is_available() else "cpu")
    agent = laya.load(args.model, device=device)
    model = agent.model
    tensors = load_file(args.head, device=device)
    for module in headfile.HEAD_MODULES:
        state = {k[len(module) + 1:]: v for k, v in tensors.items() if k.startswith(module + ".")}
        if state:
            getattr(model, module).load_state_dict(state)
    model.eval()
    # The probe encodes at the checkpoint's context, as the engine does; a head trained at
    # another length would agree here and still have learned from different inputs.
    meta = headfile.read_metadata(args.head)[0]
    context = int(agent.cfg.get("max_len", 512))
    budget = min(int(corpus.state_spec.get("head_tokens", 512)), context - 64)
    if "max_len" not in meta or "head_max_len" not in meta:
        print("parity: unverified; the head records no encoding settings")
        return 2
    if (int(meta["max_len"]), int(meta["head_max_len"])) != (context, budget):
        print("parity: the head was trained at max_len %s, head budget %s; the engine encodes at %d, %d" % (
            meta["max_len"], meta["head_max_len"], context, budget))
        return 1
    proc = None
    if args.engine:
        proc = subprocess.Popen([args.engine], stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True, bufsize=1)
        proc.stdin.write(json.dumps({"method": "hello"}) + "\n")
        proc.stdin.flush()
        proc.stdout.readline()
    worst = 0.0
    for ex in examples:
        pt = torch_probs(agent, model, corpus, ex, device)
        top = sorted(pt.items(), key=lambda kv: -kv[1])[:5]
        truth = sorted(rowfile.truth_tools(ex))
        print("truth", truth)
        print("   trainer top", [(k, round(v, 3)) for k, v in top], "| truth p", [(t, round(pt.get(t, -1), 3)) for t in truth])
        if proc is not None:
            pe = engine_probs(proc, corpus, ex)
            try:
                gap = compare_probs(pt, pe)
            except ValueError as exc:
                print(f"parity: {exc}")
                proc.stdin.close()
                proc.wait()
                return 1
            worst = max(worst, gap)
            print("   engine  top", [(k, round(pe[k], 3)) for k, _ in top], "| max |engine - trainer| %.4f" % gap)
    if proc is not None:
        proc.stdin.close()
        proc.wait()
        print("parity: worst gap %.4f over %d turns" % (worst, len(examples)))
        if worst > args.tolerance:
            return 1
    if proc is None or not examples:
        print("parity: unverified; no engine answers were compared")
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())

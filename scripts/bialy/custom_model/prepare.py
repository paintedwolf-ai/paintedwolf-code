"""Validate and encode complete splits before allocating training resources."""
import importlib.metadata
from itertools import combinations
import json
from pathlib import Path

from checkpoint import exclusive_run
from admission import derive
from common import TRAINING_SPLITS, file_digest, inventory, training_parser, write_new
from data import EncodingExclusion, assert_disjoint, encode, load_split


def prepare(paths, out, tokenizer, max_length, model_identity, checkpoint_matches=None):
    if max_length < 2 or set(paths) != set(TRAINING_SPLITS):
        raise ValueError("preparation requires three splits and a valid token limit")
    with exclusive_run(out, False):
        inputs = {name: file_digest(path) for name, path in paths.items()}
        rows = {name: load_split(path, "system_test" if name == "holdout" else name) for name, path in paths.items()}
        for first, second in combinations(TRAINING_SPLITS, 2):
            assert_disjoint(rows[first], rows[second])
        report = {"schema": "pw-training-preparation/1", "inputs": inputs, "model": model_identity,
                  "max_length": max_length, "splits": {}, "excluded": []}
        for name, values in rows.items():
            lengths = []
            destination = Path(out) / (name + ".jsonl")
            with destination.open("x", encoding="utf-8") as stream:
                for row in values:
                    keys = ("target",) if row["schema"] == "pw-training-row/1" else ("chosen", "rejected")
                    try:
                        tokens = max(len(encode(tokenizer, row, row[key], max_length)["input_ids"]) for key in keys)
                    except EncodingExclusion as exc:
                        report["excluded"].append({"split": name, "request_sha256": row["request_capture"]["sha256"],
                                                   "reason": exc.reason, **exc.details})
                        continue
                    stream.write(json.dumps(row, ensure_ascii=False) + "\n")
                    lengths.append(tokens)
            report["splits"][name] = {"input_rows": len(values), "kept_rows": len(lengths),
                                      "maximum_tokens": max(lengths, default=0), "sha256": file_digest(destination)}
        if inputs != {name: file_digest(path) for name, path in paths.items()}:
            raise ValueError("dataset changed during preparation")
        if checkpoint_matches is not None and not checkpoint_matches():
            raise ValueError("checkpoint changed during preparation")
        report["ready"] = all(value["kept_rows"] for value in report["splits"].values())
        derive([Path(out) / (name + ".jsonl") for name in paths], paths.values(), Path(out) / "source.json")
        write_new(Path(out) / "manifest.json", report)
        return report


def parser():
    p = training_parser(__doc__)
    p.add_argument("--max-length", type=int, required=True)
    return p


if __name__ == "__main__":
    args = parser().parse_args()
    from transformers import AutoTokenizer
    source = inventory(args.model)
    tokenizer = AutoTokenizer.from_pretrained(args.model, local_files_only=True, trust_remote_code=False)
    from rendering import configure_training_renderer, template_sha256
    rendering_profile = configure_training_renderer(tokenizer, args.model)
    identity = {"files": source, "template_sha256": template_sha256(tokenizer.chat_template),
                "rendering_profile": rendering_profile,
                "transformers": importlib.metadata.version("transformers")}
    report = prepare({name: getattr(args, name) for name in TRAINING_SPLITS},
                     args.out, tokenizer, args.max_length, identity, lambda: inventory(args.model) == source)
    print(json.dumps(report, indent=2))
    raise SystemExit(0 if report["ready"] else 2)

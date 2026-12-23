#!/usr/bin/env python3
"""Compare a copied Go module with its recorded upstream files and its patch.

`check` undoes the patch on the copy and compares every file with the digest in
UPSTREAM-MANIFEST.json, so the manifest and the patch together account for the
whole copy. `write` makes the patch again from the copy and the upstream module.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

MANIFEST = "UPSTREAM-MANIFEST.json"


def files(root):
    return {path.relative_to(root).as_posix() for path in root.rglob("*") if path.is_file()}


def source_files(copy):
    return files(copy) - {MANIFEST, f"{copy.name}.patch"}


def included(copy):
    records = json.loads((copy / MANIFEST).read_text())["files"]
    return {record["path"]: record["sha256"] for record in records if record["included"]}


def place(source, names, target):
    target.mkdir()
    for name in names:
        (target / name).parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(source / name, target / name)


def check(copy):
    """Return one line for each difference; none when the record is the copy."""
    recorded = included(copy)
    with tempfile.TemporaryDirectory() as scratch:
        root = Path(scratch) / "copy"
        place(copy, source_files(copy), root)
        undo = subprocess.run(
            ["git", "apply", "--reverse", "--whitespace=nowarn", str((copy / f"{copy.name}.patch").resolve())],
            cwd=root, env={"PATH": os.environ["PATH"], "GIT_CEILING_DIRECTORIES": scratch},
            capture_output=True, text=True, check=False)
        if undo.returncode:
            return [f"the patch does not come off the copy: {undo.stderr.strip()}"]
        left = files(root)
        problems = [f"{name} is neither an included upstream file nor added by the patch" for name in sorted(left - set(recorded))]
        problems += [f"{name} is recorded as included and is not in the copy" for name in sorted(set(recorded) - left)]
        problems += [f"{name} differs from upstream outside the patch" for name in sorted(left & set(recorded))
                     if hashlib.sha256((root / name).read_bytes()).hexdigest() != recorded[name]]
        return problems


def write(copy, upstream):
    """Record which upstream files the copy holds and every change to them."""
    manifest = copy / MANIFEST
    record = json.loads(manifest.read_text())
    held = source_files(copy)
    for entry in record["files"]:
        entry["included"] = entry["path"] in held
        if hashlib.sha256((upstream / entry["path"]).read_bytes()).hexdigest() != entry["sha256"]:
            raise SystemExit(f"{upstream / entry['path']} is not the recorded upstream file")
    with tempfile.TemporaryDirectory() as scratch:
        place(upstream, [entry["path"] for entry in record["files"] if entry["included"]], Path(scratch) / "a")
        place(copy, held, Path(scratch) / "b")
        diff = subprocess.run(["git", "diff", "--no-index", "--no-prefix", "--no-color", "--no-ext-diff", "a", "b"],
                              cwd=scratch, capture_output=True, check=False)
        if diff.returncode > 1:
            raise SystemExit(diff.stderr.decode())
    (copy / f"{copy.name}.patch").write_bytes(diff.stdout)
    manifest.write_text(json.dumps(record, indent=2) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("check", "write"))
    parser.add_argument("copy", type=Path)
    parser.add_argument("upstream", type=Path, nargs="?", help="the unpacked upstream module, for write")
    args = parser.parse_args()
    if args.action == "write":
        if args.upstream is None:
            parser.error("write needs the unpacked upstream module")
        write(args.copy, args.upstream)
    problems = check(args.copy)
    print("\n".join(problems) or f"{args.copy}: the manifest and the patch give the copy")
    return bool(problems)


if __name__ == "__main__":
    sys.exit(main())

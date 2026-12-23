#!/usr/bin/env python3
"""Prepare pinned decision heads during setup or stage a verified local bundle."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import struct
import sys
import tempfile

_SCRIPTS_DIR = str(Path(__file__).resolve().parent)
if _SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, _SCRIPTS_DIR)

from artifact_paths import bin_dir
from ci_policy.download import download_file

REQUIRED = {"turn-load", "unit-rank", "code-rank"}
ALLOWED = REQUIRED | {"web-rank"}
COMMIT = re.compile(r"[0-9a-f]{40}")


def source_errors(source):
    """What a release's `source` lacks to trace its heads to the Hub revisions a build
    downloads and the Bialy commit that trained them."""
    errors = []
    for part, pin in (("heads", "revision"), ("dataset", "revision"), ("factory", "commit")):
        entry = (source or {}).get(part) or {}
        if not entry.get("repo") or not entry.get("tag"):
            errors.append(f"source.{part} needs repo and tag")
        if not COMMIT.fullmatch(str(entry.get(pin, ""))):
            errors.append(f"source.{part}.{pin} must be a full 40-character commit")
    return errors


def metadata(path):
    with path.open("rb") as source:
        prefix = source.read(8)
        if len(prefix) != 8:
            raise ValueError(f"{path.name}: missing safetensors header")
        length = struct.unpack("<Q", prefix)[0]
        if length > 1024 * 1024:
            raise ValueError(f"{path.name}: oversized safetensors header")
        return json.loads(source.read(length)).get("__metadata__", {})


def read_manifest(manifest_path):
    manifest = json.loads(manifest_path.read_text())
    heads = manifest.get("heads", {})
    if manifest.get("version") != 1 or not REQUIRED <= heads.keys() <= ALLOWED:
        raise ValueError("manifest must pin turn-load, unit-rank and code-rank; web-rank is optional")
    if not manifest.get("release") or not manifest.get("backbone", {}).get("model"):
        raise ValueError("manifest must identify the release and backbone model")
    errors = source_errors(manifest.get("source"))
    if errors:
        raise ValueError("manifest must name the release's source: " + "; ".join(errors))
    if manifest["source"]["heads"]["tag"] != manifest["release"]:
        raise ValueError("source.heads.tag must be the release the manifest names")
    preload = manifest.get("preload", {})
    if not preload.get("catalog_revision") or not isinstance(preload.get("options"), dict) or not preload["options"]:
        raise ValueError("manifest must pin the preload catalog and option texts")
    if preload.get("encoding") not in ("joint", "independent") or any(not isinstance(preload.get(k), int) or preload[k] <= 0 for k in ("max_len", "head_tokens")):
        raise ValueError("manifest must identify the preload encoding and token budgets")
    for name, pin in heads.items():
        if not re.fullmatch(r"[0-9a-f]{64}", pin.get("sha256", "")):
            raise ValueError(f"{name}: invalid pinned SHA256")
    return manifest


def cache_dir(manifest):
    """This release's copy in the tool directory that checkouts of other releases share."""
    release, revision = manifest["release"], manifest["source"]["heads"]["revision"]
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*", release):
        raise ValueError(f"release {release!r} cannot name a directory")
    return bin_dir() / "decide-heads" / f"{release}-{revision}"


def verify(manifest, source, prepared=None):
    preload = manifest["preload"]
    for name, pin in manifest["heads"].items():
        expected = pin["sha256"]
        artifact = source / f"{name}.safetensors"
        if not artifact.is_file():
            raise ValueError(f"{artifact}: required head missing; run ./task setup-dev or set BIALY_HEADS_DIR")
        if prepared is not None:
            shutil.copyfile(artifact, prepared / artifact.name)
            artifact = prepared / artifact.name
        actual = hashlib.sha256(artifact.read_bytes()).hexdigest()
        if actual != expected:
            raise ValueError(f"{name}: SHA256 {actual} does not match release {expected}")
        header = metadata(artifact)
        if header.get("format") != "pw-decide-head/1" or header.get("model") != manifest["backbone"]["model"]:
            raise ValueError(f"{name}: head format or backbone differs from the release")
        if name == "turn-load":
            if header.get("corpus") != preload["catalog_revision"]:
                raise ValueError("turn-load: training corpus differs from the release vocabulary")
            if header.get("tool_encoding", "joint") != preload["encoding"] or header.get("max_len") != str(preload["max_len"]) or header.get("head_max_len") != str(preload["head_tokens"]):
                raise ValueError("turn-load: encoding differs from the release vocabulary")
        if header.get("label") != pin.get("label"):
            raise ValueError(f"{name}: head label differs from the release")


def stage(manifest_path, source, destination):
    manifest = read_manifest(manifest_path)
    destination.parent.mkdir(parents=True, exist_ok=True)
    # Verify the copied bytes before replacing any existing staged release.
    with tempfile.TemporaryDirectory(prefix=".decide-heads-", dir=destination.parent) as tmp:
        prepared = Path(tmp) / "heads"
        prepared.mkdir()
        verify(manifest, source, prepared)
        (prepared / "release.json").write_text(json.dumps(manifest, indent=2) + "\n")
        if destination.exists():
            shutil.rmtree(destination)
        shutil.move(str(prepared), str(destination))
    return manifest["release"]


def provision(manifest_path):
    """Only setup may fetch. An explicit local bundle must stand on its own."""
    manifest = read_manifest(manifest_path)
    cache = cache_dir(manifest)
    override = os.environ.get("BIALY_HEADS_DIR")
    if override:
        verify(manifest, Path(override))
        return manifest["release"]

    cache.parent.mkdir(parents=True, exist_ok=True)
    with (cache.parent / f"{cache.name}.lock").open("a") as lock:
        if os.name != "nt":
            import fcntl
            fcntl.flock(lock, fcntl.LOCK_EX)
        try:
            verify(manifest, cache)
        except ValueError:
            download_heads(manifest, cache)
    return manifest["release"]


def download_heads(manifest, cache):
    origin = manifest["source"]["heads"]
    if not re.fullmatch(r"[A-Za-z0-9_-]+/[A-Za-z0-9_-]+", origin["repo"]):
        raise ValueError("invalid heads repository")
    with tempfile.TemporaryDirectory(dir=cache.parent) as tmp:
        download = Path(tmp)
        for name, pin in manifest["heads"].items():
            url = f"https://huggingface.co/{origin['repo']}/resolve/{origin['revision']}/{name}.safetensors"
            download_file(
                url,
                download / f"{name}.safetensors",
                sha256=pin["sha256"],
                https_only=True,
                socket_timeout=60.0,
                total_timeout=600.0,
            )
        verify(manifest, download)
        (download / "release.json").write_text(json.dumps(manifest, indent=2) + "\n")
        # Never publish bytes from an incomplete download.
        cache.mkdir(exist_ok=True)
        for name in manifest["heads"]:
            artifact = download / f"{name}.safetensors"
            artifact.replace(cache / artifact.name)
        (download / "release.json").replace(cache / "release.json")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--source", type=Path)
    mode.add_argument("--provision", action="store_true")
    mode.add_argument("--cache-dir", action="store_true", help="print where --provision keeps this release")
    parser.add_argument("--manifest", type=Path, required=True)
    parser.add_argument("--destination", type=Path)
    args = parser.parse_args()
    if (args.source is None) != (args.destination is None):
        parser.error("--source and --destination go together")
    try:
        if args.cache_dir:
            print(cache_dir(read_manifest(args.manifest)))
            return
        if args.provision:
            release = provision(args.manifest)
        else:
            release = stage(args.manifest, args.source, args.destination)
    except (ValueError, OSError) as error:
        parser.exit(1, f"stage-decide-heads: {error}\n")
    print(f"stage-decide-heads: verified {release}")


if __name__ == "__main__":
    main()

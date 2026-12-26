#!/usr/bin/env python3
"""Write or verify the Linux package manifest of executable digests.

`generate` hashes every executable the package installs, as the build staged
it, and writes `manifest.json` (shape: packaging/linux/manifest/manifest.schema.json).
`seal-tree` re-digests those executables inside the tree the packages are built
from, after bundling has patched the shell.
`verify-tree` reads the manifest inside an extracted package tree and checks
that every listed executable is present with the recorded digest and size, so
staging proves the shipped manifest describes the shipped bytes.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import stat
import sys

from linux_release.payload import load as load_payload
from linux_release.payload_inventory import (
    FORMAT_VERSION,
    Executable,
    PackageManifest,
    collect as collect_payload,
    tree as payload_tree,
    validate_payload,
)

PAYLOAD = load_payload()

PACKAGE_NAME = "painted-wolf-code"
INSTALL_ROOT = "/opt/painted-wolf-code"
SHELL_EXECUTABLE = "/opt/painted-wolf-code/bin/painted-wolf-code"
HELPERS = tuple(PAYLOAD["helpers"])
ENTRY_POINTS = tuple(PAYLOAD["entry_points"])
BOOTSTRAP = PAYLOAD["setuid_bootstrap"]
LAUNCH_CATALOG = "protected-launch.json"
ARCHITECTURES = {"x86_64-unknown-linux-gnu": "x86_64", "aarch64-unknown-linux-gnu": "aarch64"}
HEX_DIGEST = re.compile(r"^[0-9a-f]{64}$")
# The Rust crate installed-manifest refuses a manifest beyond these limits;
# Go's MaxManifestBytes is tested against them.
LIMITS = json.loads((Path(__file__).resolve().parent.parent / "packaging/linux/manifest/limits.json").read_text())
MAX_MANIFEST_BYTES = LIMITS["max_bytes"]
MAX_EXECUTABLES = LIMITS["max_executables"]


def encode_manifest(manifest: dict) -> bytes:
    raw = (json.dumps(manifest, indent=2) + "\n").encode("utf-8")
    if len(raw) > MAX_MANIFEST_BYTES:
        raise ValueError(f"manifest exceeds {MAX_MANIFEST_BYTES} bytes ({len(raw)} bytes)")
    return raw


def read_manifest_bytes(path: Path) -> bytes:
    with path.open("rb") as handle:
        raw = handle.read(MAX_MANIFEST_BYTES + 1)
    if len(raw) == 0 or len(raw) > MAX_MANIFEST_BYTES:
        raise ValueError(f"manifest size {len(raw)} bytes is outside 1..{MAX_MANIFEST_BYTES}")
    return raw


def digest(path: Path) -> tuple[str, int]:
    hasher = hashlib.sha256()
    size = 0
    with path.open("rb") as handle:
        while chunk := handle.read(1 << 20):
            hasher.update(chunk)
            size += len(chunk)
    return hasher.hexdigest(), size


def is_executable_file(path: Path) -> bool:
    info = path.lstat()
    return stat.S_ISREG(info.st_mode) and bool(info.st_mode & 0o111)


def entry(installed: str, source: Path) -> dict:
    if not is_executable_file(source):
        raise ValueError(f"{source} for {installed} is not an executable regular file")
    sha, size = digest(source)
    return Executable(path=installed, sha256=sha, size=size)


def generate(args: argparse.Namespace) -> int:
    root: Path = args.root.resolve()
    tauri_dir = root / "lycaon-den" / "src-tauri"
    architecture = ARCHITECTURES.get(args.target)
    if architecture is None:
        raise ValueError(f"unsupported Linux target {args.target}")
    executables = [entry(SHELL_EXECUTABLE, tauri_dir / "target" / args.target / "release" / PACKAGE_NAME)]
    for helper in HELPERS:
        executables.append(entry(f"{INSTALL_ROOT}/bin/{helper}", tauri_dir / "binaries" / f"{helper}-{args.target}"))
    for name in ENTRY_POINTS:
        executables.append(entry(f"/usr/bin/{name}", root / "packaging" / "linux" / "bin" / name))
    executables.append(entry(BOOTSTRAP["path"], tauri_dir / "binaries" / f"{BOOTSTRAP['name']}-{args.target}"))
    engine_root = tauri_dir / "engine-root"
    for dirpath, dirnames, filenames in os.walk(engine_root):
        dirnames.sort()
        for filename in sorted(filenames):
            source = Path(dirpath) / filename
            if source.is_symlink() or not is_executable_file(source):
                continue
            relative = source.relative_to(engine_root).as_posix()
            executables.append(entry(f"{INSTALL_ROOT}/engine-root/{relative}", source))
    sources = {"bin/painted-wolf-code": tauri_dir / "target" / args.target / "release" / PACKAGE_NAME,
               "engine-root": engine_root,
               "release-version": root / "VERSION",
               "THIRD-PARTY-NOTICES.md": tauri_dir / "THIRD-PARTY-NOTICES.md",
               LAUNCH_CATALOG: root / "packaging" / "linux" / LAUNCH_CATALOG}
    sources.update({"bin/" + helper: tauri_dir / "binaries" / f"{helper}-{args.target}" for helper in HELPERS})
    manifest = PackageManifest(
        format_version=FORMAT_VERSION, package=PACKAGE_NAME, version=args.version,
        architecture=architecture, install_root=INSTALL_ROOT,
        executables=sorted(executables, key=lambda row: row["path"]),
        payload=collect_payload(sources, canonical_modes=True),
    )
    validate(manifest)
    encoded = encode_manifest(manifest)
    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_bytes(encoded)
    print(f"linux-package-manifest: {len(executables)} executables recorded in {args.output} ({len(encoded)} bytes)", file=sys.stderr)
    return 0


def validate(manifest: dict) -> None:
    if not isinstance(manifest, dict) or set(manifest) != PackageManifest.__required_keys__:
        raise ValueError("manifest keys do not match the schema")
    if type(manifest["format_version"]) is not int or manifest["format_version"] != FORMAT_VERSION or manifest["package"] != PACKAGE_NAME:
        raise ValueError("manifest identity does not match this package")
    if manifest["install_root"] != INSTALL_ROOT or manifest["architecture"] not in ARCHITECTURES.values():
        raise ValueError("manifest install root or architecture is unsupported")
    if not isinstance(manifest["version"], str) or not manifest["version"]:
        raise ValueError("manifest version is empty")
    rows = manifest["executables"]
    if not isinstance(rows, list) or not rows:
        raise ValueError("manifest lists no executables")
    if len(rows) > MAX_EXECUTABLES:
        raise ValueError(f"manifest lists {len(rows)} executables, limit {MAX_EXECUTABLES}")
    seen: set[str] = set()
    for row in rows:
        if not isinstance(row, dict) or set(row) != Executable.__required_keys__:
            raise ValueError(f"manifest row has unexpected keys: {row}")
        if not isinstance(row["path"], str) or not row["path"].startswith("/") or row["path"] in seen:
            raise ValueError(f"manifest path is relative or repeated: {row['path']}")
        if (not isinstance(row["sha256"], str) or not HEX_DIGEST.fullmatch(row["sha256"])
                or type(row["size"]) is not int or row["size"] < 0):
            raise ValueError(f"manifest digest or size is malformed for {row['path']}")
        seen.add(row["path"])
    for required in (SHELL_EXECUTABLE, *(f"{INSTALL_ROOT}/bin/{helper}" for helper in HELPERS), *(f"/usr/bin/{name}" for name in ENTRY_POINTS),
                     BOOTSTRAP["path"]):
        if required not in seen:
            raise ValueError(f"manifest omits {required}")
    validate_payload(manifest["payload"], rows, manifest["install_root"])


def verify_tree(args: argparse.Namespace) -> int:
    tree: Path = args.tree.resolve()
    manifest_path = tree / INSTALL_ROOT.lstrip("/") / "manifest.json"
    raw = read_manifest_bytes(manifest_path)
    manifest = json.loads(raw.decode("utf-8"))
    validate(manifest)
    if args.version is not None and manifest["version"] != args.version:
        raise ValueError(f"manifest version {manifest['version']} does not equal {args.version}")
    if args.architecture is not None and manifest["architecture"] != args.architecture:
        raise ValueError(f"manifest architecture {manifest['architecture']} does not equal {args.architecture}")
    if manifest["payload"] != payload_tree(tree / INSTALL_ROOT.lstrip("/")):
        raise ValueError("package payload bytes, modes, links or inventory differ from their seal")
    listed = {row["path"] for row in manifest["executables"]}
    for row in manifest["executables"]:
        installed = tree / row["path"].lstrip("/")
        if not is_executable_file(installed):
            raise ValueError(f"manifest lists {row['path']} but the package has no executable there")
        sha, size = digest(installed)
        if sha != row["sha256"] or size != row["size"]:
            raise ValueError(f"manifest digest mismatch for {row['path']}")
    # Every executable the package installs under its roots must be listed.
    for base in (tree / INSTALL_ROOT.lstrip("/"), tree / "usr" / "bin", (tree / BOOTSTRAP["path"].lstrip("/")).parent):
        for dirpath, _, filenames in os.walk(base):
            for filename in filenames:
                path = Path(dirpath) / filename
                if path.is_symlink() or not is_executable_file(path):
                    continue
                installed = "/" + path.relative_to(tree).as_posix()
                if installed not in listed:
                    raise ValueError(f"package installs executable {installed} that the manifest omits")
    print(f"linux-package-manifest: {len(listed)} executables verified under {tree}", file=sys.stderr)
    return 0


def seal_tree(args: argparse.Namespace) -> int:
    """Rewrite a staged tree's manifest from the executables the tree installs.

    Bundling patches the shell executable and packaging normalises modes after
    `generate` ran, so the package manifest is sealed against what will ship.
    """
    tree: Path = args.tree.resolve()
    manifest_path = tree / INSTALL_ROOT.lstrip("/") / "manifest.json"
    manifest = json.loads(read_manifest_bytes(manifest_path).decode("utf-8"))
    validate(manifest)
    rows = []
    for base in (tree / INSTALL_ROOT.lstrip("/"), tree / "usr" / "bin", (tree / BOOTSTRAP["path"].lstrip("/")).parent):
        for dirpath, dirnames, filenames in os.walk(base):
            dirnames.sort()
            for filename in sorted(filenames):
                path = Path(dirpath) / filename
                if not path.is_symlink() and is_executable_file(path):
                    rows.append(entry("/" + path.relative_to(tree).as_posix(), path))
    manifest["executables"] = sorted(rows, key=lambda row: row["path"])
    manifest["payload"] = payload_tree(tree / INSTALL_ROOT.lstrip("/"))
    validate(manifest)
    encoded = encode_manifest(manifest)
    # The staged file may be a hard link to the build output; replace it rather than writing through.
    sealed = manifest_path.with_suffix(".json.sealed")
    sealed.write_bytes(encoded)
    sealed.chmod(0o644)
    sealed.replace(manifest_path)
    print(f"linux-package-manifest: sealed {len(manifest['executables'])} executables in {manifest_path} ({len(encoded)} bytes)", file=sys.stderr)
    return 0


def main() -> int:
    parser = argparse.ArgumentParser()
    commands = parser.add_subparsers(dest="command", required=True)
    gen = commands.add_parser("generate")
    gen.add_argument("--root", type=Path, default=Path(__file__).resolve().parent.parent)
    gen.add_argument("--target", required=True)
    gen.add_argument("--version", required=True)
    gen.add_argument("--output", type=Path, required=True)
    gen.set_defaults(run=generate)
    seal = commands.add_parser("seal-tree")
    seal.add_argument("--tree", type=Path, required=True, help="staged package root")
    seal.set_defaults(run=seal_tree)
    verify = commands.add_parser("verify-tree")
    verify.add_argument("--tree", type=Path, required=True, help="extracted package root")
    verify.add_argument("--version")
    verify.add_argument("--architecture", choices=sorted(ARCHITECTURES.values()))
    verify.set_defaults(run=verify_tree)
    args = parser.parse_args()
    try:
        return args.run(args)
    except (OSError, ValueError, KeyError, TypeError, json.JSONDecodeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())

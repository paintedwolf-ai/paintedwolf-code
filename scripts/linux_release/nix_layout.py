"""Seal final Nix application bytes without making a publisher trust claim."""

from __future__ import annotations

import argparse
import json
from pathlib import Path
import struct
from tempfile import TemporaryDirectory

from . import nix_apparmor, payload_inventory
from .payload import load as load_payload
from .support_matrix import machines

FORMAT_VERSION = payload_inventory.FORMAT_VERSION
PAYLOAD = load_payload()
ROLES = (PAYLOAD["application"], *(role for role in PAYLOAD["helpers"] if role not in PAYLOAD["native_package_only"]))
MACHINES = {name: row["elf_machine"] for name, row in machines().items()}


def write_metadata(path: Path, document: dict):
    with TemporaryDirectory(dir=path.parent) as staging:
        staged = Path(staging) / path.name
        staged.write_text(json.dumps(document, indent=2) + "\n")
        staged.chmod(0o644)
        staged.replace(path)


def elf_architecture(path: Path, architecture: str, required=False):
    with path.open("rb") as source:
        header = source.read(20)
    if not header.startswith(b"\x7fELF"):
        if required:
            raise ValueError(f"application role must remain a real ELF: {path}")
        return
    if (len(header) != 20 or header[4:7] != b"\x02\x01\x01"
            or struct.unpack_from("<H", header, 18)[0] != MACHINES[architecture]):
        raise ValueError(f"ELF differs from the selected native architecture: {path}")


def seal(output: Path, architecture: str, version: str, nix_store: Path) -> dict:
    if architecture not in MACHINES or not version or version != version.strip():
        raise ValueError("select a supported architecture and complete product version")
    if not output.is_absolute() or output.resolve() != output:
        raise ValueError("output must identify the real absolute Nix generation")
    if not nix_store.is_absolute() or nix_store.name != "nix-store":
        raise ValueError("layout requires the selected absolute Nix GC root registrar")
    root = output / "lib/painted-wolf-code"
    for role in ROLES:
        path = root / "bin" / role
        if path.is_symlink() or not path.is_file() or not path.stat().st_mode & 0o111:
            raise ValueError(f"application role must be an installed executable regular file: {role}")
        elf_architecture(path, architecture, required=True)
    for required in ["release-version", "THIRD-PARTY-NOTICES.md", "engine-root"]:
        if not (root / required).exists():
            raise ValueError(f"incomplete application resources: {required}")
    if (root / "release-version").read_text().strip() != version:
        raise ValueError("resource and application product versions differ")
    if not (root / "THIRD-PARTY-NOTICES.md").is_file() or not (root / "THIRD-PARTY-NOTICES.md").stat().st_size:
        raise ValueError("complete dependency notices are required")
    receipt = {"format_version": 1, "output": str(output), "nix_store": str(nix_store)}
    write_metadata(root / "nix-layout.json", receipt)
    executables = []
    payload = payload_inventory.tree(root)
    for item in payload:
        if item["kind"] != "file":
            continue
        path = root / item["path"]
        elf_architecture(path, architecture)
        if item["mode"] & 0o111:
            executables.append(payload_inventory.Executable(path=str(path), sha256=item["sha256"], size=item["size"]))
    payload_inventory.validate_payload(payload, executables, str(root))
    manifest = payload_inventory.PackageManifest(
        format_version=FORMAT_VERSION, package="painted-wolf-code", version=version,
        architecture=architecture, install_root=str(root), executables=executables, payload=payload,
    )
    write_metadata(root / "manifest.json", manifest)
    nix_apparmor.write("engine", root / "bin/pw", output)
    return manifest


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output", type=Path, required=True)
    parser.add_argument("--architecture", choices=MACHINES, required=True)
    parser.add_argument("--version", required=True)
    parser.add_argument("--nix-store", type=Path, required=True)
    args = parser.parse_args()
    try:
        seal(args.output, args.architecture, args.version, args.nix_store)
    except (OSError, ValueError) as exc:
        parser.exit(1, f"Final Nix application manifest refused: {exc}\n")


if __name__ == "__main__":
    main()

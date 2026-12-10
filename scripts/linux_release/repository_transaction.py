"""Publish verified native generations and atomically select retained configurations."""

from __future__ import annotations

import argparse
import fcntl
import json
import os
from pathlib import Path
import shutil
import tempfile
from urllib.parse import urlsplit

from .support_matrix import setup_packages
from .openpgp import selection
from .repository_objects import encoded, immutable, replace
from .repository_objects import OPERATIONS
from .repository_operations import archive_trust, mark_withdrawal, retained, transition
from .repository_validation import admit


def configuration(receipt: dict, url: str, fingerprint: str) -> str:
    if receipt["family"] == "deb":
        return (f"Types: deb\nURIs: {url}/\nSuites: {receipt['channel']}\nComponents: main\n"
                "Signed-By: /etc/apt/keyrings/painted-wolf-code.asc\n")
    if receipt["family"] != "rpm":
        raise ValueError("native configuration requires deb or rpm")
    return (f"[painted-wolf-code-{receipt['channel']}]\nname=Painted Wolf Code\nmirrorlist={url}/mirrorlist\n"
            "enabled=1\ngpgcheck=1\nrepo_gpgcheck=1\ngpgkey=file:///etc/pki/rpm-gpg/painted-wolf-code.asc\n"
            f"# Verify the imported key fingerprint: {fingerprint}\n")


def activate(receipt: dict, generation: Path, channel: Path, base_url: str):
    family = receipt["family"]
    if family == "deb":
        authority = f"dists/{receipt['channel']}/InRelease"
        for row in receipt["objects"]:
            name = row["path"]
            if name == authority:
                continue
            target = channel / name
            data = (generation / name).read_bytes()
            if "/by-hash/" in name or name.startswith("pool/"):
                immutable(target, data)
            else:
                replace(target, data)
        replace(channel / authority, (generation / authority).read_bytes())
    elif family == "rpm":
        replace(channel / "mirrorlist",
                (base_url.rstrip("/") + "/generations/" + generation.name + "/\n").encode())
    else:
        raise ValueError("native activation requires deb or rpm")


def publish(receipt: dict, directory: Path, store: Path, base_url: str, catalog: Path,
            expected: str | None, rehearsal=False, operation="publish") -> dict:
    """One lock owns immutable upload, compare-and-select, and recovery on a local origin."""
    url = urlsplit(base_url)
    if (url.scheme != "https" or not url.netloc or url.query or url.fragment
            or url.username is not None):
        raise ValueError("repository origin requires an HTTPS URL without credentials or query")
    if receipt.get("family") not in setup_packages():
        raise ValueError("repository transaction requires a declared package family")
    admit(receipt, directory, catalog, rehearsal)
    key, public = selection(catalog, rehearsal)
    family, channel = receipt["family"], receipt["channel"]
    store.mkdir(parents=True, exist_ok=True)
    if store.is_symlink():
        raise ValueError("repository origin cannot be a symlink")
    with (store / ".publication.lock").open("a+") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        pointer = store / "channels" / family / channel / "current.json"
        current = json.loads(pointer.read_text()) if pointer.exists() else None
        record = transition(receipt, current, expected, operation)
        retained(store, receipt, operation)
        identity = record["generation"]
        generation = store / "generations" / identity
        manifest = generation / "generation.json"
        # Nothing references the generation until all bytes have been copied and re-admitted.
        for row in receipt["objects"]:
            immutable(generation / row["path"], (directory / row["path"]).read_bytes())
        immutable(manifest, encoded(receipt))
        archive_trust(generation, key, public, rehearsal)
        # Re-admission excludes the separately distributed key from the format inventory.
        with tempfile.TemporaryDirectory(prefix="paintedwolf-publication-readback-") as temporary:
            readback = Path(temporary)
            for row in receipt["objects"]:
                target = readback / row["path"]
                target.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(generation / row["path"], target)
            admit(receipt, readback, catalog, rehearsal)
        config = configuration(receipt, base_url.rstrip("/") + f"/channels/{family}/{channel}", key["fingerprint"])
        immutable(generation / "client.conf", config.encode())
        record = {**record, "configuration": f"generations/{identity}/client.conf"}
        mark_withdrawal(store, record)
        # The package manager consumes one final authority object. All objects reached by
        # an older authority remain available after promotion or recovery.
        activate(receipt, generation, pointer.parent, base_url)
        replace(pointer, encoded(record))
        parent = os.open(pointer.parent, os.O_RDONLY)
        try:
            os.fsync(parent)
        finally:
            os.close(parent)
        return record


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ["directory", "store", "catalog"]:
        parser.add_argument("--" + name, type=Path, required=True)
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--expected-generation")
    parser.add_argument("--rehearsal", action="store_true")
    parser.add_argument("--operation", choices=sorted(OPERATIONS), default="publish")
    args = parser.parse_args()
    try:
        receipt = json.loads((args.directory / "generation.json").read_text())
        print(json.dumps(publish(receipt, args.directory, args.store, args.base_url, args.catalog,
                                 args.expected_generation, args.rehearsal, args.operation), indent=2))
    except (OSError, ValueError, KeyError) as exc:
        parser.exit(1, f"Native repository publication failed: {exc}\n")


if __name__ == "__main__":
    main()

"""Authenticate and retain the exact public pointers used by upgrade rehearsals."""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import urllib.error

_SCRIPTS_DIR = str(Path(__file__).resolve().parents[1])
if _SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, _SCRIPTS_DIR)

from ci_policy.download import fetch_bytes

import feed_signature
import feed_signing
from release_distribution import PUBLIC_READ_HEADERS
from update_keys import generation, validate_binding

ROOT = Path(__file__).resolve().parents[2]
ORIGIN = "https://downloads.paintedwolf.dev"


def digest(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def read_bytes(url: str, limit: int) -> bytes | None:
    try:
        return fetch_bytes(
            url,
            max_bytes=limit,
            headers=PUBLIC_READ_HEADERS,
            no_redirect=True,
            socket_timeout=30.0,
            total_timeout=90.0,
        )
    except urllib.error.HTTPError as error:
        if error.code == 404:
            return None
        raise


def capture(base: str, channel: str, number: int, registry: dict, destination: Path) -> dict | None:
    relative = f"updates/{channel}/key-{number}/latest.json"
    url = f"{base}/{relative}"
    raw = read_bytes(url, 1024 * 1024)
    if raw is None:
        return None
    signature = read_bytes(url + ".sig", 16 * 1024)
    if signature is None:
        raise ValueError("published upgrade pointer signature is missing")
    manifest = json.loads(raw)
    validate_binding(registry, manifest, number)
    path = destination / relative
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(raw)
    path.with_suffix(".json.sig").write_bytes(signature)
    document = signature.decode("utf-8")
    feed_signature.check(document, file=f"latest-{channel}-key-{number}.json", version=manifest["version"], number=number, registry=registry)
    feed_signing.verify(path, document, generation(registry, number)["feed_public_key"])
    subprocess.run(["bash", str(ROOT / "scripts/release-validate-updater-manifest.sh"),
                    "--file", str(path), "--existing"],
                   env={**os.environ, "DOWNLOAD_BASE_URL": base}, check=True)
    return {"channel": channel, "generation": number, "path": relative,
            "manifest_sha256": digest(raw), "signature_sha256": digest(signature), "manifest": manifest}

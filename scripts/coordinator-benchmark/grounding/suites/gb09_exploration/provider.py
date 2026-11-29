"""Install the admitting Fireworks source in an isolated engine."""
from __future__ import annotations

import json
from pathlib import Path
import subprocess
from urllib.parse import urlsplit

from grounding.sidecar_driver import SidecarSessionClient

from .spend import MODEL, PROVIDER_ID


def read_development_key(config: Path) -> str:
    """Read only the selected provider key, keeping decrypted custody in memory."""
    descriptor = config / ".credential-vault-development-identity"
    ciphertext = config / "credential-vault.age"
    for owned in (descriptor, ciphertext):
        if not owned.is_file() or owned.stat().st_mode & 0o077:
            raise RuntimeError("The selected development vault files must be owner-only.")
    try:
        identity = json.loads(descriptor.read_bytes())
        if identity["format"] != 1 or not identity["identity"].startswith("AGE-SECRET-KEY-1"):
            raise ValueError("Invalid development identity")
        decrypted = subprocess.run(
            ["age", "--decrypt", "--identity", "-", str(ciphertext)], check=False,
            input=(identity["identity"] + "\n").encode(), capture_output=True, timeout=15,
        )
        if decrypted.returncode != 0:
            raise ValueError("Credential vault decryption failed")
        document = json.loads(decrypted.stdout)
        if document["format"] != 1 or document["vault_id"] != identity["vault_id"]:
            raise ValueError("Credential vault generation mismatch")
        key = document["namespaces"]["providers"][PROVIDER_ID]
        if not isinstance(key, str) or not key.strip():
            raise ValueError("Empty Fireworks key")
    except (KeyError, TypeError, ValueError, OSError, subprocess.SubprocessError):
        raise RuntimeError("The Fireworks development-vault credential could not be loaded.") from None
    return key


def configure_fireworks(
    client: SidecarSessionClient, base_url: str, key: str, *, fixture_context_length: int | None = None,
) -> dict:
    """Assign coordinator, lite and worker calls to one admitted loopback route."""
    base = urlsplit(base_url)
    if (base.scheme, base.hostname, base.path) != ("http", "127.0.0.1", "/inference/v1") or (
        not base.port or base.username or base.password or base.query or base.fragment
    ):
        raise ValueError("GB09 requires its authenticated loopback inference transport.")
    entry = {
        "id": PROVIDER_ID, "kind": "fireworks", "label": "GB09 Fireworks Standard",
        "base_url": base_url, "requires_api_key": True,
    }
    if fixture_context_length is not None:
        entry["models"] = [{"id": MODEL, "context_length": fixture_context_length}]
    client.request("/v1/providers", entry)
    try:
        client.request(f"/v1/providers/{PROVIDER_ID}/credential", {"api_key": key}, method="PUT")
    except Exception:
        # External callers must never get an exception that embeds request data.
        raise RuntimeError("The isolated engine refused Fireworks credential installation.") from None
    client.request(f"/v1/providers/{PROVIDER_ID}/refresh", {})
    providers = client.request("/v1/providers")["providers"]
    configured = [row for row in providers if row["id"] == PROVIDER_ID]
    if len(configured) != 1 or configured[0].get("base_url") != base_url:
        raise RuntimeError("The configured Fireworks route is not the admitting loopback transport.")
    selection = {"provider_id": PROVIDER_ID, "model": MODEL}
    policy = {
        "coordinator": selection, "lite": selection,
        "agent_pool": {"selection": "first", "models": [selection]},
    }
    client.request("/v1/settings/model-policy", policy, method="PATCH")
    resolved = client.request("/v1/settings/model-policy?effective=true")
    if any(resolved.get(field) != value for field, value in policy.items()):
        raise RuntimeError("At least one effective model pool is outside the admitted Fireworks route.")
    return {field: resolved[field] for field in policy}

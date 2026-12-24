"""Temporary Ed25519 identities used by release rehearsals and fixtures."""
import base64
from pathlib import Path
import re
import subprocess

from update_keys import decode_public_key


def minisign_generate_args(tool: str) -> list[str]:
    """Key-generation flags that always create an Ed25519 key."""
    version = subprocess.check_output([tool, "-v"], text=True, timeout=10).strip()
    match = re.fullmatch(r"minisign (\d+)\.\d+(?:\.\d+)?", version)
    if not match:
        raise ValueError("unrecognized minisign version")
    # Version 2 defaults to SLH-DSA. Older tools generate Ed25519 and
    # do not accept the algorithm option.
    return ["-G", "-E", "-W"] if int(match[1]) >= 2 else ["-G", "-W"]


def disposable_key(tool: str, public: Path, secret: Path) -> str:
    subprocess.run([tool, *minisign_generate_args(tool), "-p", str(public), "-s", str(secret)],
                   check=True, capture_output=True, timeout=60)
    encoded = base64.b64encode(public.read_bytes()).decode()
    decode_public_key(encoded)
    return encoded

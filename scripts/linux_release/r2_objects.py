"""Existing R2 release transport and public byte/cache-role verification."""

from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import subprocess
import sys
import time
import urllib.error
import urllib.request
import urllib.parse

ROOT = Path(__file__).resolve().parents[2]
_SCRIPTS_DIR = str(ROOT / "scripts")
if _SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, _SCRIPTS_DIR)

from ci_policy.download import fetch_bytes


def rehearsal_environment() -> str:
    if os.environ.get("RELEASE_R2_TRANSPORT") != "s3":
        from scripts.release_storage.rehearsal import configuration, environment
        configured = environment(configuration(os.environ), os.environ)
        os.environ.clear()
        os.environ.update(configured)
    required = ["R2_S3_ENDPOINT", "R2_BUCKET", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY",
                "RELEASE_TEST_DOWNLOAD_BASE_URL"]
    if any(not os.environ.get(name) for name in required):
        raise ValueError("explicit bucket-scoped S3 credentials and test download origin are required")
    origin = os.environ["RELEASE_TEST_DOWNLOAD_BASE_URL"].rstrip("/")
    parsed = urllib.parse.urlsplit(origin)
    if (parsed.scheme != "https" or not parsed.netloc or parsed.path or parsed.query
            or parsed.fragment or parsed.username):
        raise ValueError("test download base URL must be an HTTPS origin")
    return origin


def prefix(value: str, rehearsal: bool):
    path = PurePosixPath(value)
    if (not value or path.is_absolute() or path.as_posix() != value or ".." in path.parts
            or any(not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]*", part) for part in path.parts)
            or (rehearsal and (len(path.parts) < 2 or path.parts[0] != "release-system-tests"))):
        raise ValueError("repository storage prefix is invalid for the selected trust mode")


def warm_absence(url: str):
    def fail_present(_response):
        raise ValueError("isolated rehearsal authority unexpectedly exists")

    try:
        fetch_bytes(
            url,
            max_bytes=1,
            headers={"User-Agent": "painted-wolf-release/1"},
            socket_timeout=30.0,
            total_timeout=90.0,
            on_response=fail_present,
        )
    except urllib.error.HTTPError as error:
        if error.code != 404:
            raise


def delete_fixture_object(key: str):
    prefix(key, True)
    if os.environ.get("RELEASE_R2_TRANSPORT") == "s3":
        subprocess.run(["python3", str(ROOT / "scripts/release_storage/s3.py"), "delete", key], check=True)
        return
    subprocess.run(["bunx", "wrangler@4.115.0", "r2", "object", "delete",
                    os.environ["R2_BUCKET"] + "/" + key, "--remote"], check=True)


def cleanup_rehearsal_prefix(storage_prefix: str) -> int:
    """Delete every object under a run-owned release-system-tests/ prefix and verify emptiness."""
    if not re.fullmatch(r"release-system-tests/(native|pacman)-repositories-[a-f0-9]{32}", storage_prefix):
        raise ValueError("rehearsal cleanup requires a run-owned repository prefix")
    if os.environ.get("RELEASE_R2_TRANSPORT") != "s3":
        raise ValueError("rehearsal prefix cleanup requires S3 transport")
    from scripts.release_storage.s3 import request
    scope = storage_prefix + "/"
    listing = ("list-objects-v2", "--prefix", scope, "--max-keys", "1000", "--no-paginate")
    keys, token, seen_tokens = set(), None, set()
    for _ in range(64):
        args = (*listing, "--continuation-token", token) if token is not None else listing
        response = request(*args)
        rows = response.get("Contents", []) if isinstance(response, dict) else None
        truncated = response.get("IsTruncated", False) if isinstance(response, dict) else None
        if not isinstance(rows, list) or len(rows) > 1000 or type(truncated) is not bool:
            raise ValueError("rehearsal cleanup listing returned an invalid page")
        for item in rows:
            key = item.get("Key") if isinstance(item, dict) else None
            if not isinstance(key, str) or not key.startswith(scope):
                raise ValueError("rehearsal cleanup listing returned a key outside the run-owned prefix")
            prefix(key, True)
            keys.add(key)
        if not truncated:
            break
        token = response.get("NextContinuationToken")
        if not isinstance(token, str) or not token or token in seen_tokens:
            raise ValueError("rehearsal cleanup listing returned an invalid continuation token")
        seen_tokens.add(token)
    else:
        raise ValueError("rehearsal cleanup listing exceeds its page bound")
    for key in sorted(keys):
        delete_fixture_object(key)
    remaining = request(*listing)
    if (not isinstance(remaining, dict) or remaining.get("Contents", []) != []
            or remaining.get("IsTruncated", False) is not False):
        raise ValueError("rehearsal prefix cleanup could not verify emptiness")
    return len(keys)


def tamper_fixture_object(key: str, source: Path, destination: Path):
    prefix(key, True)
    destination.write_bytes(source.read_bytes() + b"changed fixture bytes")
    put(key, destination, True)


def public_optional_bytes(url: str, *, max_bytes=1 << 20) -> bytes | None:
    """Read a public mutable object, returning None only on HTTP 404 and raising on any read failure."""
    try:
        return fetch_bytes(
            url,
            max_bytes=max_bytes,
            headers={"Cache-Control": "no-cache, no-store", "User-Agent": "painted-wolf-release/1"},
            socket_timeout=30.0,
            total_timeout=90.0,
        )
    except urllib.error.HTTPError as error:
        if error.code == 404:
            return None
        raise


def public_bytes(url: str, source: Path, mutable=False, *, expected_identity=None, attempts=12):
    if type(attempts) is not int or not 1 <= attempts <= 24:
        raise ValueError("public verification requires a bounded retry count")
    local = hashlib.sha256()
    with source.open("rb") as stream:
        while chunk := stream.read(1 << 20):
            local.update(chunk)
    expected = local.hexdigest()
    size = source.stat().st_size
    if expected_identity is not None:
        if (not isinstance(expected_identity, dict) or set(expected_identity) != {"sha256", "bytes"}
                or not isinstance(expected_identity["sha256"], str)
                or not re.fullmatch("[a-f0-9]{64}", expected_identity["sha256"])
                or type(expected_identity["bytes"]) is not int or expected_identity["bytes"] < 0):
            raise ValueError("public repository verification requires a typed admitted byte identity")
        expected, size = expected_identity["sha256"], expected_identity["bytes"]
        if local.hexdigest() != expected or source.stat().st_size != size:
            raise ValueError("local repository object differs from its independently admitted identity")
    last = None
    for attempt in range(attempts):
        try:
            request = urllib.request.Request(url, headers={"Cache-Control": "no-cache, no-store",
                                                           "User-Agent": "painted-wolf-release/1"})
            with urllib.request.urlopen(request, timeout=30) as response:
                directives = {
                    part.strip().lower()
                    for part in response.headers.get("Cache-Control", "").split(",")
                    if part.strip()
                }
                if (mutable and "no-store" not in directives) or (not mutable and "immutable" not in directives):
                    raise ValueError("repository public cache policy differs from its object role")
                value, measured = hashlib.sha256(), 0
                while chunk := response.read(1 << 20):
                    measured += len(chunk)
                    if measured > size:
                        raise ValueError("repository public object exceeds its selected size")
                    value.update(chunk)
                if measured == size and value.hexdigest() == expected:
                    return
                last = "public repository bytes differ from selected final bytes"
        except (OSError, ValueError, urllib.error.URLError) as exc:
            last = type(exc).__name__
        if attempt + 1 < attempts:
            time.sleep(5)
    raise ValueError("repository public object did not converge: " + str(last))


def current(key: str, directory: Path) -> dict | None:
    scripts_dir = str(ROOT / "scripts")
    if scripts_dir not in sys.path:
        sys.path.insert(0, scripts_dir)
    from release_distribution import decode_storage
    if os.environ.get("RELEASE_R2_TRANSPORT") == "s3":
        from scripts.release_storage.s3 import read_bytes
        raw = read_bytes(key)
        return decode_storage(raw)
    output = directory / "remote-current.json"
    status = subprocess.check_output(["python3", str(ROOT / "scripts/release_distribution.py"),
                                      "storage-read", "--key", key, "--output", str(output)], text=True).strip()
    if status == "404":
        return None
    if status != "200":
        raise ValueError("cannot establish authenticated repository activation state")
    return decode_storage(output.read_bytes())


class ImmutableObjectConflict(subprocess.CalledProcessError):
    """Structured immutable-object byte conflict reported by our R2 writers (EX_DATAERR + JSON record)."""

    def __init__(self, key: str, returncode: int, cmd, output=None, stderr=None):
        super().__init__(returncode, cmd, output=output, stderr=stderr)
        self.key = key


def _parse_immutable_conflict_key(stderr: bytes | str | None) -> str | None:
    if isinstance(stderr, bytes):
        text = stderr.decode("utf-8", errors="replace")
    elif isinstance(stderr, str):
        text = stderr
    else:
        return None
    for line in text.splitlines():
        stripped = line.strip()
        if not stripped.startswith("{"):
            continue
        try:
            doc = json.loads(stripped)
        except json.JSONDecodeError:
            continue
        if isinstance(doc, dict) and doc.get("code") == "immutable_object_conflict" and isinstance(doc.get("key"), str):
            return doc["key"]
    return None


def _run_immutable_put(key: str, cmd: list[str]):
    try:
        subprocess.run(cmd, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    except subprocess.CalledProcessError as exc:
        conflict_key = _parse_immutable_conflict_key(exc.stderr)
        if exc.returncode == getattr(os, "EX_DATAERR", 65) and conflict_key == key:
            raise ImmutableObjectConflict(key, exc.returncode, exc.cmd, output=exc.output, stderr=exc.stderr) from exc
        raise


def put(key: str, source: Path, mutable=False):
    if os.environ.get("RELEASE_R2_TRANSPORT") == "s3":
        cmd = ["python3", str(ROOT / "scripts/release_storage/s3.py"),
               "put" if mutable else "immutable", key, str(source), "--content-type", "text/plain",
               "--cache-control", "no-cache, no-store, must-revalidate" if mutable
               else "public, max-age=31536000, immutable"]
        if mutable:
            subprocess.run(cmd, check=True)
        else:
            _run_immutable_put(key, cmd)
        return
    if mutable:
        subprocess.run(["bunx", "wrangler@4.115.0", "r2", "object", "put", os.environ["R2_BUCKET"] + "/" + key,
                        "--file", str(source), "--content-type", "text/plain",
                        "--cache-control", "no-cache, no-store, must-revalidate", "--remote"], check=True)
    else:
        _run_immutable_put(key, ["bash", str(ROOT / "scripts/release-r2-immutable-put.sh"), "--key", key,
                                 "--file", str(source)])



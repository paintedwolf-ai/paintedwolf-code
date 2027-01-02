#!/usr/bin/env python3
"""Materialize the Go vulnerability database `lint:vuln` reads.

The database is pinned so one source gives one verdict and a passing stage can
be replayed; it contains the complete upstream snapshot, so dependency changes do not
refresh advisories or omit modules newly entering the build graph. Freshness against upstream is `lint:vuln:fresh`.

`go list -m all` never names the Go distribution, which govulncheck looks up
under the pseudo-modules `stdlib` and `toolchain`; without their index rows no
standard-library advisory is ever read.
"""

from __future__ import annotations

import argparse
import gzip
import hashlib
import http.client
import json
import os
import shutil
import ssl
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
GO_DIR = ROOT / "lycaon"
VENDOR = GO_DIR / "vulndb"
PROVENANCE = GO_DIR / "vulndb-provenance.json"
UPSTREAM = "https://vuln.go.dev"
FETCH_TIMEOUT = 60
FETCH_ATTEMPTS = 5
GO_PSEUDO_MODULES = ("stdlib", "toolchain")

_TLS = threading.local()


def _close_thread_connection() -> None:
    conn = getattr(_TLS, "conn", None)
    if conn is not None:
        try:
            conn.close()
        except OSError:
            pass
        _TLS.conn = None
        _TLS.origin = None


def _get_connection(parsed: urllib.parse.SplitResult) -> http.client.HTTPConnection:
    origin = (parsed.scheme, parsed.hostname, parsed.port)
    conn = getattr(_TLS, "conn", None)
    if conn is not None and getattr(_TLS, "origin", None) == origin:
        return conn
    _close_thread_connection()
    if parsed.scheme == "https":
        conn = http.client.HTTPSConnection(
            parsed.hostname,
            port=parsed.port,
            timeout=FETCH_TIMEOUT,
            context=ssl.create_default_context(),
        )
    elif parsed.scheme == "http":
        conn = http.client.HTTPConnection(
            parsed.hostname,
            port=parsed.port,
            timeout=FETCH_TIMEOUT,
        )
    else:
        raise ValueError(f"unsupported scheme: {parsed.scheme}")
    _TLS.conn = conn
    _TLS.origin = origin
    return conn


def transient(error: Exception) -> bool:
    if isinstance(error, urllib.error.HTTPError):
        return error.code == 429 or error.code >= 500
    return isinstance(error, (urllib.error.URLError, http.client.HTTPException, TimeoutError, OSError))


def fetch(endpoint: str) -> bytes:
    url = f"{UPSTREAM}/{endpoint}.json.gz"
    parsed = urllib.parse.urlsplit(url)
    path = parsed.path + (f"?{parsed.query}" if parsed.query else "")
    for attempt in range(1, FETCH_ATTEMPTS + 1):
        try:
            conn = _get_connection(parsed)
            conn.request("GET", path, headers={"Connection": "keep-alive"})
            response = conn.getresponse()
            body = response.read()
            if response.status in (301, 302, 303, 307, 308) and response.getheader("Location"):
                redirect_url = urllib.parse.urljoin(url, response.getheader("Location"))
                with urllib.request.urlopen(redirect_url, timeout=FETCH_TIMEOUT) as redirected:  # noqa: S310
                    return gzip.decompress(redirected.read())
            if response.status != 200:
                raise urllib.error.HTTPError(url, response.status, response.reason, response.headers, None)
            return gzip.decompress(body)
        except Exception as error:  # noqa: BLE001 — classified by transient()
            _close_thread_connection()
            if attempt == FETCH_ATTEMPTS or not transient(error):
                raise SystemExit(f"vendor-vulndb: {url}: {error}") from error
            time.sleep(min(2**attempt, 16))
    raise AssertionError("unreachable")


def cached_entry(vuln_id: str, expected_modified: str) -> dict | None:
    if not expected_modified:
        return None
    path = VENDOR / "ID" / f"{vuln_id}.json"
    if not path.is_file():
        return None
    try:
        entry = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError):
        return None
    if isinstance(entry, dict) and entry.get("id") == vuln_id and entry.get("modified") == expected_modified:
        return entry
    return None


def tree_digest(directory: Path) -> str:
    """One digest over the vendored bytes, stable across filesystems."""
    digest = hashlib.sha256()
    for path in sorted(p for p in directory.rglob("*") if p.is_file()):
        digest.update(str(path.relative_to(directory)).encode())
        digest.update(b"\0")
        digest.update(hashlib.sha256(path.read_bytes()).digest())
    return digest.hexdigest()


def pinned_cache_available() -> bool:
    try:
        pin = json.loads(PROVENANCE.read_text(encoding="utf-8"))
        return (VENDOR.is_dir() and isinstance(pin, dict) and pin.get("source") == UPSTREAM
                and pin.get("coverage") == "complete" and pin.get("tree_sha256") == tree_digest(VENDOR))
    except (OSError, ValueError):
        return False


def write_json(path: Path, value: object) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, indent=1, sort_keys=True) + "\n", encoding="utf-8")


def refresh() -> int:
    kept = json.loads(fetch("index/modules"))
    absent = missing_pseudo_modules(kept)
    if absent:
        raise SystemExit(f"vendor-vulndb: upstream index has no rows for {', '.join(absent)}")
    ids = sorted({vuln["id"] for entry in kept for vuln in entry.get("vulns", [])})
    db = json.loads(fetch("index/db"))
    vulns = json.loads(fetch("index/vulns"))
    # Reuse unchanged vendored advisories when their upstream modified timestamp
    # matches, and fetch everything missing or updated before replacing the tree
    # so a failed refresh leaves the previous pin intact.
    upstream_modified = {v["id"]: v.get("modified", "") for v in vulns if v.get("id")}
    entries: dict[str, dict] = {}
    to_fetch: list[str] = []
    reuse_cache = pinned_cache_available()
    for ident in ids:
        reused_entry = cached_entry(ident, upstream_modified.get(ident, "")) if reuse_cache else None
        if reused_entry is not None:
            entries[ident] = reused_entry
        else:
            to_fetch.append(ident)
    reused = len(entries)

    if to_fetch:
        from concurrent.futures import ThreadPoolExecutor

        def _fetch_one(ident: str) -> tuple[str, dict]:
            entry = json.loads(fetch(f"ID/{ident}"))
            if not isinstance(entry, dict) or entry.get("id") != ident:
                raise ValueError(
                    f"vendor-vulndb: fetched advisory id {entry.get('id') if isinstance(entry, dict) else type(entry).__name__!r} "
                    f"does not match requested {ident!r}"
                )
            return ident, entry

        with ThreadPoolExecutor(max_workers=8) as pool:
            for ident, entry in pool.map(_fetch_one, to_fetch):
                entries[ident] = entry
    _close_thread_connection()

    VENDOR.parent.mkdir(parents=True, exist_ok=True)
    PROVENANCE.parent.mkdir(parents=True, exist_ok=True)
    staging = Path(tempfile.mkdtemp(prefix=".vulndb-staging-", dir=VENDOR.parent))
    backup = VENDOR.parent / f".vulndb-backup-{os.getpid()}"
    tmp_prov = PROVENANCE.parent / f".{PROVENANCE.name}.tmp-{os.getpid()}"
    had_existing = False
    vendor_swapped = False
    try:
        write_json(staging / "index" / "modules.json", kept)
        write_json(staging / "index" / "db.json", db)
        write_json(staging / "index" / "vulns.json", [v for v in vulns if v.get("id") in ids])
        for vuln_id, entry in entries.items():
            write_json(staging / "ID" / f"{vuln_id}.json", entry)
        digest = tree_digest(staging)
        write_json(
            tmp_prov,
            {
                "source": UPSTREAM,
                "database_modified": db.get("modified", ""),
                "coverage": "complete",
                "covered_modules": len(kept),
                "entries": len(ids),
                "tree_sha256": digest,
            },
        )

        if backup.exists():
            shutil.rmtree(backup)
        had_existing = VENDOR.exists()
        if had_existing:
            VENDOR.rename(backup)
        staging.rename(VENDOR)
        vendor_swapped = True
        os.replace(tmp_prov, PROVENANCE)
    except Exception:
        if vendor_swapped:
            if VENDOR.exists():
                shutil.rmtree(VENDOR, ignore_errors=True)
            if had_existing and backup.exists():
                backup.rename(VENDOR)
        elif had_existing and backup.exists() and not VENDOR.exists():
            backup.rename(VENDOR)
        tmp_prov.unlink(missing_ok=True)
        if staging.exists():
            shutil.rmtree(staging, ignore_errors=True)
        raise
    if had_existing and backup.exists():
        shutil.rmtree(backup)
    print(
        f"vendor-vulndb: {len(ids)} entries ({len(to_fetch)} fetched, {reused} unchanged) "
        f"covering all {len(kept)} indexed modules (database modified {db.get('modified', 'unknown')})",
        file=sys.stderr,
    )
    return 0


def missing_pseudo_modules(index: list[dict]) -> list[str]:
    present = {entry.get("path") for entry in index}
    return [path for path in GO_PSEUDO_MODULES if path not in present]


def check() -> int:
    """Offline: verify snapshot integrity, coverage, and every referenced advisory."""
    if not PROVENANCE.is_file() or not VENDOR.is_dir():
        print("vendor-vulndb: no vendored database; run ./task lint:vuln:vendor", file=sys.stderr)
        return 1
    pin = json.loads(PROVENANCE.read_text(encoding="utf-8"))

    actual = tree_digest(VENDOR)
    if actual != pin.get("tree_sha256"):
        print(
            "vendor-vulndb: vendored bytes do not match their pin; "
            "re-run ./task lint:vuln:vendor rather than editing them",
            file=sys.stderr,
        )
        return 1

    if pin.get("coverage") != "complete":
        print("vendor-vulndb: a complete snapshot is required; run ./task lint:vuln:vendor", file=sys.stderr)
        return 1

    index = VENDOR / "index" / "modules.json"
    covered = json.loads(index.read_text(encoding="utf-8"))
    absent = missing_pseudo_modules(covered)
    if absent:
        print(
            f"vendor-vulndb: index has no rows for {', '.join(absent)}, so Go distribution "
            "advisories go unread; run ./task lint:vuln:vendor",
            file=sys.stderr,
        )
        return 1
    ids = {vuln["id"] for entry in covered for vuln in entry.get("vulns", [])}
    missing = sorted(i for i in ids if not (VENDOR / "ID" / f"{i}.json").is_file())
    if missing:
        print(f"vendor-vulndb: index references absent entries: {', '.join(missing)}", file=sys.stderr)
        return 1
    if pin.get("covered_modules") != len(covered) or pin.get("entries") != len(ids):
        print(
            f"vendor-vulndb: pin counts (covered_modules={pin.get('covered_modules')}, entries={pin.get('entries')}) "
            f"differ from vendored index (covered_modules={len(covered)}, entries={len(ids)})",
            file=sys.stderr,
        )
        return 1
    print(f"vendor-vulndb: {len(ids)} entries pinned at {pin.get('database_modified', 'unknown')}")
    return 0


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--check", action="store_true", help="verify the pin without network access")
    args = parser.parse_args()
    return check() if args.check else refresh()


if __name__ == "__main__":
    sys.exit(main())

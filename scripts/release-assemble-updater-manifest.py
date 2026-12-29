#!/usr/bin/env python3
"""Verify public release builds and assemble the updater manifest."""

from __future__ import annotations

import argparse
import datetime as dt
import json
from pathlib import Path
import sys

_ROOT = Path(__file__).resolve().parents[1]
if str(_ROOT) not in sys.path:
    sys.path.insert(0, str(_ROOT))

from release_semver import parse
from release_distribution_contract.platforms import load_platforms, public_updaters
from scripts.rehearsal_refusal import RefusalError
from update_keys import UpdaterFragment, load_registry, release_binding
from updater_signature import require_version


def fail(message: str) -> None:
    raise ValueError(message)


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--catalog", type=Path, required=True)
    parser.add_argument("--fragments", type=Path, required=True)
    parser.add_argument("--version", required=True)
    parser.add_argument("--notes", type=Path, required=True)
    parser.add_argument("--pub-date", required=True)
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    try:
        version = args.version
        parse(version)
        if args.base_url != args.base_url.rstrip("/") or not args.base_url.startswith("https://"):
            fail("base URL must be an HTTPS origin without a trailing slash")
        published = dt.datetime.fromisoformat(args.pub_date.replace("Z", "+00:00"))
        if published.tzinfo is None:
            fail("publication date requires a timezone")
        expected = load_platforms(args.catalog)
        binding = release_binding(load_registry(), version)
        platforms: dict[str, dict[str, str]] = {}
        landed: set[str] = set()
        for path in sorted(args.fragments.glob("fragment-*.json")):
            if path.is_symlink():
                fail(f"{path.name} must not be a symlink")
            fragment = json.loads(path.read_text(encoding="utf-8"))
            if not isinstance(fragment, dict) or set(fragment) != UpdaterFragment.__required_keys__:
                fail(f"{path.name} has an unsupported fragment shape")
            if fragment["update_keys"] != binding:
                fail(f"{path.name} signing and embedded key generations disagree")
            key = fragment["platform"]
            if key not in expected:
                fail(f"{path.name} names unsupported platform {key!r}")
            if key in landed:
                fail(f"duplicate release fragment for {key}")
            if not isinstance(fragment["signature"], str) or not fragment["signature"].strip():
                fail(f"{path.name} has an empty signature")
            require_version(fragment["signature"], version, f"{path.name} signature")
            updater_extension = expected[key]["updater_extension"]
            if updater_extension is None:
                fail(f"{path.name} offers an updater artifact for package-managed platform {key}")
            wanted_artifact = f"painted-wolf-code_v{version}_{key}.{updater_extension}"
            if fragment["updater_artifact"] != wanted_artifact:
                fail(f"{path.name} updater artifact does not equal {wanted_artifact}")
            landed.add(key)
            if expected[key]["publication"] == "public":
                platforms[key] = {
                    "signature": fragment["signature"],
                    "url": f"{args.base_url}/releases/v{version}/{wanted_artifact}",
                }
        missing = sorted(set(public_updaters(expected)) - landed)
        if missing:
            fail(f"missing release fragments: {', '.join(missing)}")
        if not platforms:
            fail("release platform catalog has no public updater platform")
        notes = args.notes.read_text(encoding="utf-8").strip()
        if not notes:
            fail("release notes are empty")
        manifest = {
            "version": version,
            "update_keys": release_binding(load_registry(), version),
            "notes": notes,
            "pub_date": args.pub_date,
            "platforms": dict(sorted(platforms.items())),
        }
        args.output.write_text(
            json.dumps(manifest, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
    except (KeyError, OSError, TypeError, ValueError, json.JSONDecodeError) as exc:
        if isinstance(exc, RefusalError):
            print(f"error [{exc.reason}]: {exc}", file=sys.stderr)
        else:
            print(f"error: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

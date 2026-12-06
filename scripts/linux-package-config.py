#!/usr/bin/env python3
"""Emit the Tauri bundle config fragment that stages the Linux package tree.

The fragment carries the `files` map that places the engine payload under the
package install root and wires the optional packaging fragments other
subsystems ship (polkit, systemd and AppArmor). Tauri stages that tree
through its .deb target; linux-package-assemble.py builds both families from it
with dependencies rendered here from the catalog and the measured floor.
Missing optional directories are tolerated; required payloads are not.
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path
import sys

from linux_release.payload import load as load_payload
from linux_release.protected_launch import CATALOG as LAUNCH_CATALOG, PAYLOAD_NAME as LAUNCH_PAYLOAD, load as load_launch

PAYLOAD = load_payload()

INSTALL_ROOT = "/opt/painted-wolf-code"
PACKAGE_NAME = "painted-wolf-code"
APP_ID = "dev.paintedwolf.code"
HELPERS = tuple(PAYLOAD["helpers"])
ENTRY_POINTS = tuple(PAYLOAD["entry_points"])
BOOTSTRAP = PAYLOAD["setuid_bootstrap"]

# Optional packaging fragments: repository directory -> (destination directory,
# accepted suffixes, package families).
OPTIONAL_FRAGMENTS = {
    "polkit": ("/usr/share/polkit-1/actions", (".policy",), ("deb", "rpm", "pacman")),
    "systemd": ("/usr/lib/systemd/system", (".service", ".socket", ".timer"), ("deb", "rpm", "pacman")),
    "openrc": ("/etc/init.d", ("",), ("pacman",)),
    "apparmor": ("/etc/apparmor.d", ("",), ("deb",)),
}


def floor_values(path: Path) -> dict[str, str]:
    values: dict[str, str] = {}
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line:
            continue
        key, _, value = line.partition(" ")
        if not key or not value.strip():
            raise ValueError(f"malformed floor line in {path}: {line!r}")
        values[key] = value.strip()
    for required in ("kernel", "glibc", "webkitgtk", "gtk3"):
        if required not in values:
            raise ValueError(f"{path} lacks the {required} floor")
    return values


def render_dependencies(catalog: dict, family: str, floors: dict[str, str]) -> dict[str, list[str]]:
    rendered: dict[str, list[str]] = {}
    for field in ("depends", "recommends"):
        rows = catalog[family].get(field, [])
        if not isinstance(rows, list) or not all(isinstance(row, str) and row.strip() for row in rows):
            raise ValueError(f"dependencies.json {family}.{field} must be a list of non-empty strings")
        rendered[field] = [row.format(**floors) for row in rows]
    if not rendered["depends"]:
        raise ValueError(f"dependencies.json declares no {family} dependencies")
    return rendered


def required_files(root: Path, tauri_dir: Path, target: str, manifest: Path) -> dict[str, Path]:
    files: dict[str, Path] = {}
    for helper in HELPERS:
        files[f"{INSTALL_ROOT}/bin/{helper}"] = tauri_dir / "binaries" / f"{helper}-{target}"
    files[f"{INSTALL_ROOT}/engine-root"] = tauri_dir / "engine-root"
    files[f"{INSTALL_ROOT}/release-version"] = root / "VERSION"
    files[f"{INSTALL_ROOT}/THIRD-PARTY-NOTICES.md"] = tauri_dir / "THIRD-PARTY-NOTICES.md"
    files[f"{INSTALL_ROOT}/manifest.json"] = manifest
    # The protected launch's catalog is sealed payload; its setuid bootstrap is
    # installed outside the payload, whose modes never carry setuid.
    load_launch(LAUNCH_CATALOG)
    files[f"{INSTALL_ROOT}/{LAUNCH_PAYLOAD}"] = LAUNCH_CATALOG
    files[BOOTSTRAP["path"]] = tauri_dir / "binaries" / f"{BOOTSTRAP['name']}-{target}"
    for entry in ENTRY_POINTS:
        files[f"/usr/bin/{entry}"] = root / "packaging" / "linux" / "bin" / entry
    files[f"/usr/share/applications/{APP_ID}.desktop"] = root / "packaging" / "linux" / f"{APP_ID}.desktop"
    for destination, source in files.items():
        if not source.exists():
            raise ValueError(f"missing package payload for {destination}: {source}")
    return files


def optional_files(root: Path, family: str) -> dict[str, Path]:
    files: dict[str, Path] = {}
    linux = root / "packaging" / "linux"
    for fragment, (destination, suffixes, families) in OPTIONAL_FRAGMENTS.items():
        directory = linux / fragment
        if family not in families or not directory.is_dir():
            continue
        for source in sorted(directory.iterdir()):
            if not source.is_file() or source.name.startswith("."):
                continue
            if not any(source.name.endswith(suffix) for suffix in suffixes):
                raise ValueError(f"{source} is not a {fragment} fragment ({', '.join(suffixes)})")
            files[f"{destination}/{source.name}"] = source
    overrides = linux / "deb" / "lintian-overrides"
    if family == "deb" and overrides.is_file():
        files[f"/usr/share/lintian/overrides/{PACKAGE_NAME}"] = overrides
    font_notices = linux / "deb" / "reportlab-fonts-copyright"
    if family == "deb" and font_notices.is_file():
        doc = f"/usr/share/doc/{PACKAGE_NAME}"
        files[f"{doc}/reportlab-fonts-copyright"] = font_notices
        files[f"{doc}/Apache-2.0.txt"] = root / "LICENSE"
    return files


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--root", type=Path, default=Path(__file__).resolve().parent.parent)
    parser.add_argument("--target", help="Rust target triple of the build")
    parser.add_argument("--manifest", type=Path, help="generated manifest.json")
    parser.add_argument(
        "--family-only",
        choices=("deb", "rpm"),
        help="print the installed paths only this package family ships, one per line",
    )
    args = parser.parse_args()
    root = args.root.resolve()
    if args.family_only:
        other = "rpm" if args.family_only == "deb" else "deb"
        try:
            paths = optional_files(root, args.family_only).keys() - optional_files(root, other).keys()
        except (OSError, ValueError) as exc:
            print(f"error: {exc}", file=sys.stderr)
            return 1
        for path in sorted(paths):
            print(path)
        return 0
    if args.target is None or args.manifest is None:
        parser.error("--target and --manifest are required to emit the Tauri fragment")
    tauri_dir = root / "lycaon-den" / "src-tauri"
    try:
        floors = floor_values(root / "lycaon" / "internal" / "platformfloor" / "linux_floor.txt")
        catalog = json.loads((root / "packaging" / "linux" / "dependencies.json").read_text(encoding="utf-8"))
        if catalog.get("format_version") != 1:
            raise ValueError("packaging/linux/dependencies.json has an unsupported format")
        required = required_files(root, tauri_dir, args.target, args.manifest.resolve())
        files = {**required, **optional_files(root, "deb")}
        # Validate both families' constraints here; linux-package-assemble.py writes them.
        for family in ("deb", "rpm"):
            render_dependencies(catalog, family, floors)
        linux = {"deb": {"files": {destination: str(source) for destination, source in sorted(files.items())}}}
    except (OSError, ValueError, KeyError, json.JSONDecodeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 1
    json.dump({"bundle": {"linux": linux}}, sys.stdout, indent=2, sort_keys=True)
    sys.stdout.write("\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())

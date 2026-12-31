"""Compile the layered macOS icon and tie the shipped catalog to its Icon Composer source.

`regenerate` needs Xcode 26 or later. `check` runs on any host.
"""
import argparse
import hashlib
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

ROOT = Path(__file__).resolve().parents[2]
CATALOG = "icons/Assets.car"
RECORD = "icons/Assets.car.json"


def digests(tauri):
    source = hashlib.sha256()
    composer = tauri / "icons/icon.icon"
    for path in sorted(path for path in composer.rglob("*") if path.is_file() and not path.name.startswith(".")):
        content = path.read_bytes()
        source.update(f"{path.relative_to(composer).as_posix()}\0{len(content)}\0".encode())
        source.update(content)
    return {"catalog_sha256": hashlib.sha256((tauri / CATALOG).read_bytes()).hexdigest(),
            "source_sha256": source.hexdigest()}


def check(tauri):
    if CATALOG not in json.loads((tauri / "tauri.conf.json").read_text())["bundle"]["icon"]:
        raise SystemExit(f"error: tauri.conf.json does not ship {CATALOG}")
    if json.loads((tauri / RECORD).read_text()) != digests(tauri):
        raise SystemExit(f"error: {CATALOG} was not compiled from the current icons/icon.icon; "
                         "run python3 scripts/macos-build-tools/icon_catalog.py regenerate")


def compile_catalog(composer, output):
    """Pass the arguments the Tauri bundler passes; the icon is named after its directory."""
    named = output / "Icon.icon"
    shutil.copytree(composer, named)
    compiled = output / "compiled"
    compiled.mkdir()
    subprocess.run([ROOT / "scripts/macos-build-tools/actool", named, "--compile", compiled,
                    "--output-format", "human-readable-text", "--notices", "--warnings",
                    "--output-partial-info-plist", output / "info.plist",
                    "--app-icon", "Icon", "--include-all-app-icons", "--accent-color", "AccentColor",
                    "--enable-on-demand-resources", "NO", "--development-region", "en",
                    "--target-device", "mac", "--minimum-deployment-target", "26.0",
                    "--platform", "macosx"], check=True)
    catalog = compiled / "Assets.car"
    if not catalog.is_file():
        raise SystemExit("error: actool exited zero without writing Assets.car; Xcode 26 or later is required")
    return catalog


def regenerate(tauri):
    with tempfile.TemporaryDirectory() as directory:
        shutil.copyfile(compile_catalog(tauri / "icons/icon.icon", Path(directory)), tauri / CATALOG)
    (tauri / RECORD).write_text(json.dumps(digests(tauri), indent=2, sort_keys=True) + "\n")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("check", "regenerate"))
    parser.add_argument("--tauri-dir", type=Path, default=ROOT / "lycaon-den/src-tauri")
    args = parser.parse_args()
    {"check": check, "regenerate": regenerate}[args.action](args.tauri_dir)


if __name__ == "__main__":
    sys.exit(main())

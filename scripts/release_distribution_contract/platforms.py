"""Select package and updater surfaces without changing publication authority."""
from __future__ import annotations

import json
from functools import cache
from pathlib import Path
import re

from release_semver import parse
from linux_release.support_matrix import package_families, release_systems, validate_release_targets

ORIGIN = "https://downloads.paintedwolf.dev"
LEGACY_PLATFORMS = Path(__file__).resolve().parents[2] / "packaging/distribution-legacy-platforms.json"


def load_platforms(path: Path) -> dict[str, dict]:
    return parse_platforms(path.read_bytes())


def parse_platforms(raw: bytes) -> dict[str, dict]:
    catalog = json.loads(raw)
    if not isinstance(catalog, dict):
        raise ValueError("release platform catalog must be an object")
    rows = catalog.get("platforms")
    if type(catalog.get("schema_version")) is not int or catalog["schema_version"] != 2 or not isinstance(rows, list) or not rows:
        raise ValueError("release platform catalog has an unsupported shape")
    result = {}
    extension_pattern = r"[A-Za-z0-9]+(?:\.[A-Za-z0-9]+)*"
    for row in rows:
        if not isinstance(row, dict):
            raise ValueError("release platform catalog entry must be an object")
        key = row.get("updater_key")
        if not isinstance(key, str) or not re.fullmatch(r"[a-z0-9]+-[a-z0-9_]+", key):
            raise ValueError("release platform catalog has an invalid updater key")
        if key in result:
            raise ValueError("release platform catalog repeats an updater key")
        if row.get("publication") not in {"public", "candidate"}:
            raise ValueError(f"release platform {key} has an invalid publication state")
        packages = row.get("package_extensions")
        if not isinstance(packages, list) or not packages or any(
            not isinstance(value, str) or not re.fullmatch(extension_pattern, value)
            for value in packages
        ) or len(set(packages)) != len(packages):
            raise ValueError(f"release platform {key} has invalid package extensions")
        if "updater_extension" not in row:
            raise ValueError(f"release platform {key} must declare its updater ownership")
        updater = row["updater_extension"]
        if updater is not None and (not isinstance(updater, str) or not re.fullmatch(extension_pattern, updater)):
            raise ValueError(f"release platform {key} has an invalid updater extension")
        result[key] = row
    if not any(row["publication"] == "public" for row in result.values()):
        raise ValueError("release platform catalog has no public platform")
    return result


@cache
def supported_platforms():
    """Select the trusted controller's catalog independently of the release being inspected."""
    platforms = load_platforms(LEGACY_PLATFORMS.with_name("release-platforms.json"))
    validate_release_targets(platforms)
    return platforms


def validate_release_catalog(raw: bytes) -> dict[str, dict]:
    """Validate shipping inputs while keeping package publication separate from updates."""
    platforms = parse_platforms(raw)
    fields = {'artifact_arch', 'goarch', 'goos', 'package_extensions', 'publication',
              'runner', 'updater_extension', 'updater_key'}
    supported = supported_platforms()
    if platforms.keys() != supported.keys():
        raise ValueError('release platform set differs from the supported adapters')
    publications = {}
    for key, row in platforms.items():
        if (set(row) != fields or not isinstance(row['runner'], str) or not row['runner']
                or any(row[field] != supported[key][field] for field in ('goos', 'goarch', 'artifact_arch'))):
            raise ValueError('release platform execution fields are invalid')
        policy = release_systems()[row['goos']]
        public = row['publication'] == 'public'
        if policy['publication'] == 'together':
            publications.setdefault(row['goos'], set()).add(public)
        elif public != (policy['publication'] == 'required'):
            raise ValueError('platform publication differs from its declared support')
        if policy['updater'] == 'package_manager':
            if set(row['package_extensions']) != {r['package_extension'] for r in package_families().values()} or row['updater_extension'] is not None:
                raise ValueError('native Linux requires every package form and no automatic updater')
        elif row['publication'] == 'public' and row['updater_extension'] is None:
            raise ValueError('public non-Linux platform requires its automatic updater')
    if any(len(published) != 1 for published in publications.values()):
        raise ValueError('release must publish each declared platform group together')
    return platforms


def detached_signatures(row: dict) -> list[str]:
    """Linux packages other than RPM carry a detached OpenPGP signature; RPM embeds its own."""
    if release_systems()[row["goos"]]["updater"] != "package_manager":
        return []
    detached = {rule["package_extension"] for rule in package_families().values() if rule["package_signature"] == "detached"}
    return [extension for extension in row["package_extensions"] if extension in detached]


def public_updaters(platforms: dict[str, dict]) -> dict[str, dict]:
    return {key: row for key, row in platforms.items()
            if row["publication"] == "public" and row["updater_extension"] is not None}


def package_urls(version: str, catalog: Path, *, origin: str = ORIGIN) -> list[str]:
    parse(version)
    return sorted(
        f"{origin}/releases/v{version}/painted-wolf-code_v{version}_{key}.{extension}"
        for key, row in load_platforms(catalog).items() if row["publication"] == "public"
        for extension in row["package_extensions"]
    )

"""Release version parsing and platform projections."""

from __future__ import annotations

from dataclasses import dataclass
from functools import cache
import json
from pathlib import Path
import re


SEMVER = re.compile(
    r"^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)"
    r"(?:-((?:0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)"
    r"(?:\.(?:0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*))*))?"
    r"(?:\+([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$"
)


@cache
def release_channels() -> dict:
    """Channel names, eligible versions, secondary feeds and package names come from the release catalog."""
    catalog = Path(__file__).resolve().parents[1] / "packaging/linux/support-matrix.json"
    channels = json.loads(catalog.read_bytes())["channels"]
    kinds = []
    for name, row in channels.items():
        if not re.fullmatch(r"[a-z][a-z0-9-]*", name) or type(row.get("prerelease")) is not bool:
            raise ValueError("invalid release channel")
        secondary = row["also_publishes"]
        if (not isinstance(secondary, list) or len(secondary) != len(set(secondary))
                or name in secondary or set(secondary) - channels.keys()):
            raise ValueError("release channel names an invalid secondary feed")
        if (not re.fullmatch(r"[a-z0-9@-]+[.]rb", row["cask"])
                or not re.fullmatch(r"(?:-[a-z0-9-]+)?", row["repository_suffix"])
                or not re.fullmatch(r"/download/(?:[a-z0-9-]+/)?", row["download_page"])):
            raise ValueError("invalid release channel package name")
        kinds.append(row["prerelease"])
    if sorted(kinds) != [False, True]:
        raise ValueError("each SemVer prerelease state needs exactly one primary channel")
    return channels


def publication_channels(channel):
    if channel not in release_channels():
        raise ValueError(f"unknown release channel {channel!r}")
    return [channel, *release_channels()[channel]["also_publishes"]]


@dataclass(frozen=True)
class Version:
    major: int
    minor: int
    patch: int
    prerelease: tuple[str, ...] | None

    @property
    def core(self) -> str:
        return f"{self.major}.{self.minor}.{self.patch}"

    @property
    def channel(self) -> str:
        return next(name for name, row in release_channels().items() if row["prerelease"] == bool(self.prerelease))


def parse(raw: str) -> Version:
    match = SEMVER.fullmatch(raw)
    if not match:
        raise ValueError(f"invalid SemVer: {raw}")
    prerelease = match.group(4)
    return Version(
        *(int(match.group(index)) for index in range(1, 4)),
        None if prerelease is None else tuple(prerelease.split(".")),
    )


def compare(left: Version, right: Version) -> int:
    left_core = (left.major, left.minor, left.patch)
    right_core = (right.major, right.minor, right.patch)
    if left_core != right_core:
        return (left_core > right_core) - (left_core < right_core)
    if left.prerelease is None or right.prerelease is None:
        return (left.prerelease is None) - (right.prerelease is None)
    for a, b in zip(left.prerelease, right.prerelease):
        if a == b:
            continue
        a_num, b_num = a.isdigit(), b.isdigit()
        if a_num and b_num:
            return (int(a) > int(b)) - (int(a) < int(b))
        if a_num != b_num:
            return -1 if a_num else 1
        return (a > b) - (a < b)
    return (len(left.prerelease) > len(right.prerelease)) - (
        len(left.prerelease) < len(right.prerelease)
    )


def parse_release_build(raw: str) -> int:
    if not re.fullmatch(r"[1-9][0-9]*", raw):
        raise ValueError(f"invalid release build: {raw}")
    value = int(raw)
    if value > 65535:
        raise ValueError("release build exceeds the portable 65535 ceiling")
    return value


def windows_package_version(version: Version, release_build: int) -> str:
    if version.major > 255 or version.minor > 255:
        raise ValueError("Windows package major and minor versions must not exceed 255")
    parse_release_build(str(release_build))
    return f"{version.major}.{version.minor}.{release_build}"


def linux_package_version(version: Version) -> str:
    """The .deb and .rpm version: a prerelease sorts before its release through a tilde."""
    if version.prerelease is None:
        return version.core
    return f"{version.core}~{'.'.join(version.prerelease)}"


def pacman_package_version(version: Version) -> str:
    """Map supported product prereleases to the native libalpm ordering."""
    if version.prerelease is None:
        return version.core
    parts = version.prerelease
    if not re.fullmatch(r"(?:alpha|beta|rc|preview|dev)[0-9]*", parts[0]) or any(
        not part.isdigit() for part in parts[1:]
    ):
        raise ValueError("pacman prereleases require alpha/beta/rc/preview/dev followed by numeric identifiers")
    return version.core + "pre." + ".".join(parts)

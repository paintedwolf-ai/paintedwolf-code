"""Observe installed Linux package, graphical session and platform identities."""
from __future__ import annotations

import json
import os
from pathlib import Path
import platform
import shlex
import subprocess
from typing import TypedDict

from ..support_matrix import native_dispatch, support


class CompletedQuery(TypedDict):
    arguments: list[str]
    exit_code: int
    stdout: str
    stderr: str


def query(arguments: list[str]) -> dict:
    try:
        result = subprocess.run(arguments, stdin=subprocess.DEVNULL, capture_output=True, timeout=30,
                                env={"PATH": "/run/current-system/sw/bin:/usr/bin:/bin", "LC_ALL": "C"})
    except (OSError, subprocess.TimeoutExpired) as error:
        return {"arguments": arguments, "exit_code": None, "error": type(error).__name__}
    if len(result.stdout) + len(result.stderr) > 16 << 20:
        raise ValueError("platform observation exceeded its output bound")
    return CompletedQuery(arguments=arguments, exit_code=result.returncode,
                          stdout=result.stdout.decode("utf-8", "replace"), stderr=result.stderr.decode("utf-8", "replace"))


def properties(text: str) -> dict:
    result = {}
    for line in text.splitlines():
        key, separator, value = line.partition("=")
        if not separator or key in result:
            raise ValueError("platform properties have an invalid or duplicate field")
        result[key] = value
    return result


def release(path=Path("/etc/os-release")) -> dict:
    result = {}
    for raw in path.read_text().splitlines():
        if not raw or raw.startswith("#"):
            continue
        key, separator, value = raw.partition("=")
        if not separator or key in result:
            raise ValueError("OS release has an invalid or duplicate field")
        words = shlex.split(value)
        if len(words) > 1:
            raise ValueError("OS release field is not a scalar")
        result[key] = words[0] if words else ""
    if not result.get("ID"):
        raise ValueError("OS release does not identify its distribution")
    return result


def listed_session_ids() -> list[str]:
    listing = query(["loginctl", "list-sessions", "--no-legend", "--no-pager"])
    if listing["exit_code"] != 0:
        raise ValueError("graphical qualification requires actual logind or elogind session facts")
    session_ids = []
    for line in listing["stdout"].splitlines():
        fields = line.split()
        if not fields:
            continue
        session_id = fields[0]
        if not session_id.isalnum():
            raise ValueError("login manager returned an invalid session identifier")
        session_ids.append(session_id)
    return session_ids


def graphical_session() -> dict:
    session_ids = listed_session_ids()
    sessions = []
    for session_id in session_ids:
        result = query(["loginctl", "show-session", session_id, "--no-pager",
                        "--property=User", "--property=Type", "--property=Desktop", "--property=Active",
                        "--property=Remote", "--property=Class", "--property=Display", "--property=Seat"])
        if result["exit_code"] != 0:
            current = set(listed_session_ids())
            if session_id not in current and {row["id"] for row in sessions} <= current <= set(session_ids):
                continue
            raise ValueError("login manager could not describe a listed session")
        row = properties(result["stdout"])
        if (row.get("User") == str(os.getuid()) and row.get("Active") == "yes"
                and row.get("Remote") == "no" and row.get("Type") in {"wayland", "x11"}):
            sessions.append({"id": session_id, **row})
    if len(sessions) != 1:
        raise ValueError("qualification requires one active local graphical session for its nonroot account")
    session = sessions[0]
    if not session.get("Desktop"):
        session["DesktopOwner"] = gnome_owner()
        session["Desktop"] = "GNOME"
    return session


def gnome_owner() -> dict:
    command = ["busctl", "--address=unix:path=/run/user/" + str(os.getuid()) + "/bus", "--json=short", "call",
               "org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "GetConnectionUnixProcessID", "s", "org.gnome.Shell"]
    response = query(command)
    if response["exit_code"]:
        raise ValueError("empty logind desktop has no independently bound GNOME shell owner")
    value = json.loads(response["stdout"])
    if set(value) != {"type", "data"} or value["type"] != "u" or len(value["data"]) != 1 or type(value["data"][0]) is not int:
        raise ValueError("GNOME bus owner returned an invalid typed PID")
    pid = value["data"][0]
    if pid <= 1:
        raise ValueError("GNOME bus owner has no live process")
    process = Path("/proc") / str(pid)
    before = (process / "stat").read_text().rpartition(") ")[2].split()[19]
    executable = (process / "exe").resolve(strict=True)
    image = executable.stat()
    if (process.stat().st_uid != os.getuid() or executable.name != "gnome-shell"
            or image.st_uid != 0 or image.st_mode & 0o022):
        raise ValueError("GNOME bus owner is not the account's root-owned shell executable")
    if query(command) != response or (process / "stat").read_text().rpartition(") ")[2].split()[19] != before:
        raise ValueError("GNOME shell owner changed during session observation")
    return {"bus_name": "org.gnome.Shell", "pid": pid, "start_time_ticks": int(before), "executable": str(executable),
            "device": image.st_dev, "inode": image.st_ino}


def package_inventory_arguments(installation: str) -> list[str]:
    if installation == "deb":
        command = ["dpkg-query", "-W", "-f=${binary:Package}\t${Version}\n"]
    elif installation == "rpm":
        command = ["rpm", "-qa", "--qf", "%{NAME}\t%{VERSION}-%{RELEASE}.%{ARCH}\n"]
    elif installation == "pacman":
        command = ["pacman", "-Q"]
    elif installation == "nixos-system":
        command = ["nix-store", "--query", "--requisites", "/run/current-system"]
    else:
        raise ValueError(f"unknown distribution inventory {installation!r}")
    return command


def package_inventory(installation: str) -> dict:
    return query(package_inventory_arguments(installation))


def collect(environment: dict, binding: dict, guest: dict, display_protocol: str) -> tuple[dict, dict]:
    actual = release()
    os_ids = {name for row in environment["qualification"]["releases"] for name in row["os_ids"]}
    if actual["ID"] not in os_ids:
        raise ValueError("installed distribution differs from its selected support row")
    session = graphical_session()
    desktop = environment["desktop"]
    reported = set(session.get("Desktop", "").casefold().split(":"))
    marker_desktop = desktop.casefold()
    if (not reported.intersection(support()["desktops"][desktop]["session_ids"]) or guest["desktop"] != marker_desktop
            or session["Type"] != display_protocol):
        raise ValueError("actual desktop/display differs from its selected support row")
    owners = [row["id"] for row in support()["installations"] if row["distribution_inventory"]
              and row["id"] in environment["installations"]]
    if len(owners) != 1:
        raise ValueError("support row requires one distribution inventory")
    inventory = package_inventory(owners[0])
    if inventory["exit_code"] != 0:
        raise ValueError("installed package inventory could not be recorded")
    observations = {"os_release": actual, "kernel": platform.uname()._asdict(), "session": session,
                    "packages": inventory, "libc": query(["getconf", "GNU_LIBC_VERSION"]),
                    "login_manager": query(["loginctl", "--version"]),
                    "security": {"apparmor": read_optional(Path("/sys/module/apparmor/parameters/enabled")),
                                 "selinux": read_optional(Path("/sys/fs/selinux/enforce"))},
                    "repositories": repository_files(binding["artifact"]["installation"])}
    import hashlib
    inventory_raw = json.dumps(inventory, sort_keys=True).encode()
    selected = [line for line in inventory["stdout"].splitlines() if any(
        token in line.split("\t")[0].casefold() for token in ("gtk", "webkit", "mesa", "vulkan", "portal", "gnome", "plasma", "mutter", "kwin", "glib", "wayland", "xorg", "xfce", "cosmic", "cinnamon", "lxqt", "hyprland", "sway", "elogind", "systemd"))]
    if len(selected) > 2000:
        raise ValueError("runtime package observation exceeds its row bound")
    inventory_summary = {"sha256": hashlib.sha256(inventory_raw).hexdigest(), "bytes": len(inventory_raw), "runtime_packages": selected}
    encoded = lambda value: json.dumps(value, sort_keys=True)
    facts = {"distribution-and-release": encoded(actual),
             "repository-snapshots": encoded(observations["repositories"]),
             "kernel-and-libc": encoded({"kernel": observations["kernel"], "libc": observations["libc"]}),
             "gtk-webkitgtk-and-graphics-driver": encoded(inventory_summary),
             "desktop-compositor-display-protocol": encoded(session),
             "session-and-portal-provider-versions": encoded({"session": session, "packages": inventory_summary}),
             "security-policy": encoded(observations["security"]),
             "nix-version-and-locks-when-applicable": encoded(binding["payload"]) if binding["artifact"]["identity"]["kind"] == "nix-closure" else "not-applicable",
             "source-commit-and-final-package-or-closure-identity": encoded({"source_commit": binding["source_commit"], "artifact": binding["artifact"]})}
    return facts, observations


def read_optional(path: Path) -> str | None:
    return path.read_text().strip() if path.is_file() else None


def repository_files(installation: str) -> dict:
    import hashlib
    roots = native_dispatch(
        deb=[Path("/etc/apt/sources.list"), Path("/etc/apt/sources.list.d")],
        rpm=[Path("/etc/yum.repos.d")],
        pacman=[Path("/etc/pacman.conf"), Path("/etc/pacman.d/mirrorlist")],
    )
    records = {}
    if installation not in {row["id"] for row in support()["installations"]}:
        raise ValueError("unknown installation for repository observation")
    if installation in roots:
        selected = roots[installation]
    elif installation in {"nixos-system", "nix-package", "nix-profile", "home-manager", "nix-run"}:
        selected = [Path("/etc/nix/nix.conf"), Path("/run/current-system")]
    else:
        raise ValueError("installation lacks repository observation support")
    for root in selected:
        if root.is_symlink():
            records[str(root)] = {"link_target": str(root.resolve(strict=True))}
            continue
        paths = root.rglob("*") if root.is_dir() else [root]
        for path in paths:
            if path.is_file():
                raw = path.read_bytes()
                if len(raw) > 1 << 20:
                    raise ValueError("repository configuration exceeds its observation bound")
                records[str(path)] = {"sha256": hashlib.sha256(raw).hexdigest(), "bytes": len(raw)}
    return records

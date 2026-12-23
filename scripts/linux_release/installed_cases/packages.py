"""Native package lifecycle interactions, retaining failures and restoration results."""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import re
import subprocess

from ..campaign.runtime import bind
from ..installed_evidence import FinalArtifacts
from .native_package.payload import inspect, name as payload_name
from .native_package.native import command, conffiles_command, current_package, operations, owner_commands, purge_operation
from .products import require_owned_guest
from .records import CaseUnavailable, retain
from .native_workflows import native_lock
from .native_package import development, distribution, helpers


def parse_deb_conffiles(output: str) -> set[str]:
    conffiles = set()
    for line in output.splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        if stripped.endswith(" newconffile"):
            path = stripped[:-len(" newconffile")].rstrip()
        else:
            if stripped.endswith(" obsolete"):
                stripped = stripped[:-len(" obsolete")].rstrip()
            if " " not in stripped:
                raise ValueError("Debian conffile entry lacks a valid md5 digest")
            path, digest = stripped.rsplit(" ", 1)
            if not re.fullmatch(r"[0-9a-fA-F]{32}", digest):
                raise ValueError("Debian conffile entry lacks a valid md5 digest")
        if not path.startswith("/"):
            raise ValueError("Debian conffile entry must be an absolute path")
        conffiles.add(payload_name(path.lstrip("/")))
    return conffiles


def conffile_digests(root: Path, conffiles: set[str]) -> dict[str, str]:
    digests = {}
    for rel in sorted(conffiles):
        path = root / rel
        if os.path.lexists(path):
            digests[rel] = hashlib.sha256(path.read_bytes()).hexdigest()
    return digests


def _read_apparmor_profiles_via_sudo() -> str | None:
    """Read kernel AppArmor profiles via passwordless sudo when securityfs denies non-root reads."""
    env = {"PATH": "/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL": "C"}
    try:
        proc = subprocess.run(
            ["/usr/bin/sudo", "-n", "/usr/sbin/aa-status", "--json"],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            timeout=10,
            check=False,
            env=env,
        )
        if proc.returncode == 0:
            parsed = json.loads(proc.stdout.decode("utf-8", errors="strict"))
            profiles = parsed.get("profiles") if isinstance(parsed, dict) else None
            if isinstance(profiles, dict) and all(
                isinstance(k, str) and isinstance(v, str) for k, v in profiles.items()
            ):
                return "\n".join(f"{name} ({mode})" for name, mode in sorted(profiles.items()))
    except (OSError, ValueError, subprocess.SubprocessError):
        pass
    try:
        proc = subprocess.run(
            ["/usr/bin/sudo", "-n", "/bin/cat", "/sys/kernel/security/apparmor/profiles"],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            timeout=10,
            check=False,
            env=env,
        )
        if proc.returncode == 0:
            return proc.stdout.decode("utf-8", errors="strict")
    except (OSError, ValueError, subprocess.SubprocessError):
        pass
    return None


def apparmor_profile_observation(
    apparmor_root: Path = Path("/sys/kernel/security/apparmor"),
    module_enabled: Path = Path("/sys/module/apparmor/parameters/enabled"),
    lsm_list: Path = Path("/sys/kernel/security/lsm"),
    profile: str = "painted-wolf-code",
) -> tuple[str, str | None]:
    content: str | None = None
    try:
        content = (apparmor_root / "profiles").read_text(encoding="utf-8")
    except PermissionError:
        if apparmor_root == Path("/sys/kernel/security/apparmor"):
            content = _read_apparmor_profiles_via_sudo()
    except OSError:
        content = None
    if content is None:
        try:
            if module_enabled.read_text(encoding="utf-8").strip().upper() == "N":
                return "inapplicable", None
        except OSError:
            pass
        try:
            lsms = {item.strip() for item in lsm_list.read_text(encoding="utf-8").split(",") if item.strip()}
            if lsms and "apparmor" not in lsms:
                return "inapplicable", None
        except OSError:
            pass
        return "unobservable", None
    for line in content.splitlines():
        entry = line.strip()
        if entry == profile or entry.startswith(profile + " ") or entry.startswith(profile + "("):
            return "loaded", entry
    return "unloaded", None


def removal(binding: dict, capability: str, case: str, evidence_root: Path, *,
            root: Path = Path("/"), apparmor_root: Path = Path("/sys/kernel/security/apparmor"),
            apparmor_module_enabled: Path = Path("/sys/module/apparmor/parameters/enabled"),
            apparmor_lsm_list: Path = Path("/sys/kernel/security/lsm")) -> dict:
    require_owned_guest(binding)
    package = current_package(binding)
    family = binding["artifact"]["installation"]
    streams, observations = {}, {"installation": family, "restored": False}

    def run(label, arguments):
        code, output, errors = command(arguments)
        streams[label + "-stdout"], streams[label + "-stderr"] = output, errors
        observations[label] = {"arguments": arguments, "exit_code": code}
        return code, output.decode("utf-8", errors="strict").strip()

    query, header = owner_commands(family, package, binding["launcher"]["path"])
    code, owner = run("installed-owner", query)
    if code:
        raise CaseUnavailable("public launcher has no native package owner")
    if family == "deb":
        suffix = ": " + binding["launcher"]["path"]
        if not owner.endswith(suffix) or "\n" in owner:
            raise ValueError("public launcher has ambiguous native ownership")
        owner = owner[:-len(suffix)].split(":", 1)[0]
    code, selected_owner = run("selected-owner", header)
    if code or owner != "painted-wolf-code" or owner != selected_owner:
        raise ValueError("selected final package differs from installed launcher owner")
    remove, install = operations(family, package, owner)
    conffiles_cmd = conffiles_command(family, owner)
    if conffiles_cmd is not None:
        code, raw_conffiles = run("conffiles", conffiles_cmd)
        if code:
            raise ValueError("failed to query declared Debian conffiles")
        conffiles = parse_deb_conffiles(raw_conffiles)
    else:
        conffiles = set()
    observations["declared_conffiles"] = sorted(conffiles)
    entries = inspect(package, family, binding["artifact"]["identity"]["sha256"])
    pre_remove_conffiles = conffile_digests(root, conffiles)
    observations["pre_remove_conffiles"] = pre_remove_conffiles
    if family == "deb":
        pre_aa_state, pre_aa_profile = apparmor_profile_observation(
            apparmor_root, apparmor_module_enabled, apparmor_lsm_list,
        )
        observations["pre_remove_apparmor_state"] = pre_aa_state
        observations["pre_remove_apparmor_profile"] = pre_aa_profile
    status = "failed"
    try:
        code, _ = run("remove", remove)
        remaining = [entry.name for entry in entries.values()
                     if entry.kind != "directory" and entry.name not in conffiles and os.path.lexists(root / entry.name)]
        post_remove_conffiles = conffile_digests(root, conffiles)
        observations["remaining_payload_paths"] = remaining
        observations["post_remove_conffiles"] = post_remove_conffiles
        remove_ok = code == 0 and not remaining and post_remove_conffiles == pre_remove_conffiles
        apparmor_state = None
        if family == "deb":
            apparmor_state, post_aa_profile = apparmor_profile_observation(
                apparmor_root, apparmor_module_enabled, apparmor_lsm_list,
            )
            observations["apparmor_state"] = apparmor_state
            observations["post_remove_apparmor_profile"] = post_aa_profile
            if apparmor_state == "loaded":
                remove_ok = False
        purge = purge_operation(family, owner)
        if remove_ok and purge is not None:
            purge_code, _ = run("purge", purge)
            remaining_after_purge = sorted({
                *[entry.name for entry in entries.values()
                  if entry.kind != "directory" and os.path.lexists(root / entry.name)],
                *[rel for rel in conffiles if os.path.lexists(root / rel)],
            })
            observations["remaining_after_purge"] = remaining_after_purge
            if purge_code != 0 or remaining_after_purge:
                status = "failed"
            elif apparmor_state == "unobservable":
                status = "unverified"
            else:
                status = "passed"
        else:
            status = "passed" if remove_ok else "failed"
    except (OSError, ValueError) as error:
        observations["transaction_error"] = str(error)
        status = "failed"
    finally:
        try:
            # Revalidate bytes immediately before restoring; never install a changed fixture.
            current_package(binding)
            code, _ = run("restore", install)
            if code:
                raise ValueError("native package restoration failed; guest requires recovery")
            final = FinalArtifacts(format_version=1, source_commit=binding["source_commit"], artifacts=[binding["artifact"]])
            rebound = bind(final, binding["source_commit"], binding["artifact"]["id"], package.parent, Path(binding["install_root"]))
            binding.update(rebound)
            observations["restored"] = True
        except (OSError, ValueError) as error:
            observations["restoration_error"] = str(error)
            status = "failed"
    return retain(binding, capability, case, evidence_root, status, observations, streams)


def execute(binding: dict, capability: str, case: str, evidence_root: Path) -> dict:
    if capability == "installation" and case in helpers.CASES:
        return helpers.execute(binding, capability, case, evidence_root)
    if (capability, case) in distribution.CASES:
        return distribution.execute(binding, capability, case, evidence_root)
    if capability == "development" and case in development.CASES:
        return development.execute(binding, capability, case, evidence_root)
    if (capability, case) == ("installation", "package-ownership-and-removal"):
        require_owned_guest(binding)
        with native_lock():
            return removal(binding, capability, case, evidence_root)
    return retain(binding, capability, case, evidence_root, "unverified",
                  {"reason": "native interaction driver or selected lifecycle fixtures required"})

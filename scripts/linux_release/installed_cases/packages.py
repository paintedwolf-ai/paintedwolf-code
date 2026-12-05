"""Native package lifecycle interactions, retaining failures and restoration results."""
from __future__ import annotations

import os
from pathlib import Path

from ..campaign.runtime import bind
from .package_payload import inspect, name as payload_name
from .package_native import command, conffiles_command, current_package, operations, owner_commands, purge_operation
from .products import require_owned_guest
from .records import CaseUnavailable, retain
from .native_workflows import native_lock
from . import package_helpers


def parse_deb_conffiles(output: str) -> set[str]:
    conffiles = set()
    for line in output.splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        path = stripped.split()[0]
        if not path.startswith("/"):
            raise ValueError("Debian conffile entry must be an absolute path")
        conffiles.add(payload_name(path.lstrip("/")))
    return conffiles


def apparmor_profile_loaded(profiles_path: Path, profile: str = "painted-wolf-code") -> bool | None:
    try:
        content = profiles_path.read_text(encoding="utf-8")
    except OSError:
        return None
    for line in content.splitlines():
        entry = line.strip()
        if entry == profile or entry.startswith(profile + " ") or entry.startswith(profile + "("):
            return True
    return False


def removal(binding: dict, capability: str, case: str, evidence_root: Path, *,
            root: Path = Path("/"), apparmor_profiles: Path = Path("/sys/kernel/security/apparmor/profiles")) -> dict:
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
    status = "failed"
    try:
        code, _ = run("remove", remove)
        remaining = [entry.name for entry in entries.values()
                     if entry.kind != "directory" and entry.name not in conffiles and os.path.lexists(root / entry.name)]
        preserved = [entry.name for entry in entries.values()
                     if entry.kind != "directory" and entry.name in conffiles and os.path.lexists(root / entry.name)]
        observations["remaining_payload_paths"] = remaining
        observations["preserved_conffile_paths"] = preserved
        remove_ok = code == 0 and not remaining
        if family == "deb":
            loaded = apparmor_profile_loaded(apparmor_profiles)
            observations["apparmor_profile_loaded"] = loaded
            if loaded is True:
                remove_ok = False
        purge = purge_operation(family, owner)
        if remove_ok and purge is not None:
            purge_code, _ = run("purge", purge)
            remaining_after_purge = [entry.name for entry in entries.values()
                                     if entry.kind != "directory" and os.path.lexists(root / entry.name)]
            observations["remaining_after_purge"] = remaining_after_purge
            status = "passed" if purge_code == 0 and not remaining_after_purge else "failed"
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
            final = {"format_version": 1, "source_commit": binding["source_commit"], "artifacts": [binding["artifact"]]}
            rebound = bind(final, binding["source_commit"], binding["artifact"]["id"], package.parent, Path(binding["install_root"]))
            binding.update(rebound)
            observations["restored"] = True
        except (OSError, ValueError) as error:
            observations["restoration_error"] = str(error)
            status = "failed"
    return retain(binding, capability, case, evidence_root, status, observations, streams)


def execute(binding: dict, capability: str, case: str, evidence_root: Path) -> dict:
    if capability == "installation" and case in package_helpers.CASES:
        return package_helpers.execute(binding, capability, case, evidence_root)
    if (capability, case) == ("installation", "package-ownership-and-removal"):
        require_owned_guest(binding)
        with native_lock():
            return removal(binding, capability, case, evidence_root)
    return retain(binding, capability, case, evidence_root, "unverified",
                  {"reason": "native interaction driver or selected lifecycle fixtures required"})

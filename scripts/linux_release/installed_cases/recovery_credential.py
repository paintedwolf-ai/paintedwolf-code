"""Restore released history while independently exercising the newer device credential."""
import os
from pathlib import Path
import stat
from uuid import uuid4

from .app import InstalledApp, process_identity
from .desktop_ui import DesktopUI, interactive_window
from .interrupted_recovery import published, restored
from .products import require_owned_guest
from .provider import ProviderFixture
from .recovery_provider import restored_credential_turn, save_and_use, seed_definition
from .records import CaseFailed, CaseUnavailable
from . import interrupted_recovery

FIXTURE = {"format_version": 1, "fixture": "released-corpus-1.0.2"}


def vault_custody(directory):
    # The recipient's authenticated turn proves usability. Only inspect file metadata here.
    path = directory / "credential-vault.age"
    info = path.lstat()
    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1 or info.st_uid != os.getuid() or info.st_mode & 0o077:
        raise CaseFailed("device credential vault is not a private, physical owned file")
    return {"owner_verified": True, "mode": oct(stat.S_IMODE(info.st_mode))}


def engine_stopped(app):
    engine = app.observations["engine_identity"]
    try:
        identity = process_identity(engine["pid"])
    except (FileNotFoundError, ProcessLookupError):
        return
    if identity["start_time_ticks"] == engine["start_time_ticks"]:
        raise CaseUnavailable("installed engine still owns the disposable recovery database")


def run(binding):
    request = binding.get("case_inputs", {}).get("recovery")
    if request is None:
        raise CaseUnavailable("credential restoration requires a fresh released-corpus qualification profile")
    if request != FIXTURE or type(request["format_version"]) is not int:
        raise ValueError("unknown installed credential recovery fixture")
    require_owned_guest(binding)
    directory = Path.home() / ".config/paintedwolf"
    manifest, _ = interrupted_recovery.seed(directory)
    original_revision, original_name = interrupted_recovery.stored(directory, manifest)
    if original_revision != manifest["schema_identity"]["revision"]:
        raise CaseFailed("invalid initial schema identity for released recovery history")
    progress = {"phase": "first installed launch", "released_revision": original_revision}
    try:
        return observe(binding, directory, manifest, original_revision, original_name, progress)
    except (CaseUnavailable, CaseFailed) as error:
        # Keep recovery diagnostics bounded even when the nested GUI adapter captured streams.
        error.observations = {"recovery_progress": progress}
        error.streams = {}
        raise


def observe(binding, directory, manifest, original_revision, original_name, progress):
    calls = [{"name":"command","arguments":{"command":"/usr/bin/true"}}]
    with ProviderFixture.gui(calls) as provider:
        definition = seed_definition(directory, provider)
        with InstalledApp(binding) as first:
            interactive_window(first)
            migrated, name = interrupted_recovery.stored(directory, manifest)
            if migrated <= original_revision or name != original_name or first.request("GET", "/health")["status"] != 200:
                raise CaseFailed("first launch did not migrate the released history")
            progress.update(phase="snapshot publication", migrated_revision=migrated)
            point = published(directory / "upgrade-recovery", None, manifest["schema_identity"], migrated)
            progress["phase"] = "first authenticated turn"
            credential = save_and_use(first, provider, definition)
            before = vault_custody(directory)
        progress["phase"] = "isolated historical control"
        engine_stopped(first)
        interrupted_recovery.incompatible_copy(directory, manifest, migrated, original_name, "fixture-" + uuid4().hex)
        recovery = InstalledApp(binding)
        try:
            progress["phase"] = "public restore control"
            recovery.launch()
            with DesktopUI(recovery) as ui:
                ui.click("Restore snapshot")
            progress["phase"] = "restored history"
            restored(directory, manifest, (migrated, original_name))
        finally:
            recovery.stop()
        progress["phase"] = "post-restore credential custody"
        after = vault_custody(directory)
        progress["phase"] = "post-restore authenticated turn"
        after_turn = restored_credential_turn(binding, provider, credential, progress)
        if (interrupted_recovery.stored(directory, manifest) != (migrated, original_name)
                or after_turn["default_model"]["provider_id"] != credential["provider_id"]
                or after_turn["turn"]["tool_call_id"] == credential["turn"]["tool_call_id"]):
            raise CaseFailed("restored history or independent provider invocation did not match")
    return {"released_corpus": manifest["app_version"], "project_id": manifest["project_id"],
            "session_id": manifest["session_id"], "recovered_point": point,
            "negative_control_replaced": True, "provider_id": credential["provider_id"],
            "before_turn": credential["turn"], "after_turn": after_turn["turn"],
            "vault_before": before, "vault_after": after, "post_restore_discovery": after_turn["authenticated_discovery"], "post_restore_window": after_turn["window"],
            "sub_assertions": {"restart_credential_custody": "passed", "recovery_point_restore": "passed"}}, {}

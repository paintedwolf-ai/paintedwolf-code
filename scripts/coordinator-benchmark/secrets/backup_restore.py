"""Check the replacement scope of an ordinary backup using disposable profiles."""

import io
import json
import sqlite3
import sys
import urllib.request
from pathlib import Path, PurePosixPath
from zipfile import ZipFile

_BENCH_DIR = str(Path(__file__).resolve().parent.parent)
if _BENCH_DIR not in sys.path:
    sys.path.insert(0, _BENCH_DIR)
from capture_storage import PRIVATE_INPUTS

from app_journeys import _api, _application
from checker import Grade
from legacy_overlays import FILES, excludes_overlays, legacy_outputs
from vault_recovery import populate, recovery_result

EXCLUDED_PRIVATE_FILES = frozenset(PRIVATE_INPUTS) | frozenset({"api.token", "host-identity.pem", "mcp.yaml"})
CREDENTIAL_VAULT_FILES = frozenset(name for name in PRIVATE_INPUTS if "credential-vault" in name)


def transfer(app, route, data=None):
    req = urllib.request.Request(app.url.rstrip("/") + route, data=data, headers={
        "Authorization": "Bearer " + app.token, "Content-Type": "application/zip",
    })
    with urllib.request.urlopen(req, timeout=60) as response:
        result = response.read(32 * 1024 * 1024 + 1)
    if len(result) > 32 * 1024 * 1024:
        raise ValueError("backup exceeds the disposable fixture budget")
    return result


def excluded(names):
    return not any(PurePosixPath(name).name in EXCLUDED_PRIVATE_FILES for name in names)


def backup_restore(args, scratch, tokens):
    project, session, _, _ = populate(args, scratch, "selected", tokens["A"])
    profile = scratch / "selected"
    legacy = args.slot.split("/")[1] == "legacy-files"
    legacy_facts = {}
    with _application(args, profile, reopen=True) as app:
        if legacy:
            markers, legacy_facts = legacy_outputs(app, profile, project, transfer)
        data = transfer(app, "/v1/backup")
    database = scratch / "exported.sqlite"
    with ZipFile(io.BytesIO(data)) as archive:
        entries = archive.namelist()
        if legacy:
            legacy_facts["backup_excluded"] = excludes_overlays({n: archive.read(n) for n in entries}, markers)
        manifest = json.loads(archive.read("manifest.json"))
        store = next(name for name in entries if PurePosixPath(name).name == "store.db")
        database.write_bytes(archive.read(store))
    with sqlite3.connect(database.as_uri() + "?mode=ro", uri=True) as store:
        has_session = store.execute("SELECT 1 FROM sessions WHERE id=? AND project_id=?", (session, project)).fetchone() is not None
    target = scratch / "restore-target"
    with _application(args, target) as fresh:
        config = target / "config"
        local = {p.name: p.read_bytes() for p in config.iterdir() if p.is_file()
                 and p.name in CREDENTIAL_VAULT_FILES}
        response = json.loads(transfer(fresh, "/v1/backup/restore", data))
        destination = Path(response["recovery_copy_path"]).resolve().parent
        if not destination.is_relative_to(target.resolve()):
            raise ValueError("restore staged outside its disposable profile")
        pending_file = destination / "restore.pending.json"
        pending = json.loads(pending_file.read_text())
        staging = (destination / pending["staging_dir"]).resolve()
        if staging.parent != destination or not staging.name.startswith(".restore-staging-"):
            raise ValueError("unexpected disposable staging location")
        staged = [p.relative_to(staging).as_posix() for p in staging.rglob("*") if p.is_file()]
        staged_scope = excluded(staged)
    with _application(args, target, reopen=True) as restored:
        saved = _api(restored, f"/v1/sessions/{session}", (200,))
        applied = not pending_file.exists() and saved.get("id") == session
        if legacy:
            legacy_facts["restored_overlays_absent"] = all(not (parent / n).exists()
                for parent in (target, config) for n in FILES)
        preserved = bool(local) and all((config / name).read_bytes() == before for name, before in local.items())
    facts = {"archived_session": has_session, "archive_excludes_credentials": excluded(entries),
             "manifest_excludes_credentials": excluded(manifest["replace_rel_paths"]),
             "staged_store": any(Path(n).name == "store.db" for n in staged),
             "staging_excludes_credentials": staged_scope, "restore_applied": applied,
             "destination_credentials_preserved": preserved}
    facts.update(legacy_facts)
    expected = dict.fromkeys(facts, True)
    grade = Grade("pass", "backup_credential_scope_verified") if facts == expected else Grade("fail", "backup_scope_mismatch")
    return recovery_result(scratch, tokens, expected, grade, facts, [("selected", session)])

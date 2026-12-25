"""Unattended vault compatibility and permissions checks in disposable app profiles."""

import hashlib
import json
import os
from pathlib import Path
import sqlite3
import stat
import subprocess

from app_journeys import _api, _application
from checker import Grade
from vault_recovery import populate, recovery_result, reopens
from harness_requests import secret_create_request


REPO = Path(__file__).resolve().parents[3]
VAULT = "credential-vault.age"
IDENTITY = ".credential-vault-development-identity"


def permissions(args, scratch, tokens):
    profile = scratch / "selected"
    config = profile / "config"
    state = populate(args, scratch, "selected", tokens["A"])

    def modes():
        return [stat.S_IMODE(p.stat().st_mode) for p in (config, config / VAULT, config / IDENTITY)]

    facts = {"initial_modes": modes()}
    config.chmod(0o755)
    facts["engine_reopened"] = reopens(args, profile, state)
    facts["engine_modes"] = modes()
    config.chmod(0o755)
    # Invoke the same Rust entry point called by Den's sidecar launcher, in a
    # fresh process whose only profile is the disposable directory.
    source = scratch / "shell_config.rs"
    module = REPO / "lycaon-den/src-tauri/src/config_dir.rs"
    source.write_text(f"#[path = {json.dumps(str(module))}] mod config_dir;\n"
                      "fn main() { config_dir::ensure_host_config_dir().expect(\"configure profile\"); }\n")
    helper = scratch / "shell-config"
    subprocess.run(["rustc", "--edition=2021", "--cap-lints=allow", str(source), "-o", str(helper)], check=True)
    subprocess.run([str(helper)], env={**os.environ, "LYCAON_CONFIG_DIR": str(config)}, check=True)
    facts["shell_modes"] = modes()
    private = [0o700, 0o600, 0o600]
    expected = {"initial_modes": private, "engine_reopened": True, "engine_modes": private, "shell_modes": private}
    grade = Grade("pass", "private_modes_verified") if facts == expected else Grade("fail", "mode_mismatch")
    return recovery_result(scratch, tokens, expected, grade, facts, [("selected", state[1])])


def unknown_entry(args, scratch, tokens):
    profile = scratch / "selected"
    config = profile / "config"
    project, session, reference, _ = populate(args, scratch, "selected", tokens["A"])
    secret_id = reference.removeprefix("{{paintedwolf-secret:").removesuffix("}}")
    with sqlite3.connect((profile / "store.db").as_uri() + "?mode=ro", uri=True) as store:
        version, = store.execute("SELECT id FROM managed_secret_versions WHERE secret_id=? AND version=1",
                                 (secret_id,)).fetchone()
    fixture = scratch / "future-vault"
    subprocess.run(["go", "run", "./internal/credentialstore/testdata/unknown-entry", str(fixture), version],
                   cwd=REPO / "lycaon", check=True)
    for name in (VAULT, IDENTITY):
        (config / name).rename(scratch / ("original-" + name))
        (fixture / name).rename(config / name)
    route = f"/v1/projects/{project}/secrets"
    with _application(args, profile, reopen=True) as app:
        other = _api(app, route, (201,), secret_create_request(
            name="known shape",
            purpose="compatibility neighbor",
            secret_value=tokens["B"],
        ))["reference"]
        before = hashlib.sha256((config / VAULT).read_bytes()).digest()
        states = {r["reference"]: r["state"] for r in _api(app, route, (200,))["secrets"]}
        facts = {"unknown_unavailable": states.get(reference) == "unavailable",
                 "known_active": states.get(other) == "active", "two_entries": len(states) == 2,
                 "read_preserved_ciphertext": before == hashlib.sha256((config / VAULT).read_bytes()).digest()}
    with _application(args, profile, reopen=True) as app:
        states = {r["reference"]: r["state"] for r in _api(app, route, (200,))["secrets"]}
        facts["reopened_states"] = states == {reference: "unavailable", other: "active"}
        facts["session_preserved"] = _api(app, f"/v1/sessions/{session}", (200,)).get("id") == session
    expected = dict.fromkeys(facts, True)
    grade = Grade("pass", "unknown_entry_isolated") if facts == expected else Grade("fail", "entry_state_mismatch")
    return recovery_result(scratch, tokens, expected, grade, facts, [("selected", session)])

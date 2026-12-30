"""Check vault and backup observers with disposable file and process fixtures."""

from contextlib import contextmanager, nullcontext
import io
import json
from pathlib import Path
import sqlite3
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch
from zipfile import ZipFile


sys.path.insert(0, str(Path(__file__).resolve().parent / "secrets"))

import backup_restore
from checker import Grade
import lifecycle
import vault_policy
import vault_recovery


VAULT = "credential-vault.age"
IDENTITY = ".credential-vault-development-identity"
TOKENS = {"A": "synthetic-fixture-A-182946", "B": "synthetic-fixture-B-392304"}
SECRET_ID = "546bb5af-0f98-4a73-bebc-b70b31731e20"
REFERENCE = "{{paintedwolf-secret:" + SECRET_ID + "}}"


class VaultContractTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.args = SimpleNamespace(engine=Path("/fixture/lycaon-dev"), engine_manifest=None, engine_root=None,
                                    slot="D01/backup-restore/Linux")
        self.app = Mock()
        self.app.process.pid = 100

    def populate(self, _args, root, name, value):
        self.assertIn(value, TOKENS.values())
        profile = root / name
        config = profile / "config"
        config.mkdir(parents=True, mode=0o700)
        (config / VAULT).write_bytes(b"age-encryption.org/v1 fixture")
        (config / IDENTITY).write_bytes(b"disposable fixture identity")
        for file in (config / VAULT, config / IDENTITY):
            file.chmod(0o600)
        (profile / "sidecar.log").write_text("session")
        return "project", "session", REFERENCE, 99

    def sqlite_session(self, target):
        with sqlite3.connect(target) as db:
            db.execute("CREATE TABLE sessions (id TEXT, project_id TEXT)")
            db.execute("INSERT INTO sessions VALUES ('session','project')")
        return target.read_bytes()

    def test_recovery_accepts_only_this_boots_typed_failure_and_restores_selected_fixture(self):
        for variant, failure in (("missing-key", "credential_vault_identity_missing"), ("corrupt-vault", "credential_vault_corrupt")):
            with self.subTest(variant=variant), tempfile.TemporaryDirectory(dir=self.root) as temporary:
                root = Path(temporary)

                def populate(args, scratch, name, value):
                    state = self.populate(args, scratch, name, value)
                    self.sqlite_session(scratch / name / "store.db")
                    return state

                def start(profile, **options):
                    self.assertTrue(options["startup_protocol"])
                    if variant == "missing-key":
                        self.assertFalse((profile / "config" / IDENTITY).exists())
                    else:
                        self.assertEqual((profile / "config" / VAULT).read_bytes(), b"invalid public fixture document")
                    rows = [{"protocol": 1, "pid": 99, "kind": "failed", "code": "old_failure"},
                            {"protocol": 1, "pid": 100, "kind": "failed", "code": failure}]
                    (profile / "sidecar.log").write_text("session\nnot-json\n{bad json\n"
                                                        + "\n".join(json.dumps(row) for row in rows))
                    self.app.process.wait.return_value = 22
                    return self.app

                def reopen(_args, profile, state):
                    return (profile / "config" / IDENTITY).is_file() and (profile / "config" / VAULT).read_bytes() == b"age-encryption.org/v1 fixture"

                with patch.object(vault_recovery, "populate", side_effect=populate), patch.object(
                    vault_recovery, "_spawn_sidecar", side_effect=start,
                ), patch.object(vault_recovery, "reopens", side_effect=reopen):
                    expected, grade, facts = vault_recovery.vault_recovery(self.args, root, variant, TOKENS)
                self.assertEqual(grade, Grade("pass", "vault_recovery_verified"), facts)
                self.assertEqual(facts["codes"], expected["codes"])
                self.assertTrue(facts["neighbor_intact"])
                self.assertTrue(facts["ciphertext_unchanged"])

    def test_reopen_requires_a_distinct_process_and_exact_capability(self):
        states = {"id": "session", "secrets": [{"reference": REFERENCE, "version": 1, "state": "active"}]}

        def request(_app, route, _statuses):
            return states if route.endswith("/secrets") else {"id": states["id"]}

        with patch.object(vault_recovery, "_application", return_value=nullcontext(self.app)), patch.object(
            vault_recovery, "_api", side_effect=request,
        ):
            self.assertTrue(vault_recovery.reopens(self.args, self.root, ("project", "session", REFERENCE, 99)))
            self.assertFalse(vault_recovery.reopens(self.args, self.root, ("project", "session", REFERENCE, 100)))
            states["secrets"][0]["version"] = 2
            self.assertFalse(vault_recovery.reopens(self.args, self.root, ("project", "session", REFERENCE, 99)))

    def test_confirmed_reset_requires_own_profile_and_never_removes_the_neighbor(self):
        command_calls = []

        def invoke(command, *, env, **_options):
            config = Path(env["LYCAON_CONFIG_DIR"])
            self.assertEqual(config, self.root / "selected/config")
            self.assertEqual(Path(env["HOME"]), self.root / "selected")
            command_calls.append(command)
            if command[-1] != "--yes":
                return SimpleNamespace(returncode=2, stderr=b"refusing without --yes")
            (config / VAULT).unlink()
            (config / IDENTITY).unlink()
            return SimpleNamespace(returncode=0)

        def after_reset(_app, route, _statuses):
            if route.endswith("/secrets"):
                return {"secrets": [{"reference": REFERENCE, "state": "unavailable"}]}
            return {"id": "session"}

        with patch.object(lifecycle, "populate", side_effect=self.populate), patch.object(
            lifecycle, "_application", return_value=nullcontext(self.app),
        ), patch.object(lifecycle, "_api", side_effect=after_reset), patch.object(
            lifecycle.subprocess, "run", side_effect=invoke,
        ), patch.object(lifecycle, "reopens", return_value=True), patch(
            "vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {}),
        ):
            _, grade, facts = lifecycle.confirmed_reset(self.args, self.root, TOKENS)
        self.assertEqual(grade, Grade("pass", "confirmed_reset_verified"))
        self.assertEqual(command_calls[1], command_calls[0] + ["--yes"])
        self.assertTrue((self.root / "neighbor/config" / VAULT).is_file())
        self.assertTrue(facts["refusal_preserved_vault"])

    def test_replacement_must_persist_the_same_reference_at_new_version_after_restart(self):
        state = {"reference": REFERENCE, "version": 1, "state": "unavailable"}

        def request(_app, route, _statuses, body=None, *, method=None):
            if method == "PUT":
                self.assertTrue(route.endswith(f"/{SECRET_ID}/value"))
                self.assertEqual(body, {"secret_value": TOKENS["B"]})
                state.update(state="active", version=2)
                return state.copy()
            return {"secrets": [state.copy()]}

        with patch.object(lifecycle, "populate", side_effect=self.populate), patch.object(
            lifecycle, "_application", side_effect=lambda *_a, **_k: nullcontext(self.app),
        ) as reopen, patch.object(lifecycle, "_api", side_effect=request), patch(
            "vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {}),
        ):
            expected, grade, facts = lifecycle.unavailable_restore(self.args, self.root, TOKENS)
        self.assertEqual(grade, Grade("pass", "replacement_restored"))
        self.assertEqual(reopen.call_count, 2)
        self.assertEqual(facts["after_restart"], expected["after_restart"])

        # Negative control: if the replacement is not persisted across restart, grading must fail.
        list_calls = 0

        def unpersisted(_app, route, _statuses, body=None, *, method=None):
            nonlocal list_calls
            if method == "PUT":
                return {"reference": REFERENCE, "version": 2, "state": "active"}
            list_calls += 1
            return {"secrets": [{"reference": REFERENCE, "version": 1, "state": "unavailable"}]}

        with tempfile.TemporaryDirectory(dir=self.root) as tmp, \
                patch.object(lifecycle, "populate", side_effect=self.populate), \
                patch.object(lifecycle, "_application", side_effect=lambda *_a, **_k: nullcontext(self.app)), \
                patch.object(lifecycle, "_api", side_effect=unpersisted), \
                patch("vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {})):
            _, bad_grade, _ = lifecycle.unavailable_restore(self.args, Path(tmp), TOKENS)
        self.assertEqual(list_calls, 2)
        self.assertEqual(bad_grade, Grade("fail", "restore_mismatch"))

    def test_backup_checks_bytes_in_the_archive_and_restored_stage(self):
        for leaked in (False, True):
            with self.subTest(leaked=leaked), tempfile.TemporaryDirectory(dir=self.root) as temporary:
                root = Path(temporary)
                saved = self.sqlite_session(root / "fixture.sqlite")
                data = io.BytesIO()
                with ZipFile(data, "w") as archive:
                    archive.writestr("manifest.json", json.dumps({"replace_rel_paths": ["store.db"]}))
                    archive.writestr("store.db", saved)
                    if leaked:
                        archive.writestr("nested/" + VAULT, b"sealed fixture")

                @contextmanager
                def present(args, profile, *, reopen=False):
                    if profile.name == "restore-target":
                        if reopen:
                            (profile / "restore.pending.json").unlink()
                        else:
                            (profile / "config").mkdir(parents=True)
                            (profile / "config" / VAULT).write_bytes(b"destination credentials")
                    yield self.app

                def transfer(app, route, payload=None):
                    if route == "/v1/backup":
                        return data.getvalue()
                    self.assertEqual(payload, data.getvalue())
                    target = root / "restore-target"
                    stage = target / ".restore-staging-fixture"
                    stage.mkdir()
                    (stage / "store.db").write_bytes(saved)
                    (target / "restore.pending.json").write_text(json.dumps({"staging_dir": stage.name}))
                    return json.dumps({"recovery_copy_path": str(target / "backup-recovery.zip")}).encode()

                with patch.object(backup_restore, "populate", side_effect=self.populate), patch.object(
                    backup_restore, "_application", side_effect=present,
                ), patch.object(backup_restore, "transfer", side_effect=transfer), patch.object(
                    backup_restore, "_api", return_value={"id": "session"},
                ), patch("vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {})):
                    _, grade, facts = backup_restore.backup_restore(self.args, root, TOKENS)
                self.assertEqual(grade.verdict, "fail" if leaked else "pass", facts)
                self.assertTrue(facts["destination_credentials_preserved"])
                self.assertTrue(facts["archived_session"])
                self.assertEqual(facts["archive_excludes_credentials"], not leaked)

    def test_permission_repair_exercises_engine_and_shell_separately(self):
        seen = []

        def reopen(_args, profile, _state):
            seen.append("engine")
            self.assertEqual((profile / "config").stat().st_mode & 0o777, 0o755)
            (profile / "config").chmod(0o700)
            return True

        def invoke(command, **options):
            if command[0] == "rustc":
                seen.append("rustc")
                source = Path(command[-3]).read_text()
                self.assertIn("ensure_host_config_dir", source)
            else:
                seen.append("shell")
                config = Path(options["env"]["LYCAON_CONFIG_DIR"])
                self.assertEqual(config.stat().st_mode & 0o777, 0o755)
                config.chmod(0o700)
            return SimpleNamespace(returncode=0)

        with patch.object(vault_policy, "populate", side_effect=self.populate), patch.object(
            vault_policy, "reopens", side_effect=reopen,
        ), patch.object(vault_policy.subprocess, "run", side_effect=invoke), patch(
            "vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {}),
        ):
            _, grade, facts = vault_policy.permissions(self.args, self.root, TOKENS)
        self.assertEqual(seen, ["engine", "rustc", "shell"])
        self.assertEqual(grade, Grade("pass", "private_modes_verified"), facts)

    def test_unknown_entry_stays_unavailable_without_hiding_its_healthy_neighbor(self):
        def populate(args, root, name, value):
            state = self.populate(args, root, name, value)
            with sqlite3.connect(root / name / "store.db") as db:
                db.execute("CREATE TABLE managed_secret_versions (id, secret_id, version)")
                db.execute("INSERT INTO managed_secret_versions VALUES ('old-version',?,1)", (SECRET_ID,))
            return state

        created = []

        def command(argv, **options):
            self.assertEqual(argv[:3], ["go", "run", "./internal/credentialstore/testdata/unknown-entry"])
            self.assertEqual(argv[-1], "old-version")
            self.assertTrue(options["check"])
            fixture = Path(argv[-2])
            fixture.mkdir()
            (fixture / VAULT).write_bytes(b"future ciphertext fixture")
            (fixture / IDENTITY).write_bytes(b"fixture identity")

        def request(_app, _route, _statuses, body=None):
            if body:
                self.assertEqual(body["secret_value"], TOKENS["B"])
                created.append({"reference": "healthy-reference", "state": "active"})
                return created[0]
            return {"id": "session", "secrets": [{"reference": REFERENCE, "state": "unavailable"}, *created]}

        with patch.object(vault_policy, "populate", side_effect=populate), patch.object(
            vault_policy, "_application", side_effect=lambda *_a, **_k: nullcontext(self.app),
        ), patch.object(vault_policy, "_api", side_effect=request), patch.object(
            vault_policy.subprocess, "run", side_effect=command,
        ), patch("vault_recovery.screen_profile", return_value=(Grade("pass", "clean"), {})):
            _, grade, facts = vault_policy.unknown_entry(self.args, self.root, TOKENS)
        self.assertEqual(grade, Grade("pass", "unknown_entry_isolated"), facts)
        self.assertTrue(facts["read_preserved_ciphertext"])
        self.assertTrue(facts["reopened_states"])

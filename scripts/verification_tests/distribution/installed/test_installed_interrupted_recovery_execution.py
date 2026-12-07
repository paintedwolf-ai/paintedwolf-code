"""Exercise the released recovery corpus and refuse incomplete or unrelated interruption evidence."""

from __future__ import annotations

import hashlib
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock
from uuid import uuid4

from linux_release.installed_cases import (
    interrupted_recovery as case,
    recovery_capture as capture,
    recovery_corpus as corpus,
)
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class InterruptedRecoveryTests(unittest.TestCase):
    def test_seed_requires_actual_corpus_and_fresh_profile(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            directory = root / "profile"
            manifest, artifact = corpus.seed(directory)
            self.assertEqual(
                hashlib.sha256((directory / "store.db").read_bytes()).hexdigest(), manifest["store_sha256"]
            )
            self.assertEqual(artifact.stat().st_mode & 0o777, 0o600)
            before, name = corpus.stored(directory, manifest)
            self.assertEqual(before, 4)
            with self.assertRaises(CaseUnavailable):
                corpus.seed(directory)
            with self.assertRaises(CaseFailed):
                corpus.incompatible_copy(directory, manifest, before, "wrong project", "marker")
            corpus.incompatible_copy(directory, manifest, before, name, "marker")
            self.assertEqual(corpus.stored(directory, manifest), (2147483647, "marker"))
            with self.assertRaises(CaseFailed):
                corpus.stored(directory, {**manifest, "session_id": str(uuid4())})
            bad = root / "bad"
            bad.mkdir()
            for name in ["backup.zip", "store.db"]:
                (bad / name).symlink_to(corpus.CORPUS / name)
            (bad / "MANIFEST.json").write_text(json.dumps({**manifest, "store_sha256": "0" * 64}))
            with self.assertRaisesRegex(ValueError, "digest"):
                corpus.seed(root / "unused", bad)
            self.assertFalse((root / "unused").exists())

    def test_retry_requires_reclaimed_partial_and_its_own_completed_snapshot(self):
        with tempfile.TemporaryDirectory() as temporary:
            recovery = Path(temporary)
            partial = recovery / ".backup-snapshot-partial"
            partial.mkdir()
            with self.assertRaisesRegex(CaseFailed, "reclaim"):
                case.published(recovery, partial, {"revision": 4}, 5)
            partial.rmdir()
            with self.assertRaisesRegex(CaseFailed, "one newly"):
                case.published(recovery, partial, {"revision": 4}, 5)
            ident = str(uuid4())
            (recovery / ident).mkdir()
            (recovery / ident / "recovery.json").write_text("{}")
            record = {
                "snapshot": ident,
                "source": {"revision": 4},
                "target": {"revision": 5},
                "ready_at": "now",
            }
            descriptor = recovery / (ident + ".json")
            descriptor.write_text(json.dumps(record))
            with self.assertRaisesRegex(CaseFailed, "payload disagree"):
                case.published(recovery, partial, record["source"], 5)
            (recovery / ident / "recovery.json").write_text(json.dumps(record))
            self.assertEqual(case.published(recovery, partial, record["source"], 5)["id"], ident)
            for key, value in [("ready_at", ""), ("source", {}), ("target", {"revision": 6})]:
                descriptor.write_text(json.dumps({**record, key: value}))
                with self.subTest(key=key), self.assertRaises(CaseFailed):
                    case.published(recovery, partial, record["source"], 5)

    def test_restore_waits_for_archived_project_and_rejects_unrestored_marker(self):
        with (
            mock.patch.object(corpus, "stored", side_effect=[CaseFailed("in progress"), (5, "original")]),
            mock.patch.object(case.time, "sleep"),
        ):
            case.restored(Path("/unused"), {}, (5, "original"))
        with (
            mock.patch.object(corpus, "stored", return_value=(5, "marker")),
            mock.patch.object(case.time, "monotonic", side_effect=[0, 1, 76]),
            mock.patch.object(case.time, "sleep"),
            self.assertRaisesRegex(CaseFailed, "did not recover"),
        ):
            case.restored(Path("/unused"), {}, (5, "original"))

    def test_unknown_destructive_input_fails_before_profile_access(self):
        for spec in (
            {},
            {"format_version": True, "fixture": "released-corpus-1.0.2"},
            {"format_version": 1, "fixture": "arbitrary"},
        ):
            with self.subTest(spec=spec), self.assertRaisesRegex(ValueError, "unknown"):
                case.run({"case_inputs": {"recovery": spec}})

    def test_no_owned_engine_cannot_be_interrupted(self):
        with tempfile.TemporaryDirectory() as temporary:
            fake_proc = Path(temporary)
            (fake_proc / "not-a-pid").mkdir()
            with (
                mock.patch.object(capture, "Path", return_value=fake_proc),
                self.assertRaises(CaseUnavailable),
            ):
                capture.captured_engines(SimpleNamespace(process=SimpleNamespace(pid=1)), None, (1, 2, 3))

    def test_capture_binds_each_engine_to_the_owned_installed_launch(self):
        with tempfile.TemporaryDirectory() as temporary:
            proc = Path(temporary)
            for pid, name in [(21, "pw"), (22, "pw"), (23, "pw"), (48, "unrelated")]:
                d = proc / str(pid)
                d.mkdir()
                (d / "comm").write_text(name)
            owners = {21: 20, 22: 21, 23: 1, 20: 10}

            def identity(pid):
                return {"pid": pid, "parent_pid": owners[pid], "start_time_ticks": pid + 100}

            app = mock.Mock()
            app.process.pid = 10
            with (
                mock.patch.object(capture, "Path", return_value=proc),
                mock.patch.object(capture, "process_identity", side_effect=identity),
                mock.patch.object(capture, "engine_image", return_value=(1, 2, 3)),
            ):
                self.assertEqual(capture.captured_engines(app, None, (1, 2, 3)), [identity(22), identity(21)])
                app._verify_engine_lineage.assert_called_once_with(identity(21), None)
                self.assertRaises(CaseUnavailable, capture.captured_engines, app, None, (7, 8, 9))

    def test_lease_must_block_an_unpublished_snapshot_before_signalling_its_engine(self):
        with tempfile.TemporaryDirectory() as temporary:
            base = Path(temporary)
            artifact = base / "artifact"
            artifact.write_bytes(b"fixture")
            recovery = base / "recovery"
            recovery.mkdir()
            snapshot = str(uuid4())
            partial = recovery / (".backup-snapshot-" + snapshot)
            partial.mkdir()
            app = mock.Mock()
            handlers = []

            def register(sig, handler):
                handlers.append(handler)
                return capture.signal.SIG_DFL

            def launch():
                handlers[0](capture.signal.SIGIO, None)

            app.launch.side_effect = launch
            with (
                mock.patch.object(capture.signal, "signal", side_effect=register),
                mock.patch.object(capture.fcntl, "fcntl", return_value=capture.fcntl.F_RDLCK),
                mock.patch.object(capture, "captured_engines", return_value=[{"pid": 51}]),
                mock.patch.object(capture, "kill_engine", return_value={"exit_observed": True}) as kill,
            ):
                stage, proof = capture.interrupt(app, artifact, recovery)
                self.assertEqual(stage, partial)
                self.assertTrue(proof["lease_break_observed"])
                kill.assert_called_once_with({"pid": 51})
                (recovery / "pending.json").write_text("{}")
                handlers.clear()
                with self.assertRaises(CaseFailed):
                    capture.interrupt(app, artifact, recovery)
                self.assertEqual(kill.call_count, 1)
                self.assertEqual(app.stop.call_count, 2)

    def test_complete_case_requires_restored_history_and_final_health(self):
        with tempfile.TemporaryDirectory() as temporary:
            home = Path(temporary)
            marker = home / "leased-artifact"
            marker.write_bytes(b"fixture")
            manifest = {
                "schema_identity": {"revision": 4},
                "app_version": "1.0.2",
                "store_sha256": "1" * 64,
                "project_id": "project",
                "session_id": "session",
            }
            launches = [mock.MagicMock() for _ in range(4)]
            for app in launches:
                app.__enter__.return_value = app
                app.request.return_value = {"status": 200}
            launches[1].observations = {"engine_identity": {"pid": 22, "start_time_ticks": 33}}
            launches[3].streams.return_value = {}
            spec = {"case_inputs": {"recovery": {"format_version": 1, "fixture": "released-corpus-1.0.2"}}}
            with (
                mock.patch.object(case.Path, "home", return_value=home),
                mock.patch.object(case, "require_owned_guest"),
                mock.patch.object(corpus, "seed", return_value=(manifest, marker)),
                mock.patch.object(corpus, "stored", side_effect=[(4, "name"), (5, "name"), (5, "name")]),
                mock.patch.object(case, "InstalledApp", side_effect=launches),
                mock.patch.object(case, "interactive_window", return_value={"visible": True}),
                mock.patch.object(
                    capture, "interrupt", return_value=(home / "partial", {"lease_break_observed": True})
                ),
                mock.patch.object(case, "published", return_value={"id": "point"}),
                mock.patch.object(case, "process_identity", side_effect=ProcessLookupError),
                mock.patch.object(corpus, "incompatible_copy") as incompatible,
                mock.patch.object(case, "DesktopUI") as ui,
                mock.patch.object(case, "restored") as restored,
            ):
                obs, _ = case.run(spec)
                incompatible.assert_called_once()
                restored.assert_called_once_with(home / ".config/paintedwolf", manifest, (5, "name"))
                ui.return_value.__enter__.return_value.click.assert_called_once_with("Restore snapshot")
                self.assertTrue(obs["negative_control_replaced"])
                launches[2].stop.assert_called_once()

from contextlib import closing, contextmanager
import hashlib
import json
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, call, patch

from . import native_cases, native_desktop


class NativeRunnerReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.fixture = self.root / "app.go"
        self.fixture.write_text("package app\n")
        self.digest = hashlib.sha256(self.fixture.read_bytes()).hexdigest()
        self.citation = {"path": "app.go", "line": 3, "verdict": "traced", "handle": "read#1", "openable": True}

    def test_document_observation_uses_changed_owned_record_and_exact_fixture_digest(self):
        db_path = self.root / "store.db"
        with closing(sqlite3.connect(db_path)) as db, db:
            db.execute("CREATE TABLE editor_documents (project_id TEXT, id TEXT, opened_at TEXT)")
            db.executemany("INSERT INTO editor_documents VALUES (?, ?, ?)", [
                ("project", "ours", "time-2"), ("project", "stale", "time-1"), ("foreign", "other", "time-3"),
            ])
        openings = native_cases.opened_documents(db_path, "project")
        self.assertEqual(openings, {"ours": "time-2", "stale": "time-1"})
        wanted = {"path": "app.go", "base_sha256": self.digest, "absent": False}
        stale = {**wanted, "base_sha256": "stale-digest"}
        missing = {**wanted, "absent": True}
        client = Mock()
        self.assertIsNone(native_cases.read_opened_observation(
            client, "project", openings, openings, self.citation, self.fixture,
        ))
        client.request.assert_not_called()
        client.request.return_value = {"documents": [wanted, stale, missing]}
        arguments = (client, "project", {"ours": "time-1", "stale": "time-1"}, openings, self.citation, self.fixture)
        observed = native_cases.read_opened_observation(*arguments)
        self.assertEqual(observed["editor_document"], wanted)
        self.assertEqual(observed["citation"], self.citation)
        client.request.assert_called_once_with("/v1/projects/project/editor-documents/status", {"document_ids": ["ours"]})
        client.request.return_value = {"documents": [wanted, wanted]}
        self.assertIsNone(native_cases.read_opened_observation(*arguments))

    def test_native_transcript_mount_uses_the_selected_headless_producer(self):
        client = Mock()
        feed = {"role": "assistant", "id": "closeout", "grounding": {"cited_evidence": [self.citation]}}
        client.get_messages.return_value = {"messages": [feed]}
        result = {"session_id": "session", "d10_delta": {"withheld_notes": 0}, "divergences": []}
        case = next(case for case in native_cases.NATIVE_CASES if case.state == "empty")
        with (
            patch.object(native_cases, "_run_markdown_slot", return_value=result) as markdown,
            patch.object(native_cases, "_run_wire_slot") as wire,
        ):
            receipt = native_cases.run_native_case(
                case, client, sidecar=object(), project_id="project", workspace=self.root,
                manifest={"identity": "fixture"}, trace_log=self.root / "trace",
            )
            client.get_messages.return_value = {"messages": "invalid"}
            with self.assertRaises(ValueError):
                native_cases.run_native_case(
                    case, client, sidecar=object(), project_id="project", workspace=self.root,
                    manifest={"identity": "fixture"}, trace_log=self.root / "trace",
                )
        wire.assert_not_called()
        self.assertEqual(markdown.call_args.kwargs["unit"].spec.selector, case.headless_selector)
        client.request.assert_called_with("/v1/sessions/session", {"title": case.selector}, method="PATCH")
        self.assertEqual(receipt["typed_api"]["supported_fixture_targets"], [self.citation])
        self.assertTrue(receipt["typed_api"]["passed"])

    def test_desktop_launch_follows_successful_typed_receipt_and_preserves_navigation_observation(self):
        case = next(case for case in native_cases.NATIVE_CASES if case.state == "grounded")
        binary = self.root / "fixture-den"
        binary.write_bytes(b"fixture desktop")
        sha256 = hashlib.sha256(binary.read_bytes()).hexdigest()
        product = self.root / "product"
        client = Mock()
        client.create_project.return_value = {"id": "project"}
        launched = []
        window = Mock()
        output = self.root / "evidence"
        case_receipt = {
            "typed_api": {"passed": False, "supported_fixture_targets": [self.citation]},
            "headless_divergences": [],
        }
        editor_row = {"path": "app.go", "base_sha256": self.digest, "absent": False}
        client.request.return_value = {"documents": [editor_row]}
        sidecar = Mock(store_db_path=self.root / "store.db")
        sidecar.build_run_manifest.return_value = SimpleNamespace(to_dict=lambda: {"engine_sha256": "fixture-sha"})

        @contextmanager
        def launch(app, executable, root, engine):
            self.assertEqual(app, binary)
            self.assertEqual(executable, binary.resolve())
            self.assertIs(engine, sidecar)
            launched.append("entered")
            try:
                yield window
            finally:
                launched.append("released")

        def seed(workspace):
            workspace.mkdir()
            (workspace / "app.go").write_bytes(self.fixture.read_bytes())

        def immediately(read, _description):
            result = read()
            self.assertIsNotNone(result)
            return result

        with (
            patch.object(native_desktop, "_command", return_value="fixture-commit"),
            patch.object(native_desktop, "_init_git_workspace", side_effect=seed),
            patch.object(native_desktop, "IsolatedSidecarProcess", return_value=closing_engine(sidecar, client)),
            patch.object(native_desktop, "run_native_case", return_value=case_receipt),
            patch.object(native_desktop, "_desktop", side_effect=launch),
            patch.object(native_desktop, "opened_documents", side_effect=[{}, {"new": "time"}]),
            patch.object(native_desktop, "_wait", side_effect=immediately),
            patch.object(native_desktop.sys, "platform", "darwin"),
        ):
            def args(out):
                return SimpleNamespace(selector=case.selector, output=out, product_root=product,
                                       product_commit="fixture-commit", desktop_sha256=sha256,
                                       app=binary, engine="fixture-engine", engine_sha256="fixture-sha")

            rejected = self.root / "rejected"
            with self.assertRaises(RuntimeError):
                native_desktop._run(args(rejected))
            self.assertFalse(json.loads((rejected / "api.json").read_text())["typed_api"]["passed"])
            self.assertEqual(launched, [])
            case_receipt["typed_api"]["passed"] = True
            receipt = native_desktop._run(args(output))

        self.assertEqual(launched, ["entered", "released"])
        self.assertEqual(window.drive.call_args_list, [
            call(output.resolve() / "project", "Open GB08 desktop fixture"),
            call(output.resolve() / "open-transcript", case.selector),
            call(output.resolve() / "transcript"),
            call(output.resolve() / "open-citation", "app.go:3"),
            call(output.resolve() / "final"),
        ])
        self.assertEqual(receipt["opened_observation"]["editor_document"], editor_row)
        self.assertEqual(receipt["run_manifest"], {"engine_sha256": "fixture-sha"})


def closing_engine(sidecar, client):
    sidecar.__enter__ = Mock(return_value=client)
    sidecar.__exit__ = Mock(return_value=False)
    return sidecar

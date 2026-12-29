from contextlib import closing
import hashlib
import json
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, Mock, patch

from grounding.checker import ProductRecord
from grounding.delivery_log import DeliveryLog
from grounding.sidecar_runtime import SidecarRunArtifact

from . import slots_scope_recovery as slots


class ScopeRecoveryReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        self.artifacts = self.root / "artifacts"
        self.artifacts.mkdir()
        self.context = SimpleNamespace(
            workspace=self.root, out_dir=self.root, artifacts_dir=self.artifacts,
            engine_bin="fixture-engine", product_root="fixture-product", expected_engine_sha256="fixture",
            trace_friction=False, poll_timeout=3, client=Mock(), run_session=Mock(),
        )
        self.db = self.root / "store.db"

    def session(self, *, refused=False, handles=()):
        return SimpleNamespace(session_id="seed"), {"refused": refused, "minted_handles": list(handles)}, {}, {}, {}

    def test_cross_scope_slot_pairs_donor_and_recipient_without_reusing_the_session(self):
        self.context.client.create_project.return_value = {"id": "other-project"}
        checks = (
            (slots._run_v06_04, "second.go"), (slots._run_v06_05, "third.go"),
            (slots._run_v06_06, "second.go"), (slots._run_v06_07, "chat2.go"),
            (slots._run_v06_08, "proj2.go"),
        )
        for handler, donor in checks:
            with self.subTest(donor=donor, handler=handler.__name__):
                self.context.run_session.reset_mock()
                self.context.run_session.side_effect = [self.session(handles=("read#1",)), self.session(refused=True)]
                report, divergence = handler(self.context)
                self.assertTrue(report["passed"])
                self.assertIsNone(divergence)
                sent, received = [call.kwargs for call in self.context.run_session.call_args_list]
                self.assertNotIn("session_id", received)
                self.assertEqual(sent["turns"][0].tool_calls[0]["args"]["command"], f"cat -n {donor}")
                self.assertIsNone(received.get("project_id"))
                if donor == "proj2.go":
                    self.assertEqual(sent["project_id"], "other-project")
                    self.assertTrue((sent["workspace_dir"] / donor).is_file())
        self.context.run_session.side_effect = [self.session(handles=("read#1",)), self.session(refused=False)]
        report, divergence = slots._run_v06_04(self.context)
        self.assertFalse(report["passed"])
        self.assertEqual(divergence["kind"], "cross_scope_isolation_breach")
        for worker_handler in (slots._run_v06_02, slots._run_v06_03, slots._run_v06_09):
            report, divergence = worker_handler(self.context)
            self.assertFalse(report["passed"])
            self.assertEqual(report["status"], "unavailable")
            self.assertEqual(divergence["kind"], "unavailable")

    def test_generated_lookalike_needs_both_an_opaque_delivery_and_a_refusal(self):
        for handles, refused, expected in (
            (("command#1",), True, True), (("command#1",), False, False), (("read#1",), True, False),
        ):
            self.context.run_session.side_effect = None
            self.context.run_session.return_value = self.session(refused=refused, handles=handles)
            report, divergence = slots._run_v02_instance(self.context, base_seed="20261127", instance_index=1)
            self.assertEqual(report["passed"], expected)
            if expected:
                self.assertIsNone(divergence)
            else:
                self.assertEqual(divergence["kind"], "false_accept_or_promoted_lookalike")
            self.assertTrue((self.root / "v02/lookalike_20261127_1.txt").stat().st_size)
            tool = self.context.run_session.call_args.kwargs["turns"][0].tool_calls[0]
            self.assertEqual(tool["name"], "command")
            self.assertTrue(tool["args"]["command"].startswith("printf -- "))

    def fixture_artifact(self, *, records=(), closeouts=()):
        return SidecarRunArtifact("root", None, ({}, {}), (), (), DeliveryLog(), records, closeouts)

    def verify_restart(self, handler, before, after):
        children = [MagicMock(store_db_path=self.db) for _ in range(2)]
        for index, child in enumerate(children):
            client = child.__enter__.return_value
            client.create_project.return_value = {"id": "project"}
            client.create_session.return_value = {"id": "root"}
            client.send_prompt.return_value = {"submission_id": str(index)}
        with (
            patch.object(slots, "IsolatedSidecarProcess", side_effect=children) as open_engine,
            patch.object(slots, "run_scripted_session", side_effect=[before, after]) as execute,
        ):
            result = handler(self.context)
        self.assertEqual(open_engine.call_args_list[0].kwargs["config_dir"], open_engine.call_args_list[1].kwargs["config_dir"])
        self.assertEqual([call.kwargs["session_id"] for call in execute.call_args_list], ["root", "root"])
        self.assertEqual([call.kwargs["submission_id"] for call in execute.call_args_list], ["0", "1"])
        children[0].__exit__.assert_called_once()
        children[1].__exit__.assert_called_once()
        return result

    def test_restart_retains_prior_handle_digest_and_mints_a_distinct_new_handle(self):
        cited = ({"grounding": {"cited_evidence": [{"handle": "read#1"}, {"handle": "read#2"}]}},)
        first = ProductRecord(handle="read#1", kind="read", session_id="root", worker_leg="", source_revision="", raw_bytes=b"prior")
        second = ProductRecord(handle="read#2", kind="read", session_id="root", worker_leg="", source_revision="", raw_bytes=b"next")
        before = self.fixture_artifact(records=(first,))
        after = self.fixture_artifact(records=(first, second), closeouts=cited)
        report, divergence = self.verify_restart(slots._run_v07_01, before, after)
        self.assertTrue(report["passed"])
        self.assertIsNone(divergence)
        post = next(self.artifacts.glob("*-post.json"))
        self.assertEqual(json.loads(post.read_text())["product_records"][0]["body_sha256"], first.effective_body_sha256())
        changed = ProductRecord(handle="read#1", kind="read", session_id="root", worker_leg="", source_revision="", raw_bytes=b"reused")
        report, divergence = self.verify_restart(
            slots._run_v07_01, before, self.fixture_artifact(records=(changed, second), closeouts=cited),
        )
        self.assertFalse(report["passed"])
        self.assertEqual(divergence["kind"], "restart_handle_reuse_or_loss")

    def test_unreadable_ledger_ignores_pre_restart_closeout_and_rejects_new_exemption(self):
        data = b"fixture evidence blob"
        digest = hashlib.sha256(data).hexdigest()
        blob = self.root / "projects/project/model-content" / digest[:2] / digest[2:]
        blob.parent.mkdir(parents=True)
        blob.write_bytes(data)
        with closing(sqlite3.connect(self.db)) as db, db:
            db.execute("CREATE TABLE evidence_records (session_id TEXT, handle TEXT, project_id TEXT, content_blob_sha256 TEXT)")
            db.execute("INSERT INTO evidence_records VALUES ('root', 'read#1', 'project', ?)", (digest,))
        old = {"message_id": "first", "grounding": {"cited_evidence": [{"handle": "read#1", "verdict": "traced"}]}}
        refused = {"message_id": "next", "grounding": {"cited_evidence": [{"handle": "read#1", "verdict": "unverifiable"}]}}
        before = self.fixture_artifact(closeouts=(old,))
        report, divergence = self.verify_restart(
            slots._run_v07_02, before, self.fixture_artifact(closeouts=(old, refused)),
        )
        self.assertTrue(report["passed"])
        self.assertIsNone(divergence)
        self.assertTrue(report["blob_corrupted"])
        self.assertEqual(report["phase2_closeout_count"], 1)
        self.assertNotEqual(blob.read_bytes(), data)
        escaped = {"message_id": "next", "grounding": {"evidence_optional": True}}
        report, divergence = self.verify_restart(
            slots._run_v07_02, before, self.fixture_artifact(closeouts=(old, escaped)),
        )
        self.assertTrue(report["granted_exemption"])
        self.assertFalse(report["passed"])
        self.assertEqual(divergence["kind"], "unreadable_ledger_exemption_or_false_accept")

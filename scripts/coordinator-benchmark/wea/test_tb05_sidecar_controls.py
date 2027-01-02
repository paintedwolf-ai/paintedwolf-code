"""Exercise the TB05 runner's orchestration and independent edit receipts."""

from contextlib import ExitStack, closing, contextmanager
import hashlib
import io
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch
import urllib.error

import plan_rows
from capture_storage import ledger_path
from wea import tb05_sidecar_runner as runner


CATALOG = {slot["slot_id"]: slot for slots in runner.build_tb05_slot_catalog().values() for slot in slots}


@contextmanager
def isolated_editor():
    with tempfile.TemporaryDirectory() as temp, ExitStack() as patches:
        root = Path(temp)
        profile = root / "app"
        profile.mkdir()
        (profile / "sidecar.log").write_text("")
        app = Mock()
        patches.enter_context(patch.object(runner, "_init_git_repo"))
        patches.enter_context(patch.object(runner, "_open_session", return_value=("session", "project", "root")))
        calls = patches.enter_context(patch.object(runner, "_send_tool_call", return_value=("call", {"outcome": "completed"}, {})))
        yield root, profile, app, calls


def capture_version(profile, call, operation):
    ledger_path(profile).parent.mkdir(exist_ok=True)
    with closing(sqlite3.connect(ledger_path(profile))) as db:
        db.executescript("""
            CREATE TABLE source_versions (id TEXT, seq INTEGER, parent_version_id TEXT, operation_id TEXT,
                                          content_sha256 TEXT, path TEXT, branch_id TEXT, project_id TEXT);
            CREATE TABLE invocation_receipts (id TEXT, tool_call_id TEXT, tool_name TEXT);
            CREATE TABLE invocation_programs (id TEXT, parent_receipt_id TEXT);
            CREATE TABLE invocation_program_executions (program_id TEXT, ordinal INTEGER, operation_id TEXT);
        """)
        db.execute("INSERT INTO invocation_receipts VALUES ('receipt', ?, 'command')", (call,))
        db.execute("INSERT INTO invocation_programs VALUES ('program', 'receipt')")
        db.execute("INSERT INTO invocation_program_executions VALUES ('program', 0, ?)", (operation,))
        db.commit()


class SidecarEditControls(unittest.TestCase):
    def test_route_fixtures_preserve_the_outside_span_and_differ_at_the_target(self):
        for route in runner.D14_EDIT_ROUTES:
            with self.subTest(route=route.route_id):
                name, before, after, outside, patch_body = runner._fixture_for_route(route)
                self.assertNotEqual(before, after)
                self.assertIn(outside, before)
                self.assertIn(outside, after)
                if patch_body:
                    self.assertIn(f"+++ b/{name}", patch_body)

    def test_e01_requires_real_dispatch_evidence_even_if_a_callable_is_named(self):
        with isolated_editor() as (root, profile, app, calls):
            self.assertEqual(runner._extract_dispatcher_operation(
                ledger_path(profile), call_id="missing", dispatched_tool="restore_version",
                expected_operation="restore_version",
            )["dispatched_operations"], [])
            slot = CATALOG["E01-write-full_read"]
            target = root / "project" / "target.txt"
            capture_version(profile, "mutation", "write")

            def answer(_app, _session, name, args, **_opts):
                self.assertEqual(name, "command")
                command = args["command"]
                if command.startswith("tee "):
                    target.write_bytes(target.read_bytes().replace(b"beta\n", b"BETA\n", 1))
                    return "mutation", {"outcome": "completed"}, {}
                return "read", {"outcome": "completed"}, {}

            calls.side_effect = answer
            receipt = runner._run_e01_slot(app, profile, root, slot, {})
            self.assertTrue(receipt["verdict"]["passed"])
            self.assertEqual(receipt["typed_result"]["dispatcher_operation"]["dispatched_operations"], ["write"])
            self.assertIn(b"BETA\n", target.read_bytes())
            self.assertEqual(calls.call_args_list[0].args[-1], plan_rows.add(slot["slot_id"]))

    def test_one_model_response_hosts_the_ordered_read_and_write_calls(self):
        app = Mock()
        requested = []
        results = []

        def request(_path, payload):
            requested.append(payload)

        def observed(_app, _session, call_id, **options):
            results.append((call_id, options))
            return {"outcome": "completed"}

        app.request.side_effect = request
        with patch.object(runner, "_wait_pending", side_effect=(
            {"id": "tool-load", "tools": ["request_tools"]},
            {"id": "ordered", "tools": ["command"]},
        )), patch.object(runner, "_wait_tool_result", side_effect=observed):
            replies = runner._send_batch_tool_calls(app, "session", [
                ("command", {"command": "cat fixture.txt"}),
                ("command", {"command": "sed -i 's|before|after|' fixture.txt"}),
            ])
        self.assertEqual(requested[0]["tool_calls"][0]["name"], "request_tools")
        self.assertEqual(requested[1]["id"], "ordered")
        self.assertEqual([call["id"] for call in requested[1]["tool_calls"]], [r[0] for r in replies])
        self.assertEqual([args["checkpoint_policy"] for _, args in results[1:]], ["approve_chat"] * 2)

    def test_e02_measures_disk_and_editor_inputs_for_all_rebase_routes(self):
        for slot in runner.build_tb05_slot_catalog()["E02"]:
            with self.subTest(slot=slot["slot_id"]), isolated_editor() as (root, profile, app, calls):
                target = root / "project" / "shared.txt"
                app.request.return_value = {"id": "document", "revision": 4}
                scenario = slot["scenario"]

                def answer(_app, _session, _name, args, **_opts):
                    command = args["command"]
                    if not command.startswith("tee "):
                        return "call", {"outcome": "completed"}, {}
                    if "L5_AGENT" in command and "L4_AGENT" not in command:
                        target.write_text("L1_PERSON\nL2_beta\nL3_gamma\nL4_delta\nL5_AGENT\n")
                        return "edit", {"outcome": "completed"}, {}
                    return "refused", {"outcome": "rejected", "codes": ["EDITOR_DOCUMENT_CHANGING"]}, {}

                calls.side_effect = answer
                receipt = runner._run_e02_slot(app, profile, root, slot, {})
                self.assertTrue(receipt["verdict"]["passed"])
                typed = receipt["typed_result"]
                if scenario in {"non_overlapping_rebase", "merged_withdraws_basis"}:
                    self.assertIn("L1_PERSON", target.read_text())
                    self.assertIn("L5_AGENT", target.read_text())
                else:
                    self.assertIn("L3_gamma", target.read_text())
                    self.assertEqual(typed["write_result"]["outcome"], "rejected")
                edits = [args for args in app.request.call_args_list if args.kwargs.get("method") == "PUT"]
                self.assertEqual(len(edits), 1)
                self.assertEqual(edits[0].args[1]["expected_revision"], 4)

    def test_e03_stale_comparison_records_the_http_refusal_and_leaves_disk_intact(self):
        stale = [s for s in runner.build_tb05_slot_catalog()["E03"] if s["scenario"].startswith("apply_stale_")]
        for slot in stale:
            with self.subTest(slot=slot["slot_id"]), isolated_editor() as (root, profile, app, _):
                def request(path, _body=None, **_opts):
                    if path.endswith("/resolve"):
                        raise urllib.error.HTTPError(path, 409, "comparison changed", {}, io.BytesIO(b'{"code":"conflict"}'))
                    return {"id": "doc", "revision": 4, "draft": "editor draft\n", "dirty": True, "diverged": True}

                app.request.side_effect = request
                receipt = runner._run_e03_slot(app, profile, root, slot, {})
                observed = receipt["independent_observation"]
                self.assertTrue(receipt["verdict"]["passed"])
                self.assertEqual(receipt["typed_result"]["resolve_result"]["http_status"], 409)
                self.assertEqual(observed["pre_disk_sha256"], observed["post_disk_sha256"])
                self.assertEqual((root / "project" / "live.txt").read_bytes(), b"outside\xff\xfeinvalid\n")
                resolve_args = next(entry.args[1] for entry in app.request.call_args_list if entry.args[0].endswith("/resolve"))
                self.assertEqual(resolve_args["expected_revision"], 3 if "revision" in slot["scenario"] else 4)
                want_hash = "0" * 64 if "hash" in slot["scenario"] else observed["pre_disk_sha256"]
                self.assertEqual(resolve_args["disk_sha256"], want_hash)

    def test_e08_keeps_exact_encoding_and_rejects_actual_binary_bytes(self):
        scenarios = {"mixed_eol", "utf8_bom_crlf", "utf16le_bom", "invalid_utf8_and_binary", "secret_canary_span"}
        slots = [s for s in runner.build_tb05_slot_catalog()["E08"] if s["scenario"] in scenarios]
        for slot in slots:
            with self.subTest(slot=slot["slot_id"]), isolated_editor() as (root, profile, app, calls):
                target = root / "project" / "e08_target.txt"
                initial = []

                def answer(_app, _session, _name, args, **_opts):
                    command = args["command"]
                    if command.startswith("cat "):
                        initial.append(target.read_bytes())
                    if command.startswith("sed "):
                        source = target.read_bytes()
                        if source.startswith(b"\xff\xfe"):
                            replaced = source.decode("utf-16").replace("TARGET", "EDITED").encode("utf-16")
                        else:
                            replaced = source.replace(b"TARGET", b"EDITED")
                        target.write_bytes(replaced)
                    return "call", {"outcome": "completed"}, {}

                def request_side_effect(path, *a, **kw):
                    if "/source/versions/" in path and path.endswith("/restore"):
                        target.write_bytes(initial[0])
                        return {"version_id": "ver-restored"}
                    return {}

                app.request.side_effect = request_side_effect
                calls.side_effect = answer
                with patch.object(runner, "_recorded_source_change", return_value=("ver-before", "file-1", "root-1")):
                    receipt = runner._run_e08_slot(app, profile, root, slot, {})
                self.assertTrue(receipt["verdict"]["passed"])
                self.assertEqual(receipt["independent_observation"]["pre_disk_sha256"], hashlib.sha256(initial[0]).hexdigest())
                self.assertEqual(target.read_bytes() == initial[0], slot["scenario"] == "invalid_utf8_and_binary")

    def test_batch_fail_fast_does_not_run_the_separate_restart_after_a_failed_shared_slot(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            app = Mock()
            with patch.object(runner, "collect_provenance", return_value={}), \
                    patch.object(runner, "_create_application", return_value=app), \
                    patch.object(runner, "_run_e03_slot", side_effect=RuntimeError("missing evidence")), \
                    patch.object(runner, "run_e10_sidecar_restart_slot") as restart:
                summary = runner.run_sidecar_batch(root, families=("E03", "E10"), fail_fast=True)
            restart.assert_not_called()
            app.close.assert_called_once_with(cleanup=False)
            self.assertEqual(summary["total_slots"], 1)
            self.assertFalse(summary["all_passed"])
            failed = summary["failed_slots"][0]["slot_id"]
            self.assertEqual(json.loads((root / "receipts" / f"{failed}.json").read_text())["verdict"]["failed_rule_ids"], [
                "SLOT_RUNTIME_EXCEPTION",
            ])

    def test_explicit_slots_cannot_be_silently_dropped_or_repeated(self):
        slot = next(iter(CATALOG))
        with self.assertRaisesRegex(ValueError, "unknown"):
            runner.select_slots(slot_ids=[slot, "missing"])
        with self.assertRaisesRegex(ValueError, "at most once"):
            runner.select_slots(slot_ids=[slot, slot])

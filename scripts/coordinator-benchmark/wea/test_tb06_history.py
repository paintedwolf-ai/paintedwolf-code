"""Unit and observer tests for TB06 · Attribution, restore and rewind (E04, E05, E06, E07, E09)."""

from __future__ import annotations

from contextlib import closing
import json
import pathlib
import sqlite3
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch
from uuid import UUID

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

from capture_storage import ledger_path
from wea.observers import sha256_bytes
from wea import tb06_sidecar_runner
from wea.tb06_history import (
    evaluate_e04_attribution,
    evaluate_e05_restore,
    evaluate_e06_rewind,
    evaluate_e07_files_marks,
    evaluate_e09_worktrees_and_outside,
    observe_attribution_state,
    observe_files_marks_counts,
    parse_go_tb06_receipts,
    run_tb06_qualification_controls,
    snapshot_rewind_boundary,
)


def _seed_tb06_sqlite(db_path: pathlib.Path) -> None:
    conn = sqlite3.connect(db_path)
    conn.executescript(
        """
        CREATE TABLE messages (
            id TEXT PRIMARY KEY, content TEXT, session_id TEXT, ord INTEGER,
            tool_result_call_id TEXT, tool_result_json TEXT
        );
        CREATE TABLE rewind_operations (operation_id TEXT PRIMARY KEY, status TEXT);
        CREATE TABLE source_operations (
            id TEXT PRIMARY KEY,
            project_id TEXT,
            branch_id TEXT,
            origin TEXT,
            person_id TEXT,
            session_id TEXT,
            job_id TEXT,
            turn INTEGER,
            cause TEXT,
            command_window_id TEXT,
            tool_name TEXT
        );
        CREATE TABLE source_versions (
            id TEXT PRIMARY KEY,
            project_id TEXT,
            file_id TEXT,
            root_id TEXT,
            path TEXT,
            state TEXT,
            content_sha256 TEXT,
            operation_id TEXT,
            seq INTEGER,
            landing TEXT
        );
        CREATE TABLE source_effects (
            id TEXT PRIMARY KEY,
            project_id TEXT,
            file_id TEXT,
            operation_id TEXT,
            ordinal INTEGER,
            walk_visible INTEGER
        );
        CREATE TABLE source_line_attr (
            project_id TEXT,
            branch_id TEXT,
            file_id TEXT,
            start_line INTEGER,
            end_line INTEGER,
            effect_id TEXT
        );
        CREATE TABLE source_agent_presentations (
            project_id TEXT,
            file_id TEXT,
            effect_id TEXT
        );
        CREATE TABLE source_presentation_watermarks (
            project_id TEXT,
            file_id TEXT,
            through_ordinal INTEGER
        );
        """
    )
    conn.execute("INSERT INTO messages VALUES ('m1', 'edit files', 's1', 1, NULL, NULL)")
    conn.execute(
        "INSERT INTO source_operations VALUES ('op1', 'p1', '', 'agent', '', 's1', '', 1, '', NULL, 'command')"
    )
    conn.execute(
        "INSERT INTO source_operations VALUES ('op2', 'p1', 'job-w1', 'agent', '', 's1', 'job-w1', 1, '', NULL, 'command')"
    )
    conn.execute(
        "INSERT INTO source_versions VALUES ('v1', 'p1', 'f1', 'r1', 'a.go', 'content', 'aaa', 'op1', 1, 'working_file')"
    )
    conn.execute(
        "INSERT INTO source_effects VALUES ('e1', 'p1', 'f1', 'op1', 1, 1)"
    )
    conn.execute(
        "INSERT INTO source_effects VALUES ('e2', 'p1', 'f2', 'op2', 2, 1)"
    )
    conn.execute(
        "INSERT INTO source_line_attr VALUES ('p1', '', 'f1', 1, 3, 'e1')"
    )
    conn.execute(
        "INSERT INTO source_agent_presentations VALUES ('p1', 'f1', 'e1')"
    )
    conn.commit()
    conn.close()


class TestTB06ObserversAndEvaluators(unittest.TestCase):
    def test_agent_edit_opens_and_completes_structured_progress(self):
        calls = []

        def request(path, body=None):
            if path.endswith("/prompts"):
                return {"message_id": "admitted-anchor"}
            if path.endswith("/respond"):
                self.assertEqual(body, {"id": "pending-finish", "content": "Done."})
                return {}
            self.assertEqual(path, "/v1/sessions/session")
            return {"status": "idle"}

        def send_call(app, session, name, args):
            self.assertEqual(session, "session")
            calls.append((name, args))
            return "tool-call", {"outcome": "completed"}, {}

        app = SimpleNamespace(request=request, wait_for=lambda observe, *args: self.assertTrue(observe()))
        with patch.object(tb06_sidecar_runner, "_send_tool_call", side_effect=send_call), \
                patch.object(tb06_sidecar_runner, "_wait_pending", return_value={"id": "pending-finish"}):
            _, _, anchor = tb06_sidecar_runner._run_agent_edit_turn(app, "session", "notes.txt", "old", "new", "Edit notes.")

        self.assertEqual(anchor, "admitted-anchor")
        self.assertEqual(calls, [
            ("update_progress", {"replace": [{"label": "Read and edit notes.txt"}]}),
            ("command", {"command": "cat notes.txt"}),
            ("command", {"command": "edit --path notes.txt --old-string old --new-string new"}),
            ("update_progress", {"replace": [{"label": "Read and edit notes.txt", "state": "done"}]}),
        ])

    def test_qualification_controls_pass(self) -> None:
        res = run_tb06_qualification_controls()
        self.assertTrue(res["qualified"], msg=json.dumps(res, indent=2))

    def test_readonly_sqlite_observers_and_rewind_boundary(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            proj = root / "proj"
            proj.mkdir()
            (proj / "a.go").write_bytes(b"package a\n")
            db_path = root / "store.db"
            _seed_tb06_sqlite(db_path)

            attr = observe_attribution_state(db_path, "p1")
            self.assertTrue(attr["available"])
            self.assertEqual(len(attr["operations"]), 2)
            self.assertEqual(len(attr["versions"]), 1)
            self.assertEqual(len(attr["line_attr"]), 1)

            marks = observe_files_marks_counts(db_path, "p1")
            self.assertTrue(marks["available"])
            # Worker branch effect e2 on f2 MUST NOT be counted as trunk mark!
            self.assertEqual(marks["marked_file_ids"], ["f1"])
            self.assertEqual(marks["marked_file_count"], 1)
            self.assertEqual(marks["unpresented_agent_file_count"], 1)
            self.assertEqual(marks["unpresented_agent_effect_count"], 1)

            snap = snapshot_rewind_boundary(proj, db_path)
            self.assertTrue(snap["available"])
            self.assertEqual(snap["tree_hashes"]["a.go"], sha256_bytes(b"package a\n"))
            self.assertEqual(snap["table_counts"]["messages"], 1)
            self.assertEqual(snap["table_counts"]["source_versions"], 1)
            self.assertEqual(snap["table_counts"]["source_effects"], 2)

    def test_e05_e06_e07_e09_fail_closed_on_missing_instrumentation(self) -> None:
        self.assertEqual(evaluate_e04_attribution({})["verdict"], "unknown")
        self.assertEqual(evaluate_e05_restore({})["verdict"], "unknown")
        self.assertEqual(evaluate_e06_rewind({})["verdict"], "unknown")
        self.assertEqual(evaluate_e07_files_marks({})["verdict"], "unknown")
        self.assertEqual(evaluate_e09_worktrees_and_outside({})["verdict"], "unknown")

    def test_e09_detects_checkout_branch_mismatch_and_outside_mutation(self) -> None:
        sha_a = sha256_bytes(b"a\n")
        sha_b = sha256_bytes(b"b\n")
        res = evaluate_e09_worktrees_and_outside({
            "checkouts": [
                {
                    "label": "wt2",
                    "expected_sha256": sha_a,
                    "disk_sha256": sha_a,
                    "expected_branch": "worktree:wt2",
                    "recorded_branch": "",
                }
            ],
            "outside_refusals": [
                {"path": "/tmp/out.txt", "refused": False, "pre_sha256": sha_a, "post_sha256": sha_b},
            ],
        })
        self.assertEqual(res["verdict"], "fail")
        self.assertEqual(
            set(res["failed_rule_ids"]),
            {"e09_checkout_branch_mismatch", "e09_outside_not_refused", "e09_outside_mutated"},
        )

    def test_parse_go_tb06_receipts(self) -> None:
        sample = "\n".join([
            "=== RUN   TestWEATB06E04AttributionAndBranchIdentity",
            '    tb06_history_test.go:100: WEA_TB06_RECEIPT:{"family":"E04","head_sha256":"abc"}',
            "--- PASS: TestWEATB06E04AttributionAndBranchIdentity (0.12s)",
            '    tb06_history_test.go:200: WEA_TB06_RECEIPT:{"family":"E05","disk_conflict_refused":true}',
        ])
        parsed = parse_go_tb06_receipts(sample)
        self.assertEqual(sorted(parsed.keys()), ["E04", "E05"])
        self.assertEqual(parsed["E04"]["head_sha256"], "abc")
        self.assertTrue(parsed["E05"]["disk_conflict_refused"])

    def test_e06_receipt_collector_single_case_and_failing_case_controls(self) -> None:
        import os
        import stat
        import sys
        import tempfile
        from wea.tb06_history import run_go_tb06_suite

        def write_fake_go(root: pathlib.Path, exit_code: int, receipt_json: str) -> pathlib.Path:
            script = root / "fake-go"
            script.write_text(
                f"#!{sys.executable}\n"
                "import sys\n"
                f"print('    tb06_history_test.go:1407: WEA_TB06_RECEIPT:' + {receipt_json!r})\n"
                f"sys.exit({exit_code})\n",
                encoding="utf-8",
            )
            script.chmod(script.stat().st_mode | stat.S_IXUSR)
            return script

        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            slot_blocker = {
                "variant": "blocker_working_file_changed",
                "go_test_selector": "^TestWEATB06E06RewindBlockersAndBoundaries$/^blocker_working_file_changed$",
            }
            slot_midway = {
                "variant": "failed_rewind_midway_compensates_without_partial_suffix",
                "go_test_selector": "^TestWEATB06E06RewindBlockersAndBoundaries$/^failed_rewind_midway_compensates_without_partial_suffix$",
            }

            # Control 1: single slot passing with only its own receipt field passes for that slot
            # and fails if checked against an unrun slot whose boolean was omitted.
            single_receipt = json.dumps({"family": "E06", "blockers_reached": ["working_file_changed"]})
            fake_ok = write_fake_go(root, 0, single_receipt)
            res_ok = run_go_tb06_suite(root, slot=slot_blocker, go_bin=str(fake_ok))
            self.assertTrue(res_ok["passed"])
            self.assertEqual(res_ok["selector"], slot_blocker["go_test_selector"])
            self.assertEqual(res_ok["validation"]["verdict"], "pass")

            res_unrun = run_go_tb06_suite(root, slot=slot_midway, go_bin=str(fake_ok))
            self.assertFalse(res_unrun["passed"])
            self.assertEqual(res_unrun["validation"]["verdict"], "fail")

            # Control 2: failing case (non-zero exit and/or omitted boolean) fails collector validation.
            failed_receipt = json.dumps({"family": "E06", "blockers_reached": []})
            fake_fail = write_fake_go(root, 1, failed_receipt)
            res_fail = run_go_tb06_suite(root, slot=slot_midway, go_bin=str(fake_fail))
            self.assertFalse(res_fail["passed"])
            self.assertEqual(res_fail["returncode"], 1)
            self.assertEqual(res_fail["validation"]["verdict"], "fail")

            # Control 3: non-zero exit fails even if receipt fields were present.
            fake_nonzero = write_fake_go(root, 1, single_receipt)
            res_nonzero = run_go_tb06_suite(root, slot=slot_blocker, go_bin=str(fake_nonzero))
            self.assertFalse(res_nonzero["passed"])
            self.assertEqual(res_nonzero["returncode"], 1)
            self.assertEqual(os.path.basename(str(fake_nonzero)), "fake-go")


class TestTB06InprocManifestAndSidecarRunner(unittest.TestCase):
    def test_inproc_manifest_matches_go_selectors_and_pinned_owner(self) -> None:
        wea_dir = pathlib.Path(__file__).resolve().parent
        repo_root = wea_dir.parent.parent.parent
        manifest_path = wea_dir / "tb06_inproc_manifest.json"
        self.assertTrue(manifest_path.is_file())
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))

        self.assertEqual(manifest["card"], "TB06")
        self.assertEqual(manifest["family"], "E06")
        self.assertEqual(manifest["lane"], "in-process")
        self.assertEqual(manifest["slot_count"], 8)
        self.assertEqual(len(manifest["slots"]), 8)
        self.assertEqual(manifest["product_owner_source"]["git_short_head"], "bbeb46e72c")
        self.assertEqual(
            manifest["product_owner_source"]["git_head"],
            "bbeb46e72ce3d1cfc052259cadcce29185bb40bd",
        )
        self.assertEqual(
            manifest["test_only_overlay_files"],
            ["lycaon/test/wea/tb06_history_test.go"],
        )

        go_test_src = (repo_root / "lycaon" / "test" / "wea" / "tb06_history_test.go").read_text(encoding="utf-8")
        slot_ids = set()
        for slot in manifest["slots"]:
            self.assertEqual(slot["family"], "E06")
            self.assertEqual(slot["lane"], "in-process")
            self.assertNotIn(slot["slot_id"], slot_ids)
            slot_ids.add(slot["slot_id"])
            self.assertIn(f't.Run("{slot["variant"]}"', go_test_src)
            self.assertIn(slot["variant"], slot["go_test_selector"])

    def test_sidecar_slot_catalog_matches_50_slot_ledger(self) -> None:
        from collections import Counter
        from wea.tb06_sidecar_runner import TB06_SIDECAR_SLOTS, main as sidecar_main

        self.assertEqual(len(TB06_SIDECAR_SLOTS), 50)
        counts = Counter(s.family for s in TB06_SIDECAR_SLOTS)
        self.assertEqual(dict(counts), {"E04": 18, "E05": 12, "E06": 10, "E07": 5, "E09": 5})
        self.assertEqual(len({s.slot_id for s in TB06_SIDECAR_SLOTS}), 50)

        e04_pairs = {(s.params["branch"], s.params["author"]) for s in TB06_SIDECAR_SLOTS if s.family == "E04"}
        self.assertEqual(len(e04_pairs), 18)

        restart_slots = [s.slot_id for s in TB06_SIDECAR_SLOTS if s.requires_restart]
        self.assertEqual(len(restart_slots), 2)
        self.assertTrue(all(sid.startswith("E06-") for sid in restart_slots))

        # CLI --list-slots returns 0 cleanly.
        import io
        from contextlib import redirect_stdout

        buf = io.StringIO()
        with redirect_stdout(buf):
            rc = sidecar_main(["--list-slots"])
        self.assertEqual(rc, 0)
        listed = json.loads(buf.getvalue())
        self.assertEqual(len(listed), 50)

    def test_sidecar_batch_receipt_schema_and_warmed_reuse(self) -> None:
        from unittest import mock
        from wea import tb06_sidecar_runner as sr

        created_apps: list[pathlib.Path] = []

        class _FakeApp:
            def __init__(self, d: pathlib.Path) -> None:
                self.directory = d
                self.closed = False

            def ready(self) -> None:
                pass

            def close(self, cleanup: bool = True) -> None:
                self.closed = True

        def fake_create(app_dir, **_kwargs):
            created_apps.append(pathlib.Path(app_dir))
            return _FakeApp(pathlib.Path(app_dir))

        fake_prov = {
            "product_source": {
                "executable_path": "/opt/lycaon-dev",
                "executable_sha256": "a" * 64,
                "go_build_id": "bid-bbeb46e72c",
                "effective_git_head": "bbeb46e72ce3d1cfc052259cadcce29185bb40bd",
                "verified": True,
            },
            "harness_source": {"git_head": "5af39d87b9", "dirty": False},
        }

        with tempfile.TemporaryDirectory() as tmp:
            out_dir = pathlib.Path(tmp) / "out"
            with (
                mock.patch.object(sr, "_create_application", side_effect=fake_create),
                mock.patch.object(sr, "collect_provenance", return_value=fake_prov),
                mock.patch.object(sr, "_drive_e04_slot", return_value=({"ok": True}, {"sha": "abc"}, [])),
                mock.patch.object(sr, "_drive_e07_slot", return_value=({"ok": True}, {"marks": 1}, [])),
            ):
                summary = sr.run_tb06_sidecar_batch(
                    out_dir,
                    slot_ids={"E04-01-trunk-person", "E04-02-trunk-agent", "E07-01-initial_marks_and_ai_counts"},
                )

            # All 3 non-restart slots reused ONE warmed sidecar!
            self.assertEqual(len(created_apps), 1)
            self.assertEqual(summary["total_slots"], 3)
            self.assertEqual(summary["passed"], 3)
            self.assertEqual(summary["failed"], 0)
            self.assertTrue((out_dir / "summary.json").is_file())
            for rpath in summary["slot_receipts"]:
                rec = json.loads(pathlib.Path(rpath).read_text(encoding="utf-8"))
                for key in (
                    "slot_id",
                    "family",
                    "lane",
                    "product_source",
                    "harness_source",
                    "typed_result",
                    "independent_observation",
                    "verdict",
                ):
                    self.assertIn(key, rec)
                self.assertEqual(rec["lane"], "sidecar")
                self.assertEqual(rec["verdict"], "pass")

    def test_source_write_and_external_observation_require_matching_disk_and_ledger(self):
        for author in ("person", "external"):
            for drift in (False, True):
                with self.subTest(author=author, drift=drift), tempfile.TemporaryDirectory() as raw:
                    root = pathlib.Path(raw)
                    target = root / "project/target.txt"
                    ledger_path(root).parent.mkdir(exist_ok=True)
                    db = ledger_path(root)
                    _seed_tb06_sqlite(db)

                    def request(path, body, *, method):
                        if author == "person":
                            self.assertEqual((method, path), ("PUT", "/v1/projects/p1/source"))
                            self.assertEqual((body["path"], body["root_id"]), (target.name, "r1"))
                            self.assertEqual(body["base_sha256"], sha256_bytes(target.read_bytes()))
                            self.assertEqual(UUID(body["operation_id"]).version, 4)
                            self.assertEqual(body["encoding"], "utf-8")
                            target.write_text(body["content"], encoding=body["encoding"])
                        else:
                            self.assertEqual(method, "POST")
                            self.assertEqual(body["client_id"], "wea-ctrl")
                            if path == "/v1/projects/p1/editor-documents":
                                self.assertEqual((body["root_id"], body["path"]), ("r1", target.name))
                                return {"id": "doc 1"}
                            self.assertEqual(path, "/v1/projects/p1/editor-documents/doc%201/observe")
                        digest = sha256_bytes(target.read_bytes())
                        with closing(sqlite3.connect(db)) as conn, conn:
                            conn.execute("UPDATE source_operations SET origin=? WHERE id='op1'",
                                         ("user" if author == "person" else "external",))
                            conn.execute("UPDATE source_versions SET path=?, content_sha256=? WHERE id='v1'",
                                         (target.name, "wrong" if drift else digest))
                        return {}

                    app = SimpleNamespace(directory=root, request=request)
                    slot = SimpleNamespace(slot_id="ctrl", params=dict(author=author, branch="trunk"))
                    with patch.object(tb06_sidecar_runner, "_open_session", return_value=("s1", "p1", "r1")):
                        _, observed, failures = tb06_sidecar_runner._drive_e04_slot(app, slot, root)
                    self.assertNotEqual(observed["pre_sha256"], observed["post_sha256"])
                    self.assertEqual(failures, ["e04_ledger_sha_mismatch"] if drift else [])

    def test_presentation_round_trip_requires_independent_marks_and_counts(self):
        for persist in (True, False):
            with self.subTest(persist=persist), tempfile.TemporaryDirectory() as raw:
                root = pathlib.Path(raw)
                ledger_path(root).parent.mkdir(exist_ok=True)
                db = ledger_path(root)
                _seed_tb06_sqlite(db)
                marked = True

                def request(path, body, *, method):
                    nonlocal marked
                    if method == "GET":
                        self.assertEqual(path, "/v1/projects/p1/source/walk?baseline=presentation")
                        row = dict(file_id="f1", presentation_effect_id="e1", presentation_ordinal=1)
                        return {"files": [row] if marked else []}
                    with closing(sqlite3.connect(db)) as conn, conn:
                        if method == "POST":
                            self.assertEqual(path, "/v1/projects/p1/source/seen")
                            self.assertEqual(body, dict(file_id="f1", effect_id="e1", ordinal=1))
                            marked = False
                            if persist:
                                conn.execute("INSERT INTO source_presentation_watermarks VALUES ('p1', 'f1', 1)")
                                conn.execute("DELETE FROM source_agent_presentations")
                        else:
                            self.assertEqual((method, path), ("DELETE", "/v1/projects/p1/source/seen/f1?through_ordinal=1"))
                            marked = True
                            if persist:
                                conn.execute("DELETE FROM source_presentation_watermarks")
                                conn.execute("INSERT INTO source_agent_presentations VALUES ('p1', 'f1', 'e1')")
                    return {}

                def edit(_app, _session_id, path, old, new, _label):
                    target = root / "project" / path
                    target.write_text(target.read_text().replace(old, new))
                    return {"outcome": "completed"}, {"outcome": "completed"}, None

                app = SimpleNamespace(directory=root, request=request)
                slot = SimpleNamespace(variant="withdraw_presentation_restores_mark")
                with patch.object(tb06_sidecar_runner, "_open_session", return_value=("s1", "p1", "r1")), \
                     patch.object(tb06_sidecar_runner, "_run_agent_edit_turn", side_effect=edit):
                    _, observed, failures = tb06_sidecar_runner._drive_e07_slot(app, slot, root)
                self.assertEqual(observed["independent_counts_before"], observed["independent_counts_after_withdraw"])
                if persist:
                    self.assertEqual(failures, [])
                else:
                    self.assertIn("e07_clear_did_not_remove_db_mark", failures)
                    self.assertIn("e07_clear_did_not_decrease_ai_count", failures)

    def test_extract_attached_root_id_from_project_response(self) -> None:
        from wea.tb06_sidecar_runner import _extract_attached_root_id

        with tempfile.TemporaryDirectory() as tmp:
            p1 = pathlib.Path(tmp) / "primary"
            p2 = pathlib.Path(tmp) / "checkout-2"
            p1.mkdir()
            p2.mkdir()
            resp = {
                "id": "proj-1",
                "roots": [
                    {"id": "r-primary", "path": str(p1), "label": "primary"},
                    {"id": "r-wt2", "path": str(p2), "label": "checkout-2"},
                ],
            }
            self.assertEqual(
                _extract_attached_root_id(resp, label="checkout-2", path=p2, exclude_id="r-primary"),
                "r-wt2",
            )


if __name__ == "__main__":
    unittest.main()

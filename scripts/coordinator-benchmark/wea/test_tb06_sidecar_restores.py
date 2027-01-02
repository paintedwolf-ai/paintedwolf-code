"""TB06 E05 restore controls with real disk and retained source-version witnesses."""

from contextlib import closing
import os
from pathlib import Path
import re
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch
from urllib.parse import parse_qs, urlsplit

from capture_storage import ledger_path
from git_fixture import fixture_git
from host_route_stub import host_route
from wea import tb06_sidecar_runner as tb06


class TestTB06SidecarRestores(unittest.TestCase):
    def test_named_tool_and_git_restore_routes_require_their_own_retained_witness(self):
        # The fixture commits as itself, so the machine's Git needs no author.
        self.enterContext(patch.dict(os.environ, {
            "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_COUNT": "1",
            "GIT_CONFIG_KEY_0": "user.useConfigOnly", "GIT_CONFIG_VALUE_0": "true",
        }))
        cases = [
            ("text_restore_tool", None), ("text_restore_tool", "false tool attribution"),
            ("git_produced_version_restore", None), ("git_produced_version_restore", "untagged history"),
        ]
        v1, v2 = b"alpha\nbeta\n", b"alpha\nbeta-v2\n"
        v1_sha = tb06.sha256_bytes(v1)
        base = {"version_id": "original", "file_id": "file", "content_sha256": v1_sha}
        for variant, defect in cases:
            with self.subTest(variant=variant, defect=defect), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                app = Mock(directory=root)
                app.wait_for.side_effect = lambda observe, *_args, **_kwargs: observe()
                target = root / "project/notes.txt"
                ledger_path(root).parent.mkdir(exist_ok=True)
                with closing(sqlite3.connect(ledger_path(root))) as db, db:
                    db.executescript("""
                        CREATE TABLE source_versions (id TEXT, file_id TEXT, project_id TEXT, root_id TEXT, path TEXT,
                                                      content_sha256 TEXT, branch_id TEXT, seq INTEGER, operation_id TEXT);
                        CREATE TABLE source_operations (id TEXT, git_transition_id TEXT, cause TEXT);
                    """)

                def edit(_app, _sid, path, old, new, _prompt):
                    self.assertEqual(path, "notes.txt")
                    target.write_text(target.read_text().replace(old, new))
                    return {"outcome": "completed"}, {"outcome": "completed"}, "user"

                def tool(_app, _sid, name, args):
                    if name == "command" and args["command"].startswith("git "):
                        fixture_git(target.parent, "checkout", "tb06-retained")
                        with closing(sqlite3.connect(ledger_path(root))) as db, db:
                            db.execute("INSERT INTO source_versions VALUES ('original','file','project','root','notes.txt',?,'',1,'operation')",
                                       (v1_sha,))
                            db.execute("INSERT INTO source_operations VALUES ('operation',?,?)",
                                       (None if defect else "transition", "write" if defect else "git_operation"))
                    elif name == "restore_version":
                        self.assertEqual(args, {"path": "notes.txt", "version_id": "original"})
                        target.write_bytes(v1)
                    return "tool", {"outcome": "completed"}, {}

                def api(_app, path, body, *, method):
                    path = host_route(method, path)
                    self.assertEqual(variant, "git_produced_version_restore")
                    if method == "PUT":
                        self.assertEqual(body["base_sha256"], tb06.sha256_bytes(target.read_bytes()))
                        target.write_bytes(body["content"].encode())
                        return 200, {}
                    self.assertTrue(path.endswith("/original/restore"))
                    self.assertEqual(body["base"]["sha256"], tb06.sha256_bytes(v2))
                    self.assertEqual(target.read_bytes(), v2)
                    target.write_bytes(v1)
                    return 200, {"changed": True, "sha256": v1_sha, "version_id": "original"}

                slot = next(slot for slot in tb06.TB06_SIDECAR_SLOTS if slot.variant == variant)
                head = {**base, "tool_name": "command" if defect else "restore_version"}
                with patch.object(tb06, "_open_session", return_value=("session", "project", "root")), \
                        patch.object(tb06, "_http_call", side_effect=api) as http, \
                        patch.object(tb06, "_send_tool_call", side_effect=tool) as tools, \
                        patch.object(tb06, "_finish_turn_text"), patch.object(tb06, "_complete_progress"), \
                        patch.object(tb06, "_run_agent_edit_turn", side_effect=edit), \
                        patch.object(tb06, "observe_file_versions", return_value=[base]), \
                        patch.object(tb06, "observe_latest_file_version", return_value=head):
                    typed, p, failures = tb06._drive_e05_slot(app, slot, root)
                if variant == "text_restore_tool":
                    self.assertIn("restore_version", [call.args[2] for call in tools.call_args_list])
                    http.assert_not_called()
                elif not defect:
                    self.assertEqual(typed["retained_git_version"]["git_transition_id"], "transition")
                    self.assertEqual(http.call_count, 4)
                expected = {"false tool attribution": "e05_tool_restore_not_observed", "untagged history": "e05_git_version_not_observed"}
                self.assertEqual(failures, [expected[defect]] if defect else [], (typed, p))
                if not defect:
                    self.assertEqual(target.read_bytes(), v1)

    def test_nontext_namespace_and_absence_routes_really_restore_immutable_versions(self):
        variants = {
            "binary_restore": "icon.bin",
            "utf16le_bom_restore": "utf16.txt",
            "rename_restore": "notes.txt",
            "deleted_missing_parents_restore": "deep/nested/gone.txt",
            "absent_predecessor_restore": "notes.txt",
        }
        cases = [(variant, None) for variant in variants] + [
            ("binary_restore", "no retained version"), ("utf16le_bom_restore", "no mutation"),
            ("rename_restore", "wrong identity"), ("deleted_missing_parents_restore", "no restore bytes"),
            ("absent_predecessor_restore", "no retained absence"),
        ]
        for variant, fault in cases:
            with self.subTest(variant=variant, fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                proj = root / "project"
                original_rel = variants[variant]
                original_path = proj / original_rel
                app = Mock(directory=root)
                ledger_path(root).parent.mkdir(exist_ok=True)
                db_path = ledger_path(root)
                with closing(sqlite3.connect(db_path)) as db, db:
                    db.execute("""
                        CREATE TABLE source_versions (
                          id TEXT PRIMARY KEY, file_id TEXT, project_id TEXT, root_id TEXT, path TEXT,
                          branch_id TEXT, landing TEXT, state TEXT, content_sha256 TEXT, seq INTEGER
                        )
                    """)
                initial = b""
                versions = {}

                def remember_content():
                    with closing(sqlite3.connect(db_path)) as db, db:
                        if fault != "no retained version":
                            db.execute("INSERT OR IGNORE INTO source_versions VALUES ('initial','file','project','root',?,'','working_file','content',?,1)",
                                       (original_rel, tb06.sha256_bytes(initial)))
                        db.execute("INSERT OR IGNORE INTO source_versions VALUES ('old-other','foreign','wrong','root',?,'','working_file','content',?,20)",
                                   (original_rel, tb06.sha256_bytes(initial)))
                    versions["initial"] = initial

                def api(_app, path, body=None, *, method=None):
                    path = host_route(method, path)
                    nonlocal initial
                    if not initial:
                        initial = original_path.read_bytes()
                    if path.endswith("/rename"):
                        self.assertEqual(body["from"], original_rel)
                        self.assertEqual(body["root_id"], "root")
                        new = proj / body["to"]
                        new.parent.mkdir()
                        original_path.rename(new)
                        return 200, {"path": body["to"]}
                    if method == "PUT":
                        remember_content()
                        target = proj / body["path"]
                        self.assertEqual(body["base_sha256"], tb06.sha256_bytes(target.read_bytes()))
                        if fault != "no mutation":
                            mutated = body["content"].encode("utf-16le" if body["encoding"] == "utf-16le-bom" else "utf-8")
                            target.write_bytes((b"\xff\xfe" if body["encoding"] == "utf-16le-bom" else b"") + mutated)
                        return 200, {}
                    if method == "DELETE":
                        remember_content()
                        query = parse_qs(urlsplit(path).query)
                        self.assertEqual(query["path"], [original_rel])
                        self.assertEqual(query["root_id"], ["root"])
                        original_path.unlink()
                        if fault != "no retained absence":
                            with closing(sqlite3.connect(db_path)) as db, db:
                                db.execute("INSERT INTO source_versions VALUES ('absence','file','project','root',?,'','working_file','absent','',2)",
                                           (original_rel,))
                        versions["absence"] = None
                        return 204, {}
                    self.assertEqual(method, "POST")
                    self.assertTrue(path.endswith("/restore"))
                    vid = path.split("/")[-2]
                    selected = versions[vid]
                    target = proj / body["path"]
                    self.assertEqual(body["file_id"], "file")
                    self.assertEqual(body["root_id"], "root")
                    if body["base"]["state"] == "absent":
                        self.assertFalse(target.exists())
                    else:
                        self.assertEqual(body["base"]["sha256"], tb06.sha256_bytes(target.read_bytes()))
                    if fault != "no restore bytes":
                        if selected is None:
                            target.unlink()
                        else:
                            target.parent.mkdir(parents=True, exist_ok=True)
                            target.write_bytes(selected)
                    response = {"changed": True, "version_id": "wrong" if fault == "wrong identity" else vid,
                                "file_id": body["file_id"], "root_id": body["root_id"], "path": body["path"],
                                "state": "absent" if selected is None else "content"}
                    if selected is not None:
                        response["sha256"] = tb06.sha256_bytes(selected)
                    return 200, response

                def tool(_app, session_id, name, args):
                    self.assertEqual(session_id, "session")
                    if name == "command":
                        raw = re.search(r"fromhex\('([a-f0-9]+)'\)", args["command"])
                        self.assertIsNotNone(raw)
                        original_path.write_bytes(bytes.fromhex(raw.group(1)))
                    else:
                        self.assertEqual(name, "update_progress")
                    return "tool", {"outcome": "completed"}, {}

                slot = next(slot for slot in tb06.TB06_SIDECAR_SLOTS if slot.variant == variant)
                with patch.object(tb06, "_open_session", return_value=("session", "project", "root")), \
                        patch.object(tb06, "_http_call", side_effect=api), patch.object(tb06, "_send_tool_call", side_effect=tool), \
                        patch.object(tb06, "_finish_session") as close:
                    typed, observation, failures = tb06._drive_e05_slot(app, slot, root)
                if fault:
                    self.assertEqual(failures, [{
                        "no retained version": "e05_retained_version_not_observed",
                        "no mutation": "e05_fixture_write_not_observed",
                        "wrong identity": "e05_restore_not_observed",
                        "no restore bytes": "e05_restore_not_observed",
                        "no retained absence": "e05_retained_absence_not_observed",
                    }[fault]], typed)
                else:
                    self.assertFalse(failures, (typed, observation))
                    self.assertNotEqual(observation["before"], observation["after"])
                    self.assertEqual(observation["after"]["exists"], variant != "absent_predecessor_restore")
                    self.assertEqual(observation["missing_parents_before_restore"], variant == "deleted_missing_parents_restore")
                    self.assertEqual(observation["old_path_absent_after_rename_restore"], variant == "rename_restore")
                    self.assertEqual(typed["selected_version_id"], "absence" if variant == "absent_predecessor_restore" else "initial")
                close.assert_called_once_with(app, "session")

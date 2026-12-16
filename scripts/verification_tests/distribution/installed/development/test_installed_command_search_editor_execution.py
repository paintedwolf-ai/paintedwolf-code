"""Check the installed editor diagnostic against synthetic checkout and capture records."""
import contextlib
from pathlib import Path
import sqlite3
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import uuid

from scripts.linux_release.installed_cases.command_search import editor, fixture, worker
from scripts.linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class EditorEvidence(unittest.TestCase):
    def setUp(self):
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        self.fixture = fixture.prepare_linked_checkout_fixture(root)
        self.path = self.fixture.linked / fixture.LINKED_TARGET_REL
        self.project, root_id = str(uuid.uuid4()), str(uuid.uuid4())
        self.source = self.path.read_text()
        self.draft = self.source.replace(fixture.LINKED_TARGET_SYMBOL, fixture.UNSAVED_DRAFT_SYMBOL)
        self.turn = SimpleNamespace(app=object(), workspace=self.fixture.linked, observations={"project_id": self.project})
        self.db = sqlite3.connect(":memory:")
        self.addCleanup(self.db.close)
        self.db.executescript("""
            create table project_roots (id,project_id,path);
            create table editor_documents (root_id,project_id,path,dirty,diverged,revision,draft,base_content);
        """)
        self.db.execute("insert into project_roots values (?,?,?)", (root_id, self.project, str(self.turn.workspace)))
        self.db.execute("insert into editor_documents values (?,?,?,1,0,9,?,?)",
                        (root_id, self.project, self.fixture.target_rel, self.draft, self.source))
        self.enterContext(patch.object(editor, "_database", side_effect=lambda app: contextlib.nullcontext(self.db)))

    def test_confirmation_binds_root_project_draft_and_base(self):
        def verify():
            return editor._confirm(self.turn, self.source, self.draft)
        self.assertEqual(verify(), 9)
        for column in ("project_id", "path", "root_id", "dirty", "diverged", "base_content", "draft"):
            self.db.execute("savepoint original")
            self.db.execute("update editor_documents set " + column + "='other'")
            self.assertIsNone(verify())
            self.db.execute("rollback to original")
        self.db.execute("insert into editor_documents select * from editor_documents")
        with self.assertRaises(CaseFailed):
            verify()
        self.path.write_text(self.draft)
        with self.assertRaises(CaseFailed):
            verify()

    def test_unconfirmed_draft_retains_the_observed_row_facts(self):
        observed = {}
        self.db.execute("update editor_documents set draft=?, revision=null", (self.draft + "\n",))
        self.assertIsNone(editor._confirm(self.turn, self.source, self.draft, observed))
        self.assertEqual(observed, {"rows": 1, "expected_draft_length": len(self.draft), "dirty": 1, "diverged": 0,
                                    "revision_present": False, "draft_matches": 0, "base_matches": 1,
                                    "draft_length": len(self.draft) + 1})
        self.db.execute("delete from editor_documents")
        self.assertIsNone(editor._confirm(self.turn, self.source, self.draft, observed))
        self.assertEqual(observed, {"rows": 0, "expected_draft_length": len(self.draft)})

    def test_delegation_refusals_are_retained_with_their_reason(self):
        provider = worker.Delegation()
        provider.delegating = True
        request = {"model": worker.MODEL, "tools": [{"function": {"name": "command"}}],
                   "messages": [{"role": "user", "content": worker.GOAL},
                                {"role": "assistant", "tool_calls": [{"function": {
                                    "name": "command", "arguments": '{"command": "pwd"}'}}]}]}
        with self.assertRaises(ValueError):
            provider.completion(request)
        with self.assertRaises(ValueError):
            provider.completion({**request, "model": "other"})
        self.assertEqual(provider.delegation_refusals,
                         ["unexpected worker or coordinator call sequence", "unexpected delegation provider model"])

    def test_fresh_and_draft_search_check_each_output(self):
        for edit in (False, True):
            symbol = fixture.UNSAVED_DRAFT_SYMBOL if edit else fixture.LINKED_TARGET_SYMBOL
            version = self.draft if edit else self.source
            values = [self.fixture.target_rel + "\n", version, f'{symbol}\t{self.fixture.target_rel}\t4;"\tkind:function\n',
                      version.splitlines()[3] + "\n"]
            self.assertEqual(worker.verify_search(values, edit=edit), symbol)
            with self.assertRaises(CaseFailed):
                worker.verify_search(values, edit=not edit)
            for i in range(len(values)):
                invalid = list(values)
                invalid[i] += fixture.PRIMARY_DECOY_SYMBOL
                with self.assertRaises(CaseFailed):
                    worker.verify_search(invalid, edit=edit)
            evidence = {}
            with (patch.object(editor, "DesktopUI") as ui, patch.object(editor, "drive_worker") as drive):
                owned = ui.return_value.__enter__.return_value
                owned.windows.return_value = [({"pid": 1}, SimpleNamespace(name="Application"))]
                self.enterContext(patch.object(editor.shutil, "which", return_value="xdotool"))
                run = self.enterContext(patch.object(editor.subprocess, "run"))
                def toggle(cmd, **kwargs):
                    owned.descendants.return_value = ([SimpleNamespace(name="Crossbar", getRole=lambda: owned.api.ROLE_DIALOG)]
                                                      if cmd[-1] == "ctrl+o" else [])
                run.side_effect = toggle
                if edit:
                    owned.api.ROLE_TEXT = 42
                    field = SimpleNamespace(name=f"Contents of {fixture.LINKED_TARGET_REL}", getRole=lambda: 42,
                                            getState=lambda: SimpleNamespace(contains=lambda state: True))
                    owned.descendants.return_value = [field]
                by_command = dict(zip(worker.COMMANDS[1:], values))
                requested = []
                def call(name, args):
                    cmd = args["command"]
                    requested.append(cmd)
                    if edit and len(requested) == 1:
                        return self.source
                    return by_command[cmd]
                editor.inspect_checkout(self.turn, None, call, evidence, edit=edit)
                self.assertEqual(requested[-4:], worker.COMMANDS[1:])
                self.assertEqual(drive.called, edit)
                self.assertTrue(evidence["crossbar_closed_after"])
                self.assertTrue(evidence["crossbar_observed_open"])
                self.assertTrue(evidence["crossbar_observed_dismissal"])
                if edit:
                    self.assertTrue(evidence["dirty_revision_preserved"])
                    self.assertEqual(owned.fill.call_args.args[2], self.draft)
                    self.assertTrue(owned.fill.call_args.kwargs["paste"])

    def test_crossbar_retries_only_attributed_transient_errors(self):
        with patch.object(editor, "_sample") as sample, patch.object(editor, "retry_inventory") as retry:
            ui = SimpleNamespace(app=self.turn.app)
            retry.return_value = True
            sample.side_effect = [IndexError(), ("frame", False)]
            self.assertEqual(editor._crossbar(ui), ("frame", False))
            sample.side_effect = IndexError()
            with self.assertRaises(CaseUnavailable):
                editor._crossbar(ui)
            retry.return_value = False
            with self.assertRaises(IndexError):
                editor._crossbar(ui)

    def test_missing_or_open_crossbar_window_fails_closed(self):
        with patch.object(editor, "DesktopUI") as ui:
            owned = ui.return_value.__enter__.return_value
            owned.windows.return_value = []
            with self.assertRaises(CaseUnavailable):
                editor._closed(self.turn.app)
            owned.windows.return_value = [({"pid": 1}, SimpleNamespace(name="Crossbar", getRole=lambda: owned.api.ROLE_DIALOG))]
            with self.assertRaises(CaseFailed):
                editor._closed(self.turn.app)

    def test_crossbar_control_rejects_lost_focus_and_misbound_window(self):
        with (patch.object(editor, "DesktopUI") as ui, patch.object(editor.shutil, "which", return_value="xdotool"),
              patch.object(editor.subprocess, "run") as run):
            owned = ui.return_value.__enter__.return_value
            owned.windows.return_value = [({"pid": 1}, SimpleNamespace(name="Application"))]
            owned._x11_window_is_owned_active.return_value = False
            with self.assertRaises(CaseUnavailable):
                editor.crossbar_control(self.turn.app, {})
            run.assert_not_called()
            owned._x11_window_is_owned_active.return_value = True
            owned.windows.side_effect = [owned.windows.return_value, [({"pid": 2}, SimpleNamespace(name="Application"))]]
            evidence = {}
            with self.assertRaises(CaseUnavailable):
                editor.crossbar_control(self.turn.app, evidence)
            self.assertNotIn("crossbar_closed_after", evidence)

    def test_completed_target_read_has_scoped_editor_link(self):
        response = {"choices": [{"message": {"content": "complete"}}]}
        provider = editor.DraftDelegation()
        provider.select({"name": "command", "arguments": {"command": worker.COMMANDS[2]}})
        with patch.object(worker.Delegation, "completion", return_value=response):
            provider.completion({"tools": [{}]})
        self.assertIn(fixture.LINKED_TARGET_REL, response["choices"][0]["message"]["content"])

"""Bound the external GTK offer and require its matching installed attachment."""
import io
import json
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

from linux_release.installed_cases.pointer import drop, gtk_source
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class ExternalProjectDrop(unittest.TestCase):
    def test_source_protocol_reports_only_the_offered_fixture_uri(self):
        gi, repository = mock.Mock(), mock.Mock()
        tile = repository.Gtk.EventBox.return_value
        tile.get_window.return_value.get_origin.return_value = (1, 10, 20)
        tile.get_allocated_width.return_value, tile.get_allocated_height.return_value = 100, 30
        source_window = repository.Gtk.Window.return_value
        source_window.is_active.side_effect = (False, True)
        def mapped(callback):
            self.assertTrue(callback(tile, None))
            self.assertFalse(callback(tile, None))
        tile.add_tick_callback.side_effect = mapped
        path = Path("/tmp/source file.md")
        with mock.patch.dict(sys.modules, {"gi": gi, "gi.repository": repository}), mock.patch("builtins.print") as output:
            gtk_source.serve(path)
            self.assertEqual(gi.require_version.call_args_list, [mock.call("Gdk", "3.0"), mock.call("Gtk", "3.0")])
            event, offer = tile.connect.call_args.args
            self.assertEqual(event, "drag-data-get")
            self.assertEqual(json.loads(output.call_args.args[0]), {"event": "ready", "x": 60, "y": 35})
            selection = mock.Mock()
            offer(None, None, selection, None, None)
            selection.set_uris.assert_called_once_with([path.as_uri()])
            self.assertEqual(json.loads(output.call_args.args[0]), {"event": "offered", "uri": path.as_uri()})

    def test_messages_are_bounded_and_the_drag_must_move(self):
        with mock.patch.object(drop.select, "select", return_value=([], [], [])), self.assertRaises(CaseUnavailable):
            drop._message(io.BytesIO())
        with mock.patch.object(drop.select, "select", return_value=([1], [], [])):
            self.assertEqual(drop._message(io.BytesIO(b'{"event":"ready"}\n')), {"event": "ready"})
            for payload in (b"", b"x" * 4097):
                with self.assertRaises(CaseUnavailable):
                    drop._message(io.BytesIO(payload))
        cmd = drop.drag_command("xdotool", (120, 95), (1104, 1008))
        self.assertEqual(cmd[8:11], ["mousemove", "136", "110"])
        with self.assertRaises(CaseUnavailable):
            drop.drag_command("xdotool", (0, 0), (0, 0))

    def run_drop(self, problem=None):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            ui, worker = mock.Mock(), mock.Mock()
            row = ui.find.return_value.parent
            row.getRole.return_value = ui.api.ROLE_LIST_ITEM
            ui.windows.return_value = [(1, object())]
            ui.descendants.side_effect = lambda target, *args: [row] if target is row else []
            calls = []

            def message(_stream):
                calls.append(1)
                if len(calls) == 1:
                    return {"event": "ready", "x": "1" if problem == "coordinate" else 1, "y": 2}
                path, = (root / "drag input").iterdir()
                row.name = {"basename": path.name, "absolute": str(path)}.get(problem, str(path.relative_to(root)))
                return {"event": "offered", "uri": "wrong" if problem == "uri" else path.as_uri()}

            with (
                mock.patch.object(drop.subprocess, "Popen", return_value=worker),
                mock.patch.object(drop, "_message", side_effect=message),
                mock.patch.object(drop.subprocess, "run", side_effect=(
                    subprocess.TimeoutExpired("xdotool", 8) if problem == "timeout" else None)),
            ):
                try:
                    return drop.drop_project_file(ui, root, (100, 100), {}, "xdotool")
                finally:
                    worker.terminate.assert_called_once()
                    worker.stdout.close.assert_called_once()

    def test_witness_requires_the_exact_offer_and_project_relative_path(self):
        result = self.run_drop()
        self.assertTrue(result["source_offered_uri"] and result["attachment_removed"])
        self.assertTrue(result["file"].startswith("drag input/drop-"))
        for problem, error in (("uri", CaseFailed), ("basename", CaseFailed), ("absolute", CaseFailed),
                               ("coordinate", CaseUnavailable), ("timeout", CaseUnavailable)):
            with self.subTest(problem=problem), self.assertRaises(error):
                self.run_drop(problem)

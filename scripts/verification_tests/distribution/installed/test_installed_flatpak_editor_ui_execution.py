"""Verify the installed editor chooser, exact menu activation and confined content witness."""
from pathlib import Path
from types import SimpleNamespace
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases.flatpak import editor


def control(role, label):
    node = MagicMock()
    node.name = label
    node.getRole.return_value = role
    node.queryAction.return_value.nActions = 1
    node.queryAction.return_value.doAction.return_value = True
    node.queryComponent.return_value.grabFocus.return_value = True
    return node


class Accessible:
    def __init__(self, name, children=(), *, pid=None, text=""):
        self.name, self.children, self.pid, self.text = name, children, pid, text
        self.childCount = len(children)

    def __getitem__(self, index):
        return self.children[index]

    def get_process_id(self):
        return self.pid

    def queryText(self):
        return SimpleNamespace(characterCount=len(self.text), getText=lambda start, end: self.text[start:end])


class FlatpakEditorAccessibilityTests(unittest.TestCase):
    def test_picker_then_file_popup_selects_the_configured_editor(self):
        app = MagicMock()
        app.process.poll.return_value = None
        ui = MagicMock()
        ui.app = app
        ui.api = SimpleNamespace(ROLE_PUSH_BUTTON=1, ROLE_COMBO_BOX=2, ROLE_LIST_ITEM=3, ROLE_MENU_ITEM=4)
        ui.windows.return_value = [("owned", object())]
        labels = [(1, "Settings"), (1, "Editor"), (2, "External editor"), (3, "✓ VS Code"),
                  (1, "Close settings"), (1, "Files"), (1, "notes.txt"), (2, "More actions for notes.txt"),
                  (4, "Open in new window"), (4, "Open in"), (4, "VS Code")]
        nodes = [control(role, label) for role, label in labels]
        other_options = [control(3, "VS Code Insiders"), control(3, "VS Code — not detected")]
        ui.descendants.return_value = [*other_options, *nodes]
        ui.visible.return_value = True
        with patch.object(editor, "DesktopUI") as desktop, patch.object(editor, "dismiss_first_run_gate", return_value=[]), \
                patch.object(editor, "run", return_value={"exit_code": 0, "timed_out": False, "output_limit": False}), \
                patch.object(editor, "project_for_owned_root", return_value={"project_id": "owned-project"}):
            desktop.return_value.__enter__.return_value = ui
            selection = editor._select_external_editor_via_ui(app, "VS Code")
            opened = editor._trigger_open_fixture_in_editor_via_ui(app, Path("/fixture"), "notes.txt", "VS Code")
        self.assertEqual(selection["selected_editor_label"], "✓ VS Code")
        self.assertEqual(opened["actions"], ["Files", "notes.txt", "More actions for notes.txt", "Open in", "VS Code"])
        for option in other_options:
            option.queryAction.assert_not_called()
        nodes[3].queryAction.return_value.doAction.assert_called_once_with(0)
        nodes[6].queryComponent.return_value.grabFocus.assert_called_once_with()
        nodes[6].queryAction.assert_not_called()
        nodes[8].queryAction.assert_not_called()
        nodes[10].queryAction.return_value.doAction.assert_called_once_with(0)

    def test_only_the_selected_flatpak_process_can_supply_the_file_contents(self):
        instance = {"pid": 121, "child_pid": 122, "application": "org.gnome.TextEditor"}
        canary = "unique marker"
        foreign = Accessible("Other editor", [Accessible("notes.txt", text=canary)], pid=120)
        owned = Accessible("Text Editor", [Accessible("notes.txt", [Accessible("Text", text="different")])], pid=121)
        desktop = Accessible("Desktop", [foreign, owned])
        with patch.object(editor, "DesktopUI") as ui:
            ui.return_value.__enter__.return_value.api.Registry.getDesktop.return_value = desktop
            before = editor._inspect_flatpak_editor_atspi(object(), instance, "notes.txt", canary)
            self.assertTrue(before["title_matched"])
            self.assertFalse(before["marker_matched"])
            owned[0][0].text = canary
            after = editor._inspect_flatpak_editor_atspi(object(), instance, "notes.txt", canary)
        self.assertTrue(after["marker_matched"])
        self.assertEqual(after["matched_app_names"], ["Text Editor"])

    def test_only_the_instance_bus_proxy_can_witness_the_editor_marker(self):
        instance = {"pid": 800, "child_pid": 801, "application": "org.gnome.TextEditor"}
        with TemporaryDirectory() as directory:
            root = Path(directory)
            proxy = root / "xdg-dbus-proxy"
            proxy.touch()
            for pid in (800, 805):
                path = root / str(pid)
                path.mkdir()
                (path / "exe").symlink_to(proxy)
                (path / "cgroup").write_text("0::/user.slice/app-flatpak-org.gnome.TextEditor-800.scope\n")
            def owns(pid):
                return editor._instance_accessible_owner(pid, instance, proc=root, proxy=proxy)
            self.assertTrue(owns(805))
            self.assertFalse(owns(1))
            self.assertFalse(owns(806))
            (root / "805/cgroup").write_text("0::/user.slice/app-flatpak-org.gnome.TextEditor-900.scope\n")
            self.assertFalse(owns(805))
            (root / "800/cgroup").write_text((root / "805/cgroup").read_text())
            self.assertFalse(owns(805))
            (root / "805/exe").unlink()
            (root / "805/exe").touch()
            self.assertFalse(owns(805))

"""Tests AT-SPI text attribute scanner failure, staleness, and unreadable subtree handling."""

import io
import json
from pathlib import Path
import sys
import types
import unittest
from unittest.mock import patch

HARNESS_DIR = Path(__file__).resolve().parent
if str(HARNESS_DIR) not in sys.path:
    sys.path.insert(0, str(HARNESS_DIR))

import webkit_atspi_text_attributes as scanner


class _FakeRole:
    LIST_ITEM = "list-item"
    PARAGRAPH = "paragraph"


class _FakeTextIface:
    def __init__(self, text="hi", fail_attr=None):
        self.text = text
        self.fail_attr = fail_attr


class _FakeNode:
    def __init__(self, role=_FakeRole.PARAGRAPH, name="node", text=None, children=None,
                 pid=None, parent=None, child_count_error=None, child_at_error=None):
        self._role = role
        self._name = name
        self._text = text
        self._children = list(children or [])
        for c in self._children:
            if c is not None:
                c._parent = self
        self._pid = pid
        self._parent = parent
        self._child_count_error = child_count_error
        self._child_at_error = child_at_error

    def get_process_id(self):
        return self._pid

    def get_role(self):
        return self._role

    def get_role_name(self):
        return self._role

    def get_name(self):
        return self._name

    def get_parent(self):
        return self._parent

    def get_attributes(self):
        return {"tag": "div"}

    def get_text_iface(self):
        return self._text

    def get_child_count(self):
        if self._child_count_error is not None:
            raise self._child_count_error
        return len(self._children)

    def get_child_at_index(self, idx):
        if self._child_at_error is not None:
            raise self._child_at_error
        return self._children[idx]


class _FakeAtspi:
    Role = _FakeRole

    def __init__(self, desktop_fn):
        self._desktop_fn = desktop_fn

    def get_desktop(self, _index):
        return self._desktop_fn()

    class Text:
        @staticmethod
        def get_character_count(text):
            return len(text.text)

        @staticmethod
        def get_text(text, _start, _end):
            return text.text

        @staticmethod
        def get_attribute_run(text, offset, include_defaults):
            if text.fail_attr is not None:
                text.fail_attr(offset, include_defaults)
            return ({}, 0, len(text.text))

        @staticmethod
        def get_default_attributes(_text):
            return {}

        @staticmethod
        def get_n_selections(_text):
            return 0


class _FakePageProcess:
    def __init__(self, surface_count: int):
        self.pid = 4242
        self.returncode = None
        lines = ["loaded\n"] + [f'ready {json.dumps({"ok": True})}\n' for _ in range(surface_count)]
        self.stdout = io.StringIO("".join(lines))
        self.stdin = io.StringIO()

    def poll(self):
        return self.returncode

    def terminate(self):
        self.returncode = 0

    def wait(self, timeout=None):
        return 0

    def kill(self):
        self.returncode = -9


def _run_with_tree(desktop_fn):
    fake_atspi = _FakeAtspi(desktop_fn)
    fake_client = types.ModuleType("atspi_client")
    fake_client.load_atspi = lambda *_args: fake_atspi
    fake_client.enable_accessibility_bus = lambda: None
    fake_surfaces = [("chat", "return { ok: true };")]

    with patch.dict(sys.modules, {"atspi_client": fake_client}), \
         patch.object(scanner, "SURFACES", fake_surfaces), \
         patch.object(scanner.subprocess, "Popen", return_value=_FakePageProcess(len(fake_surfaces))), \
         patch.object(scanner.time, "sleep", lambda _s: None), \
         patch.object(scanner.time, "monotonic", side_effect=iter(range(0, 10000, 10))):
        return scanner.run_scan("http://127.0.0.1:18888")


class WebKitAtspiScannerTests(unittest.TestCase):
    def test_persistent_failure_on_present_object_exits_one_while_web_process_lives(self):
        def always_fail(_offset, _defaults):
            raise RuntimeError("AT-SPI GetAttributeRun failed")

        list_item = _FakeNode(role=_FakeRole.LIST_ITEM, name="row", text=_FakeTextIface("ok"))
        broken = _FakeNode(role=_FakeRole.PARAGRAPH, name="broken", text=_FakeTextIface("bad", fail_attr=always_fail))
        app = _FakeNode(name="app", pid=4242, children=[list_item, broken])
        desktop = _FakeNode(name="desktop", children=[app])

        rc = _run_with_tree(lambda: desktop)
        self.assertEqual(rc, 1)

    def test_gone_object_on_relookup_counts_as_stale_and_succeeds(self):
        app_children = []

        def remove_on_first_call(_offset, _defaults):
            # Simulate the page re-rendering and removing the second child.
            if len(app_children) > 1:
                app_children.pop(1)
            raise RuntimeError("object gone")

        list_item = _FakeNode(role=_FakeRole.LIST_ITEM, name="row", text=_FakeTextIface("ok"))
        transient = _FakeNode(role=_FakeRole.PARAGRAPH, name="transient", text=_FakeTextIface("old", fail_attr=remove_on_first_call))
        app_children.extend([list_item, transient])

        def desktop_fn():
            app = _FakeNode(name="app", pid=4242, children=app_children)
            return _FakeNode(name="desktop", children=[app])

        rc = _run_with_tree(desktop_fn)
        self.assertEqual(rc, 0)

    def test_replaced_object_succeeding_on_relookup_counts_as_stale_and_succeeds(self):
        app_children = []

        def replace_on_first_call(_offset, _defaults):
            app_children[1] = _FakeNode(role=_FakeRole.PARAGRAPH, name="fresh", text=_FakeTextIface("fresh"))
            raise RuntimeError("stale handle")

        list_item = _FakeNode(role=_FakeRole.LIST_ITEM, name="row", text=_FakeTextIface("ok"))
        old = _FakeNode(role=_FakeRole.PARAGRAPH, name="old", text=_FakeTextIface("old", fail_attr=replace_on_first_call))
        app_children.extend([list_item, old])

        def desktop_fn():
            app = _FakeNode(name="app", pid=4242, children=app_children)
            return _FakeNode(name="desktop", children=[app])

        rc = _run_with_tree(desktop_fn)
        self.assertEqual(rc, 0)

    def test_unreadable_subtree_returns_unverified_exit_two(self):
        list_item = _FakeNode(role=_FakeRole.LIST_ITEM, name="row", text=_FakeTextIface("ok"))
        unreadable = _FakeNode(role=_FakeRole.PARAGRAPH, name="broken-subtree",
                               child_count_error=RuntimeError("D-Bus subtree read failed"))
        app = _FakeNode(name="app", pid=4242, children=[list_item, unreadable])
        desktop = _FakeNode(name="desktop", children=[app])

        rc = _run_with_tree(lambda: desktop)
        self.assertEqual(rc, 2)


if __name__ == "__main__":
    unittest.main()

"""Verify WebKitGTK AT-SPI text-attribute scan distinguishes stale, failing, and unreadable objects."""

from __future__ import annotations

import io
import json
from pathlib import Path
import sys
import types
import unittest
from unittest.mock import patch


HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import webkit_atspi_text_attributes as scan


class _FakeText:
    def __init__(self, content: str, *, fail_on_attr: bool = False) -> None:
        self.content = content
        self.fail_on_attr = fail_on_attr


class _FakeNode:
    def __init__(
        self,
        role: str,
        name: str,
        *,
        pid: int = 0,
        text: _FakeText | None = None,
        children: list[_FakeNode] | None = None,
        raise_on_children: Exception | None = None,
    ) -> None:
        self._role = role
        self._name = name
        self._pid = pid
        self._text = text
        self._children = list(children or [])
        self._raise_on_children = raise_on_children
        self._parent: _FakeNode | None = None
        for child in self._children:
            child._parent = self

    def get_process_id(self) -> int:
        return self._pid

    def get_role(self) -> str:
        return self._role

    def get_role_name(self) -> str:
        return self._role

    def get_name(self) -> str:
        return self._name

    def get_attributes(self) -> dict[str, str]:
        return {"tag": "div"}

    def get_parent(self) -> _FakeNode | None:
        return self._parent

    def get_text_iface(self) -> _FakeText | None:
        return self._text

    def get_child_count(self) -> int:
        if self._raise_on_children is not None:
            raise self._raise_on_children
        return len(self._children)

    def get_child_at_index(self, index: int) -> _FakeNode | None:
        if self._raise_on_children is not None:
            raise self._raise_on_children
        return self._children[index]


class _FakeAtspi:
    class Role:
        LIST_ITEM = "list item"
        PARAGRAPH = "paragraph"
        APPLICATION = "application"

    class Text:
        @staticmethod
        def get_character_count(text: _FakeText) -> int:
            return len(text.content)

        @staticmethod
        def get_text(text: _FakeText, _start: int, _end: int) -> str:
            return text.content

        @staticmethod
        def get_attribute_run(text: _FakeText, _offset: int, _defaults: bool) -> None:
            if text.fail_on_attr:
                raise RuntimeError("at-spi call failed")

        @staticmethod
        def get_default_attributes(_text: _FakeText) -> None:
            return None

        @staticmethod
        def get_n_selections(_text: _FakeText) -> int:
            return 0

    def __init__(self, desktop_provider) -> None:
        self._desktop_provider = desktop_provider

    def get_desktop(self, _index: int) -> _FakeNode:
        return self._desktop_provider()


class _FakePage:
    def __init__(self, pid: int = 4242) -> None:
        self.pid = pid
        self.returncode: int | None = None
        self.stdin = io.StringIO()
        lines = ["loaded\n"] + [
            "ready " + json.dumps({"ok": True, "diagnostics": {}}) + "\n"
            for _ in scan.SURFACES
        ]
        self.stdout = io.StringIO("".join(lines))

    def poll(self) -> int | None:
        return self.returncode

    def terminate(self) -> None:
        self.returncode = 0

    def wait(self, timeout: float | None = None) -> int:
        self.returncode = 0
        return 0

    def kill(self) -> None:
        self.returncode = -9


class WebKitAtspiTextAttributesTests(unittest.TestCase):
    def _run_with_desktop(self, desktop_provider) -> int:
        fake_atspi = _FakeAtspi(desktop_provider)
        fake_client = types.ModuleType("atspi_client")
        fake_client.load_atspi = lambda *_args: fake_atspi
        fake_client.enable_accessibility_bus = lambda: None
        clock = {"now": 0.0}

        def fast_monotonic() -> float:
            clock["now"] += 10.0
            return clock["now"]

        with (
            patch.dict(sys.modules, {"atspi_client": fake_client}),
            patch.object(scan.subprocess, "Popen", return_value=_FakePage()),
            patch.object(scan.time, "monotonic", side_effect=fast_monotonic),
            patch.object(scan.time, "sleep"),
        ):
            return scan.run_scan("http://127.0.0.1:14300")

    def test_persistent_object_failing_again_exits_one_while_web_process_lives(self) -> None:
        failing_item = _FakeNode(
            _FakeAtspi.Role.LIST_ITEM,
            "broken",
            text=_FakeText("hi", fail_on_attr=True),
        )
        ok_item = _FakeNode(
            _FakeAtspi.Role.LIST_ITEM,
            "ok",
            text=_FakeText("ok", fail_on_attr=False),
        )
        app = _FakeNode(_FakeAtspi.Role.APPLICATION, "Den", pid=4242, children=[ok_item, failing_item])
        desktop = _FakeNode("desktop", "desktop", children=[app])

        rc = self._run_with_desktop(lambda: desktop)
        self.assertEqual(rc, 1)

    def test_gone_object_on_relookup_counts_as_stale_and_passes(self) -> None:
        calls = {"count": 0}
        ok_item_1 = _FakeNode(_FakeAtspi.Role.LIST_ITEM, "ok1", text=_FakeText("a"))
        ok_item_2 = _FakeNode(_FakeAtspi.Role.LIST_ITEM, "ok2", text=_FakeText("b"))
        vanishing = _FakeNode(_FakeAtspi.Role.PARAGRAPH, "transient", text=_FakeText("c", fail_on_attr=True))

        def desktop_provider() -> _FakeNode:
            calls["count"] += 1
            if calls["count"] == 1:
                app = _FakeNode(_FakeAtspi.Role.APPLICATION, "Den", pid=4242, children=[ok_item_1, ok_item_2, vanishing])
            else:
                # Re-lookup sees the transient object is gone.
                app = _FakeNode(_FakeAtspi.Role.APPLICATION, "Den", pid=4242, children=[ok_item_1, ok_item_2])
            return _FakeNode("desktop", "desktop", children=[app])

        rc = self._run_with_desktop(desktop_provider)
        self.assertEqual(rc, 0)

    def test_unreadable_subtree_returns_unverified(self) -> None:
        ok_item = _FakeNode(_FakeAtspi.Role.LIST_ITEM, "ok", text=_FakeText("a"))
        broken_branch = _FakeNode(
            _FakeAtspi.Role.PARAGRAPH,
            "unreadable",
            raise_on_children=RuntimeError("dbus timeout"),
        )
        app = _FakeNode(_FakeAtspi.Role.APPLICATION, "Den", pid=4242, children=[ok_item, broken_branch])
        desktop = _FakeNode("desktop", "desktop", children=[app])

        rc = self._run_with_desktop(lambda: desktop)
        self.assertEqual(rc, 2)

    def test_inserted_sibling_before_failing_node_does_not_mask_failure(self) -> None:
        calls = {"count": 0}
        ok_item = _FakeNode(_FakeAtspi.Role.LIST_ITEM, "ok", text=_FakeText("a"))
        inserted = _FakeNode(_FakeAtspi.Role.PARAGRAPH, "inserted", text=_FakeText("new"))
        failing = _FakeNode(_FakeAtspi.Role.PARAGRAPH, "broken", text=_FakeText("bad", fail_on_attr=True))

        def desktop_provider() -> _FakeNode:
            calls["count"] += 1
            if calls["count"] == 1:
                app = _FakeNode(_FakeAtspi.Role.APPLICATION, "Den", pid=4242, children=[ok_item, failing])
            else:
                # A healthy sibling is inserted at failing's old index; failing shifts to index 2.
                app = _FakeNode(_FakeAtspi.Role.APPLICATION, "Den", pid=4242, children=[ok_item, inserted, failing])
            return _FakeNode("desktop", "desktop", children=[app])

        with patch.object(scan, "SURFACES", [("s1", None)]):
            rc = self._run_with_desktop(desktop_provider)
        self.assertEqual(rc, 1)

    def test_missing_child_and_excessive_depth_return_unverified(self) -> None:
        class _NullChildNode(_FakeNode):
            def get_child_count(self) -> int:
                return 2

            def get_child_at_index(self, index: int) -> _FakeNode | None:
                return self._children[0] if index == 0 else None

        ok_item = _FakeNode(_FakeAtspi.Role.LIST_ITEM, "ok", text=_FakeText("a"))
        app_missing = _NullChildNode(_FakeAtspi.Role.APPLICATION, "Den", pid=4242, children=[ok_item])
        self.assertEqual(self._run_with_desktop(lambda: _FakeNode("desktop", "desktop", children=[app_missing])), 2)

        deep = _FakeNode(_FakeAtspi.Role.PARAGRAPH, "leaf", text=_FakeText("leaf"))
        for i in range(125):
            deep = _FakeNode(_FakeAtspi.Role.PARAGRAPH, f"n{i}", children=[deep])
        app_deep = _FakeNode(_FakeAtspi.Role.APPLICATION, "Den", pid=4242, children=[ok_item, deep])
        self.assertEqual(self._run_with_desktop(lambda: _FakeNode("desktop", "desktop", children=[app_deep])), 2)

    def test_different_node_going_away_on_each_pass_returns_unverified(self) -> None:
        calls = {"count": 0}
        ok_item = _FakeNode(_FakeAtspi.Role.LIST_ITEM, "ok", text=_FakeText("ok"))

        def desktop_provider() -> _FakeNode:
            calls["count"] += 1
            if calls["count"] <= 3:
                vanishing = _FakeNode(
                    _FakeAtspi.Role.PARAGRAPH,
                    f"transient-{calls['count']}",
                    text=_FakeText("c", fail_on_attr=True),
                )
                app = _FakeNode(_FakeAtspi.Role.APPLICATION, "Den", pid=4242, children=[ok_item, vanishing])
            else:
                # On the final confirmation read, transient-3 has gone away.
                app = _FakeNode(_FakeAtspi.Role.APPLICATION, "Den", pid=4242, children=[ok_item])
            return _FakeNode("desktop", "desktop", children=[app])

        with patch.object(scan, "SURFACES", [("s1", None)]):
            rc = self._run_with_desktop(desktop_provider)
        self.assertEqual(rc, 2)


if __name__ == "__main__":
    unittest.main()

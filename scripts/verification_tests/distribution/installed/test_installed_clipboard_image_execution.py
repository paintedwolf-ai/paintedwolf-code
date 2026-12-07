"""Unit tests for installed X11 image clipboard paste verification."""
from __future__ import annotations

import hashlib
import io
import struct
import subprocess
import types
import unittest
from unittest import mock

from linux_release.installed_cases import desktop_clipboard, desktop_clipboard_image as img_clip
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class _FakeAction:
    def __init__(self, on_invoke=None, ok: bool = True):
        self.nActions = 1
        self._on_invoke = on_invoke
        self._ok = ok

    def doAction(self, index: int) -> bool:
        if index != 0:
            return False
        if self._on_invoke is not None:
            self._on_invoke()
        return self._ok


class _FakeNode:
    def __init__(self, name: str, role: int = 43, *, action=None):
        self.name = name
        self._role = role
        self._action = action

    def getRole(self) -> int:
        return self._role

    def queryText(self):
        return None

    def queryAction(self):
        return self._action


class _FakeDesktopUI:
    def __init__(self, nodes_provider):
        self.api = types.SimpleNamespace(ROLE_PUSH_BUTTON=43)
        self.app = types.SimpleNamespace(process=types.SimpleNamespace(poll=lambda: None))
        self._nodes_provider = nodes_provider

    def windows(self, _deadline: float):
        return [({"pid": 4242, "window_id": "0x123"}, object())]

    def descendants(self, _window, _deadline: float):
        return list(self._nodes_provider())

    def visible(self, _node) -> bool:
        return True


class InstalledImageClipboardTests(unittest.TestCase):
    def test_build_deterministic_png_produces_valid_png_structure(self):
        first = img_clip.build_deterministic_png(16, 16)
        second = img_clip.build_deterministic_png(16, 16)
        self.assertEqual(first, second)
        self.assertTrue(first.startswith(b"\x89PNG\r\n\x1a\n"))
        self.assertEqual(first[12:16], b"IHDR")
        width, height = struct.unpack("!II", first[16:24])
        self.assertEqual((width, height), (16, 16))
        self.assertIn(b"IDAT", first)
        self.assertTrue(first.endswith(b"\x00\x00\x00\x00IEND\xaeB`\x82"))

    def test_verify_image_clipboard_paste_passes_positive_and_negative_controls(self):
        clipboard_state = {"mime": "", "data": b""}
        attached = {"present": False}

        def fake_set(payload: bytes, mime: str, _env, _xclip):
            clipboard_state["mime"] = mime
            clipboard_state["data"] = payload

        def fake_read(mime: str, _env, _xclip) -> bytes:
            return clipboard_state["data"] if clipboard_state["mime"] == mime else b""

        def fake_paste() -> str:
            # Emulate GTK request_image: only valid PNG header attaches a chip.
            if clipboard_state["data"].startswith(b"\x89PNG\r\n\x1a\n"):
                attached["present"] = True
            return "0x123"

        def nodes_provider():
            if not attached["present"]:
                return []
            return [
                _FakeNode("1 attached", role=28),
                _FakeNode("Clear all", role=43),
                _FakeNode("Pasted image.png", role=28),
                _FakeNode(
                    "Remove Pasted image.png",
                    role=43,
                    action=_FakeAction(on_invoke=lambda: attached.__setitem__("present", False)),
                ),
            ]

        ui = _FakeDesktopUI(nodes_provider)
        ticks = iter([float(i) * 0.25 for i in range(40)])
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes", side_effect=fake_set),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", side_effect=fake_read),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["TARGETS", "image/png"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            obs = img_clip.verify_image_clipboard_paste(
                ui,
                {"DISPLAY": ":99"},
                "/usr/bin/xclip",
                fake_paste,
            )

        expected_png = img_clip.build_deterministic_png(16, 16)
        self.assertFalse(obs["baseline_image_chip_present"])
        self.assertTrue(obs["negative_control_corrupt_png_rejected"])
        self.assertEqual(obs["staged_png_bytes"], len(expected_png))
        self.assertEqual(obs["staged_png_sha256"], hashlib.sha256(expected_png).hexdigest())
        self.assertTrue(obs["clipboard_png_readback_matched"])
        self.assertTrue(obs["image_chip_observed"])
        self.assertTrue(obs["clear_all_observed"])
        self.assertTrue(obs["image_label_observed"])
        self.assertTrue(obs["chip_removed_after_click"])

    def test_verify_image_clipboard_paste_fails_closed_when_valid_png_not_attached(self):
        png = img_clip.build_deterministic_png(16, 16)
        ui = _FakeDesktopUI(lambda: [])
        ticks = iter([float(i) * 1.0 for i in range(40)])
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", return_value=png),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["image/png"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseFailed) as ctx:
                img_clip.verify_image_clipboard_paste(
                    ui, {"DISPLAY": ":99"}, "/usr/bin/xclip", lambda: "0x123"
                )
        self.assertIn("did not attach pasted X11 CLIPBOARD PNG", str(ctx.exception))

    def test_verify_image_clipboard_paste_fails_closed_when_corrupt_png_falsely_attaches(self):
        attached = {"present": False}

        def fake_paste() -> str:
            attached["present"] = True
            return "0x123"

        ui = _FakeDesktopUI(
            lambda: [_FakeNode("Remove Pasted image.png", role=43)] if attached["present"] else []
        )
        ticks = iter([float(i) * 0.25 for i in range(20)])
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseFailed) as ctx:
                img_clip.verify_image_clipboard_paste(
                    ui, {"DISPLAY": ":99"}, "/usr/bin/xclip", fake_paste
                )
        self.assertIn("corrupt non-PNG", str(ctx.exception))

    def test_verify_image_clipboard_paste_raises_unavailable_on_xclip_readback_mismatch(self):
        ui = _FakeDesktopUI(lambda: [])
        ticks = iter([float(i) * 0.5 for i in range(20)])
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", return_value=b"corrupted"),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["image/png"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                img_clip.verify_image_clipboard_paste(
                    ui, {"DISPLAY": ":99"}, "/usr/bin/xclip", lambda: "0x123"
                )
        self.assertEqual(str(ctx.exception), "xclip-image-clipboard-readback-mismatch")

    def test_build_deterministic_png_rejects_non_positive_dimensions(self):
        with self.assertRaises(ValueError):
            img_clip.build_deterministic_png(0, 16)
        with self.assertRaises(ValueError):
            img_clip.build_deterministic_png(16, -1)

    def test_set_and_read_x11_clipboard_helpers(self):
        class _FakeProc:
            def __init__(self, *, rc=0, broken_pipe=False, timeout=False):
                self._rc = rc
                self._timeout = timeout
                self.killed = False
                self.stdin = io.BytesIO()
                if broken_pipe:
                    self.stdin.write = mock.Mock(side_effect=BrokenPipeError)

            def wait(self, timeout=None):
                if self._timeout and not self.killed:
                    raise subprocess.TimeoutExpired(["xclip"], timeout or 5)
                return self._rc

            def kill(self):
                self.killed = True

        with mock.patch.object(img_clip.subprocess, "Popen", return_value=_FakeProc(rc=0)):
            img_clip.set_x11_clipboard_bytes(b"png", "image/png", {"DISPLAY": ":0"}, "/usr/bin/xclip")

        with mock.patch.object(img_clip.subprocess, "Popen", return_value=_FakeProc(rc=0, broken_pipe=True)):
            img_clip.set_x11_clipboard_bytes(b"png", "image/png", {"DISPLAY": ":0"}, "/usr/bin/xclip")

        with mock.patch.object(img_clip.subprocess, "Popen", return_value=_FakeProc(rc=1)):
            with self.assertRaisesRegex(CaseUnavailable, "xclip-image-clipboard-write-failed"):
                img_clip.set_x11_clipboard_bytes(b"png", "image/png", {"DISPLAY": ":0"}, "/usr/bin/xclip")

        with mock.patch.object(img_clip.subprocess, "Popen", return_value=_FakeProc(timeout=True)):
            with self.assertRaisesRegex(CaseUnavailable, "xclip-image-clipboard-write-timed-out"):
                img_clip.set_x11_clipboard_bytes(b"png", "image/png", {"DISPLAY": ":0"}, "/usr/bin/xclip")

        with mock.patch.object(
            img_clip.subprocess, "run", return_value=types.SimpleNamespace(returncode=0, stdout=b"abc")
        ):
            self.assertEqual(img_clip.read_x11_clipboard_bytes("image/png", {}, "/usr/bin/xclip"), b"abc")
        with mock.patch.object(
            img_clip.subprocess, "run", return_value=types.SimpleNamespace(returncode=1, stdout=b"abc")
        ):
            self.assertEqual(img_clip.read_x11_clipboard_bytes("image/png", {}, "/usr/bin/xclip"), b"")

        with mock.patch.object(
            img_clip.subprocess,
            "run",
            return_value=types.SimpleNamespace(returncode=0, stdout=b"TARGETS\n\nimage/png\n"),
        ):
            self.assertEqual(img_clip.read_x11_clipboard_targets({}, "/usr/bin/xclip"), ["TARGETS", "image/png"])
        with mock.patch.object(
            img_clip.subprocess, "run", return_value=types.SimpleNamespace(returncode=1, stdout=b"TARGETS\n")
        ):
            self.assertEqual(img_clip.read_x11_clipboard_targets({}, "/usr/bin/xclip"), [])

    def test_node_text_snippet_and_scan_handles_reject_markers_and_invisible_nodes(self):
        class _TextNode(_FakeNode):
            def __init__(self, text: str, *, raise_err: bool = False):
                super().__init__("", role=28)
                self._text = text
                self._raise_err = raise_err

            def queryText(self):
                if self._raise_err:
                    raise RuntimeError("boom")
                return types.SimpleNamespace(
                    characterCount=len(self._text),
                    getText=lambda start, end: self._text[start:end],
                )

        self.assertEqual(img_clip._node_text_snippet(_TextNode("Image could not be read")), "Image could not be read")
        self.assertEqual(img_clip._node_text_snippet(_TextNode("x", raise_err=True)), "")
        self.assertEqual(img_clip._node_text_snippet(_FakeNode("plain")), "")

        hidden = _FakeNode("Remove Pasted image.png", role=43)
        reject = _TextNode("File is too large to paste")
        ui = _FakeDesktopUI(lambda: [hidden, reject])
        ui.visible = lambda node: node is not hidden
        scan = img_clip.scan_image_attachment_controls(ui, 9999.0)
        self.assertIsNone(scan["remove_button"])
        self.assertEqual(scan["reject_texts"], ["File is too large to paste"])

    def test_poll_image_attachment_retries_transient_error_and_rejects_fatal_error(self):
        ui = _FakeDesktopUI(lambda: [])
        ticks = iter([0.0, 0.1, 0.2, 0.3, 0.4, 0.5])
        with (
            mock.patch.object(
                img_clip,
                "scan_image_attachment_controls",
                side_effect=[RuntimeError("transient"), {"remove_button": None, "clear_button": None, "image_label_present": False, "attach_count_label": None, "reject_texts": []}],
            ),
            mock.patch.object(img_clip, "retry_inventory", return_value=True),
            mock.patch.object(img_clip.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            res = img_clip._poll_image_attachment(ui, want_present=False, timeout=1.0)
        self.assertIsNone(res["remove_button"])

        ticks = iter([0.0, 0.1])
        with (
            mock.patch.object(img_clip, "scan_image_attachment_controls", side_effect=RuntimeError("fatal")),
            mock.patch.object(img_clip, "retry_inventory", return_value=False),
            mock.patch.object(img_clip.time, "monotonic", side_effect=lambda: next(ticks)),
        ):
            with self.assertRaisesRegex(CaseUnavailable, "installed-app-image-attachment-inventory-unavailable"):
                img_clip._poll_image_attachment(ui, want_present=False, timeout=1.0)

    def test_verify_image_clipboard_paste_failure_branches(self):
        # 1. Baseline chip already present
        ui_baseline = _FakeDesktopUI(lambda: [_FakeNode("Remove Pasted image.png", role=43)])
        ticks = iter([float(i) for i in range(10)])
        with (
            mock.patch.object(img_clip.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaisesRegex(CaseFailed, "before image paste"):
                img_clip.verify_image_clipboard_paste(ui_baseline, {}, "/usr/bin/xclip", lambda: "0x1")

        # 2. Reject text observed on positive paste
        png = img_clip.build_deterministic_png(16, 16)
        pasted = {"count": 0}

        def paste_counter():
            pasted["count"] += 1
            return "0x1"

        ui_reject = _FakeDesktopUI(
            lambda: [_FakeNode("Unsupported image format", role=28)] if pasted["count"] >= 2 else []
        )
        ticks = iter([float(i) for i in range(30)])
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", return_value=png),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["image/png"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaisesRegex(CaseFailed, "rejected valid pasted"):
                img_clip.verify_image_clipboard_paste(ui_reject, {}, "/usr/bin/xclip", paste_counter)

        # 3. Remove button doAction returns False
        pasted["count"] = 0
        ui_no_remove = _FakeDesktopUI(
            lambda: [_FakeNode("Remove Pasted image.png", role=43, action=_FakeAction(ok=False))]
            if pasted["count"] >= 2
            else []
        )
        ticks = iter([float(i) for i in range(30)])
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", return_value=png),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["image/png"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaisesRegex(CaseFailed, "did not accept AT-SPI activation"):
                img_clip.verify_image_clipboard_paste(ui_no_remove, {}, "/usr/bin/xclip", paste_counter)

        # 4. Chip does not clear after Remove click
        pasted["count"] = 0
        ui_stuck = _FakeDesktopUI(
            lambda: [_FakeNode("Remove Pasted image.png", role=43, action=_FakeAction(ok=True))]
            if pasted["count"] >= 2
            else []
        )
        ticks = iter([float(i) * 2.0 for i in range(30)])
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", return_value=png),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["image/png"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaisesRegex(CaseFailed, "did not clear after Remove click"):
                img_clip.verify_image_clipboard_paste(ui_stuck, {}, "/usr/bin/xclip", paste_counter)

    def test_find_installed_composer_rejects_filter_providers_and_never_clicks_settings(self):
        class _StatefulNode(_FakeNode):
            def __init__(self, name: str, role: int = 43, *, editable: bool = False, action=None):
                super().__init__(name, role=role, action=action)
                self._editable = editable

            def getState(self):
                return types.SimpleNamespace(contains=lambda state: self._editable and state == 100)

        settings_clicked = {"called": False}
        filter_node = _StatefulNode("Filter providers\u2026", role=79, editable=True)
        settings_btn = _StatefulNode(
            "Settings",
            role=43,
            editable=False,
            action=_FakeAction(on_invoke=lambda: settings_clicked.__setitem__("called", True)),
        )
        composer_node = _StatefulNode("Describe your idea", role=79, editable=True)

        scan_calls = {"n": 0}

        def nodes_provider():
            scan_calls["n"] += 1
            if scan_calls["n"] == 1:
                return [filter_node, settings_btn]
            return [filter_node, composer_node]

        ui = _FakeDesktopUI(nodes_provider)
        ui.api = types.SimpleNamespace(
            STATE_EDITABLE=100,
            ROLE_ENTRY=79,
            ROLE_TEXT=60,
            ROLE_DOCUMENT_TEXT=82,
            ROLE_PARAGRAPH=71,
            ROLE_PUSH_BUTTON=43,
            ROLE_PAGE_TAB=37,
            ROLE_LIST_ITEM=33,
        )
        ticks = iter([float(i) * 0.2 for i in range(20)])
        with (
            mock.patch.object(desktop_clipboard.time, "monotonic", side_effect=lambda: next(ticks)),
            mock.patch.object(desktop_clipboard.time, "sleep", return_value=None),
        ):
            _, chosen = desktop_clipboard._find_installed_composer(ui, timeout=5.0, allow_settings_nav=False)

        self.assertIs(chosen, composer_node)
        self.assertFalse(settings_clicked["called"])

    def test_readback_refreshes_stale_composer_handle_via_atspi_text_without_extents(self):
        class _StaleComposer:
            def queryComponent(self):
                raise NotImplementedError("stale")

            def queryText(self):
                raise NotImplementedError("stale")

        class _FreshComposer:
            def queryText(self):
                return types.SimpleNamespace(
                    characterCount=25,
                    getText=lambda start, end: "pw-clipboard-marker-12345"[start:end],
                )

        ui = _FakeDesktopUI(lambda: [])
        with (
            mock.patch.object(desktop_clipboard, "_set_x11_clipboard"),
            mock.patch.object(desktop_clipboard, "_read_x11_clipboard", side_effect=lambda _e, _x: captured_sentinel["v"]),
            mock.patch.object(desktop_clipboard, "_activate_x11_window", return_value="0x123"),
            mock.patch.object(
                desktop_clipboard,
                "_find_installed_composer",
                return_value=({"pid": 42}, _FreshComposer()),
            ),
        ):
            captured_sentinel = {"v": ""}

            def fake_set(val, _e, _x):
                captured_sentinel["v"] = val

            with mock.patch.object(desktop_clipboard, "_set_x11_clipboard", side_effect=fake_set):
                text, ok = desktop_clipboard._readback_pasted_via_app_copy(
                    _StaleComposer(),
                    {"DISPLAY": ":0"},
                    "/usr/bin/xclip",
                    "/usr/bin/xdotool",
                    "pw-clipboard-marker-12345",
                    ui=ui,
                    window_id="0x123",
                )

        self.assertTrue(ok)
        self.assertEqual(text, "pw-clipboard-marker-12345")

    def test_stale_atspi_object_does_not_exist_is_treated_as_stale_not_case_failed(self):
        class _StaleAtspiNode:
            def queryComponent(self):
                raise RuntimeError('atspi_error: Object does not exist at path "/org/a11y/atspi/accessible/123" (1)')

            def queryText(self):
                raise RuntimeError('atspi_error: Object does not exist at path "/org/a11y/atspi/accessible/123" (1)')

            def getState(self):
                raise RuntimeError('atspi_error: Object does not exist at path "/org/a11y/atspi/accessible/123" (1)')

        ui = _FakeDesktopUI(lambda: [])
        ui.api = types.SimpleNamespace(DESKTOP_COORDS=0, STATE_FOCUSED=11)
        node = _StaleAtspiNode()
        self.assertIsNone(desktop_clipboard._focus_composer(node))
        self.assertEqual(desktop_clipboard._read_atspi_text(node), "")
        self.assertIsNone(desktop_clipboard._composer_center(ui, node))
        self.assertIsNone(desktop_clipboard._composer_has_atspi_focus(ui, node))


if __name__ == "__main__":
    unittest.main()

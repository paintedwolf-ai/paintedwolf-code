"""Unit tests for installed X11 image clipboard paste verification."""
from __future__ import annotations

import hashlib
import io
import json
from pathlib import Path
import struct
import subprocess
import tempfile
import types
import unittest
from unittest import mock

from linux_release.installed_cases import desktop_clipboard, desktop_clipboard_image as img_clip
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class _FakeAction:
    def __init__(self, on_invoke=None, ok: bool = True, *, n_actions: int = 1, raise_err=None):
        self.nActions = n_actions
        self._on_invoke = on_invoke
        self._ok = ok
        self._raise_err = raise_err

    def doAction(self, index: int) -> bool:
        if self._raise_err is not None:
            raise self._raise_err
        if index != 0:
            return False
        if self._on_invoke is not None:
            self._on_invoke()
        return self._ok


class _FakeText:
    def __init__(self, text: str):
        self._text = text
        self.characterCount = len(text)

    def getText(self, start: int, end: int) -> str:
        return self._text[start:end]


class _FakeNode:
    def __init__(
        self,
        name: str,
        role: int = 43,
        *,
        action=None,
        visible: bool = True,
        text_iface=None,
        text_error=None,
        action_error=None,
    ):
        self.name = name
        self._role = role
        self._action = action
        self.visible = visible
        self._text_iface = text_iface
        self._text_error = text_error
        self._action_error = action_error

    def getRole(self) -> int:
        return self._role

    def queryText(self):
        if self._text_error is not None:
            raise self._text_error
        return self._text_iface

    def queryAction(self):
        if self._action_error is not None:
            raise self._action_error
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

    def visible(self, node) -> bool:
        return bool(getattr(node, "visible", True))


_TEST_BINDING = {
    "source_commit": "0" * 40, "artifact": {"kind": "deb", "arch": "x86_64", "version": "1.1.0"},
    "package_kind": "deb", "arch": "x86_64", "version": "1.1.0",
    "desktop_bin": "/usr/bin/paintedwolf-code", "pw_bin": "/usr/bin/pw",
}


class _FakeOwnedApp:
    def __init__(self):
        self.process = types.SimpleNamespace(pid=4242, poll=lambda: None)
        self.observations = {"capture_complete": True, "output_limit": False, "session": {}}
    def __enter__(self): return self
    def __exit__(self, *_a): return False
    def request(self, _method, _path): return {"status": 200}
    def stop(self): return None
    def streams(self): return {}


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

    def test_xclip_binary_helpers_cover_success_broken_pipe_timeout_and_nonzero(self):
        class _FakeProc:
            def __init__(self, *, rc=0, broken_pipe=False, timeout=False, stderr_file=None):
                self._rc = rc
                self._timeout = timeout
                self.killed = False
                self._stderr_file = stderr_file
                self.stdin = self._make_stdin(broken_pipe)

            @staticmethod
            def _make_stdin(broken_pipe: bool):
                buf = io.BytesIO()
                if broken_pipe:
                    def _boom(_data):
                        raise BrokenPipeError("broken")
                    buf.write = _boom  # type: ignore[method-assign]
                return buf

            def wait(self, timeout=None):
                if self._timeout and timeout is not None:
                    raise subprocess.TimeoutExpired(["xclip"], timeout)
                if self._stderr_file is not None and self._rc != 0:
                    self._stderr_file.write(b"xclip error")
                return self._rc

            def kill(self):
                self.killed = True

        # Success path + BrokenPipeError with rc=0 succeeding cleanly
        with mock.patch.object(
            img_clip.subprocess,
            "Popen",
            side_effect=lambda *_a, **kw: _FakeProc(rc=0, stderr_file=kw["stderr"]),
        ):
            img_clip.set_x11_clipboard_bytes(b"abc", "image/png", {"DISPLAY": ":99"}, "/usr/bin/xclip")

        with mock.patch.object(
            img_clip.subprocess,
            "Popen",
            side_effect=lambda *_a, **kw: _FakeProc(rc=0, broken_pipe=True, stderr_file=kw["stderr"]),
        ):
            img_clip.set_x11_clipboard_bytes(b"abc", "image/png", {"DISPLAY": ":99"}, "/usr/bin/xclip")

        # Nonzero exit -> CaseUnavailable
        with mock.patch.object(
            img_clip.subprocess,
            "Popen",
            side_effect=lambda *_a, **kw: _FakeProc(rc=1, stderr_file=kw["stderr"]),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                img_clip.set_x11_clipboard_bytes(b"abc", "image/png", {"DISPLAY": ":99"}, "/usr/bin/xclip")
        self.assertIn("xclip-image-clipboard-write-failed", str(ctx.exception))

        # TimeoutExpired -> kill + CaseUnavailable
        created: list[_FakeProc] = []

        def _make_timeout(*_a, **kw):
            proc = _FakeProc(rc=0, timeout=True, stderr_file=kw["stderr"])
            created.append(proc)
            return proc

        with mock.patch.object(img_clip.subprocess, "Popen", side_effect=_make_timeout):
            with self.assertRaises(CaseUnavailable) as ctx:
                img_clip.set_x11_clipboard_bytes(b"abc", "image/png", {"DISPLAY": ":99"}, "/usr/bin/xclip")
        self.assertEqual(str(ctx.exception), "xclip-image-clipboard-write-timed-out")
        self.assertTrue(created[0].killed)

        # read_x11_clipboard_bytes & read_x11_clipboard_targets
        with mock.patch.object(
            img_clip.subprocess,
            "run",
            side_effect=[
                types.SimpleNamespace(returncode=0, stdout=b"\x89PNG"),
                types.SimpleNamespace(returncode=1, stdout=b"err"),
                types.SimpleNamespace(returncode=0, stdout=b"TARGETS\n\n image/png \n"),
                types.SimpleNamespace(returncode=1, stdout=b""),
            ],
        ):
            self.assertEqual(img_clip.read_x11_clipboard_bytes("image/png", {}, "/usr/bin/xclip"), b"\x89PNG")
            self.assertEqual(img_clip.read_x11_clipboard_bytes("image/png", {}, "/usr/bin/xclip"), b"")
            self.assertEqual(img_clip.read_x11_clipboard_targets({}, "/usr/bin/xclip"), ["TARGETS", "image/png"])
            self.assertEqual(img_clip.read_x11_clipboard_targets({}, "/usr/bin/xclip"), [])

    def test_scan_and_poll_cover_text_snippets_visibility_reject_and_inventory_errors(self):
        self.assertEqual(
            img_clip._node_text_snippet(_FakeNode("", role=28, text_iface=_FakeText("Image could not be read"))),
            "Image could not be read",
        )
        self.assertEqual(
            img_clip._node_text_snippet(_FakeNode("", role=28, text_error=RuntimeError("boom"))),
            "",
        )
        self.assertEqual(img_clip._node_text_snippet(_FakeNode("plain", role=28)), "")

        nodes = [
            _FakeNode("Remove Pasted image.png", role=43, visible=False),
            _FakeNode("", role=28),
            _FakeNode("", role=28, text_iface=_FakeText("Image could not be read")),
            _FakeNode("", role=28, text_iface=_FakeText("Image could not be read")),
            _FakeNode("", role=28, text_iface=_FakeText("File is too large to paste")),
            _FakeNode("", role=28, text_iface=_FakeText("")),
            _FakeNode("", role=28, text_error=RuntimeError("boom")),
        ]
        ui = _FakeDesktopUI(lambda: nodes)
        scan = img_clip.scan_image_attachment_controls(ui, 10.0)
        self.assertIsNone(scan["remove_button"])
        self.assertEqual(scan["reject_texts"], ["Image could not be read", "File is too large to paste"])

        # _poll_image_attachment propagates CaseUnavailable
        with (
            mock.patch.object(img_clip, "scan_image_attachment_controls", side_effect=CaseUnavailable("gone")),
            mock.patch.object(img_clip.time, "monotonic", side_effect=[0.0, 0.0]),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                img_clip._poll_image_attachment(ui, want_present=True, timeout=1.0)
        self.assertEqual(str(ctx.exception), "gone")

        # _poll_image_attachment retries transient error and succeeds on subsequent scan
        clean_scan = {
            "remove_button": None,
            "clear_button": None,
            "image_label_present": False,
            "attach_count_label": None,
            "reject_texts": [],
        }
        with (
            mock.patch.object(
                img_clip,
                "scan_image_attachment_controls",
                side_effect=[RuntimeError("transient"), clean_scan],
            ),
            mock.patch.object(img_clip, "retry_inventory", return_value=True),
            mock.patch.object(img_clip.time, "monotonic", side_effect=[0.0, 0.1, 0.2, 0.3]),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            res = img_clip._poll_image_attachment(ui, want_present=False, timeout=1.0)
        self.assertIsNone(res["remove_button"])

        # _poll_image_attachment retries transient error then exits at deadline
        with (
            mock.patch.object(img_clip, "scan_image_attachment_controls", side_effect=RuntimeError("transient")),
            mock.patch.object(img_clip, "retry_inventory", return_value=True),
            mock.patch.object(img_clip.time, "monotonic", side_effect=[0.0, 0.2, 1.5]),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            res = img_clip._poll_image_attachment(ui, want_present=True, timeout=1.0)
        self.assertIsNone(res["remove_button"])

        # _poll_image_attachment raises CaseUnavailable when retry_inventory is False
        with (
            mock.patch.object(img_clip, "scan_image_attachment_controls", side_effect=RuntimeError("fatal")),
            mock.patch.object(img_clip, "retry_inventory", return_value=False),
            mock.patch.object(img_clip.time, "monotonic", side_effect=[0.0, 0.1]),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                img_clip._poll_image_attachment(ui, want_present=True, timeout=1.0)
        self.assertEqual(str(ctx.exception), "installed-app-image-attachment-inventory-unavailable")

    def test_verify_image_clipboard_paste_fail_closed_edge_paths(self):
        png = img_clip.build_deterministic_png(16, 16)

        # 1. Baseline chip already present
        ui_baseline = _FakeDesktopUI(lambda: [_FakeNode("Remove Pasted image.png", role=43)])
        with (
            mock.patch.object(img_clip.time, "monotonic", side_effect=[float(i) for i in range(10)]),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseFailed) as ctx:
                img_clip.verify_image_clipboard_paste(ui_baseline, {}, "/usr/bin/xclip", lambda: "0x1")
        self.assertIn("before image paste", str(ctx.exception))

        # 2. TARGETS missing image/png fails with readback mismatch
        ui_empty = _FakeDesktopUI(lambda: [])
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", return_value=png),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["TARGETS", "text/plain"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=[float(i) for i in range(20)]),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseUnavailable) as ctx:
                img_clip.verify_image_clipboard_paste(ui_empty, {}, "/usr/bin/xclip", lambda: "0x1")
        self.assertEqual(str(ctx.exception), "xclip-image-clipboard-readback-mismatch")

        # 3. Positive paste triggers reject text
        stage = {"step": 0}

        def _paste_step():
            stage["step"] += 1
            return "0x1"

        ui_reject = _FakeDesktopUI(
            lambda: [_FakeNode("Image is too large to paste", role=28)] if stage["step"] >= 2 else []
        )
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", return_value=png),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["image/png"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=[float(i) * 10.0 for i in range(30)]),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseFailed) as ctx:
                img_clip.verify_image_clipboard_paste(ui_reject, {}, "/usr/bin/xclip", _paste_step)
        self.assertIn("rejected valid pasted", str(ctx.exception))

        # 4. Remove button doAction raises
        stage["step"] = 0
        ui_action_err = _FakeDesktopUI(
            lambda: [
                _FakeNode(
                    "Remove Pasted image.png",
                    role=43,
                    action=_FakeAction(raise_err=RuntimeError("atspi-err")),
                )
            ]
            if stage["step"] >= 2
            else []
        )
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", return_value=png),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["image/png"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=[float(i) * 10.0 for i in range(30)]),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseFailed) as ctx:
                img_clip.verify_image_clipboard_paste(ui_action_err, {}, "/usr/bin/xclip", _paste_step)
        self.assertIn("AT-SPI doAction failed", str(ctx.exception))

        # 5. Remove button rejects activation (doAction returns False)
        stage["step"] = 0
        ui_action_false = _FakeDesktopUI(
            lambda: [_FakeNode("Remove Pasted image.png", role=43, action=_FakeAction(ok=False))]
            if stage["step"] >= 2
            else []
        )
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", return_value=png),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["image/png"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=[float(i) * 10.0 for i in range(30)]),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseFailed) as ctx:
                img_clip.verify_image_clipboard_paste(ui_action_false, {}, "/usr/bin/xclip", _paste_step)
        self.assertIn("did not accept AT-SPI activation", str(ctx.exception))

        # 6. Chip does not clear after Remove click
        stage["step"] = 0
        ui_sticky = _FakeDesktopUI(
            lambda: [_FakeNode("Remove Pasted image.png", role=43, action=_FakeAction(ok=True))]
            if stage["step"] >= 2
            else []
        )
        with (
            mock.patch.object(img_clip, "set_x11_clipboard_bytes"),
            mock.patch.object(img_clip, "read_x11_clipboard_bytes", return_value=png),
            mock.patch.object(img_clip, "read_x11_clipboard_targets", return_value=["image/png"]),
            mock.patch.object(img_clip.time, "monotonic", side_effect=[float(i) * 10.0 for i in range(40)]),
            mock.patch.object(img_clip.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseFailed) as ctx:
                img_clip.verify_image_clipboard_paste(ui_sticky, {}, "/usr/bin/xclip", _paste_step)
        self.assertIn("did not clear after Remove click", str(ctx.exception))

    def test_only_complete_settled_shell_without_composer_may_trigger_setup(self):
        settings = _FakeNode("Settings")
        first = _FakeNode("Message", role=79)
        second = _FakeNode("Message composer", role=79)
        def probe(ui):
            with mock.patch.object(desktop_clipboard, "_is_editable_text_node",
                                   side_effect=lambda ui, node: node is not settings):
                return desktop_clipboard._find_installed_composer(
                    ui, allow_settings_nav=False, probe_shell=True, require_unique=True)
        scan = mock.Mock(side_effect=[[settings]])
        with self.assertRaisesRegex(CaseUnavailable, "installed-app-composer-control-not-found"):
            probe(_FakeDesktopUI(scan))
        scan.assert_called_once_with()
        def partial():
            yield settings
            raise CaseUnavailable("partial-inventory")
        ui = _FakeDesktopUI(lambda: [])
        ui.descendants = lambda *_: partial()
        with self.assertRaisesRegex(CaseUnavailable, "partial-inventory"):
            probe(ui)
        with self.assertRaises(CaseFailed):
            probe(_FakeDesktopUI(lambda: [settings, first, second]))
        self.assertIs(probe(_FakeDesktopUI(lambda: [settings, first]))[1], first)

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

    def test_find_installed_composer_rejects_settings_inputs_and_navigates_back_to_composer(self):
        class _StatefulNode(_FakeNode):
            def __init__(self, name: str, role: int = 43, *, editable: bool = False, action=None):
                super().__init__(name, role=role, action=action)
                self._editable = editable

            def getState(self):
                return types.SimpleNamespace(contains=lambda state: self._editable and state == 100)

        nav = {"back_clicked": False}
        api_key_node = _StatefulNode("API key", role=79, editable=True)
        back_btn = _StatefulNode(
            "Back",
            role=43,
            editable=False,
            action=_FakeAction(on_invoke=lambda: nav.__setitem__("back_clicked", True)),
        )
        composer_node = _StatefulNode("Ask a question", role=79, editable=True)

        ui = _FakeDesktopUI(
            lambda: [api_key_node, composer_node] if nav["back_clicked"] else [api_key_node, back_btn]
        )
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

        self.assertTrue(nav["back_clicked"])
        self.assertIs(chosen, composer_node)

    def test_focused_settings_filter_with_valid_x11_ownership_fails_closed_without_paste(self):
        class _FocusedFilterNode(_FakeNode):
            def getState(self):
                return types.SimpleNamespace(contains=lambda state: state in (100, 200))

        class _OwnedFilterUI(_FakeDesktopUI):
            def __init__(self, app):
                super().__init__(lambda: [_FocusedFilterNode("Filter providers\u2026", role=79)])
                self.app = app
                self.api = types.SimpleNamespace(
                    STATE_EDITABLE=100, STATE_FOCUSED=200, ROLE_ENTRY=79, ROLE_TEXT=60,
                    ROLE_DOCUMENT_TEXT=82, ROLE_PARAGRAPH=71, ROLE_PUSH_BUTTON=43, ROLE_PAGE_TAB=37, ROLE_LIST_ITEM=33,
                )
            def __enter__(self): return self
            def __exit__(self, *_a): return False

        binding = dict(_TEST_BINDING)
        ticks = iter([0.0, 0.0, 0.1, 25.0, 30.0, 30.0, 30.1, 60.0])
        fake_provider_cm = mock.MagicMock()
        fake_provider_cm.__enter__.return_value = object()
        fake_provider_cm.__exit__.return_value = False
        fake_turn = types.SimpleNamespace(observations={"project_opened": True})
        fake_turn_cm = mock.MagicMock()
        fake_turn_cm.__enter__.return_value = fake_turn
        fake_turn_cm.__exit__.return_value = False
        dc = desktop_clipboard
        with (
            tempfile.TemporaryDirectory() as tmp,
            mock.patch.object(dc.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(dc, "InstalledApp", return_value=_FakeOwnedApp()),
            mock.patch.object(dc, "interactive_window", return_value={"window": "0x123", "pid": 4242}),
            mock.patch.object(dc, "session_environment", return_value={"DISPLAY": ":99", "XDG_RUNTIME_DIR": "/run/user/1000"}),
            mock.patch.object(dc, "DesktopUI", side_effect=_OwnedFilterUI),
            mock.patch.object(dc, "_dismiss_onboarding_if_present", return_value=[]),
            mock.patch.object(dc.ProviderFixture, "gui", return_value=fake_provider_cm),
            mock.patch.object(dc, "GuiToolTurn", return_value=fake_turn_cm),
            mock.patch.object(dc, "_invoke_named_control", return_value=None),
            mock.patch.object(dc, "_send_paste_keystroke") as mock_paste,
            mock.patch.object(dc, "verify_image_clipboard_paste") as mock_img_paste,
            mock.patch.object(dc.time, "monotonic", side_effect=lambda: next(ticks, 100.0)),
            mock.patch.object(dc.time, "sleep", return_value=None),
        ):
            root = Path(tmp)
            result = dc.execute_text_and_image_clipboard(binding, root)
            doc = json.loads((root / "clipboard" / "text-and-image-clipboard" / "execution.json").read_text())

        obs = doc["observations"]
        self.assertEqual(result["status"], "unverified")
        self.assertEqual(obs["reason"], "installed-app-composer-control-not-found")
        self.assertEqual(obs["sub_assertions"], {"text_clipboard_paste": "not_run", "image_clipboard_paste": "unverified"})
        mock_paste.assert_not_called()
        mock_img_paste.assert_not_called()

    def test_unlabelled_or_generic_editable_field_fails_closed_without_paste_and_positive_composer_passes(self):
        class _EditableNode(_FakeNode):
            def __init__(self, name: str):
                super().__init__(name, role=79)
            def getState(self): return types.SimpleNamespace(contains=lambda state: state in (100, 200))
            def queryComponent(self):
                return types.SimpleNamespace(grabFocus=lambda: True, getExtents=lambda _ct: types.SimpleNamespace(x=10, y=20, width=200, height=40))
            def queryText(self):
                return _FakeText(self._text_value) if hasattr(self, "_text_value") else _FakeText("")

        class _OwnedUI(_FakeDesktopUI):
            def __init__(self, app, nodes):
                super().__init__(lambda: nodes)
                self.app = app
                self.api = types.SimpleNamespace(
                    STATE_EDITABLE=100, STATE_FOCUSED=200, ROLE_ENTRY=79, ROLE_TEXT=60,
                    ROLE_DOCUMENT_TEXT=82, ROLE_PARAGRAPH=71, ROLE_PUSH_BUTTON=43, ROLE_PAGE_TAB=37,
                    ROLE_LIST_ITEM=33, DESKTOP_COORDS=0,
                )
            def __enter__(self): return self
            def __exit__(self, *_a): return False

        dc, binding = desktop_clipboard, dict(_TEST_BINDING)

        # Negative controls: unlabelled (""), generic ("Untitled input"), and GitStrip ("Commit message…") fail closed.
        fake_provider_cm = mock.MagicMock()
        fake_provider_cm.__enter__.return_value = object()
        fake_provider_cm.__exit__.return_value = False
        fake_turn_cm = mock.MagicMock()
        fake_turn_cm.__enter__.return_value = types.SimpleNamespace(observations={"project_opened": True})
        fake_turn_cm.__exit__.return_value = False
        for bad_name in ("", "Untitled input", "Commit message\u2026 (⏎ commit · ⇧⏎ newline)"):
            ticks = iter([0.0, 0.0, 0.1, 25.0, 30.0, 30.0, 30.1, 60.0])
            with (
                tempfile.TemporaryDirectory() as tmp,
                mock.patch.object(dc.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                mock.patch.object(dc, "InstalledApp", return_value=_FakeOwnedApp()),
                mock.patch.object(dc, "interactive_window", return_value={"window": "0x123", "pid": 4242}),
                mock.patch.object(dc, "session_environment", return_value={"DISPLAY": ":99", "XDG_RUNTIME_DIR": "/run/user/1000"}),
                mock.patch.object(dc, "DesktopUI", side_effect=lambda app, n=bad_name: _OwnedUI(app, [_EditableNode(n)])),
                mock.patch.object(dc, "_dismiss_onboarding_if_present", return_value=[]),
                mock.patch.object(dc.ProviderFixture, "gui", return_value=fake_provider_cm),
                mock.patch.object(dc, "GuiToolTurn", return_value=fake_turn_cm),
                mock.patch.object(dc, "_invoke_named_control", return_value=None),
                mock.patch.object(dc, "_send_paste_keystroke") as mock_paste,
                mock.patch.object(dc, "verify_image_clipboard_paste") as mock_img_paste,
                mock.patch.object(dc.time, "monotonic", side_effect=lambda: next(ticks, 100.0)),
                mock.patch.object(dc.time, "sleep", return_value=None),
            ):
                root = Path(tmp)
                result = dc.execute_text_and_image_clipboard(binding, root)
                doc = json.loads((root / "clipboard" / "text-and-image-clipboard" / "execution.json").read_text())

            obs = doc["observations"]
            self.assertEqual(result["status"], "unverified", f"expected unverified for {bad_name!r}")
            self.assertEqual(obs["reason"], "installed-app-composer-control-not-found")
            self.assertEqual(obs["sub_assertions"], {"text_clipboard_paste": "not_run", "image_clipboard_paste": "unverified"})
            mock_paste.assert_not_called()
            mock_img_paste.assert_not_called()

        # Positive controls: real product-owned conversation composer labels pass cleanly
        # even when GitStrip's "Commit message…" textarea is also visible in the same owned window.
        for composer_label in ("Describe your idea", "Ask a question\u2026", "Message\u2026"):
            composer = _EditableNode(composer_label)
            staged = {"text": ""}

            def _fake_set(text, _env, _xclip, buf=staged):
                buf["text"] = text

            def _fake_paste(*_args, node=composer, buf=staged, **_kwargs):
                node._text_value = buf["text"]
                return "0x123"

            with (
                tempfile.TemporaryDirectory() as tmp,
                mock.patch.object(dc.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                mock.patch.object(dc, "InstalledApp", return_value=_FakeOwnedApp()),
                mock.patch.object(dc, "interactive_window", return_value={"window": "0x123", "pid": 4242}),
                mock.patch.object(dc, "session_environment", return_value={"DISPLAY": ":99", "XDG_RUNTIME_DIR": "/run/user/1000"}),
                mock.patch.object(dc, "DesktopUI", side_effect=lambda app, target=composer: _OwnedUI(app, [_EditableNode("Commit message\u2026"), target])),
                mock.patch.object(dc, "_dismiss_onboarding_if_present", return_value=[]),
                mock.patch.object(dc, "_set_x11_clipboard", side_effect=_fake_set),
                mock.patch.object(dc, "_send_paste_keystroke", side_effect=_fake_paste),
                mock.patch.object(dc, "verify_image_clipboard_paste", return_value={"image_chip_observed": True, "chip_removed_after_click": True}),
                mock.patch.object(dc.time, "sleep", return_value=None),
            ):
                root = Path(tmp)
                result = dc.execute_text_and_image_clipboard(binding, root)
                doc = json.loads((root / "clipboard" / "text-and-image-clipboard" / "execution.json").read_text())

            self.assertEqual(result["status"], "passed", f"expected passed for {composer_label!r}")
            self.assertEqual(doc["observations"]["composer"]["name"], composer_label)
            self.assertEqual(
                doc["observations"]["sub_assertions"],
                {"text_clipboard_paste": "passed", "image_clipboard_paste": "passed"},
            )

    def test_fresh_profile_mounts_composer_via_provider_fixture_and_reraises_other_unavailable(self):
        class _SimpleUI(_FakeDesktopUI):
            def __init__(self, app):
                super().__init__(lambda: [])
                self.app = app
                self.api = types.SimpleNamespace(DESKTOP_COORDS=0, STATE_FOCUSED=200)
            def __enter__(self): return self
            def __exit__(self, *_a): return False

        class _Composer(_FakeNode):
            def __init__(self):
                super().__init__("What would you like to work on?", role=79)
                self.text_value = ""
            def queryComponent(self):
                return types.SimpleNamespace(grabFocus=lambda: True, getExtents=lambda _ct: types.SimpleNamespace(x=10, y=20, width=200, height=40))
            def queryText(self): return _FakeText(self.text_value)
            def getState(self): return types.SimpleNamespace(contains=lambda state: state == 200)

        binding = dict(_TEST_BINDING)

        # 0. Real ProviderFixture.gui([]) must fail constructor validation while the 1-call placeholder succeeds.
        with self.assertRaisesRegex(ValueError, "one to sixteen tool calls"):
            desktop_clipboard.ProviderFixture.gui([])

        # 1. Fresh profile: first lookup misses composer -> real ProviderFixture.gui(...) + GuiToolTurn mounts it -> passes.
        composer = _Composer()
        staged = {"text": ""}
        created_fixtures: list = []
        real_gui = desktop_clipboard.ProviderFixture.gui

        def _validated_gui(calls, *, vision=False):
            fixture = real_gui(calls, vision=vision)
            created_fixtures.append(fixture)
            return fixture

        fake_turn_cm = mock.MagicMock()
        fake_turn_cm.__enter__.return_value = types.SimpleNamespace(observations={"turn_mounted": True})
        fake_turn_cm.__exit__.return_value = False
        dc = desktop_clipboard
        with (
            tempfile.TemporaryDirectory() as tmp,
            mock.patch.object(dc.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(dc, "InstalledApp", return_value=_FakeOwnedApp()),
            mock.patch.object(dc, "interactive_window", return_value={"window": "0x123", "pid": 4242}),
            mock.patch.object(dc, "session_environment", return_value={"DISPLAY": ":99", "XDG_RUNTIME_DIR": "/run/user/1000"}),
            mock.patch.object(dc, "DesktopUI", side_effect=_SimpleUI),
            mock.patch.object(dc, "_dismiss_onboarding_if_present", return_value=[]),
            mock.patch.object(
                dc, "_find_installed_composer",
                side_effect=[CaseUnavailable("installed-app-composer-control-not-found"), ({"pid": 4242, "window_id": "0x123"}, composer)],
            ),
            mock.patch.object(dc.ProviderFixture, "gui", side_effect=_validated_gui) as mock_pf,
            mock.patch.object(dc.ProviderFixture, "__enter__", autospec=True, side_effect=lambda self: self),
            mock.patch.object(dc.ProviderFixture, "__exit__", return_value=False),
            mock.patch.object(dc, "GuiToolTurn", return_value=fake_turn_cm) as mock_turn,
            mock.patch.object(dc, "_invoke_named_control", return_value="Got it") as mock_got_it,
            mock.patch.object(dc, "_set_x11_clipboard", side_effect=lambda t, _e, _x: staged.__setitem__("text", t)),
            mock.patch.object(dc, "_send_paste_keystroke", side_effect=lambda *_a, **_kw: (setattr(composer, "text_value", staged["text"]), "0x123")[1]),
            mock.patch.object(dc, "verify_image_clipboard_paste", return_value={"image_chip_observed": True, "chip_removed_after_click": True}),
            mock.patch.object(dc.time, "sleep", return_value=None),
        ):
            root = Path(tmp)
            result = dc.execute_text_and_image_clipboard(binding, root)
            doc = json.loads((root / "clipboard" / "text-and-image-clipboard" / "execution.json").read_text())

        self.assertEqual(result["status"], "passed")
        self.assertEqual(doc["observations"]["session_setup"], {"turn_mounted": True})
        expected_calls = [{"name": "command", "arguments": {"command": "true"}}]
        mock_pf.assert_called_once_with(expected_calls)
        self.assertEqual(len(created_fixtures), 1)
        self.assertIsInstance(created_fixtures[0], dc.ProviderFixture)
        self.assertTrue(created_fixtures[0].gui_purpose)
        self.assertEqual(created_fixtures[0].calls, expected_calls)
        mock_turn.assert_called_once()
        self.assertIs(mock_turn.call_args.args[1], created_fixtures[0])
        mock_got_it.assert_called_once()

        # 2. Non-matching CaseUnavailable re-raises without launching ProviderFixture or GuiToolTurn.
        with (
            tempfile.TemporaryDirectory() as tmp,
            mock.patch.object(dc.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
            mock.patch.object(dc, "InstalledApp", return_value=_FakeOwnedApp()),
            mock.patch.object(dc, "interactive_window", return_value={"window": "0x123", "pid": 4242}),
            mock.patch.object(dc, "session_environment", return_value={"DISPLAY": ":99", "XDG_RUNTIME_DIR": "/run/user/1000"}),
            mock.patch.object(dc, "DesktopUI", side_effect=_SimpleUI),
            mock.patch.object(dc, "_dismiss_onboarding_if_present", return_value=[]),
            mock.patch.object(dc, "_find_installed_composer", side_effect=CaseUnavailable("installed-app-composer-inventory-unavailable")),
            mock.patch.object(dc.ProviderFixture, "gui") as mock_pf2,
            mock.patch.object(dc, "GuiToolTurn") as mock_turn2,
        ):
            root = Path(tmp)
            result2 = dc.execute_text_and_image_clipboard(binding, root)
            doc2 = json.loads((root / "clipboard" / "text-and-image-clipboard" / "execution.json").read_text())

        self.assertEqual(result2["status"], "unverified")
        self.assertEqual(doc2["observations"]["reason"], "installed-app-composer-inventory-unavailable")
        mock_pf2.assert_not_called()
        mock_turn2.assert_not_called()

    def test_readback_stale_defunct_refresh_window_and_refusal_controls(self):
        dc = desktop_clipboard
        marker, env, clip = "pw-clipboard-marker-12345", {"DISPLAY": ":0"}, {"v": ""}
        proc_id = {"pid": 4242, "start_ticks": 12345, "executable": "/usr/bin/paintedwolf-code"}
        other_id = {"pid": 9999, "start_ticks": 99999, "executable": "/usr/bin/paintedwolf-code"}
        api = types.SimpleNamespace(
            STATE_EDITABLE=100, STATE_FOCUSED=200, ROLE_ENTRY=79, ROLE_TEXT=60, ROLE_DOCUMENT_TEXT=82,
            ROLE_PARAGRAPH=71, ROLE_PUSH_BUTTON=43, ROLE_PAGE_TAB=37, ROLE_LIST_ITEM=33, DESKTOP_COORDS=0,
        )

        def _fake_set(val, _e, _x): clip["v"] = val

        def _mk_composer(text_val, x, y, *, focus_ok=True, no_comp=False, defunct_ext=False):
            def _comp():
                if no_comp: raise NotImplementedError("no comp")
                if defunct_ext:
                    return types.SimpleNamespace(grabFocus=mock.Mock(side_effect=NotImplementedError()), getExtents=mock.Mock(side_effect=RuntimeError("GLib.Error: defunct")))
                return types.SimpleNamespace(
                    grabFocus=(lambda: focus_ok) if focus_ok is not None else mock.Mock(side_effect=NotImplementedError()),
                    getExtents=lambda _ct: types.SimpleNamespace(x=x, y=y, width=100, height=40),
                )
            return types.SimpleNamespace(
                name="What would you like to work on?", getRole=lambda: 79,
                getState=lambda: types.SimpleNamespace(contains=lambda s: s in (100, 200)),
                queryComponent=_comp, queryText=lambda: _FakeText(text_val),
            )

        class _MultiWindowUI:
            def __init__(self, windows_seq):
                self.app, self.api, self._windows_seq, self.seen_deadlines = _FakeOwnedApp(), api, windows_seq, []
            def windows(self, deadline):
                self.seen_deadlines.append(deadline)
                return [(ident, idx) for idx, (ident, _nodes) in enumerate(self._windows_seq)]
            def descendants(self, win_idx, _deadline): return list(self._windows_seq[win_idx][1])
            def visible(self, _node): return True

        def _x11_run(cmd, **_kw):
            if len(cmd) >= 2 and cmd[1] == "getwindowgeometry":
                return types.SimpleNamespace(returncode=0, stdout=b"X=0\nY=0\nWIDTH=800\nHEIGHT=600\n", stderr=b"")
            if "ctrl+c" in cmd: clip["v"] = marker
            return types.SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        # 1. Real two-window inventory with process_identity(pid): rejects mismatched pid, defunct sibling,
        # no-extents node, and second owned window outside target_wid; accepts target_wid + 2.0s deadline.
        stale_ni = types.SimpleNamespace(queryComponent=mock.Mock(side_effect=NotImplementedError("stale")), queryText=mock.Mock(side_effect=NotImplementedError("stale")))
        win_wrong_pid = (other_id, [_mk_composer(marker, 10, 20)])
        win_outside = (proc_id, [_mk_composer("wrong-window-marker", 1100, 50), _mk_composer(marker, 10, 20, defunct_ext=True), _mk_composer(marker, 10, 20, no_comp=True)])
        win_target = (proc_id, [_mk_composer(marker, 10, 20)])
        ui_two = _MultiWindowUI([win_wrong_pid, win_outside, win_target])
        now_t = 1000.0
        defunct_comp = types.SimpleNamespace(queryComponent=mock.Mock(side_effect=RuntimeError("GLib.Error: Object is defunct")))
        defunct_ext = _mk_composer("", 10, 20, defunct_ext=True)
        ui_click = _MultiWindowUI([win_wrong_pid, win_outside, (proc_id, [_mk_composer("", 10, 20, focus_ok=None)])])
        refusing = types.SimpleNamespace(queryComponent=lambda: types.SimpleNamespace(grabFocus=lambda: False))
        with (
            mock.patch.object(dc, "_set_x11_clipboard", side_effect=_fake_set),
            mock.patch.object(dc, "_read_x11_clipboard", side_effect=lambda _e, _x: clip["v"]),
            mock.patch.object(dc, "_activate_x11_window", return_value="0x123"),
            mock.patch.object(dc, "_require_active_x11_window", return_value=0x123),
            mock.patch.object(dc.time, "sleep", return_value=None),
        ):
            # 1. Real two-window inventory with process_identity(pid) & 2.0s deadline.
            with mock.patch.object(dc.subprocess, "run", side_effect=_x11_run), mock.patch.object(dc.time, "monotonic", return_value=now_t):
                text, ok = dc._readback_pasted_via_app_copy(stale_ni, env, "/usr/bin/xclip", "/usr/bin/xdotool", marker, ui=ui_two, window_id="0x123", expected_identity=proc_id)
            self.assertTrue(ok and text == marker)
            self.assertEqual(ui_two.seen_deadlines, [now_t + 2.0])
            # 2. Genuine grabFocus() -> False refusal fails closed immediately without calling refresh.
            with mock.patch.object(dc, "_find_installed_composer") as mock_find_refuse:
                with self.assertRaisesRegex(CaseFailed, "refused AT-SPI grabFocus"):
                    dc._readback_pasted_via_app_copy(refusing, env, "/usr/bin/xclip", "/usr/bin/xdotool", marker, ui=ui_two, window_id="0x123")
                mock_find_refuse.assert_not_called()
            # 3. Defunct queryComponent / getExtents refreshes into target_wid & verifies click geometry (with owned_pids fallback).
            with mock.patch.object(dc, "_descendant_pids", return_value=[4242]), mock.patch.object(dc.subprocess, "run", side_effect=_x11_run):
                for broken in (defunct_comp, defunct_ext):
                    text, ok = dc._readback_pasted_via_app_copy(broken, env, "/usr/bin/xclip", "/usr/bin/xdotool", marker, ui=ui_click, window_id="0x123", pids=[4242])
                    self.assertTrue(ok and text == marker)
            # 4a. Only outside-window & no-extents composers present -> fails closed (never returns early on AT-SPI text!).
            t_seq = iter([0.0, 0.1, 3.0])
            with mock.patch.object(dc.subprocess, "run", side_effect=_x11_run), mock.patch.object(dc.time, "monotonic", side_effect=lambda: next(t_seq, 5.0)):
                with self.assertRaisesRegex(CaseFailed, "queryComponent\\(\\) failed unexpectedly"):
                    dc._readback_pasted_via_app_copy(defunct_comp, env, "/usr/bin/xclip", "/usr/bin/xdotool", marker, ui=_MultiWindowUI([win_outside]), window_id="0x123", expected_identity=proc_id)
            # 4b. Geometry lookup unavailable propagates CaseUnavailable -> re-raises stale_error CaseFailed.
            with mock.patch.object(dc.subprocess, "run", return_value=types.SimpleNamespace(returncode=1, stdout=b"", stderr=b"bad")):
                with self.assertRaisesRegex(CaseFailed, "queryComponent\\(\\) failed unexpectedly"):
                    dc._readback_pasted_via_app_copy(defunct_comp, env, "/usr/bin/xclip", "/usr/bin/xdotool", marker, ui=_MultiWindowUI([win_target]), window_id="0x123", expected_identity=proc_id)
            # 4c. ui=None re-raises stale_error; unverified node / refreshed grabFocus->False fail closed.
            with self.assertRaisesRegex(CaseFailed, "queryComponent\\(\\) failed unexpectedly"):
                dc._readback_pasted_via_app_copy(defunct_comp, env, "/usr/bin/xclip", "/usr/bin/xdotool", marker, ui=None, window_id="0x123")
            with mock.patch.object(dc.subprocess, "run", side_effect=_x11_run), mock.patch.object(dc, "_find_installed_composer", return_value=(proc_id, _mk_composer(marker, 10, 20, no_comp=True))):
                with self.assertRaisesRegex(CaseUnavailable, "installed-app-composer-component-unavailable"):
                    dc._readback_pasted_via_app_copy(stale_ni, env, "/usr/bin/xclip", "/usr/bin/xdotool", marker, ui=ui_two, window_id="0x123", expected_identity=proc_id)
            with mock.patch.object(dc.subprocess, "run", side_effect=_x11_run), mock.patch.object(dc, "_find_installed_composer", return_value=(proc_id, _mk_composer("", 10, 20, focus_ok=False))):
                with self.assertRaisesRegex(CaseFailed, "refused AT-SPI grabFocus"):
                    dc._readback_pasted_via_app_copy(defunct_comp, env, "/usr/bin/xclip", "/usr/bin/xdotool", marker, ui=ui_two, window_id="0x123", expected_identity=proc_id)
            # 4d. Overlapping same-PID second AT-SPI window at identical coordinates (10,20):
            # preserved top-level AT-SPI window (index 1) selects exact original window; without it, fails closed as ambiguous!
            ui_overlap = _MultiWindowUI([(proc_id, [_mk_composer("wrong-overlap-window", 10, 20)]), win_target])
            with mock.patch.object(dc.subprocess, "run", side_effect=_x11_run):
                captured_win: list = []
                dc._find_installed_composer(ui_overlap, timeout=1.0, allow_settings_nav=False, expected_window=1, window_out=captured_win)
                self.assertEqual(captured_win, [1])
                text_ov, ok_ov = dc._readback_pasted_via_app_copy(stale_ni, env, "/usr/bin/xclip", "/usr/bin/xdotool", marker, ui=ui_overlap, window_id="0x123", expected_identity=proc_id, expected_window=1)
                self.assertTrue(ok_ov and text_ov == marker)
                with self.assertRaisesRegex(CaseFailed, "ambiguous installed app composer"):
                    dc._readback_pasted_via_app_copy(stale_ni, env, "/usr/bin/xclip", "/usr/bin/xdotool", marker, ui=ui_overlap, window_id="0x123", expected_identity=proc_id)

    def test_execute_clipboard_polling_refreshes_defunct_atspi_text_and_fails_closed_when_unrecoverable(self):
        dc = desktop_clipboard
        staged = {"text": ""}
        proc_id = {"pid": 4242, "start_ticks": 12345, "executable": "/usr/bin/paintedwolf-code"}

        class _UI:
            api = types.SimpleNamespace(DESKTOP_COORDS=0, STATE_FOCUSED=200)
            def __init__(self, _app): pass
            def __enter__(self): return self
            def __exit__(self, *_a): return False

        def _mk_node(text_fn):
            comp = types.SimpleNamespace(grabFocus=lambda: True, getExtents=lambda _ct: types.SimpleNamespace(x=10, y=20, width=100, height=40))
            return types.SimpleNamespace(name="What would you like to work on?", getRole=lambda: 79, queryComponent=lambda: comp, queryText=text_fn, getState=lambda: types.SimpleNamespace(contains=lambda _s: True))

        defunct_node = _mk_node(mock.Mock(side_effect=RuntimeError("GLib.Error: defunct")))
        fresh_node = _mk_node(lambda: _FakeText(staged["text"]))
        still_broken = _mk_node(mock.Mock(side_effect=[_FakeText(""), RuntimeError("GLib.Error: still defunct")]))

        def _run_case(find_seq, *, paste_se=None, img_se=None):
            with (
                tempfile.TemporaryDirectory() as tmp,
                mock.patch.object(dc.shutil, "which", side_effect=lambda n: f"/usr/bin/{n}"),
                mock.patch.object(dc, "InstalledApp", return_value=_FakeOwnedApp()),
                mock.patch.object(dc, "interactive_window", return_value={"window": "0x123", "pid": 4242}),
                mock.patch.object(dc, "session_environment", return_value={"DISPLAY": ":99"}),
                mock.patch.object(dc, "DesktopUI", side_effect=_UI),
                mock.patch.object(dc, "_dismiss_onboarding_if_present", return_value=[]),
                mock.patch.object(dc, "_find_installed_composer", side_effect=find_seq),
                mock.patch.object(dc, "_set_x11_clipboard", side_effect=lambda t, _e, _x: staged.__setitem__("text", t)),
                mock.patch.object(dc, "_send_paste_keystroke", side_effect=paste_se, return_value="0x123"),
                mock.patch.object(dc, "_require_active_x11_window", return_value=0x123),
                mock.patch.object(dc, "_verify_point_in_x11_window"),
                mock.patch.object(dc, "_descendant_pids", return_value=[4242]),
                mock.patch.object(dc, "verify_image_clipboard_paste", side_effect=img_se, return_value={"image_chip_observed": True}),
                mock.patch.object(dc.time, "sleep", return_value=None),
            ):
                return dc.execute_text_and_image_clipboard(dict(_TEST_BINDING), Path(tmp))

        self.assertEqual(_run_case([(proc_id, defunct_node), (proc_id, fresh_node)])["status"], "passed")
        self.assertEqual(_run_case([(proc_id, defunct_node), CaseUnavailable("installed-app-composer-control-not-found")])["status"], "failed")
        self.assertEqual(_run_case([(proc_id, defunct_node), (proc_id, still_broken)])["status"], "failed")

        # Arm64 stale AT-SPI errors (domain or message) return None/"" instead of CaseFailed and trigger live refresh.
        class _DomainErr(RuntimeError):
            domain = "g-dbus-error-quark"
        stale_msg = RuntimeError('atspi_error: Object does not exist at path "/org/a11y/atspi/accessible/123" (1)')
        class _BadCount:
            @property
            def characterCount(self): raise stale_msg
        stale_arm64 = types.SimpleNamespace(
            name="What would you like to work on?", getRole=lambda: 79,
            queryComponent=mock.Mock(side_effect=stale_msg), queryText=mock.Mock(side_effect=stale_msg), getState=mock.Mock(side_effect=stale_msg),
        )
        ui_api = _UI(None)
        self.assertTrue(dc._is_stale_atspi_error(_DomainErr("gone")) and dc._is_stale_atspi_error(stale_msg))
        self.assertIsNone(dc._focus_composer(stale_arm64))
        self.assertIsNone(dc._focus_composer(types.SimpleNamespace(queryComponent=lambda: types.SimpleNamespace(grabFocus=mock.Mock(side_effect=_DomainErr("gone"))))))
        self.assertEqual(dc._read_atspi_text(stale_arm64), "")
        self.assertEqual(dc._read_atspi_text(types.SimpleNamespace(queryText=lambda: _BadCount())), "")
        self.assertEqual(dc._read_atspi_text(types.SimpleNamespace(queryText=lambda: types.SimpleNamespace(characterCount=5, getText=mock.Mock(side_effect=stale_msg)))), "")
        self.assertIsNone(dc._composer_center(ui_api, stale_arm64))
        self.assertIsNone(dc._composer_has_atspi_focus(ui_api, stale_arm64))
        # Pre-target_wid and post-target_wid (_focus_live/_center_live) both refresh cleanly.
        live_comp = types.SimpleNamespace(grabFocus=lambda: True, getExtents=lambda _c: types.SimpleNamespace(x=10, y=20, width=100, height=40))
        stale_after_text = _mk_node(lambda: _FakeText(staged["text"]))
        stale_after_text.queryComponent = mock.Mock(side_effect=[live_comp, live_comp, live_comp, live_comp, stale_msg, stale_msg])
        res_arm64 = _run_case(
            [(proc_id, stale_arm64), (proc_id, stale_after_text), (proc_id, fresh_node)],
            paste_se=lambda *_a, **kw: (kw["focus_callback"](), kw["geometry_callback"](), "0x123")[2],
            img_se=lambda _u, _e, _x, paste_fn: (paste_fn(), {"image_chip_observed": True})[1],
        )
        self.assertEqual(res_arm64["status"], "passed")


if __name__ == "__main__":
    unittest.main()

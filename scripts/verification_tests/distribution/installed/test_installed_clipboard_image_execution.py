"""Unit tests for installed X11 image clipboard paste verification."""
from __future__ import annotations

import hashlib
import struct
import types
import unittest
from unittest import mock

from linux_release.installed_cases import desktop_clipboard_image as img_clip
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


if __name__ == "__main__":
    unittest.main()

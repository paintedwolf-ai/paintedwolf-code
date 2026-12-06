"""Unit tests for generation-aware browser observer binding and non-blocking trash right-click."""
from __future__ import annotations

from pathlib import Path
import subprocess
import tempfile
import types
import unittest
from unittest import mock

from linux_release.campaign.runtime import file_identity
from linux_release.installed_cases import browser_boundary, workspace_trash
from linux_release.installed_cases.records import CaseUnavailable


class BrowserGenerationObserverTests(unittest.TestCase):
    def _make_sealed_install(self, root: Path, gen_id: str, *, gen_content: bytes | None = None):
        logical = root / "engine-root" / "browser" / "chrome-headless-shell"
        logical.parent.mkdir(parents=True, exist_ok=True)
        logical.write_bytes(b"#!/bin/sh\nexit 0\n")
        logical.chmod(0o755)
        logical_ident = file_identity(logical)
        logical_ident.pop("header", None)

        gen_bin = root / "generations" / gen_id / "engine-root" / "browser" / "chrome-headless-shell"
        gen_bin.parent.mkdir(parents=True, exist_ok=True)
        gen_bin.write_bytes(b"#!/bin/sh\nexit 0\n" if gen_content is None else gen_content)
        gen_bin.chmod(0o755)
        gen_ident = file_identity(gen_bin)
        gen_ident.pop("header", None)

        binding = {
            "install_root": str(root),
            "images": {str(logical): logical_ident},
        }
        return binding, logical_ident, gen_ident

    def test_expected_browser_image_uses_selected_generation_inode_when_digest_matches(self):
        gen_id = "a" * 64
        with tempfile.TemporaryDirectory() as tmp:
            binding, logical_ident, gen_ident = self._make_sealed_install(Path(tmp), gen_id)
            self.assertNotEqual(logical_ident["inode"], gen_ident["inode"])
            logical_result = browser_boundary._expected_browser_image(binding)
            gen_result = browser_boundary._expected_browser_image(binding, selected_generation_id=gen_id)

        self.assertEqual(logical_result, [logical_ident["device"], logical_ident["inode"], logical_ident["bytes"]])
        self.assertEqual(gen_result, [gen_ident["device"], gen_ident["inode"], gen_ident["bytes"]])

    def test_expected_browser_image_rejects_tampered_generation_binary(self):
        gen_id = "b" * 64
        with tempfile.TemporaryDirectory() as tmp:
            binding, _, _ = self._make_sealed_install(Path(tmp), gen_id, gen_content=b"#!/bin/sh\necho tampered\n")
            with self.assertRaisesRegex(ValueError, "differs from the sealed candidate image"):
                browser_boundary._expected_browser_image(binding, selected_generation_id=gen_id)

    def test_expected_browser_image_rejects_malformed_generation_id(self):
        with tempfile.TemporaryDirectory() as tmp:
            binding, _, _ = self._make_sealed_install(Path(tmp), "c" * 64)
            with self.assertRaisesRegex(ValueError, "malformed selected_generation_id"):
                browser_boundary._expected_browser_image(binding, selected_generation_id="../escape")


class WorkspaceTrashRightClickTests(unittest.TestCase):
    def _fake_ui_and_node(self):
        ext = types.SimpleNamespace(x=320, y=130, width=190, height=48)
        comp = types.SimpleNamespace(getExtents=lambda _coords: ext)
        node = types.SimpleNamespace(queryComponent=lambda: comp)
        ui = types.SimpleNamespace(api=types.SimpleNamespace(DESKTOP_COORDS=0))
        return ui, node

    def test_right_click_node_omits_blocking_sync_flag(self):
        ui, node = self._fake_ui_and_node()
        captured: list[list[str]] = []

        def fake_run(cmd, **_kwargs):
            captured.append(list(cmd))
            return types.SimpleNamespace(returncode=0, stderr=b"")

        with mock.patch.object(workspace_trash.subprocess, "run", side_effect=fake_run):
            info = workspace_trash._right_click_node({"DISPLAY": ":0"}, "/usr/bin/xdotool", ui, node)

        self.assertEqual(captured, [["/usr/bin/xdotool", "mousemove", "415", "154", "click", "3"]])
        self.assertNotIn("--sync", captured[0])
        self.assertEqual(info, {"x": 415, "y": 154, "width": 190, "height": 48})

    def test_right_click_node_converts_timeout_to_case_unavailable(self):
        ui, node = self._fake_ui_and_node()
        with mock.patch.object(
            workspace_trash.subprocess,
            "run",
            side_effect=subprocess.TimeoutExpired(["/usr/bin/xdotool"], 10),
        ):
            with self.assertRaisesRegex(CaseUnavailable, "xdotool-right-click-timed-out"):
                workspace_trash._right_click_node({"DISPLAY": ":0"}, "/usr/bin/xdotool", ui, node)


if __name__ == "__main__":
    unittest.main()

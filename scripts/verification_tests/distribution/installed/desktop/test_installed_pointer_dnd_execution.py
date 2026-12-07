"""Unit and negative-control tests for input/pointer-and-drag-drop installed driver."""
from __future__ import annotations

from contextlib import nullcontext
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_pointer_dnd as dpd
from linux_release.installed_cases.records import CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "deb-1.1.0-rc1-amd64", "kind": "deb", "arch": "x86_64", "version": "1.1.0-rc1"},
}


class _FakeApp:
    def __init__(
        self,
        *,
        health_before: int = 200,
        health_after: int = 200,
        capture_complete: bool = True,
        output_limit: bool = False,
    ):
        self._health_seq = iter([health_before, health_after])
        self.process = SimpleNamespace(pid=4200, poll=lambda: None)
        self.observations = {
            "session": {"display": ":93", "xdg_runtime_dir": "/run/user/1000"},
            "capture_complete": capture_complete,
            "output_limit": output_limit,
        }
        self.stopped = False

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def request(self, method: str, path: str) -> dict:
        if method == "GET" and path == "/health":
            return {"status": next(self._health_seq, 200)}
        raise AssertionError(f"unexpected request {method} {path}")

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class _FakeComposer:
    def __init__(self, *, name: str = "Message", role: int = 10, width: int = 400, text_fn=None):
        self.name = name
        self._role = role
        self._width = width
        self._text_fn = text_fn or (lambda: "")

    def getRole(self) -> int:
        return self._role

    def getState(self):
        return SimpleNamespace(contains=lambda s: s == 99)

    def queryComponent(self):
        return SimpleNamespace(
            getExtents=lambda coord: SimpleNamespace(x=100, y=500, width=self._width, height=40),
        )

    def queryText(self):
        fn = self._text_fn

        class _Txt:
            @property
            def characterCount(self) -> int:
                return len(fn())

            def getText(self, start: int, end: int) -> str:
                return fn()[start:end]

        return _Txt()


class _FakeDesktopUI:
    def __init__(self, app, nodes):
        self.app = app
        self.nodes = list(nodes)
        self.api = SimpleNamespace(
            ROLE_ENTRY=10,
            ROLE_TEXT=11,
            ROLE_DOCUMENT_TEXT=12,
            ROLE_PARAGRAPH=13,
            STATE_EDITABLE=99,
            DESKTOP_COORDS=0,
        )

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def visible(self, node) -> bool:
        return True

    def click(self, label: str) -> None:
        raise CaseUnavailable(f"absent-{label}")

    def windows(self, deadline: float):
        return [({"pid": 4242, "window_id": "0x555"}, "win")]

    def descendants(self, window, deadline: float):
        return list(self.nodes)


class PointerAndDragDropDriverTests(unittest.TestCase):
    def _run_case(
        self,
        *,
        app: _FakeApp | None = None,
        accept_click_input: bool = True,
        composer_width: int = 400,
        xdotool_path: str | None = "/usr/bin/xdotool",
        drag_error: Exception | None = None,
        drop_error: Exception | None = None,
    ) -> tuple[dict, dict]:
        app = app or _FakeApp()
        typed = {"text": ""}
        composer = _FakeComposer(width=composer_width, text_fn=lambda: typed["text"])

        def fake_click_type(x, y, marker, env, xdotool_bin, *, window_id=None, pids=None):
            if accept_click_input:
                typed["text"] = marker
            return window_id

        def fake_drag_wheel(x1, x2, y, env, xdotool_bin):
            if drag_error is not None:
                raise drag_error

        ticks = iter([0.0] * 10 + [10.0, 20.0])
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.object(dpd.shutil, "which", return_value=xdotool_path),
                mock.patch.object(dpd, "InstalledApp", return_value=app),
                mock.patch.object(dpd, "project_session", return_value=nullcontext((root, {"project_id": "local"}))),
                mock.patch.object(dpd, "drop_project_file", side_effect=drop_error, return_value={"file": "marker.md"}),
                mock.patch.object(dpd, "interactive_window", return_value={"window": "ok"}),
                mock.patch.object(dpd, "session_environment", return_value={"DISPLAY": ":93"}),
                mock.patch.object(dpd, "DesktopUI", side_effect=lambda a: _FakeDesktopUI(a, [composer])),
                mock.patch.object(dpd, "_pointer_click_and_type", side_effect=fake_click_type),
                mock.patch.object(dpd, "_pointer_drag_and_wheel", side_effect=fake_drag_wheel),
                mock.patch.object(dpd.time, "monotonic", side_effect=lambda: next(ticks, 100.0)),
                mock.patch.object(dpd.time, "sleep", return_value=None),
            ):
                res = dpd.execute_pointer_and_drag_drop(BINDING, root)
                doc = json.loads((root / "input" / "pointer-and-drag-drop" / "execution.json").read_text())
                return res, doc["observations"]

    def test_pointer_subassertions_require_external_drop(self):
        app = _FakeApp()
        res, obs = self._run_case(app=app)
        self.assertEqual(res["status"], "passed")
        self.assertIs(obs["pointer_click_marker_observed"], True)
        self.assertEqual(obs["sub_assertions"]["pointer_click_focus_and_input"]["status"], "passed")
        self.assertEqual(obs["sub_assertions"]["pointer_drag_and_wheel_stability"]["status"], "passed")
        self.assertEqual(obs["sub_assertions"]["external_xdnd_file_drop"]["status"], "passed")
        refused, failure = self._run_case(drop_error=CaseUnavailable("absent source"))
        self.assertEqual(refused["status"], "unverified")
        self.assertEqual(failure["reason"], "absent source")
        self.assertTrue(app.stopped)

    def test_broken_app_negative_controls_fail_closed(self):
        for label, kwargs in [
            ("pointer_click_ignored", {"accept_click_input": False}),
            ("zero_extents", {"composer_width": 0}),
            ("unhealthy_before", {"app": _FakeApp(health_before=500)}),
            ("unhealthy_after", {"app": _FakeApp(health_after=503)}),
            ("incomplete_capture", {"app": _FakeApp(capture_complete=False)}),
            ("output_limit", {"app": _FakeApp(output_limit=True)}),
        ]:
            with self.subTest(label=label):
                res, _ = self._run_case(**kwargs)
                self.assertEqual(res["status"], "failed")

    def test_missing_tools_returns_unverified(self):
        res, obs = self._run_case(xdotool_path=None)
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["reason"], "installed-desktop-pointer-tools-unavailable")

    def test_helpers_resolve_descendant_window_and_dispatch_xdotool(self):
        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp)
            for pid, comm, ppid in ((100, "pw-launch", 1), (200, "painted-wolf-code", 100)):
                (proc / str(pid)).mkdir()
                (proc / str(pid) / "stat").write_text(f"{pid} ({comm}) S {ppid} 1 1 0\n")
            self.assertEqual(dpd._descendant_pids([100], proc_root=proc), [100, 200])

        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(cmd)
            if cmd[1] == "search":
                return SimpleNamespace(returncode=0, stdout=b"0x777\n", stderr=b"")
            if cmd[1] == "windowactivate":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"no wm")
            return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

        with (
            mock.patch.object(dpd, "_descendant_pids", return_value=[100, 200]),
            mock.patch.object(dpd.subprocess, "run", side_effect=fake_run),
        ):
            wid = dpd._pointer_click_and_type(300, 520, "pw-ptr-1", {"DISPLAY": ":93"}, "/usr/bin/xdotool", pids=[100])
            dpd._pointer_drag_and_wheel(200, 400, 520, {"DISPLAY": ":93"}, "/usr/bin/xdotool")
        self.assertEqual(wid, "0x777")
        self.assertEqual(calls[-1][1], "mousemove")
        self.assertNotIn("--sync", calls[-1])
        self.assertIn("mousedown", calls[-1])
        self.assertIn("mouseup", calls[-1])

    def test_prelaunch_unavailable_and_wayland_guard_preserve_unverified(self):
        class _PreLaunchUnavailableApp:
            def __init__(self):
                # Mirrors real InstalledApp before launch(): process is None and capture_complete is absent.
                self.process = None
                self.observations = {}
                self.stopped = False

            def __enter__(self):
                raise CaseUnavailable("guest already has a running engine")

            def __exit__(self, *args):
                return False

            def stop(self) -> None:
                self.stopped = True

            def streams(self) -> dict[str, bytes]:
                return {"stdout": b"", "stderr": b""}

        app_pre = _PreLaunchUnavailableApp()
        res_pre, obs_pre = self._run_case(app=app_pre)
        self.assertEqual(res_pre["status"], "unverified")
        self.assertEqual(obs_pre["reason"], "guest already has a running engine")
        self.assertTrue(app_pre.stopped)

        app_wl = _FakeApp()
        app_wl.observations["session"] = {"Type": "wayland"}
        res_wl, obs_wl = self._run_case(app=app_wl)
        self.assertEqual(res_wl["status"], "unverified")
        self.assertEqual(obs_wl["reason"], "x11-pointer-driver-requires-x11-session")

    def test_desktop_dispatcher_routes_pointer_and_drag_drop(self):
        sentinel = {"status": "unverified", "id": "pointer-and-drag-drop"}
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(desktop, "execute_pointer_and_drag_drop", return_value=sentinel) as m:
                out = desktop.execute(BINDING, "input", "pointer-and-drag-drop", Path(tmp))
        self.assertEqual(out, sentinel)
        m.assert_called_once()


if __name__ == "__main__":
    unittest.main()

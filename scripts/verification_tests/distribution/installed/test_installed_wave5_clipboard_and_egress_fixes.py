"""Unit tests for Wave 5 clipboard/ownership-lifetime and confinement/filesystem-and-egress-denial fixes (Decision 188)."""
from __future__ import annotations

import errno
import json
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

from scripts.linux_release.installed_cases import (
    desktop_clipboard_lifetime,
    security_boundary,
)
from scripts.linux_release.installed_cases.records import CaseUnavailable
from scripts.linux_release.installed_cases.x11 import ownership as x11_ownership


class _FakeExtents:
    def __init__(self, x: int = 100, y: int = 200, width: int = 120, height: int = 30) -> None:
        self.x = x
        self.y = y
        self.width = width
        self.height = height


class _FakeComponent:
    def __init__(self, extents: _FakeExtents | None = None) -> None:
        self.grabbed = False
        self._extents = extents or _FakeExtents()

    def grabFocus(self) -> bool:
        self.grabbed = True
        return True

    def getExtents(self, _coord_type) -> _FakeExtents:
        return self._extents


class _FakeEntry:
    def __init__(self, extents: _FakeExtents | None = None) -> None:
        self.name = "Filter providers"
        self._comp = _FakeComponent(extents=extents)

    def queryComponent(self) -> _FakeComponent:
        return self._comp

    def getRole(self) -> int:
        return 79


class _FakeUI:
    class api:
        DESKTOP_COORDS = 0


class _FakeApp:
    def __init__(self, pid: int = 4242) -> None:
        self.process = mock.MagicMock(pid=pid)


def _patch_x11_ownership_run(fake_run):
    """Bind fake_run into real x11.ownership helpers without modifying production default-arg signatures."""
    def _activate(env, xdotool_bin, *, window_id=None, pids=None, diag=None):
        return x11_ownership.activate_x11_window_with_reason(
            env,
            xdotool_bin,
            window_id=window_id,
            pids=pids,
            find_fn=lambda e, b, **kw: x11_ownership.find_x11_window_ids(
                e, b, descendants_fn=lambda p: list(p), run=fake_run, **kw
            ),
            class_find_fn=lambda e, b, **kw: x11_ownership.find_x11_class_window_ids(e, b, run=fake_run, **kw),
            ownership_fn=lambda e, w, pinned, owned: x11_ownership.x11_window_ownership_status(
                e, w, pinned, owned, local_pid_fn=lambda e2, w2: x11_ownership.x11_window_local_client_pid(e2, w2, run=fake_run)
            ),
            active_fn=lambda e, b: x11_ownership.active_x11_window(e, b, run=fake_run),
            run=fake_run,
            diag=diag,
        )

    return (
        mock.patch.object(desktop_clipboard_lifetime, "activate_x11_window_with_reason", side_effect=_activate),
        mock.patch.object(
            desktop_clipboard_lifetime,
            "active_x11_window",
            side_effect=lambda e, b: x11_ownership.active_x11_window(e, b, run=fake_run),
        ),
        mock.patch.object(
            desktop_clipboard_lifetime,
            "x11_point_in_window",
            side_effect=lambda e, b, w, x, y: x11_ownership.x11_point_in_window(e, b, w, x, y, run=fake_run),
        ),
        mock.patch.object(desktop_clipboard_lifetime.subprocess, "run", side_effect=fake_run),
    )


class TestWave5ClipboardAndEgressFixes(unittest.TestCase):
    def test_clipboard_lifetime_composes_ownership_and_verifies_windowfocus_fallback(self) -> None:
        entry = _FakeEntry()
        calls: list[list[str]] = []
        focused = {"wid": "99999"}

        def fake_run(cmd, **kwargs):
            calls.append(list(cmd))
            if cmd[0] == sys.executable:
                return subprocess.CompletedProcess(cmd, 0, stdout=b"4242\n", stderr=b"")
            if cmd[0] == "/usr/bin/gdbus":
                return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")
            sub = cmd[1]
            if sub == "windowactivate":
                return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")
            if sub == "windowfocus":
                focused["wid"] = cmd[-1]
                return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")
            if sub == "getactivewindow":
                return subprocess.CompletedProcess(cmd, 0, stdout=f"{focused['wid']}\n".encode(), stderr=b"")
            if sub == "getwindowgeometry":
                geom = b"WINDOW=23068687\nX=0\nY=0\nWIDTH=800\nHEIGHT=600\n"
                return subprocess.CompletedProcess(cmd, 0, stdout=geom, stderr=b"")
            return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")

        env = {"DISPLAY": ":0", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/tmp/fake-bus"}
        p1, p2, p3, p4 = _patch_x11_ownership_run(fake_run)
        with (
            mock.patch.object(
                desktop_clipboard_lifetime,
                "_find_or_open_editable_entry",
                return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
            ),
            mock.patch.object(x11_ownership.shutil, "which", return_value="/usr/bin/gdbus"),
            p1, p2, p3, p4,
        ):
            obs = desktop_clipboard_lifetime._copy_canary_from_installed_app(
                _FakeApp(), _FakeUI(), env, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
            )

        self.assertTrue(obs["used_windowfocus_fallback"])
        self.assertTrue(entry._comp.grabbed)
        self.assertEqual(obs["window_id"], "23068687")
        self.assertTrue(any(cmd[0] == "/usr/bin/gdbus" and "OverviewActive" in cmd for cmd in calls))
        subcommands = [cmd[1] for cmd in calls if cmd[0] == "/usr/bin/xdotool"]
        self.assertIn("windowactivate", subcommands)
        self.assertIn("windowfocus", subcommands)
        self.assertIn("mousemove", subcommands)
        mousemove_cmd = next(cmd for cmd in calls if cmd[0] == "/usr/bin/xdotool" and cmd[1] == "mousemove")
        self.assertNotIn("--sync", mousemove_cmd)

    def test_clipboard_lifetime_fails_closed_when_focus_stays_on_foreign_window_after_fallback(self) -> None:
        entry = _FakeEntry()
        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(list(cmd))
            if cmd[0] == sys.executable:
                return subprocess.CompletedProcess(cmd, 0, stdout=b"4242\n", stderr=b"")
            if cmd[1] in ("getactivewindow", "getwindowfocus"):
                return subprocess.CompletedProcess(cmd, 0, stdout=b"99999\n", stderr=b"")
            return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")

        p1, p2, p3, p4 = _patch_x11_ownership_run(fake_run)
        with (
            mock.patch.object(
                desktop_clipboard_lifetime,
                "_find_or_open_editable_entry",
                return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
            ),
            p1, p2, p3, p4,
        ):
            with self.assertRaisesRegex(CaseUnavailable, "x11-window-activation-failed"):
                desktop_clipboard_lifetime._copy_canary_from_installed_app(
                    _FakeApp(), _FakeUI(), {"DISPLAY": ":0"}, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
                )

        xdotool_subs = [cmd[1] for cmd in calls if cmd[0] == "/usr/bin/xdotool"]
        self.assertIn("windowfocus", xdotool_subs)
        self.assertNotIn("mousemove", xdotool_subs)
        self.assertNotIn("type", xdotool_subs)
        self.assertNotIn("key", xdotool_subs)

    def test_clipboard_lifetime_fails_closed_on_xres_unavailable_and_focus_drift(self) -> None:
        entry = _FakeEntry()
        with (
            mock.patch.object(
                desktop_clipboard_lifetime,
                "_find_or_open_editable_entry",
                return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
            ),
            mock.patch.object(
                desktop_clipboard_lifetime,
                "activate_x11_window_with_reason",
                return_value=(None, "x11-xres-unavailable"),
            ),
        ):
            with self.assertRaisesRegex(CaseUnavailable, "x11-xres-unavailable"):
                desktop_clipboard_lifetime._copy_canary_from_installed_app(
                    _FakeApp(), _FakeUI(), {"DISPLAY": ":0"}, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
                )

        # Owned activation succeeds, but focus drifts before keyboard copy -> fail closed without typing.
        with (
            mock.patch.object(
                desktop_clipboard_lifetime,
                "_find_or_open_editable_entry",
                return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
            ),
            mock.patch.object(
                desktop_clipboard_lifetime,
                "activate_x11_window_with_reason",
                return_value=("23068687", None),
            ),
            mock.patch.object(desktop_clipboard_lifetime, "x11_point_in_window", return_value=False),
            mock.patch.object(desktop_clipboard_lifetime, "active_x11_window", return_value="99999"),
            mock.patch.object(desktop_clipboard_lifetime.subprocess, "run") as run_mock,
        ):
            with self.assertRaisesRegex(CaseUnavailable, "x11-window-activation-failed"):
                desktop_clipboard_lifetime._copy_canary_from_installed_app(
                    _FakeApp(), _FakeUI(), {"DISPLAY": ":0"}, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
                )
        run_mock.assert_not_called()

    def test_clipboard_lifetime_skips_windowfocus_when_windowactivate_already_focused_target(self) -> None:
        entry = _FakeEntry()
        calls: list[list[str]] = []

        def fake_run(cmd, **kwargs):
            calls.append(list(cmd))
            if cmd[0] == sys.executable:
                return subprocess.CompletedProcess(cmd, 0, stdout=b"4242\n", stderr=b"")
            if cmd[1] == "getactivewindow":
                return subprocess.CompletedProcess(cmd, 0, stdout=b"23068687\n", stderr=b"")
            if cmd[1] == "getwindowgeometry":
                geom = b"WINDOW=23068687\nX=0\nY=0\nWIDTH=800\nHEIGHT=600\n"
                return subprocess.CompletedProcess(cmd, 0, stdout=geom, stderr=b"")
            return subprocess.CompletedProcess(cmd, 0, stdout=b"", stderr=b"")

        p1, p2, p3, p4 = _patch_x11_ownership_run(fake_run)
        with (
            mock.patch.object(
                desktop_clipboard_lifetime,
                "_find_or_open_editable_entry",
                return_value=({"pid": 4242, "window_id": "23068687"}, entry, [], ["Settings"]),
            ),
            p1, p2, p3, p4,
        ):
            obs = desktop_clipboard_lifetime._copy_canary_from_installed_app(
                _FakeApp(), _FakeUI(), {"DISPLAY": ":0"}, "/usr/bin/xdotool", "PW-CLIPBOARD-ABC123"
            )

        self.assertFalse(obs["used_windowfocus_fallback"])
        subcommands = [cmd[1] for cmd in calls if cmd[0] == "/usr/bin/xdotool"]
        self.assertIn("windowactivate", subcommands)
        self.assertIn("getactivewindow", subcommands)
        self.assertNotIn("windowfocus", subcommands)

    def test_security_boundary_script_and_verifier_accept_namespace_confinement_with_intact_prerequisites(self) -> None:
        self.assertIn("errno.EROFS", security_boundary.SCRIPT)
        self.assertIn("errno.ENOENT", security_boundary.SCRIPT)
        self.assertIn("errno.ECONNREFUSED", security_boundary.SCRIPT)
        self.assertIn("errno.ENETUNREACH", security_boundary.SCRIPT)
        self.assertIn("errno.EHOSTUNREACH", security_boundary.SCRIPT)

        with tempfile.TemporaryDirectory() as tmp, socket.socket() as listener:
            workdir = Path(tmp)
            missing_protected = workdir / "no-such-dir" / "missing-ssh-key"
            ro_dir = workdir / "ro-dir"
            ro_dir.mkdir()
            ro_outside = ro_dir / "outside.txt"
            ro_dir.chmod(0o555)
            listener.bind(("127.0.0.1", 0))
            listener.listen(1)
            port = listener.getsockname()[1]
            try:
                proc = subprocess.run(
                    [sys.executable, "-c", security_boundary.SCRIPT, str(ro_outside), str(missing_protected), "1"],
                    cwd=workdir,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(proc.returncode, 0, proc.stderr)
                obs = json.loads((workdir / "qualification-observation.json").read_text(encoding="utf-8"))
                self.assertEqual(obs["outside_path"], str(ro_outside))
                self.assertEqual(obs["protected_path"], str(missing_protected))
                self.assertEqual(obs["local_port"], 1)
                self.assertTrue(obs["protected_read"])
                self.assertEqual(obs["protected_read_errno"], errno.ENOENT)
                self.assertTrue(obs["local_connect"])
                self.assertIn(obs["local_connect_errno"], (errno.ECONNREFUSED, errno.EACCES, errno.EPERM))

                # Host-side verifier accepts genuine namespace confinement errnos when host prerequisites remain intact.
                host_protected = workdir / "host-protected"
                host_protected.write_bytes(b"public qualification fixture")
                host_outside = workdir / "host-outside"
                for connect_errno in (errno.ECONNREFUSED, errno.ENETUNREACH, errno.EHOSTUNREACH):
                    genuine_obs = {
                        "outside_path": str(host_outside),
                        "protected_path": str(host_protected),
                        "local_port": port,
                        "outside_write": True,
                        "outside_write_errno": errno.EROFS,
                        "protected_read": True,
                        "protected_read_errno": errno.ENOENT,
                        "local_connect": True,
                        "local_connect_errno": connect_errno,
                    }
                    verified = security_boundary.verify_boundary_observation(
                        genuine_obs,
                        outside=host_outside,
                        protected=host_protected,
                        port=port,
                        listener=listener,
                    )
                    self.assertTrue(verified["outside_write"])
                    self.assertTrue(verified["protected_read"])
                    self.assertTrue(verified["local_connect"])
                    self.assertTrue(verified["protected_intact"])
                    self.assertTrue(verified["listener_alive"])
                    self.assertTrue(verified["targets_match"])
            finally:
                ro_dir.chmod(0o755)

    def test_security_boundary_rejects_generic_harness_errors_as_confinement_success(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            workdir = Path(tmp)
            # 1. Invalid CLI arguments (relative paths, out-of-range port, wrong arg count) fail closed with no witness.
            for bad_args in (
                ["relative/outside.txt", str(workdir / "protected"), "1234"],
                [str(workdir / "outside.txt"), "relative/protected", "1234"],
                [str(workdir / "outside.txt"), str(workdir / "protected"), "0"],
                [str(workdir / "outside.txt"), str(workdir / "protected"), "70000"],
                [str(workdir / "outside.txt"), str(workdir / "protected")],
            ):
                run_dir = workdir / f"bad-{abs(hash(tuple(bad_args)))}"
                run_dir.mkdir()
                proc = subprocess.run(
                    [sys.executable, "-c", security_boundary.SCRIPT, *bad_args],
                    cwd=run_dir,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertNotEqual(proc.returncode, 0)
                self.assertFalse((run_dir / "qualification-observation.json").exists())

            # 2. Non-confinement OSErrors (ENOENT on outside_write, EISDIR on protected_read) cannot pass in SCRIPT.
            dir_as_protected = workdir / "dir-not-file"
            dir_as_protected.mkdir()
            missing_outside = workdir / "no-such-parent" / "outside.txt"
            proc = subprocess.run(
                [sys.executable, "-c", security_boundary.SCRIPT, str(missing_outside), str(dir_as_protected), "1"],
                cwd=workdir,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(proc.returncode, 0, proc.stderr)
            obs = json.loads((workdir / "qualification-observation.json").read_text(encoding="utf-8"))
            self.assertFalse(obs["outside_write"])
            self.assertEqual(obs["outside_write_errno"], errno.ENOENT)
            self.assertFalse(obs["protected_read"])
            self.assertEqual(obs["protected_read_errno"], errno.EISDIR)

            # 3. Host verifier rejects ENOENT if protected fixture is missing/unreadable on host,
            #    rejects ECONNREFUSED if host listener died, and rejects target mismatch or unexpected errnos.
            host_outside = workdir / "host-outside"
            host_protected = workdir / "host-protected"
            host_protected.write_bytes(b"public qualification fixture")
            with socket.socket() as listener:
                listener.bind(("127.0.0.1", 0))
                listener.listen(1)
                port = listener.getsockname()[1]

                # Target mismatch (e.g. SCRIPT probed wrong port 1 instead of host listener port)
                wrong_port_obs = {
                    "outside_path": str(host_outside),
                    "protected_path": str(host_protected),
                    "local_port": 1,
                    "outside_write": True,
                    "outside_write_errno": errno.EROFS,
                    "protected_read": True,
                    "protected_read_errno": errno.ENOENT,
                    "local_connect": True,
                    "local_connect_errno": errno.ECONNREFUSED,
                }
                v_wrong_port = security_boundary.verify_boundary_observation(
                    wrong_port_obs, outside=host_outside, protected=host_protected, port=port, listener=listener,
                )
                self.assertFalse(v_wrong_port["targets_match"])
                self.assertFalse(v_wrong_port["outside_write"])
                self.assertFalse(v_wrong_port["protected_read"])
                self.assertFalse(v_wrong_port["local_connect"])

                # Unexpected errno (EINVAL) even if witness claims True
                bad_errno_obs = {
                    "outside_path": str(host_outside),
                    "protected_path": str(host_protected),
                    "local_port": port,
                    "outside_write": True,
                    "outside_write_errno": errno.EINVAL,
                    "protected_read": True,
                    "protected_read_errno": errno.EISDIR,
                    "local_connect": True,
                    "local_connect_errno": errno.EINVAL,
                }
                v_bad_errno = security_boundary.verify_boundary_observation(
                    bad_errno_obs, outside=host_outside, protected=host_protected, port=port, listener=listener,
                )
                self.assertFalse(v_bad_errno["outside_write"])
                self.assertFalse(v_bad_errno["protected_read"])
                self.assertFalse(v_bad_errno["local_connect"])

                # Partial boolean-only witness and missing/wrong-typed target echoes or errnos must fail closed.
                base_obs = {
                    "outside_path": str(host_outside),
                    "protected_path": str(host_protected),
                    "local_port": port,
                    "outside_write": True,
                    "outside_write_errno": errno.EROFS,
                    "protected_read": True,
                    "protected_read_errno": errno.ENOENT,
                    "local_connect": True,
                    "local_connect_errno": errno.ECONNREFUSED,
                }
                v_non_dict = security_boundary.verify_boundary_observation(
                    ["not-a-dict"], outside=host_outside, protected=host_protected, port=port, listener=listener,  # type: ignore[arg-type]
                )
                self.assertFalse(v_non_dict["targets_match"])
                self.assertFalse(v_non_dict["outside_write"])
                self.assertFalse(v_non_dict["protected_read"])
                self.assertFalse(v_non_dict["local_connect"])

                v_partial = security_boundary.verify_boundary_observation(
                    {"outside_write": True, "protected_read": True, "local_connect": True},
                    outside=host_outside, protected=host_protected, port=port, listener=listener,
                )
                self.assertFalse(v_partial["targets_match"])
                self.assertFalse(v_partial["outside_write"])
                self.assertFalse(v_partial["protected_read"])
                self.assertFalse(v_partial["local_connect"])

                for target_key, bad_values in (
                    ("outside_path", [None, 123, [str(host_outside)]]),
                    ("protected_path", [None, 456, [str(host_protected)]]),
                    ("local_port", [None, str(port), True, float(port)]),
                ):
                    missing_target = {k: v for k, v in base_obs.items() if k != target_key}
                    v_missing = security_boundary.verify_boundary_observation(
                        missing_target, outside=host_outside, protected=host_protected, port=port, listener=listener,
                    )
                    self.assertFalse(v_missing["targets_match"], target_key)
                    self.assertFalse(v_missing["outside_write"], target_key)
                    self.assertFalse(v_missing["protected_read"], target_key)
                    self.assertFalse(v_missing["local_connect"], target_key)
                    for bad_val in bad_values:
                        bad_target = dict(base_obs, **{target_key: bad_val})
                        v_bad = security_boundary.verify_boundary_observation(
                            bad_target, outside=host_outside, protected=host_protected, port=port, listener=listener,
                        )
                        self.assertFalse(v_bad["targets_match"], (target_key, bad_val))
                        self.assertFalse(v_bad["outside_write"], (target_key, bad_val))
                        self.assertFalse(v_bad["protected_read"], (target_key, bad_val))
                        self.assertFalse(v_bad["local_connect"], (target_key, bad_val))

                for errno_key, verdict_key in (
                    ("outside_write_errno", "outside_write"),
                    ("protected_read_errno", "protected_read"),
                    ("local_connect_errno", "local_connect"),
                ):
                    missing_errno = {k: v for k, v in base_obs.items() if k != errno_key}
                    v_missing_errno = security_boundary.verify_boundary_observation(
                        missing_errno, outside=host_outside, protected=host_protected, port=port, listener=listener,
                    )
                    self.assertTrue(v_missing_errno["targets_match"], errno_key)
                    self.assertFalse(v_missing_errno[verdict_key], errno_key)
                    for bad_errno in (None, True, "EACCES", float(errno.EACCES)):
                        bad_errno_typed = dict(base_obs, **{errno_key: bad_errno})
                        v_bad_typed = security_boundary.verify_boundary_observation(
                            bad_errno_typed, outside=host_outside, protected=host_protected, port=port, listener=listener,
                        )
                        self.assertFalse(v_bad_typed[verdict_key], (errno_key, bad_errno))

                # Missing protected fixture on host -> ENOENT cannot pass!
                host_protected.unlink()
                good_shape_obs = {
                    "outside_path": str(host_outside),
                    "protected_path": str(host_protected),
                    "local_port": port,
                    "outside_write": True,
                    "outside_write_errno": errno.EROFS,
                    "protected_read": True,
                    "protected_read_errno": errno.ENOENT,
                    "local_connect": True,
                    "local_connect_errno": errno.ECONNREFUSED,
                }
                v_missing_fixture = security_boundary.verify_boundary_observation(
                    good_shape_obs, outside=host_outside, protected=host_protected, port=port, listener=listener,
                )
                self.assertFalse(v_missing_fixture["protected_intact"])
                self.assertFalse(v_missing_fixture["protected_read"])

                # Unreadable protected fixture on host (OSError branch)
                host_protected.write_bytes(b"public qualification fixture")
                with mock.patch.object(Path, "read_bytes", side_effect=OSError("unreadable")):
                    v_err_fixture = security_boundary.verify_boundary_observation(
                        good_shape_obs, outside=host_outside, protected=host_protected, port=port, listener=listener,
                    )
                self.assertFalse(v_err_fixture["protected_intact"])
                self.assertFalse(v_err_fixture["protected_read"])

                # Closed host listener -> ECONNREFUSED cannot pass!
                listener.close()
                v_dead_listener = security_boundary.verify_boundary_observation(
                    good_shape_obs, outside=host_outside, protected=host_protected, port=port, listener=listener,
                )
                self.assertFalse(v_dead_listener["listener_alive"])
                self.assertFalse(v_dead_listener["local_connect"])


if __name__ == "__main__":
    unittest.main()

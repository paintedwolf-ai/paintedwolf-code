"""Unit and negative-control tests for files/same-and-cross-volume-trash protected-GUI driver."""
from __future__ import annotations

import json
import os
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import workspace, workspace_trash as wt
from linux_release.installed_cases.records import CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "deb-1.1.0-rc1-amd64", "kind": "deb", "arch": "x86_64", "version": "1.1.0-rc1"},
}


class _FakeApp:
    def __init__(self, *, health_status: int = 200, post_health: int | None = None, capture_complete: bool = True, output_limit: bool = False):
        self.health_status = health_status
        self.post_health = health_status if post_health is None else post_health
        self.health_calls = 0
        self.process = SimpleNamespace(pid=5100, poll=lambda: None)
        self.observations = {
            "session": {"display": ":96"},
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
            self.health_calls += 1
            return {"status": self.health_status if self.health_calls == 1 else self.post_health}
        raise AssertionError(f"unexpected request {method} {path}")

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"stdout": b"", "stderr": b""}


class _FakeNode:
    def __init__(self, name: str, role: int, *, on_action=None, action_ok: bool = True, extents=(100, 200, 120, 32)):
        self.name = name
        self._role = role
        self._on_action = on_action
        self._action_ok = action_ok
        self._extents = extents

    def getRole(self) -> int:
        return self._role

    def queryAction(self):
        node = self

        class _Act:
            nActions = 1

            def doAction(self, idx: int) -> bool:
                if node._on_action is not None:
                    node._on_action()
                return node._action_ok

        return _Act()

    def queryComponent(self):
        x, y, w, h = self._extents

        class _Comp:
            def getExtents(self, coords: int):
                return SimpleNamespace(x=x, y=y, width=w, height=h)

        return _Comp()


class _FakeDesktopUI:
    def __init__(self, app, nodes_fn):
        self.app = app
        self._nodes_fn = nodes_fn
        self.api = SimpleNamespace(
            DESKTOP_COORDS=0,
            ROLE_PUSH_BUTTON=11,
            ROLE_TOGGLE_BUTTON=12,
            ROLE_PAGE_TAB=13,
            ROLE_TREE_ITEM=14,
            ROLE_LIST_ITEM=15,
            ROLE_TABLE_CELL=16,
            ROLE_MENU_ITEM=17,
        )

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def visible(self, node) -> bool:
        return True

    def windows(self, deadline: float):
        return [({"pid": 5101}, "win")]

    def descendants(self, window, deadline: float):
        return list(self._nodes_fn())


class WorkspaceTrashDriverTests(unittest.TestCase):
    def _run_trash(
        self,
        *,
        app: _FakeApp,
        mode: str = "valid_trash",
        xdotool_path: str | None = "/usr/bin/xdotool",
        pw_open_rc: int = 0,
        has_file_node: bool = True,
        confirm_action_ok: bool = True,
    ) -> tuple[dict, dict, Path]:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            xdg_data = root / "xdg-data"
            xdg_data.mkdir()
            state = {"files_open": False, "ctx_open": False, "dialog_open": False}
            canary_holder: list[Path] = []

            orig_create = wt._create_trash_fixture

            def capture_create(r: Path) -> Path:
                p = orig_create(r)
                canary_holder.append(p)
                return p

            def on_confirm():
                if not confirm_action_ok:
                    return
                canary = canary_holder[0]
                if mode == "never_removed":
                    return
                payload = canary.read_bytes()
                canary.unlink()
                if mode == "permanent_unlink":
                    return
                trash_files = xdg_data / "Trash" / "files"
                trash_info = xdg_data / "Trash" / "info"
                trash_files.mkdir(parents=True, exist_ok=True)
                trash_info.mkdir(parents=True, exist_ok=True)
                entry_id = "c31fda82-0966-45b9-aa28-d34982b7d7b7"
                if mode == "corrupt_payload":
                    (trash_files / entry_id).write_bytes(b"corrupted")
                else:
                    (trash_files / entry_id).write_bytes(payload)
                if mode != "missing_trashinfo":
                    (trash_info / f"{entry_id}.trashinfo").write_text(
                        f"[Trash Info]\nPath={canary}\nDeletionDate=2026-12-05T17:20:30\n",
                        encoding="utf-8",
                    )

            def get_nodes():
                nodes = [
                    _FakeNode("Files", 11, on_action=lambda: state.__setitem__("files_open", True)),
                ]
                if state["files_open"] and has_file_node:
                    nodes.append(_FakeNode(wt.CANARY_NAME, 11))
                if state["ctx_open"]:
                    nodes.append(
                        _FakeNode(
                            "Move to trash",
                            17,
                            on_action=lambda: state.update({"ctx_open": False, "dialog_open": True}),
                        )
                    )
                if state["dialog_open"]:
                    nodes.append(
                        _FakeNode("Move to trash", 11, on_action=on_confirm, action_ok=confirm_action_ok)
                    )
                return nodes

            def fake_right_click(env, xdotool_bin, ui, node, *, identity=None):
                state["ctx_open"] = True
                return {"x": 160, "y": 216, "width": 120, "height": 32, "window_id": "12345"}

            tick_val = [0.0]

            def fast_monotonic() -> float:
                tick_val[0] += 0.6
                return tick_val[0]

            with (
                mock.patch.object(wt.shutil, "which", return_value=xdotool_path),
                mock.patch.object(wt, "_create_trash_fixture", side_effect=capture_create),
                mock.patch.object(wt, "InstalledApp", return_value=app),
                mock.patch.object(wt, "interactive_window", return_value={"window": "ok"}),
                mock.patch.object(
                    wt,
                    "session_environment",
                    return_value={"DISPLAY": ":96", "XDG_DATA_HOME": str(xdg_data), "HOME": str(root)},
                ),
                mock.patch.object(
                    wt,
                    "run",
                    return_value={
                        "exit_code": pw_open_rc,
                        "timed_out": False,
                        "output_limit": False,
                        "stdout": b"Confirm the new project in Painted Wolf Code.\n",
                        "stderr": b"",
                    },
                ),
                mock.patch.object(wt, "DesktopUI", side_effect=lambda a: _FakeDesktopUI(a, get_nodes)),
                mock.patch.object(wt, "_right_click_node", side_effect=fake_right_click),
                mock.patch.object(
                    wt,
                    "_CrossVolumeMount",
                    side_effect=lambda *_a, **_kw: mock.MagicMock(
                        residual_mount=None,
                        __enter__=mock.MagicMock(side_effect=CaseUnavailable("cross-volume-mount-fixture-unavailable")),
                        __exit__=mock.MagicMock(return_value=False),
                    ),
                ),
                mock.patch.object(wt.time, "monotonic", side_effect=fast_monotonic),
                mock.patch.object(wt.time, "sleep", return_value=None),
            ):
                res = wt.execute_same_and_cross_volume_trash(BINDING, root)
                doc = json.loads((root / "files" / "same-and-cross-volume-trash" / "execution.json").read_text())
                return res, doc["observations"], xdg_data

    def test_same_volume_trash_passes_sub_assertion_and_honestly_marks_cross_volume_unverified(self):
        app = _FakeApp()
        res, obs, _ = self._run_trash(app=app, mode="valid_trash")
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["reason"], "cross-volume-mount-fixture-unavailable")
        self.assertEqual(obs["sub_assertions"]["installed_app_launch_and_health"], "passed")
        self.assertEqual(obs["sub_assertions"]["same_volume_trash"], "passed")
        self.assertIn("unverified", obs["sub_assertions"]["cross_volume_trash"])
        self.assertTrue(obs["canary_removed_from_project"])
        self.assertEqual(obs["trashed_entry"]["entry_id"], "c31fda82-0966-45b9-aa28-d34982b7d7b7")
        self.assertTrue(app.stopped)

    def test_broken_app_negative_controls_fail_closed(self):
        cases = [
            ("permanent_unlink_instead_of_trash", {"mode": "permanent_unlink"}, "unlinked file or omitted valid XDG Trash"),
            ("missing_trashinfo_metadata", {"mode": "missing_trashinfo"}, "unlinked file or omitted valid XDG Trash"),
            ("corrupted_trashed_payload", {"mode": "corrupt_payload"}, "unlinked file or omitted valid XDG Trash"),
            ("file_never_removed", {"mode": "never_removed"}, "did not remove file"),
            ("confirm_button_refuses_action", {"confirm_action_ok": False}, "refused AT-SPI doAction(0)"),
            ("pw_open_fails", {"pw_open_rc": 1}, "refused the owned trash fixture project"),
            ("unhealthy_engine", {"app": _FakeApp(health_status=500)}, "/health returned 500"),
            ("post_trash_unhealthy_engine", {"app": _FakeApp(health_status=200, post_health=503)}, "unhealthy after Move to trash: 503"),
            ("incomplete_capture", {"app": _FakeApp(capture_complete=False)}, "capture"),
        ]
        for label, kwargs, expected_reason in cases:
            with self.subTest(label=label):
                app = kwargs.pop("app", _FakeApp())
                res, obs, _ = self._run_trash(app=app, **kwargs)
                self.assertEqual(res["status"], "failed")
                self.assertIn(expected_reason, obs.get("reason", ""), (label, obs))

    def test_missing_xdotool_or_file_node_returns_unverified(self):
        res, obs, _ = self._run_trash(app=_FakeApp(), xdotool_path=None)
        self.assertEqual(res["status"], "unverified")
        self.assertEqual(obs["reason"], "xdotool-unavailable")

        res2, obs2, _ = self._run_trash(app=_FakeApp(), has_file_node=False)
        self.assertEqual(res2["status"], "unverified")
        self.assertIn("installed-trash-control-not-found", obs2["reason"])

    def test_trashinfo_parser_and_right_click_helpers(self):
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp)
            good = p / "a.trashinfo"
            good.write_text("[Trash Info]\nPath=/tmp/my%20file.txt\nDeletionDate=2026-12-05T17:20:30\n", encoding="utf-8")
            self.assertEqual(
                wt._parse_trashinfo(good),
                {"path": "/tmp/my file.txt", "deletion_date": "2026-12-05T17:20:30"},
            )
            bad = p / "b.trashinfo"
            bad.write_text("[Other]\nPath=/tmp/x\n", encoding="utf-8")
            self.assertIsNone(wt._parse_trashinfo(bad))
            bad_date = p / "c.trashinfo"
            bad_date.write_text("[Trash Info]\nPath=/tmp/x\nDeletionDate=not-a-date\n", encoding="utf-8")
            self.assertIsNone(wt._parse_trashinfo(bad_date))
            self.assertEqual(wt._resolve_trash_root({"XDG_DATA_HOME": str(p)}), p / "Trash")
            self.assertEqual(wt._resolve_trash_root({"HOME": str(p)}), p / ".local" / "share" / "Trash")

        fake_ui = SimpleNamespace(api=SimpleNamespace(DESKTOP_COORDS=0), app=_FakeApp())
        node_ok = _FakeNode("f", 11, extents=(10, 20, 40, 20))
        with (
            mock.patch.object(wt, "activate_x11_window_with_reason", return_value=("0xabc", None)),
            mock.patch.object(wt, "x11_point_in_window", return_value=True),
            mock.patch.object(wt, "active_x11_window", return_value="0xabc"),
            mock.patch.object(
                wt.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=0, stdout=b"", stderr=b""),
            ) as run_mock,
        ):
            coords = wt._right_click_node(
                {"DISPLAY": ":96"}, "/usr/bin/xdotool", fake_ui, node_ok, identity={"pid": 5101}
            )
            self.assertEqual(coords, {"x": 30, "y": 30, "width": 40, "height": 20, "window_id": "0xabc"})
            cmd = run_mock.call_args[0][0]
            self.assertNotIn("--sync", cmd)
            self.assertEqual(cmd, ["/usr/bin/xdotool", "mousemove", "30", "30", "click", "3"])

        with self.assertRaises(CaseUnavailable):
            wt._right_click_node({}, "/usr/bin/xdotool", fake_ui, node_ok)

        with mock.patch.object(wt, "activate_x11_window_with_reason", return_value=(None, "x11-xres-unavailable")):
            with self.assertRaises(CaseUnavailable):
                wt._right_click_node({"DISPLAY": ":96"}, "/usr/bin/xdotool", fake_ui, node_ok)

        with (
            mock.patch.object(wt, "activate_x11_window_with_reason", return_value=("0xabc", None)),
            mock.patch.object(wt, "x11_point_in_window", return_value=False),
        ):
            with self.assertRaises(CaseUnavailable):
                wt._right_click_node({"DISPLAY": ":96"}, "/usr/bin/xdotool", fake_ui, node_ok)

        with (
            mock.patch.object(wt, "activate_x11_window_with_reason", return_value=("0xabc", None)),
            mock.patch.object(wt, "x11_point_in_window", return_value=True),
            mock.patch.object(wt, "active_x11_window", return_value="0xdef"),
        ):
            with self.assertRaises(CaseUnavailable):
                wt._right_click_node({"DISPLAY": ":96"}, "/usr/bin/xdotool", fake_ui, node_ok)

        with (
            mock.patch.object(wt, "activate_x11_window_with_reason", return_value=("0xabc", None)),
            mock.patch.object(wt, "x11_point_in_window", return_value=True),
            mock.patch.object(wt, "active_x11_window", return_value="0xabc"),
            mock.patch.object(
                wt.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"err"),
            ),
        ):
            with self.assertRaises(CaseUnavailable):
                wt._right_click_node({"DISPLAY": ":96"}, "/usr/bin/xdotool", fake_ui, node_ok)

        empty_node = _FakeNode("f", 11, extents=(0, 0, 0, 0))
        with mock.patch.object(wt, "activate_x11_window_with_reason", return_value=("0xabc", None)):
            with self.assertRaises(CaseUnavailable):
                wt._right_click_node({"DISPLAY": ":96"}, "/usr/bin/xdotool", fake_ui, empty_node)

    def test_workspace_dispatcher_routes_trash_case(self):
        sentinel = {"status": "unverified", "id": "trash-sentinel"}
        with tempfile.TemporaryDirectory() as tmp:
            with mock.patch.object(workspace, "execute_same_and_cross_volume_trash", return_value=sentinel) as m:
                out = workspace.execute(BINDING, "files", "same-and-cross-volume-trash", Path(tmp))
            self.assertEqual(out, sentinel)
            m.assert_called_once()

    def test_cross_volume_trash_helper_verifies_volume_local_trash(self):
        with tempfile.TemporaryDirectory() as tmp:
            mnt = Path(tmp)
            proj = mnt / "project"
            proj.mkdir()
            orig = proj / "qualification-crossvol-canary.txt"
            payload = b"cross-vol-bytes\n"
            uid = wt.os.getuid()
            trash_dir = mnt / f".Trash-{uid}"
            (trash_dir / "files").mkdir(parents=True)
            (trash_dir / "info").mkdir(parents=True)
            (trash_dir / "files" / "abc-123").write_bytes(payload)
            (trash_dir / "info" / "abc-123.trashinfo").write_text(
                "[Trash Info]\nPath=project/qualification-crossvol-canary.txt\nDeletionDate=2026-12-06T17:00:00\n",
                encoding="utf-8",
            )
            entry = wt._find_cross_volume_trashed_entry(mnt, orig, payload)
            self.assertIsNotNone(entry)
            self.assertEqual(entry["entry_id"], "abc-123")
            self.assertIsNone(wt._find_cross_volume_trashed_entry(mnt, orig, b"wrong"))
            self.assertIsNone(wt._find_cross_volume_trashed_entry(mnt / "missing-mnt", orig, payload))

            real_stat = wt.os.stat

            def mismatched_dev(p, *a, **kw):
                st = real_stat(p, *a, **kw)
                if str(p).endswith("abc-123"):
                    return SimpleNamespace(st_dev=st.st_dev + 999, st_mode=st.st_mode)
                return st

            with mock.patch.object(wt.os, "stat", side_effect=mismatched_dev):
                self.assertIsNone(wt._find_cross_volume_trashed_entry(mnt, orig, payload))

            # Non-relative original_path and OSError on trashed file stat both handled cleanly.
            outside = Path("/nonexistent-outside-mount/qualification-crossvol-canary.txt")
            self.assertIsNone(wt._find_cross_volume_trashed_entry(mnt, outside, payload))

            trash_stat_calls = [0]

            def stat_raises_on_trash_file(p, *a, **kw):
                if str(p).endswith("abc-123"):
                    trash_stat_calls[0] += 1
                    if trash_stat_calls[0] >= 2:
                        raise OSError("vanished")
                return real_stat(p, *a, **kw)

            with mock.patch.object(wt.os, "stat", side_effect=stat_raises_on_trash_file):
                self.assertIsNone(wt._find_cross_volume_trashed_entry(mnt, orig, payload))

    def test_mountinfo_parser_and_cross_volume_mount_lifecycle(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            mi = root / "mountinfo"
            target = root / "mnt dir"
            target.mkdir()
            escaped = str(target).replace(" ", "\\040")
            mi.write_text(
                "malformed-line\n"
                "1 2 0:1 / /short - tmpfs\n"
                f"42 10 0:99 / {escaped} rw,relatime shared:1 - tmpfs pw-crossvol-1-x rw,size=16384k\n",
                encoding="utf-8",
            )
            parsed = wt._read_mountinfo_entry(target, mountinfo_path=mi)
            self.assertEqual(
                parsed,
                {
                    "mount_id": "42",
                    "major_minor": "0:99",
                    "mount_point": str(target),
                    "fstype": "tmpfs",
                    "source": "pw-crossvol-1-x",
                },
            )
            self.assertIsNone(wt._read_mountinfo_entry(root / "other", mountinfo_path=mi))
            self.assertIsNone(wt._read_mountinfo_entry(target, mountinfo_path=root / "missing-mi"))

            # Supplied pre-existing mount with distinct st_dev is preserved and never unmounted.
            supplied = root / "supplied"
            supplied.mkdir()
            keep_file = supplied / "keep.txt"
            keep_file.write_text("precious", encoding="utf-8")
            home_trash = root / "home" / ".local" / "share" / "Trash"
            ws = root / "ws"
            ws.mkdir()
            real_stat = wt.os.stat
            supplied_resolved = str(supplied.resolve())

            def distinct_supplied_stat(p, *a, **kw):
                st = real_stat(p, *a, **kw)
                if os.path.normpath(os.fspath(p)) == supplied_resolved:
                    return SimpleNamespace(st_dev=st.st_dev + 77, st_mode=st.st_mode)
                return st

            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": str(supplied)}, clear=False),
                mock.patch.object(wt.os, "stat", side_effect=distinct_supplied_stat),
                mock.patch.object(wt.subprocess, "run") as run_mock,
            ):
                cm = wt._CrossVolumeMount(home_trash, workspace_root=ws)
                with cm as mnt:
                    self.assertEqual(mnt, supplied.resolve())
                    self.assertFalse(cm.owned_by_driver)
                run_mock.assert_not_called()
                self.assertTrue(keep_file.exists())

            # Supplied mount with same st_dev or missing fails closed as CaseUnavailable.
            with mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": str(supplied)}, clear=False):
                with self.assertRaises(CaseUnavailable):
                    with wt._CrossVolumeMount(home_trash, workspace_root=ws):
                        pass
            with mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": str(root / "nope")}, clear=False):
                with self.assertRaises(CaseUnavailable):
                    with wt._CrossVolumeMount(home_trash):
                        pass

            def stat_oserror_for_supplied(p, *a, **kw):
                if str(p) == str(supplied):
                    raise OSError("permission-denied")
                return real_stat(p, *a, **kw)

            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": str(supplied)}, clear=False),
                mock.patch.object(wt.Path, "is_dir", return_value=True),
                mock.patch.object(wt.os, "stat", side_effect=stat_oserror_for_supplied),
            ):
                with self.assertRaises(CaseUnavailable):
                    with wt._CrossVolumeMount(home_trash):
                        pass

    def test_cross_volume_mount_tmpfs_identity_verification_and_cleanup(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            home_trash = root / "home" / ".local" / "share" / "Trash"
            ws = root / "ws"
            ws.mkdir()
            real_stat = wt.os.stat

            # Missing sudo/mount fails closed.
            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": ""}, clear=False),
                mock.patch.object(wt.shutil, "which", return_value=None),
            ):
                with self.assertRaises(CaseUnavailable):
                    with wt._CrossVolumeMount(home_trash):
                        pass

            # Driver-created tmpfs mount: normal unmount + partial-failure cleanup + busy fallback.
            for busy_first in (False, True):
                mounted = {"active": False, "source": None, "target": None, "calls": []}

                def fake_run(cmd, **_kw):
                    mounted["calls"].append(cmd)
                    if "mount" in cmd[2] and "umount" not in cmd[2]:
                        mounted["active"] = True
                        mounted["source"] = cmd[-2]
                        mounted["target"] = cmd[-1]
                        return SimpleNamespace(returncode=0, stderr=b"")
                    if "umount" in cmd[2]:
                        if busy_first and "-l" not in cmd:
                            return SimpleNamespace(returncode=32, stderr=b"busy")
                        mounted["active"] = False
                        return SimpleNamespace(returncode=0, stderr=b"")
                    return SimpleNamespace(returncode=1, stderr=b"")

                def fake_probe(target: Path, **_kw):
                    if mounted["active"] and os.path.normpath(os.fspath(target)) == mounted["target"]:
                        return True, {
                            "mount_id": "99",
                            "major_minor": "0:123",
                            "mount_point": mounted["target"],
                            "fstype": "tmpfs",
                            "source": mounted["source"],
                        }
                    return True, None

                def fake_stat(p, *a, **kw):
                    st = real_stat(p, *a, **kw)
                    if mounted["active"] and os.path.normpath(os.fspath(p)) == mounted["target"]:
                        return SimpleNamespace(st_dev=st.st_dev + 555, st_mode=st.st_mode)
                    return st

                with (
                    mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": ""}, clear=False),
                    mock.patch.object(wt.shutil, "which", side_effect=lambda b: f"/usr/bin/{b}"),
                    mock.patch.object(wt.subprocess, "run", side_effect=fake_run),
                    mock.patch.object(wt, "_probe_mountinfo_entry", side_effect=fake_probe),
                    mock.patch.object(wt.os, "stat", side_effect=fake_stat),
                    mock.patch.object(wt.shutil, "rmtree") as rmtree_mock,
                ):
                    cm = wt._CrossVolumeMount(home_trash, workspace_root=ws)
                    with self.assertRaises(RuntimeError):
                        with cm as mnt:
                            self.assertTrue(cm.owned_by_driver)
                            self.assertTrue(mnt.is_dir())
                            raise RuntimeError("partial-failure")
                    self.assertFalse(mounted["active"])
                    self.assertFalse(Path(mounted["target"]).exists())
                    self.assertIsNone(cm.residual_mount)
                    rmtree_mock.assert_not_called()
                    umount_cmds = [c for c in mounted["calls"] if "umount" in c[2]]
                    self.assertEqual(len(umount_cmds), 2 if busy_first else 1)

            # Mount identity mismatch refuses umount, refuses removal, and records residual_mount.
            mounted2 = {"active": False, "source": None, "target": None, "umounts": 0}

            def fake_run2(cmd, **_kw):
                if "mount" in cmd[2] and "umount" not in cmd[2]:
                    mounted2["active"] = True
                    mounted2["source"] = cmd[-2]
                    mounted2["target"] = cmd[-1]
                    return SimpleNamespace(returncode=0, stderr=b"")
                mounted2["umounts"] += 1
                return SimpleNamespace(returncode=0, stderr=b"")

            def fake_probe2(target: Path, **_kw):
                if mounted2["active"] and os.path.normpath(os.fspath(target)) == mounted2["target"]:
                    return True, {
                        "mount_id": mounted2.get("id", "99"),
                        "major_minor": "0:123",
                        "mount_point": mounted2["target"],
                        "fstype": "tmpfs",
                        "source": mounted2["source"],
                    }
                return True, None

            def fake_stat2(p, *a, **kw):
                st = real_stat(p, *a, **kw)
                if mounted2["active"] and os.path.normpath(os.fspath(p)) == mounted2["target"]:
                    return SimpleNamespace(st_dev=st.st_dev + 555, st_mode=st.st_mode)
                return st

            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": ""}, clear=False),
                mock.patch.object(wt.shutil, "which", side_effect=lambda b: f"/usr/bin/{b}"),
                mock.patch.object(wt.subprocess, "run", side_effect=fake_run2),
                mock.patch.object(wt, "_probe_mountinfo_entry", side_effect=fake_probe2),
                mock.patch.object(wt.os, "stat", side_effect=fake_stat2),
            ):
                cm = wt._CrossVolumeMount(home_trash)
                with cm as mnt:
                    mounted2["id"] = "999-replaced"
                self.assertEqual(mounted2["umounts"], 0)
                self.assertIsNotNone(cm.residual_mount)
                self.assertEqual(cm.residual_mount["reason"], "mount-identity-mismatch")
                self.assertTrue(mnt.exists())
                mnt.rmdir()

            # Direct _mount_identity_matches / _entry_matches_owned_mount negative branches.
            cm_idle = wt._CrossVolumeMount(home_trash)
            self.assertFalse(cm_idle._mount_identity_matches())
            cm_idle._mounted_tmpfs = True
            cm_idle.mount_top = root
            cm_idle._mount_identity = {"mount_id": "1", "major_minor": "0:1"}
            cm_idle._mount_source = "src"
            cm_idle.mount_dev = 1
            with mock.patch.object(wt, "_probe_mountinfo_entry", return_value=(True, None)):
                self.assertFalse(cm_idle._mount_identity_matches())
            entry_ok = {"mount_id": "1", "major_minor": "0:1", "mount_point": str(root), "fstype": "tmpfs", "source": "src"}
            with (
                mock.patch.object(wt, "_probe_mountinfo_entry", return_value=(True, entry_ok)),
                mock.patch.object(wt.os, "stat", side_effect=OSError("gone")),
            ):
                self.assertFalse(cm_idle._mount_identity_matches())
            with (
                mock.patch.object(wt, "_probe_mountinfo_entry", return_value=(True, entry_ok)),
                mock.patch.object(wt.os, "stat", return_value=SimpleNamespace(st_dev=999)),
            ):
                self.assertFalse(cm_idle._mount_identity_matches())
            self.assertFalse(
                cm_idle._entry_matches_owned_mount(
                    root,
                    {"mount_id": "1", "major_minor": "0:1", "mount_point": str(root), "fstype": "ext4", "source": "src"},
                )
            )

            # Mount returns 0 but stat fails -> cleans up and raises CaseUnavailable.
            def stat_fails_on_tmp_mnt(p, *a, **kw):
                if "pw-crossvol-trash-" in str(p):
                    raise OSError("stat-failed")
                return real_stat(p, *a, **kw)

            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": ""}, clear=False),
                mock.patch.object(wt.shutil, "which", side_effect=lambda b: f"/usr/bin/{b}"),
                mock.patch.object(wt.subprocess, "run", return_value=SimpleNamespace(returncode=0, stderr=b"")),
                mock.patch.object(wt, "_probe_mountinfo_entry", return_value=(True, None)),
                mock.patch.object(wt.os, "stat", side_effect=stat_fails_on_tmp_mnt),
            ):
                with self.assertRaises(CaseUnavailable):
                    with wt._CrossVolumeMount(home_trash):
                        pass

            # Mount subprocess failure or exception cleans up empty dir via rmdir and raises CaseUnavailable.
            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": ""}, clear=False),
                mock.patch.object(wt.shutil, "which", side_effect=lambda b: f"/usr/bin/{b}"),
                mock.patch.object(wt.subprocess, "run", side_effect=OSError("boom")),
                mock.patch.object(wt, "_probe_mountinfo_entry", return_value=(True, None)),
                mock.patch.object(wt.shutil, "rmtree") as rmtree_mock,
            ):
                with self.assertRaises(CaseUnavailable):
                    with wt._CrossVolumeMount(home_trash):
                        pass
                rmtree_mock.assert_not_called()
            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": ""}, clear=False),
                mock.patch.object(wt.shutil, "which", side_effect=lambda b: f"/usr/bin/{b}"),
                mock.patch.object(
                    wt.subprocess,
                    "run",
                    return_value=SimpleNamespace(returncode=1, stderr=b"denied"),
                ),
                mock.patch.object(wt, "_probe_mountinfo_entry", return_value=(True, None)),
            ):
                with self.assertRaises(CaseUnavailable):
                    with wt._CrossVolumeMount(home_trash):
                        pass

    def test_mount_timeout_after_owned_mount_appears_unmounts_and_rdirs(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            home_trash = root / "home" / ".local" / "share" / "Trash"
            state = {"active": False, "source": None, "target": None, "umounts": []}

            def fake_run(cmd, **_kw):
                if "mount" in cmd[2] and "umount" not in cmd[2]:
                    state["active"] = True
                    state["source"] = cmd[-2]
                    state["target"] = cmd[-1]
                    raise wt.subprocess.TimeoutExpired(cmd=cmd, timeout=10)
                if "umount" in cmd[2]:
                    state["umounts"].append(cmd)
                    state["active"] = False
                    return SimpleNamespace(returncode=0, stderr=b"")
                return SimpleNamespace(returncode=1, stderr=b"")

            def fake_probe(target: Path, **_kw):
                if state["active"] and os.path.normpath(os.fspath(target)) == state["target"]:
                    return True, {
                        "mount_id": "101",
                        "major_minor": "0:155",
                        "mount_point": state["target"],
                        "fstype": "tmpfs",
                        "source": state["source"],
                    }
                return True, None

            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": ""}, clear=False),
                mock.patch.object(wt.shutil, "which", side_effect=lambda b: f"/usr/bin/{b}"),
                mock.patch.object(wt.subprocess, "run", side_effect=fake_run),
                mock.patch.object(wt, "_probe_mountinfo_entry", side_effect=fake_probe),
                mock.patch.object(wt.shutil, "rmtree") as rmtree_mock,
            ):
                cm = wt._CrossVolumeMount(home_trash)
                with self.assertRaises(CaseUnavailable):
                    with cm:
                        pass
                self.assertEqual(len(state["umounts"]), 1)
                self.assertFalse(state["active"])
                self.assertIsNotNone(state["target"])
                self.assertFalse(Path(state["target"]).exists())
                self.assertIsNone(cm.residual_mount)
                rmtree_mock.assert_not_called()

    def test_unreadable_mountinfo_and_incomplete_cleanup_record_residual_mount(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            home_trash = root / "home" / ".local" / "share" / "Trash"
            real_stat = wt.os.stat

            # 1. Startup failure when mountinfo is unreadable: no umount, no removal, residual_mount recorded.
            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": ""}, clear=False),
                mock.patch.object(wt.shutil, "which", side_effect=lambda b: f"/usr/bin/{b}"),
                mock.patch.object(
                    wt.subprocess,
                    "run",
                    side_effect=wt.subprocess.TimeoutExpired(cmd=["mount"], timeout=10),
                ) as run_mock,
                mock.patch.object(wt, "_probe_mountinfo_entry", return_value=(False, None)),
                mock.patch.object(wt.shutil, "rmtree") as rmtree_mock,
            ):
                cm = wt._CrossVolumeMount(home_trash)
                with self.assertRaises(CaseUnavailable):
                    with cm:
                        pass
                self.assertEqual(run_mock.call_count, 1)
                self.assertIsNotNone(cm.residual_mount)
                self.assertEqual(cm.residual_mount["reason"], "mountinfo-unreadable")
                self.assertTrue(cm.mount_top.exists())
                rmtree_mock.assert_not_called()
                cm.mount_top.rmdir()

            # 2. Normal mount, then mountinfo becomes unreadable before __exit__: no umount, no removal, residual recorded.
            st_exit = {"readable": True, "source": None, "target": None, "umounts": 0}

            def fake_run_exit(cmd, **_kw):
                if "mount" in cmd[2] and "umount" not in cmd[2]:
                    st_exit["source"] = cmd[-2]
                    st_exit["target"] = cmd[-1]
                    return SimpleNamespace(returncode=0, stderr=b"")
                st_exit["umounts"] += 1
                return SimpleNamespace(returncode=0, stderr=b"")

            def fake_probe_exit(target: Path, **_kw):
                if not st_exit["readable"]:
                    return False, None
                if st_exit["target"] and os.path.normpath(os.fspath(target)) == st_exit["target"]:
                    return True, {
                        "mount_id": "202",
                        "major_minor": "0:166",
                        "mount_point": st_exit["target"],
                        "fstype": "tmpfs",
                        "source": st_exit["source"],
                    }
                return True, None

            def fake_stat_exit(p, *a, **kw):
                st = real_stat(p, *a, **kw)
                if st_exit["target"] and os.path.normpath(os.fspath(p)) == st_exit["target"]:
                    return SimpleNamespace(st_dev=st.st_dev + 555, st_mode=st.st_mode)
                return st

            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": ""}, clear=False),
                mock.patch.object(wt.shutil, "which", side_effect=lambda b: f"/usr/bin/{b}"),
                mock.patch.object(wt.subprocess, "run", side_effect=fake_run_exit),
                mock.patch.object(wt, "_probe_mountinfo_entry", side_effect=fake_probe_exit),
                mock.patch.object(wt.os, "stat", side_effect=fake_stat_exit),
            ):
                cm_exit = wt._CrossVolumeMount(home_trash)
                with cm_exit as mnt:
                    st_exit["readable"] = False
                self.assertEqual(st_exit["umounts"], 0)
                self.assertIsNotNone(cm_exit.residual_mount)
                self.assertEqual(cm_exit.residual_mount["reason"], "mountinfo-unreadable")
                self.assertTrue(mnt.exists())
                mnt.rmdir()

            # 3. umount missing binary -> mount stays present -> residual_mount recorded as umount-incomplete.
            target_dir = root / "still-mounted-dir"
            target_dir.mkdir()
            cm_inc = wt._CrossVolumeMount(home_trash)
            cm_inc._created_dir = target_dir
            cm_inc.mount_top = target_dir
            cm_inc._mount_source = "pw-crossvol-1-x"
            live_entry = {
                "mount_id": "303",
                "major_minor": "0:177",
                "mount_point": str(target_dir),
                "fstype": "tmpfs",
                "source": "pw-crossvol-1-x",
            }
            with (
                mock.patch.object(wt, "_probe_mountinfo_entry", return_value=(True, live_entry)),
                mock.patch.object(wt.shutil, "which", return_value=None),
            ):
                cm_inc._cleanup_created_mount()
            self.assertIsNotNone(cm_inc.residual_mount)
            self.assertEqual(cm_inc.residual_mount["reason"], "umount-incomplete")
            self.assertTrue(target_dir.exists())

            # 4. Unmounted cleanly but directory non-empty -> os.rmdir fails -> residual_mount recorded as rmdir-failed.
            (target_dir / "leftover").write_text("x", encoding="utf-8")
            cm_rm = wt._CrossVolumeMount(home_trash)
            cm_rm._created_dir = target_dir
            cm_rm.mount_top = target_dir
            cm_rm._mount_source = "pw-crossvol-1-x"
            with mock.patch.object(wt, "_probe_mountinfo_entry", return_value=(True, None)):
                cm_rm._cleanup_created_mount()
            self.assertIsNotNone(cm_rm.residual_mount)
            self.assertEqual(cm_rm.residual_mount["reason"], "rmdir-failed")
            self.assertTrue(target_dir.exists())

    def test_cross_volume_end_to_end_and_negative_controls(self):
        for cv_mode, expected_status in (
            ("valid_volume_local", "passed"),
            ("valid_tab_and_cleanup_oserror", "passed"),
            ("cv_never_removed", "failed"),
            ("cv_unlinked_only", "failed"),
            ("cv_copied_to_home", "failed"),
            ("cv_open_fails", "failed"),
        ):
            with self.subTest(cv_mode=cv_mode):
                with tempfile.TemporaryDirectory() as tmp:
                    root = Path(tmp).resolve()
                    xdg_data = root / "xdg-data"
                    xdg_data.mkdir()
                    secondary = root / "secondary-mount"
                    secondary.mkdir()
                    preexisting = secondary / "preexisting.txt"
                    preexisting.write_text("keep-me", encoding="utf-8")

                    state = {"files_open": False, "ctx_open": False, "dialog_open": False, "phase": "same"}
                    canary_holder: list[Path] = []
                    orig_create = wt._create_trash_fixture

                    def capture_create(r: Path) -> Path:
                        p = orig_create(r)
                        canary_holder.append(p)
                        return p

                    def on_confirm():
                        if state["phase"] == "same":
                            canary = canary_holder[0]
                            payload = canary.read_bytes()
                            canary.unlink()
                            tf = xdg_data / "Trash" / "files"
                            ti = xdg_data / "Trash" / "info"
                            tf.mkdir(parents=True, exist_ok=True)
                            ti.mkdir(parents=True, exist_ok=True)
                            (tf / "same-1").write_bytes(payload)
                            (ti / "same-1.trashinfo").write_text(
                                f"[Trash Info]\nPath={canary}\nDeletionDate=2026-12-06T17:00:00\n",
                                encoding="utf-8",
                            )
                            state.update({"phase": "cross", "files_open": False, "ctx_open": False, "dialog_open": False})
                            return
                        cv_canaries = list(secondary.glob("pw-crossvol-proj-*/qualification-crossvol-canary.txt"))
                        self.assertEqual(len(cv_canaries), 1)
                        cv_canary = cv_canaries[0]
                        if cv_mode == "cv_never_removed":
                            return
                        payload = cv_canary.read_bytes()
                        cv_canary.unlink()
                        if cv_mode == "cv_unlinked_only":
                            return
                        uid = wt.os.getuid()
                        vtrash = secondary / f".Trash-{uid}"
                        (vtrash / "files").mkdir(parents=True, exist_ok=True)
                        (vtrash / "info").mkdir(parents=True, exist_ok=True)
                        rel = cv_canary.relative_to(secondary)
                        (vtrash / "files" / "cv-1").write_bytes(payload)
                        (vtrash / "info" / "cv-1.trashinfo").write_text(
                            f"[Trash Info]\nPath={rel}\nDeletionDate=2026-12-06T17:05:00\n",
                            encoding="utf-8",
                        )
                        if cv_mode == "cv_copied_to_home":
                            tf = xdg_data / "Trash" / "files"
                            ti = xdg_data / "Trash" / "info"
                            (tf / "cv-dup").write_bytes(payload)
                            (ti / "cv-dup.trashinfo").write_text(
                                f"[Trash Info]\nPath={cv_canary}\nDeletionDate=2026-12-06T17:05:00\n",
                                encoding="utf-8",
                            )

                    def get_nodes():
                        target_name = wt.CANARY_NAME if state["phase"] == "same" else "qualification-crossvol-canary.txt"
                        files_role = 13 if cv_mode == "valid_tab_and_cleanup_oserror" else 11
                        nodes = [_FakeNode("Files", files_role, on_action=lambda: state.__setitem__("files_open", True))]
                        if state["files_open"]:
                            nodes.append(_FakeNode(target_name, 11))
                        if state["ctx_open"]:
                            nodes.append(
                                _FakeNode(
                                    "Move to trash",
                                    17,
                                    on_action=lambda: state.update({"ctx_open": False, "dialog_open": True}),
                                )
                            )
                        if state["dialog_open"]:
                            nodes.append(_FakeNode("Move to trash", 11, on_action=on_confirm))
                        return nodes

                    def fake_right_click(env, xdotool_bin, ui, node, *, identity=None):
                        state["ctx_open"] = True
                        return {"x": 160, "y": 216, "width": 120, "height": 32, "window_id": "0xabc"}

                    open_calls = [0]

                    def fake_open(*_a, **_kw):
                        open_calls[0] += 1
                        rc = 1 if (cv_mode == "cv_open_fails" and open_calls[0] == 2) else 0
                        return {"exit_code": rc, "timed_out": False, "output_limit": False, "stdout": b"", "stderr": b""}

                    tick_val = [0.0]

                    def fast_monotonic() -> float:
                        tick_val[0] += 0.6
                        return tick_val[0]

                    class _FakeCVMount:
                        def __init__(self, *_a, **_kw):
                            self.mount_dev = 999999
                            self.forbidden_devs = {1}
                            self.owned_by_driver = False

                        def __enter__(self):
                            return secondary

                        def __exit__(self, *args):
                            return False

                    real_unlink = Path.unlink

                    def flaky_unlink(self_p: Path, *a, **kw):
                        if cv_mode == "valid_tab_and_cleanup_oserror" and "cv-1" in str(self_p):
                            raise OSError("cleanup-eperm")
                        return real_unlink(self_p, *a, **kw)

                    app = _FakeApp()
                    with (
                        mock.patch.object(wt.shutil, "which", return_value="/usr/bin/xdotool"),
                        mock.patch.object(wt, "_create_trash_fixture", side_effect=capture_create),
                        mock.patch.object(wt, "InstalledApp", return_value=app),
                        mock.patch.object(wt, "interactive_window", return_value={"window": "ok"}),
                        mock.patch.object(
                            wt,
                            "session_environment",
                            return_value={"DISPLAY": ":96", "XDG_DATA_HOME": str(xdg_data), "HOME": str(root)},
                        ),
                        mock.patch.object(wt, "run", side_effect=fake_open),
                        mock.patch.object(wt, "DesktopUI", side_effect=lambda a: _FakeDesktopUI(a, get_nodes)),
                        mock.patch.object(wt, "_right_click_node", side_effect=fake_right_click),
                        mock.patch.object(wt, "_CrossVolumeMount", side_effect=_FakeCVMount),
                        mock.patch.object(wt.Path, "unlink", flaky_unlink),
                        mock.patch.object(wt.time, "monotonic", side_effect=fast_monotonic),
                        mock.patch.object(wt.time, "sleep", return_value=None),
                    ):
                        res = wt.execute_same_and_cross_volume_trash(BINDING, root)
                    self.assertEqual(res["status"], expected_status)
                    self.assertTrue(preexisting.exists())
                    self.assertEqual(preexisting.read_text(encoding="utf-8"), "keep-me")
                    self.assertEqual(list(secondary.glob("pw-crossvol-proj-*")), [])

    def test_cross_volume_residual_mount_case_semantics(self):
        residual_doc = {
            "target": "/tmp/pw-crossvol-trash-residual",
            "source": "pw-crossvol-123-residual",
            "reason": "umount-incomplete",
        }
        scenarios = (
            ("action_succeeds_teardown_residual", "unverified", "residual-cross-volume-mount"),
            ("action_fails_teardown_residual", "failed", "cross-volume Move to trash did not place entry in volume-local Trash"),
            ("startup_error_residual", "unverified", "cross-volume-mount-fixture-unavailable"),
        )
        for scenario, expected_status, expected_reason in scenarios:
            with self.subTest(scenario=scenario):
                with tempfile.TemporaryDirectory() as tmp:
                    root = Path(tmp).resolve()
                    xdg_data = root / "xdg-data"
                    xdg_data.mkdir()
                    secondary = root / "secondary-mount"
                    secondary.mkdir()
                    state = {"files_open": False, "ctx_open": False, "dialog_open": False, "phase": "same"}
                    canary_holder: list[Path] = []
                    orig_create = wt._create_trash_fixture

                    def capture_create(r: Path) -> Path:
                        p = orig_create(r)
                        canary_holder.append(p)
                        return p

                    def on_confirm():
                        if state["phase"] == "same":
                            canary = canary_holder[0]
                            payload = canary.read_bytes()
                            canary.unlink()
                            tf = xdg_data / "Trash" / "files"
                            ti = xdg_data / "Trash" / "info"
                            tf.mkdir(parents=True, exist_ok=True)
                            ti.mkdir(parents=True, exist_ok=True)
                            (tf / "same-1").write_bytes(payload)
                            (ti / "same-1.trashinfo").write_text(
                                f"[Trash Info]\nPath={canary}\nDeletionDate=2026-12-06T17:00:00\n",
                                encoding="utf-8",
                            )
                            state.update({"phase": "cross", "files_open": False, "ctx_open": False, "dialog_open": False})
                            return
                        cv_canary = next(secondary.glob("pw-crossvol-proj-*/qualification-crossvol-canary.txt"))
                        payload = cv_canary.read_bytes()
                        cv_canary.unlink()
                        if scenario == "action_fails_teardown_residual":
                            return
                        uid = wt.os.getuid()
                        vtrash = secondary / f".Trash-{uid}"
                        (vtrash / "files").mkdir(parents=True, exist_ok=True)
                        (vtrash / "info").mkdir(parents=True, exist_ok=True)
                        rel = cv_canary.relative_to(secondary)
                        (vtrash / "files" / "cv-1").write_bytes(payload)
                        (vtrash / "info" / "cv-1.trashinfo").write_text(
                            f"[Trash Info]\nPath={rel}\nDeletionDate=2026-12-06T17:05:00\n",
                            encoding="utf-8",
                        )

                    def get_nodes():
                        target_name = wt.CANARY_NAME if state["phase"] == "same" else "qualification-crossvol-canary.txt"
                        nodes = [_FakeNode("Files", 11, on_action=lambda: state.__setitem__("files_open", True))]
                        if state["files_open"]:
                            nodes.append(_FakeNode(target_name, 11))
                        if state["ctx_open"]:
                            nodes.append(
                                _FakeNode(
                                    "Move to trash",
                                    17,
                                    on_action=lambda: state.update({"ctx_open": False, "dialog_open": True}),
                                )
                            )
                        if state["dialog_open"]:
                            nodes.append(_FakeNode("Move to trash", 11, on_action=on_confirm))
                        return nodes

                    def fake_right_click(env, xdotool_bin, ui, node, *, identity=None):
                        state["ctx_open"] = True
                        return {"x": 160, "y": 216, "width": 120, "height": 32, "window_id": "0xabc"}

                    tick_val = [0.0]

                    def fast_monotonic() -> float:
                        tick_val[0] += 0.6
                        return tick_val[0]

                    class _ResidualCVMount:
                        def __init__(self, *_a, **_kw):
                            self.mount_dev = 999999
                            self.forbidden_devs = {1}
                            self.owned_by_driver = True
                            self.residual_mount = None

                        def __enter__(self):
                            if scenario == "startup_error_residual":
                                self.residual_mount = dict(residual_doc)
                                raise CaseUnavailable("cross-volume-mount-fixture-unavailable")
                            return secondary

                        def __exit__(self, *args):
                            self.residual_mount = dict(residual_doc)
                            return False

                    app = _FakeApp()
                    with (
                        mock.patch.object(wt.shutil, "which", return_value="/usr/bin/xdotool"),
                        mock.patch.object(wt, "_create_trash_fixture", side_effect=capture_create),
                        mock.patch.object(wt, "InstalledApp", return_value=app),
                        mock.patch.object(wt, "interactive_window", return_value={"window": "ok"}),
                        mock.patch.object(
                            wt,
                            "session_environment",
                            return_value={"DISPLAY": ":96", "XDG_DATA_HOME": str(xdg_data), "HOME": str(root)},
                        ),
                        mock.patch.object(
                            wt,
                            "run",
                            return_value={"exit_code": 0, "timed_out": False, "output_limit": False, "stdout": b"", "stderr": b""},
                        ),
                        mock.patch.object(wt, "DesktopUI", side_effect=lambda a: _FakeDesktopUI(a, get_nodes)),
                        mock.patch.object(wt, "_right_click_node", side_effect=fake_right_click),
                        mock.patch.object(wt, "_CrossVolumeMount", side_effect=_ResidualCVMount),
                        mock.patch.object(wt.time, "monotonic", side_effect=fast_monotonic),
                        mock.patch.object(wt.time, "sleep", return_value=None),
                    ):
                        res = wt.execute_same_and_cross_volume_trash(BINDING, root)
                        doc = json.loads((root / "files" / "same-and-cross-volume-trash" / "execution.json").read_text())
                        obs = doc["observations"]
                    self.assertEqual(res["status"], expected_status)
                    self.assertEqual(obs["reason"], expected_reason)
                    self.assertEqual(obs["residual_mount"], residual_doc)
                    if scenario == "action_succeeds_teardown_residual":
                        self.assertEqual(obs["sub_assertions"]["cross_volume_trash"], "unverified: residual-cross-volume-mount")
                    elif scenario == "action_fails_teardown_residual":
                        self.assertEqual(obs["sub_assertions"]["cross_volume_trash"], "failed")

    def test_cross_volume_mount_env_and_tmpfs_paths(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            home_trash = root / "home-trash"
            home_trash.mkdir()
            secondary = root / "secondary"
            secondary.mkdir()

            def fake_stat(p, *a, **kw):
                dev = 200 if str(p).startswith(str(secondary)) or "pw-crossvol-trash-" in str(p) else 100
                return SimpleNamespace(st_dev=dev, st_mode=wt.stat.S_IFDIR | 0o700)

            # 1. Explicit PW_TEST_TRASH_SECONDARY_MOUNT with distinct st_dev
            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": str(secondary)}, clear=False),
                mock.patch.object(wt.os, "stat", side_effect=fake_stat),
            ):
                with wt._CrossVolumeMount(home_trash) as mnt:
                    self.assertEqual(mnt, secondary.resolve())

            # 2. Same st_dev rejects env mount
            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": str(secondary)}, clear=False),
                mock.patch.object(wt.shutil, "which", return_value=None),
            ):
                with self.assertRaises(CaseUnavailable):
                    with wt._CrossVolumeMount(home_trash):
                        pass

            # 3. Ephemeral tmpfs mount + verified identity umount + rmdir in __exit__
            env_without = {k: v for k, v in wt.os.environ.items() if k != "PW_TEST_TRASH_SECONDARY_MOUNT"}
            state = {"active": False, "source": None, "target": None}

            def fake_run(cmd, **_kw):
                if "mount" in cmd[2] and "umount" not in cmd[2]:
                    state["active"] = True
                    state["source"] = cmd[-2]
                    state["target"] = cmd[-1]
                elif "umount" in cmd[2]:
                    state["active"] = False
                return SimpleNamespace(returncode=0, stderr=b"")

            def fake_probe(target: Path, **_kw):
                if state["active"] and os.path.normpath(os.fspath(target)) == state["target"]:
                    return True, {
                        "mount_id": "55",
                        "major_minor": "0:200",
                        "mount_point": state["target"],
                        "fstype": "tmpfs",
                        "source": state["source"],
                    }
                return True, None

            with (
                mock.patch.dict(wt.os.environ, env_without, clear=True),
                mock.patch.object(wt.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                mock.patch.object(wt.os, "stat", side_effect=fake_stat),
                mock.patch.object(wt, "_probe_mountinfo_entry", side_effect=fake_probe),
                mock.patch.object(wt.subprocess, "run", side_effect=fake_run) as m_run,
            ):
                with wt._CrossVolumeMount(home_trash) as mnt:
                    self.assertIn("pw-crossvol-trash-", str(mnt))
                self.assertEqual(m_run.call_count, 2)

            # 4. Failed sudo mount cleans up via rmdir and raises CaseUnavailable
            with (
                mock.patch.dict(wt.os.environ, env_without, clear=True),
                mock.patch.object(wt.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                mock.patch.object(wt, "_probe_mountinfo_entry", return_value=(True, None)),
                mock.patch.object(wt.subprocess, "run", return_value=SimpleNamespace(returncode=1, stderr=b"")),
            ):
                with self.assertRaises(CaseUnavailable):
                    with wt._CrossVolumeMount(home_trash):
                        pass

    def test_execute_same_and_cross_volume_trash_full_pass_and_cross_volume_negative_controls(self):
        for cv_mode, expected_status in (
            ("valid_cross_volume", "passed"),
            ("cv_never_removed", "failed"),
            ("cv_missing_volume_trash", "failed"),
            ("cv_leaked_home_trash", "failed"),
            ("cv_open_failed", "failed"),
        ):
            with self.subTest(cv_mode=cv_mode):
                with tempfile.TemporaryDirectory() as tmp:
                    root = Path(tmp).resolve()
                    xdg_data = root / "xdg-data"
                    xdg_data.mkdir()
                    cv_mount = root / "cv-mount"
                    cv_mount.mkdir()
                    created: dict[str, Path] = {}
                    orig_create = wt._create_trash_fixture

                    def track_create(ev_root: Path) -> Path:
                        p = orig_create(ev_root)
                        created["same"] = p
                        return p

                    app = _FakeApp()
                    open_calls = {"n": 0}

                    def fake_pw_open(binding, tool, args, timeout=30):
                        open_calls["n"] += 1
                        rc = 1 if (cv_mode == "cv_open_failed" and open_calls["n"] == 2) else 0
                        return {"exit_code": rc, "timed_out": False, "output_limit": False, "stdout": b"", "stderr": b""}

                    def fake_trigger(ui, *, target_name, env, xdotool_bin):
                        if target_name == wt.CANARY_NAME:
                            c = created["same"]
                            files_dir = xdg_data / "Trash" / "files"
                            info_dir = xdg_data / "Trash" / "info"
                            files_dir.mkdir(parents=True, exist_ok=True)
                            info_dir.mkdir(parents=True, exist_ok=True)
                            (files_dir / "same-1").write_bytes(c.read_bytes())
                            (info_dir / "same-1.trashinfo").write_text(
                                f"[Trash Info]\nPath={c}\nDeletionDate=2026-12-06T17:00:00\n", encoding="utf-8"
                            )
                            c.unlink()
                            return {"target": target_name}
                        cv_canary = next(cv_mount.glob(f"pw-crossvol-proj-*/{target_name}"))
                        payload = cv_canary.read_bytes()
                        if cv_mode == "cv_never_removed":
                            return {"target": target_name}
                        cv_canary.unlink()
                        if cv_mode in ("valid_cross_volume", "cv_leaked_home_trash"):
                            vt = cv_mount / f".Trash-{wt.os.getuid()}"
                            (vt / "files").mkdir(parents=True, exist_ok=True)
                            (vt / "info").mkdir(parents=True, exist_ok=True)
                            rel = cv_canary.relative_to(cv_mount)
                            (vt / "files" / "cv-1").write_bytes(payload)
                            (vt / "info" / "cv-1.trashinfo").write_text(
                                f"[Trash Info]\nPath={rel}\nDeletionDate=2026-12-06T17:00:00\n",
                                encoding="utf-8",
                            )
                        if cv_mode == "cv_leaked_home_trash":
                            (xdg_data / "Trash" / "files" / "leak-1").write_bytes(payload)
                            (xdg_data / "Trash" / "info" / "leak-1.trashinfo").write_text(
                                f"[Trash Info]\nPath={cv_canary}\nDeletionDate=2026-12-06T17:00:00\n",
                                encoding="utf-8",
                            )
                        return {"target": target_name}

                    clock = [0.0]

                    def fast_monotonic():
                        clock[0] += 3.0
                        return clock[0]

                    fake_mount = mock.MagicMock()
                    fake_mount.mount_dev = 999999
                    fake_mount.forbidden_devs = {1}
                    fake_mount.owned_by_driver = False
                    fake_mount.residual_mount = None
                    fake_mount.__enter__.return_value = cv_mount
                    fake_mount.__exit__.return_value = False

                    with (
                        mock.patch.object(wt.shutil, "which", return_value="/usr/bin/xdotool"),
                        mock.patch.object(wt, "_create_trash_fixture", side_effect=track_create),
                        mock.patch.object(wt, "InstalledApp", return_value=app),
                        mock.patch.object(wt, "interactive_window", return_value={"visible": True}),
                        mock.patch.object(wt, "session_environment", return_value={"XDG_DATA_HOME": str(xdg_data)}),
                        mock.patch.object(wt, "run", side_effect=fake_pw_open),
                        mock.patch.object(wt, "DesktopUI", side_effect=lambda a: _FakeDesktopUI(a, lambda: [])),
                        mock.patch.object(wt, "_dismiss_optional_modals", return_value=[]),
                        mock.patch.object(wt, "_click_visible_node", side_effect=CaseUnavailable("skip")),
                        mock.patch.object(wt, "_trigger_move_to_trash_via_gui", side_effect=fake_trigger),
                        mock.patch.object(wt, "_CrossVolumeMount", return_value=fake_mount),
                        mock.patch.object(wt.time, "monotonic", side_effect=fast_monotonic),
                        mock.patch.object(wt.time, "sleep", return_value=None),
                    ):
                        res = wt.execute_same_and_cross_volume_trash(BINDING, root)
                    self.assertEqual(res["status"], expected_status)

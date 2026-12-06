"""Unit and negative-control tests for files/same-and-cross-volume-trash protected-GUI driver."""
from __future__ import annotations

import json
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

            def fake_right_click(env, xdotool_bin, ui, node):
                state["ctx_open"] = True
                return {"x": 160, "y": 216, "width": 120, "height": 32}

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
                    side_effect=lambda _r: mock.MagicMock(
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
            ("permanent_unlink_instead_of_trash", {"mode": "permanent_unlink"}),
            ("missing_trashinfo_metadata", {"mode": "missing_trashinfo"}),
            ("corrupted_trashed_payload", {"mode": "corrupt_payload"}),
            ("file_never_removed", {"mode": "never_removed"}),
            ("confirm_button_refuses_action", {"confirm_action_ok": False}),
            ("pw_open_fails", {"pw_open_rc": 1}),
            ("unhealthy_engine", {"app": _FakeApp(health_status=500)}),
            ("post_trash_unhealthy_engine", {"app": _FakeApp(health_status=200, post_health=503)}),
            ("incomplete_capture", {"app": _FakeApp(capture_complete=False)}),
        ]
        for label, kwargs in cases:
            with self.subTest(label=label):
                app = kwargs.pop("app", _FakeApp())
                res, _, _ = self._run_trash(app=app, **kwargs)
                self.assertEqual(res["status"], "failed")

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
            self.assertEqual(wt._resolve_trash_root({"XDG_DATA_HOME": str(p)}), p / "Trash")
            self.assertEqual(wt._resolve_trash_root({"HOME": str(p)}), p / ".local" / "share" / "Trash")

        fake_ui = SimpleNamespace(api=SimpleNamespace(DESKTOP_COORDS=0))
        node_ok = _FakeNode("f", 11, extents=(10, 20, 40, 20))
        with mock.patch.object(
            wt.subprocess,
            "run",
            return_value=SimpleNamespace(returncode=0, stdout=b"", stderr=b""),
        ):
            coords = wt._right_click_node({"DISPLAY": ":96"}, "/usr/bin/xdotool", fake_ui, node_ok)
            self.assertEqual(coords, {"x": 30, "y": 30, "width": 40, "height": 20})

        with mock.patch.object(
            wt.subprocess,
            "run",
            return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"err"),
        ):
            with self.assertRaises(CaseUnavailable):
                wt._right_click_node({"DISPLAY": ":96"}, "/usr/bin/xdotool", fake_ui, node_ok)

        empty_node = _FakeNode("f", 11, extents=(0, 0, 0, 0))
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

    def test_cross_volume_mount_env_and_tmpfs_paths(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            home_trash = root / "home-trash"
            home_trash.mkdir()
            secondary = root / "secondary"
            secondary.mkdir()

            def fake_stat(p, **kwargs):
                dev = 200 if str(p).startswith(str(secondary)) or "pw-crossvol-trash-" in str(p) else 100
                return SimpleNamespace(st_dev=dev, st_mode=wt.stat.S_IFDIR | 0o700)

            # 1. Explicit PW_TEST_TRASH_SECONDARY_MOUNT with distinct st_dev
            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": str(secondary)}, clear=False),
                mock.patch.object(wt.os, "stat", side_effect=fake_stat),
            ):
                with wt._CrossVolumeMount(home_trash) as mnt:
                    self.assertEqual(mnt, secondary.resolve())

            # 2. Same st_dev rejects env mount and falls through when sudo missing
            with (
                mock.patch.dict(wt.os.environ, {"PW_TEST_TRASH_SECONDARY_MOUNT": str(secondary)}, clear=False),
                mock.patch.object(wt.shutil, "which", return_value=None),
            ):
                with self.assertRaises(CaseUnavailable):
                    with wt._CrossVolumeMount(home_trash):
                        pass

            # 3. Ephemeral tmpfs mount + clean umount in __exit__
            env_without = {k: v for k, v in wt.os.environ.items() if k != "PW_TEST_TRASH_SECONDARY_MOUNT"}
            with (
                mock.patch.dict(wt.os.environ, env_without, clear=True),
                mock.patch.object(wt.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                mock.patch.object(wt.os, "stat", side_effect=fake_stat),
                mock.patch.object(wt.subprocess, "run", return_value=SimpleNamespace(returncode=0)) as m_run,
            ):
                with wt._CrossVolumeMount(home_trash) as mnt:
                    self.assertIn("pw-crossvol-trash-", str(mnt))
                self.assertEqual(m_run.call_count, 2)

            # 4. Failed sudo mount cleans up and raises CaseUnavailable
            with (
                mock.patch.dict(wt.os.environ, env_without, clear=True),
                mock.patch.object(wt.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"),
                mock.patch.object(wt.subprocess, "run", return_value=SimpleNamespace(returncode=1)),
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
                    root = Path(tmp)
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
                        cv_canary = cv_mount / "project" / target_name
                        payload = cv_canary.read_bytes()
                        if cv_mode == "cv_never_removed":
                            return {"target": target_name}
                        cv_canary.unlink()
                        if cv_mode in ("valid_cross_volume", "cv_leaked_home_trash"):
                            vt = cv_mount / f".Trash-{wt.os.getuid()}"
                            (vt / "files").mkdir(parents=True, exist_ok=True)
                            (vt / "info").mkdir(parents=True, exist_ok=True)
                            (vt / "files" / "cv-1").write_bytes(payload)
                            (vt / "info" / "cv-1.trashinfo").write_text(
                                f"[Trash Info]\nPath=project/{target_name}\nDeletionDate=2026-12-06T17:00:00\n",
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

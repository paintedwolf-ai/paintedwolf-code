"""Installed Linux desktop accessibility drivers verify AT-SPI, scaling, Orca, and reduced motion."""
from __future__ import annotations

from contextlib import nullcontext
from itertools import count
import json
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from linux_release.installed_cases import desktop, desktop_a11y as a11y, desktop_ui as ui
from linux_release.installed_cases import desktop_a11y_media as media
from linux_release.installed_cases.records import CaseUnavailable

API = SimpleNamespace(
    ROLE_FRAME=1,
    ROLE_DIALOG=2,
    ROLE_PUSH_BUTTON=3,
    ROLE_ENTRY=4,
    ROLE_PASSWORD_TEXT=5,
    ROLE_HEADING=6,
    STATE_DEFUNCT=10,
    STATE_SHOWING=11,
    STATE_SENSITIVE=12,
    STATE_ENABLED=13,
    STATE_FOCUSABLE=14,
    STATE_FOCUSED=15,
    XY_SCREEN=0,
)
IDENTITY = {"pid": 321, "parent_pid": 100, "start_time_ticks": 99}
BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "painted-wolf-code.deb", "installation": "deb", "sha256": "a" * 64},
}


class FakeNode:
    def __init__(
        self,
        role: int,
        name: str = "",
        *,
        children=(),
        extents=(0, 0, 100, 30),
        text: str | None = None,
        attrs=None,
        role_name: str = "heading",
        pid: int = 321,
    ):
        self.role = role
        self.name = name
        self.children = list(children)
        self._extents = extents
        self._text = text
        self._attrs = attrs
        self._role_name = role_name
        self.pid = pid
        self.states = {API.STATE_SHOWING, API.STATE_SENSITIVE, API.STATE_ENABLED, API.STATE_FOCUSABLE}
        self._on_focus = None
        self._allow_focus = True

    @property
    def childCount(self) -> int:
        return len(self.children)

    def __getitem__(self, index: int):
        return self.children[index]

    def getRole(self) -> int:
        return self.role

    def getRoleName(self) -> str:
        return self._role_name

    def getState(self):
        return SimpleNamespace(contains=lambda state: state in self.states)

    def get_process_id(self) -> int:
        return self.pid

    def queryComponent(self):
        x, y, w, h = self._extents

        def grab_focus() -> bool:
            if not self._allow_focus:
                return False
            self.states.add(API.STATE_FOCUSED)
            if self._on_focus is not None:
                self._on_focus(self)
            return True

        return SimpleNamespace(
            getExtents=lambda _coord: SimpleNamespace(x=x, y=y, width=w, height=h),
            grabFocus=grab_focus,
        )

    def queryText(self):
        if self._text is None:
            raise NotImplementedError("no text interface")
        text = self._text
        attrs = self._attrs
        return SimpleNamespace(
            characterCount=len(text),
            getText=lambda start, end: text[start:end],
            getDefaultAttributes=lambda: attrs,
        )


class FakeApp:
    def __init__(self, _binding):
        self.observations = {"launch_identity": IDENTITY, "capture_complete": True}
        self.process = SimpleNamespace(poll=lambda: None)
        self.stopped = False

    def __enter__(self):
        self.observations["session"] = {"id": "1", "Type": "x11", "Desktop": "ubuntu:GNOME", "DISPLAY": ":99"}
        return self

    def __exit__(self, _kind, _val, _tb):
        return False

    def stop(self):
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {}


def _make_api(children, frame_extents=(0, 0, 1440, 900)):
    window = FakeNode(API.ROLE_FRAME, "Painted Wolf Code", children=children, extents=frame_extents)
    desktop_root = FakeNode(0, children=[FakeNode(0, children=[window])])
    return SimpleNamespace(**vars(API), Registry=SimpleNamespace(getDesktop=lambda _idx: desktop_root))


def _read_execution(root: Path, case: str) -> dict:
    return json.loads((root / "accessibility" / case / "execution.json").read_text())


class InstalledDesktopA11yTests(unittest.TestCase):
    def setUp(self):
        def strict_session_env(session: dict) -> dict:
            if "id" not in session or "Type" not in session:
                raise KeyError("id")
            return dict(session)

        self._patches = [
            patch.object(a11y, "time", SimpleNamespace(monotonic=count(step=0.1).__next__, sleep=lambda _: None)),
            patch.object(
                a11y,
                "require_owned_guest",
                return_value={"format_version": 1, "desktop": "gnome", "package": "/opt/painted-wolf-code"},
            ),
            patch.object(ui, "process_identity", return_value=IDENTITY),
            patch.object(ui, "accessibility_bus", return_value=nullcontext()),
            patch.object(a11y, "InstalledApp", side_effect=FakeApp),
            patch.object(a11y, "interactive_window", return_value={"visible": True, "normal_actionable_control": True}),
            patch.object(
                a11y,
                "graphical_session",
                return_value={"id": "1", "Type": "x11", "Desktop": "ubuntu:GNOME", "DISPLAY": ":99"},
            ),
            patch.object(a11y, "session_environment", side_effect=strict_session_env),
        ]
        for p in self._patches:
            p.start()
            self.addCleanup(p.stop)

    def test_parse_helpers(self):
        self.assertEqual(
            a11y.parse_atspi_attributes(["family-name:Inter", "size: 8pt", "malformed", ":empty"]),
            {"family-name": "Inter", "size": "8pt"},
        )
        self.assertEqual(a11y.parse_atspi_attributes({"weight": "500"}), {"weight": "500"})
        self.assertEqual(a11y.parse_atspi_attributes(None), {})
        self.assertEqual(a11y.parse_pt_size("9.5pt"), 9.5)
        self.assertIsNone(a11y.parse_pt_size("auto"))
        self.assertIsNone(a11y.parse_pt_size(None))

    def test_session_command_env_overrides_inherited_runner_home(self):
        captured_envs: list[dict[str, str]] = []

        def fake_run(argv, **kwargs):
            captured_envs.append(dict(kwargs.get("env") or {}))
            return subprocess.CompletedProcess(argv, 0, "1.5\n", "")

        fake_pw = SimpleNamespace(pw_dir="/home/paintedwolf-test")
        session = {"id": "2", "Type": "x11", "Desktop": "GNOME", "User": "1002", "DISPLAY": ":0"}
        with patch.dict("os.environ", {"HOME": "/home/runner", "XDG_CONFIG_HOME": "/home/runner/.config"}), \
             patch.object(a11y, "session_environment", return_value={"HOME": "/home/runner", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
             patch.object(a11y.pwd, "getpwuid", return_value=fake_pw) as pw_mock, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/dconf"), \
             patch.object(a11y.subprocess, "run", side_effect=fake_run):
            a11y._gsettings_get(session, "org.gnome.desktop.interface", "text-scaling-factor")
            a11y._portal_read(session, "org.gnome.desktop.interface", "text-scaling-factor")
            a11y._gsettings_set(session, "org.gnome.desktop.interface", "text-scaling-factor", "1.5")
            a11y._dconf_write(session, "/org/gnome/desktop/interface/text-scaling-factor", "1.5")

        self.assertEqual(pw_mock.call_count, 4)
        for call in pw_mock.call_args_list:
            self.assertEqual(call.args, (1002,))
        self.assertEqual(len(captured_envs), 4)
        for env in captured_envs:
            self.assertEqual(env["HOME"], "/home/paintedwolf-test")
            self.assertEqual(env["XDG_CONFIG_HOME"], "/home/paintedwolf-test/.config")

        # Unresolvable passwd entry must fail closed and never silently inherit runner HOME.
        with patch.dict("os.environ", {"HOME": "/home/runner"}), \
             patch.object(a11y, "session_environment", return_value={"HOME": "/home/runner"}), \
             patch.object(a11y.pwd, "getpwuid", side_effect=KeyError(99999)), \
             patch.object(a11y.subprocess, "run") as run_mock:
            with self.assertRaises(a11y.CaseUnavailable):
                a11y._gsettings_get({"User": "99999"}, "org.gnome.desktop.interface", "text-scaling-factor")
            run_mock.assert_not_called()

        # Invalid/non-numeric session User must fail closed and never fall back to os.getuid() / runner HOME.
        with patch.dict("os.environ", {"HOME": "/home/runner"}), \
             patch.object(a11y, "session_environment", return_value={"HOME": "/home/runner"}), \
             patch.object(a11y.subprocess, "run") as run_mock:
            with self.assertRaises(a11y.CaseUnavailable):
                a11y._gsettings_set({"User": "invalid-uid"}, "org.gnome.desktop.interface", "text-scaling-factor", "1.0")
            run_mock.assert_not_called()

    def test_atspi_text_attributes_passes_and_fails_closed(self):
        rich_attrs = ["family-name:Inter", "size:8pt", "fg-color:28,27,26", "weight:500"]
        api = _make_api([
            FakeNode(API.ROLE_HEADING, "Chats", text="Chats", attrs=rich_attrs, extents=(99, 325, 33, 17)),
            FakeNode(API.ROLE_PUSH_BUTTON, "New chat", extents=(91, 272, 250, 34)),
        ])
        with tempfile.TemporaryDirectory() as tmp, patch.object(ui, "load_api", return_value=api):
            root = Path(tmp)
            result = desktop.execute(BINDING, "accessibility", "atspi-text-attributes", root)
            self.assertEqual(result["status"], "passed")
            obs = _read_execution(root, "atspi-text-attributes")["observations"]
            self.assertEqual(obs["rich_sample_count"], 1)
            self.assertEqual(obs["representative_samples"][0]["default_attributes"]["family-name"], "Inter")

        # Missing required attribute keys -> failed.
        sparse_api = _make_api([FakeNode(API.ROLE_HEADING, "Chats", text="Chats", attrs=["style:normal"])])
        with tempfile.TemporaryDirectory() as tmp, patch.object(ui, "load_api", return_value=sparse_api):
            result = a11y.execute(BINDING, "accessibility", "atspi-text-attributes", Path(tmp))
            self.assertEqual(result["status"], "failed")

        # No visible text nodes -> failed.
        empty_api = _make_api([FakeNode(API.ROLE_PUSH_BUTTON, "New chat")])
        with tempfile.TemporaryDirectory() as tmp, patch.object(ui, "load_api", return_value=empty_api):
            result = a11y.execute(BINDING, "accessibility", "atspi-text-attributes", Path(tmp))
            self.assertEqual(result["status"], "failed")

        # Missing AT-SPI client -> unverified.
        with tempfile.TemporaryDirectory() as tmp, patch.object(
            ui, "load_api", side_effect=CaseUnavailable("normal-native-accessibility-client-unavailable")
        ):
            result = a11y.execute(BINDING, "accessibility", "atspi-text-attributes", Path(tmp))
            self.assertEqual(result["status"], "unverified")

    def test_overflow_and_large_text_passes_overflows_and_unavailable(self):
        default_api = _make_api([
            FakeNode(API.ROLE_HEADING, "Chats", text="Chats", attrs={"size": "8pt"}, extents=(99, 325, 33, 17)),
            FakeNode(API.ROLE_PUSH_BUTTON, "New chat", extents=(91, 272, 250, 34)),
        ])
        large_api = _make_api([
            FakeNode(API.ROLE_HEADING, "Chats", text="Chats", attrs={"size": "9pt"}, extents=(99, 347, 35, 19)),
            FakeNode(API.ROLE_PUSH_BUTTON, "New chat", extents=(91, 291, 250, 37)),
        ])
        overflow_api = _make_api([
            FakeNode(API.ROLE_PUSH_BUTTON, "New chat", extents=(1300, 291, 250, 37)),
        ])

        state = {"scale": "1.0"}

        def fake_run(argv, **_kwargs):
            if argv[:2] == ["gsettings", "get"]:
                return subprocess.CompletedProcess(argv, 0, f"{state['scale']}\n", "")
            if argv[:2] == ["gsettings", "set"]:
                state["scale"] = argv[-1]
                return subprocess.CompletedProcess(argv, 0, "", "")
            if argv and argv[0] == "gdbus":
                return subprocess.CompletedProcess(argv, 0, f"(<<{state['scale']}>>,)\n", "")
            return subprocess.CompletedProcess(argv, 0, "", "")

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=fake_run) as run_mock, \
             patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
             patch.object(ui, "load_api", side_effect=[default_api, large_api]):
            root = Path(tmp)
            result = desktop.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "passed")
            obs = _read_execution(root, "overflow-and-large-text")["observations"]
            self.assertTrue(obs["text_scaled"])
            self.assertTrue(obs["controls_scaled"])
            self.assertTrue(obs["all_controls_in_bounds"])
            self.assertTrue(obs["large_scale_probe"]["portal_matched"])
            # Restored original text-scaling-factor in finally.
            write_calls = [
                call.args[0] for call in run_mock.call_args_list
                if call.args[0][:2] in (["gsettings", "set"], ["dconf", "write"])
            ]
            self.assertEqual(write_calls[-1][-1], "1.0")

        # Control outside window bounds -> failed.
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=fake_run), \
             patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
             patch.object(ui, "load_api", side_effect=[default_api, overflow_api]):
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", Path(tmp))
            self.assertEqual(result["status"], "failed")

        # No measurable scaling growth -> failed with scale probes and app-stderr retained.
        class StreamFakeApp(FakeApp):
            def streams(self) -> dict[str, bytes]:
                return {"app-stderr": b"desktop settings observation: Ready\n"}

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y, "InstalledApp", side_effect=StreamFakeApp), \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=fake_run), \
             patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
             patch.object(ui, "load_api", side_effect=[default_api, default_api]):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "failed")
            obs = _read_execution(root, "overflow-and-large-text")["observations"]
            self.assertEqual(obs["failure_observations"]["large_scale_probe"]["expected"], 1.5)
            self.assertTrue(obs["failure_observations"]["large_scale_probe"]["portal_matched"])
            self.assertEqual(
                (root / "accessibility" / "overflow-and-large-text" / "app-stderr.bin").read_bytes(),
                b"desktop settings observation: Ready\n",
            )

        # Delayed portal propagation + delayed UI reflow settles and passes.
        portal_calls = {"count": 0}

        def delayed_run(argv, **_kwargs):
            if argv[:2] == ["gsettings", "get"]:
                return subprocess.CompletedProcess(argv, 0, f"{state['scale']}\n", "")
            if argv[:2] == ["gsettings", "set"]:
                state["scale"] = argv[-1]
                return subprocess.CompletedProcess(argv, 0, "", "")
            if argv and argv[0] == "gdbus":
                portal_calls["count"] += 1
                if state["scale"] == "1.5" and portal_calls["count"] < 3:
                    return subprocess.CompletedProcess(argv, 0, "(<<1.0>>,)\n", "")
                return subprocess.CompletedProcess(argv, 0, f"(<<{state['scale']}>>,)\n", "")
            return subprocess.CompletedProcess(argv, 0, "", "")

        collect_calls = {"count": 0}
        real_collect = a11y._collect_surface_metrics

        def delayed_collect(ui_obj):
            collect_calls["count"] += 1
            if collect_calls["count"] == 2:
                return real_collect(SimpleNamespace(
                    api=default_api,
                    windows=lambda: [(IDENTITY, default_api.Registry.getDesktop(0)[0][0])],
                    descendants=ui_obj.descendants,
                    visible=ui_obj.visible,
                ))
            return real_collect(ui_obj)

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=delayed_run), \
             patch.object(a11y, "_collect_surface_metrics", side_effect=delayed_collect), \
             patch.object(a11y.time, "sleep", return_value=None), \
             patch.object(ui, "load_api", side_effect=[default_api, large_api]):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "passed")
            self.assertGreaterEqual(collect_calls["count"], 3)
            self.assertGreaterEqual(portal_calls["count"], 3)

        # gsettings set fails to persist, dconf write fallback succeeds -> passes.
        dconf_state = {"scale": "1.0"}

        def dconf_fallback_run(argv, **_kwargs):
            if argv[:2] == ["gsettings", "get"]:
                return subprocess.CompletedProcess(argv, 0, f"{dconf_state['scale']}\n", "")
            if argv[:2] == ["gsettings", "set"]:
                return subprocess.CompletedProcess(argv, 0, "", "dconf-WARNING: failed to commit\n")
            if argv[:2] == ["dconf", "write"]:
                dconf_state["scale"] = argv[-1]
                return subprocess.CompletedProcess(argv, 0, "", "")
            if argv and argv[0] == "gdbus":
                return subprocess.CompletedProcess(argv, 0, f"(<<{dconf_state['scale']}>>,)\n", "")
            return subprocess.CompletedProcess(argv, 0, "", "")

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=dconf_fallback_run), \
             patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0), \
             patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
             patch.object(ui, "load_api", side_effect=[default_api, large_api]):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "passed")
            self.assertEqual(dconf_state["scale"], "1.0")
            obs = _read_execution(root, "overflow-and-large-text")["observations"]
            self.assertTrue(obs["large_scale_probe"]["dconf_fallback"]["attempted"])
            self.assertIn("failed to commit", obs["large_scale_probe"]["gsettings_set_stderr"])

        # Baseline 1.0 fails to persist (stuck at original 1.25) -> unverified BEFORE collecting baseline witness.
        def stuck_baseline_run(argv, **_kwargs):
            if argv[:2] == ["gsettings", "get"]:
                return subprocess.CompletedProcess(argv, 0, "1.25\n", "")
            if argv[:2] == ["gsettings", "set"]:
                return subprocess.CompletedProcess(argv, 0, "", "Using the 'memory' GSettings backend.\n")
            if argv[:2] == ["dconf", "write"]:
                return subprocess.CompletedProcess(argv, 1, "", "error: cannot autolaunch D-Bus\n")
            if argv and argv[0] == "gdbus":
                return subprocess.CompletedProcess(argv, 0, "(<<1.25>>,)\n", "")
            return subprocess.CompletedProcess(argv, 0, "", "")

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=stuck_baseline_run), \
             patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0), \
             patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
             patch.object(ui, "load_api") as load_api_mock:
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "unverified")
            load_api_mock.assert_not_called()
            obs = _read_execution(root, "overflow-and-large-text")["observations"]
            self.assertEqual(obs["reason"], "desktop-settings-did-not-persist-text-scale")
            self.assertFalse(obs["failure_observations"]["default_scale_probe"]["gsettings_matched"])

        # Early termination after dconf fallback (1.0 persisted via dconf, 1.5 fails, primary restore fails) ->
        # original 1.25 is restored via dconf fallback.
        early_state = {"scale": "1.25", "dconf_writes": []}

        def early_term_restore_run(argv, **_kwargs):
            if argv[:2] == ["gsettings", "get"]:
                return subprocess.CompletedProcess(argv, 0, f"{early_state['scale']}\n", "")
            if argv[:2] == ["gsettings", "set"]:
                if argv[-1] == "1.25":
                    return subprocess.CompletedProcess(argv, 1, "", "gsettings restore failed\n")
                return subprocess.CompletedProcess(argv, 0, "", "dconf-WARNING: failed to commit\n")
            if argv[:2] == ["dconf", "write"]:
                early_state["dconf_writes"].append(argv[-1])
                if argv[-1] == "1.5":
                    return subprocess.CompletedProcess(argv, 1, "", "dconf write 1.5 refused\n")
                early_state["scale"] = argv[-1]
                return subprocess.CompletedProcess(argv, 0, "", "")
            if argv and argv[0] == "gdbus":
                return subprocess.CompletedProcess(argv, 0, f"(<<{early_state['scale']}>>,)\n", "")
            return subprocess.CompletedProcess(argv, 0, "", "")

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=early_term_restore_run), \
             patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0), \
             patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
             patch.object(ui, "load_api", side_effect=[default_api]):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "unverified")
            self.assertEqual(early_state["scale"], "1.25")
            self.assertEqual(early_state["dconf_writes"][-1], "1.25")

        # Cleanup reports exit 0 on both gsettings and dconf, but readback stays on 1.5 ->
        # case fails closed instead of passing, recording restore_scale_probe.
        stuck_restore_state = {"scale": "1.0", "saw_large": False}

        def stuck_restore_run(argv, **_kwargs):
            if argv[:2] == ["gsettings", "get"]:
                return subprocess.CompletedProcess(argv, 0, f"{stuck_restore_state['scale']}\n", "")
            if argv[:2] == ["gsettings", "set"]:
                if argv[-1] == "1.5":
                    stuck_restore_state["scale"] = "1.5"
                    stuck_restore_state["saw_large"] = True
                return subprocess.CompletedProcess(argv, 0, "", "")
            if argv[:2] == ["dconf", "write"]:
                return subprocess.CompletedProcess(argv, 0, "", "")
            if argv and argv[0] == "gdbus":
                return subprocess.CompletedProcess(argv, 0, f"(<<{stuck_restore_state['scale']}>>,)\n", "")
            return subprocess.CompletedProcess(argv, 0, "", "")

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=stuck_restore_run), \
             patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0), \
             patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
             patch.object(ui, "load_api", side_effect=[default_api, large_api]):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "failed")
            obs = _read_execution(root, "overflow-and-large-text")["observations"]
            self.assertEqual(obs["reason"], "large-text-scale-restore-failed")
            self.assertFalse(obs["failure_observations"]["restore_scale_probe"]["gsettings_matched"])

        # Primary failure (overflow) + cleanup mismatch preserves primary failure reason and records restore_scale_probe.
        stuck_restore_state["scale"] = "1.0"
        stuck_restore_state["saw_large"] = False
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=stuck_restore_run), \
             patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0), \
             patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
             patch.object(ui, "load_api", side_effect=[default_api, overflow_api]):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "failed")
            obs = _read_execution(root, "overflow-and-large-text")["observations"]
            self.assertEqual(obs["reason"], "large-text-control-overflowed-window-bounds")
            self.assertFalse(obs["failure_observations"]["restore_scale_probe"]["gsettings_matched"])

        # Primary CaseFailed without observations + dconf TimeoutExpired during cleanup preserves primary failure
        # and attaches restore_scale_probe instead of letting cleanup's CaseUnavailable replace it.
        dconf_timeout_state = {"scale": "1.25", "in_cleanup": False}

        def dconf_timeout_cleanup_run(argv, **_kwargs):
            if argv[:2] == ["gsettings", "get"]:
                return subprocess.CompletedProcess(argv, 0, f"{dconf_timeout_state['scale']}\n", "")
            if argv[:2] == ["gsettings", "set"]:
                if argv[-1] == "1.25":
                    dconf_timeout_state["in_cleanup"] = True
                    return subprocess.CompletedProcess(argv, 1, "", "gsettings restore failed\n")
                dconf_timeout_state["scale"] = argv[-1]
                return subprocess.CompletedProcess(argv, 0, "", "")
            if argv[:2] == ["dconf", "write"]:
                raise subprocess.TimeoutExpired(argv, timeout=10)
            if argv and argv[0] == "gdbus":
                return subprocess.CompletedProcess(argv, 0, f"(<<{dconf_timeout_state['scale']}>>,)\n", "")
            return subprocess.CompletedProcess(argv, 0, "", "")

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=dconf_timeout_cleanup_run), \
             patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0), \
             patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
             patch.object(ui, "load_api", side_effect=a11y.CaseFailed("primary-ui-failure")):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "failed")
            obs = _read_execution(root, "overflow-and-large-text")["observations"]
            self.assertEqual(obs["reason"], "primary-ui-failure")
            self.assertIn("restore_scale_probe", obs["failure_observations"])
            self.assertIn("error", obs["failure_observations"]["restore_scale_probe"]["dconf_fallback"])

        # Unparseable original scale -> unverified without mutating settings.
        invalid_writes: list[list[str]] = []

        def invalid_original_run(argv, **_kwargs):
            if argv[:2] == ["gsettings", "get"]:
                return subprocess.CompletedProcess(argv, 0, "not-a-float\n", "")
            if argv[:2] in (["gsettings", "set"], ["dconf", "write"]):
                invalid_writes.append(argv)
            return subprocess.CompletedProcess(argv, 0, "", "")

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=invalid_original_run):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "unverified")
            self.assertEqual(invalid_writes, [])

        # Desktop refuses to persist 1.5 (both gsettings and dconf stay 1.0) -> unverified (honest!).
        def stuck_scale_run(argv, **_kwargs):
            if argv[:2] == ["gsettings", "get"]:
                return subprocess.CompletedProcess(argv, 0, "1.0\n", "")
            if argv[:2] == ["gsettings", "set"]:
                return subprocess.CompletedProcess(argv, 0, "", "Using the 'memory' GSettings backend.\n")
            if argv[:2] == ["dconf", "write"]:
                return subprocess.CompletedProcess(argv, 1, "", "error: cannot autolaunch D-Bus\n")
            if argv and argv[0] == "gdbus":
                return subprocess.CompletedProcess(argv, 0, "(<<1.0>>,)\n", "")
            return subprocess.CompletedProcess(argv, 0, "", "")

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/gsettings"), \
             patch.object(a11y.subprocess, "run", side_effect=stuck_scale_run), \
             patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0), \
             patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
             patch.object(ui, "load_api", side_effect=[default_api]):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", root)
            self.assertEqual(result["status"], "unverified")
            obs = _read_execution(root, "overflow-and-large-text")["observations"]
            self.assertEqual(obs["reason"], "desktop-settings-did-not-persist-text-scale")
            self.assertFalse(obs["failure_observations"]["large_scale_probe"]["portal_matched"])
            self.assertIn("memory", obs["failure_observations"]["large_scale_probe"]["gsettings_set_stderr"])

        # Missing gsettings -> unverified.
        with tempfile.TemporaryDirectory() as tmp, patch.object(a11y.shutil, "which", return_value=None):
            result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", Path(tmp))
            self.assertEqual(result["status"], "unverified")

    def test_orca_navigation_correlates_focus_and_speech_and_rejects_unrelated_speech(self):
        debug_path_box: list[Path] = []
        btn1 = FakeNode(API.ROLE_PUSH_BUTTON, "New chat", role_name="push button", extents=(91, 272, 250, 34))
        btn2 = FakeNode(API.ROLE_PUSH_BUTTON, "Settings", role_name="push button", extents=(91, 807, 123, 28))

        def append_speech(node: FakeNode) -> None:
            with debug_path_box[0].open("a", encoding="utf-8") as fh:
                fh.write(f"SPEECH OUTPUT: '{node.name} push button.'\n")

        btn1._on_focus = append_speech
        btn2._on_focus = append_speech
        api = _make_api([btn1, btn2])

        def fake_popen(argv, **_kwargs):
            for arg in argv:
                if arg.startswith("--debug-file="):
                    p = Path(arg.split("=", 1)[1])
                    debug_path_box[:] = [p]
                    p.write_text("SPEECH OUTPUT: 'Screen reader on.'\napp=dev.paintedwolf.code\n", encoding="utf-8")
            proc = Mock()
            proc.poll.return_value = None
            proc.returncode = 0
            return proc

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/orca"), \
             patch.object(a11y.subprocess, "run", return_value=subprocess.CompletedProcess(["orca"], 0, "50.3\n", "")), \
             patch.object(a11y.subprocess, "Popen", side_effect=fake_popen), \
             patch.object(a11y.time, "sleep"), \
             patch.object(ui, "load_api", return_value=api):
            root = Path(tmp)
            result = desktop.execute(BINDING, "accessibility", "orca-navigation", root)
            self.assertEqual(result["status"], "passed")
            obs = _read_execution(root, "orca-navigation")["observations"]
            self.assertEqual(obs["orca_version"], "50.3")
            self.assertEqual({s["control"] for s in obs["navigation_steps"]}, {"New chat", "Settings"})
            self.assertEqual(len(obs["navigation_steps"]), 2)
            self.assertTrue(all(s["focused"] for s in obs["navigation_steps"]))

        # Negative control (Decision 082): app registration + startup speech alone
        # WITHOUT control-correlated speech after focus move MUST FAIL.
        no_speech_btn1 = FakeNode(API.ROLE_PUSH_BUTTON, "New chat", role_name="push button")
        no_speech_btn2 = FakeNode(API.ROLE_PUSH_BUTTON, "Settings", role_name="push button")
        no_speech_api = _make_api([no_speech_btn1, no_speech_btn2])
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/orca"), \
             patch.object(a11y.subprocess, "run", return_value=subprocess.CompletedProcess(["orca"], 0, "50.3\n", "")), \
             patch.object(a11y.subprocess, "Popen", side_effect=fake_popen), \
             patch.object(a11y.time, "sleep"), \
             patch.object(a11y.time, "monotonic", side_effect=iter(range(100))), \
             patch.object(ui, "load_api", return_value=no_speech_api):
            result = a11y.execute(BINDING, "accessibility", "orca-navigation", Path(tmp))
            self.assertEqual(result["status"], "failed")
            self.assertEqual(
                _read_execution(Path(tmp), "orca-navigation")["observations"]["reason"],
                "orca-navigation-missing-correlated-speech",
            )

        # Negative control: focus refused -> failed.
        unfocusable = FakeNode(API.ROLE_PUSH_BUTTON, "New chat", role_name="push button")
        unfocusable._allow_focus = False
        unfocusable_api = _make_api([unfocusable, FakeNode(API.ROLE_PUSH_BUTTON, "Settings", role_name="push button")])
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/orca"), \
             patch.object(a11y.subprocess, "run", return_value=subprocess.CompletedProcess(["orca"], 0, "50.3\n", "")), \
             patch.object(a11y.subprocess, "Popen", side_effect=fake_popen), \
             patch.object(ui, "load_api", return_value=unfocusable_api):
            result = a11y.execute(BINDING, "accessibility", "orca-navigation", Path(tmp))
            self.assertEqual(result["status"], "failed")

        # Missing orca binary -> unverified.
        with tempfile.TemporaryDirectory() as tmp, patch.object(a11y.shutil, "which", return_value=None):
            result = a11y.execute(BINDING, "accessibility", "orca-navigation", Path(tmp))
            self.assertEqual(result["status"], "unverified")

        # Orca exits prematurely -> failed.
        exited = Mock()
        exited.poll.return_value = 1
        exited.returncode = 1
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/orca"), \
             patch.object(a11y.subprocess, "run", return_value=subprocess.CompletedProcess(["orca"], 0, "50.3\n", "")), \
             patch.object(a11y.subprocess, "Popen", return_value=exited), \
             patch.object(ui, "load_api", return_value=api):
            result = a11y.execute(BINDING, "accessibility", "orca-navigation", Path(tmp))
            self.assertEqual(result["status"], "failed")

    def test_reduced_motion_stays_unverified_without_app_animation_witness_and_fails_stale_portal(self):
        portal_values = iter(["(<<true>>,)", "(<<false>>,)", "(<<true>>,)"])

        def fake_run(argv, **_kwargs):
            if argv[0] == "gsettings" and argv[1] == "get":
                return subprocess.CompletedProcess(argv, 0, "true\n", "")
            if argv[0] == "gsettings":
                return subprocess.CompletedProcess(argv, 0, "", "")
            return subprocess.CompletedProcess(argv, 0, next(portal_values) + "\n", "")

        # Portal toggle + interactive launch alone (without animated-surface hook) must NOT claim passed.
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/tool"), \
             patch.object(a11y.subprocess, "run", side_effect=fake_run):
            root = Path(tmp)
            result = desktop.execute(BINDING, "accessibility", "reduced-motion", root)
            self.assertEqual(result["status"], "unverified")
            obs = _read_execution(root, "reduced-motion")["observations"]
            self.assertEqual(obs["reason"], "installed-app-reduced-motion-animation-observation-not-yet-wired")
            self.assertIn("false", obs["failure_observations"]["portal_reduced_motion"])

        # With active animated-surface hook: anim_on changes pixels (>0), anim_off suppresses animation (0) -> passed.
        binding_with_anim = {**BINDING, "reduced_motion_animator": lambda _app: nullcontext()}
        portal_pass = iter(["(<<true>>,)", "(<<false>>,)", "(<<true>>,)"])

        def pass_run(argv, **_kwargs):
            if argv[0] == "gsettings" and argv[1] == "get":
                return subprocess.CompletedProcess(argv, 0, "true\n", "")
            if argv[0] == "gsettings":
                return subprocess.CompletedProcess(argv, 0, "", "")
            return subprocess.CompletedProcess(argv, 0, next(portal_pass) + "\n", "")

        on_diffs = [
            {"identical_bytes": False, "changed_pixels": 128},
            {"identical_bytes": False, "changed_pixels": 128},
            {"identical_bytes": False, "changed_pixels": 128},
        ]
        off_diffs = [
            {"identical_bytes": False, "changed_pixels": 266},
            {"identical_bytes": True, "changed_pixels": 0},
            {"identical_bytes": True, "changed_pixels": 0},
            {"identical_bytes": False, "changed_pixels": 9509},
        ]
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/tool"), \
             patch.object(a11y.subprocess, "run", side_effect=pass_run), \
             patch.object(a11y, "_capture_frame_diffs", side_effect=[on_diffs, off_diffs]):
            root = Path(tmp)
            result = desktop.execute(binding_with_anim, "accessibility", "reduced-motion", root)
            self.assertEqual(result["status"], "passed")
            obs = _read_execution(root, "reduced-motion")["observations"]
            self.assertEqual(obs["anim_off_diffs"][1]["changed_pixels"], 0)

        # Broken-app negative control: frames STILL animate when enable-animations=false -> MUST FAIL.
        portal_broken = iter(["(<<true>>,)", "(<<false>>,)", "(<<true>>,)"])

        def broken_run(argv, **_kwargs):
            if argv[0] == "gsettings" and argv[1] == "get":
                return subprocess.CompletedProcess(argv, 0, "true\n", "")
            if argv[0] == "gsettings":
                return subprocess.CompletedProcess(argv, 0, "", "")
            return subprocess.CompletedProcess(argv, 0, next(portal_broken) + "\n", "")

        still_animating = [
            {"identical_bytes": False, "changed_pixels": 128},
            {"identical_bytes": False, "changed_pixels": 128},
            {"identical_bytes": False, "changed_pixels": 128},
        ]
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/tool"), \
             patch.object(a11y.subprocess, "run", side_effect=broken_run), \
             patch.object(a11y, "_capture_frame_diffs", side_effect=[on_diffs, still_animating]):
            root = Path(tmp)
            result = a11y.execute(binding_with_anim, "accessibility", "reduced-motion", root)
            self.assertEqual(result["status"], "failed")
            self.assertEqual(
                _read_execution(root, "reduced-motion")["observations"]["reason"],
                "installed-app-continued-animating-under-reduced-motion",
            )

        # Pixel diff helper sanity.
        self.assertEqual(a11y.count_changed_pixels(b"same", b"same"), 0)
        self.assertGreater(a11y.count_changed_pixels(b"aaaa", b"aaab"), 0)

        # Portal ignores toggle -> failed (negative control).
        def stale_run(argv, **_kwargs):
            if argv[0] == "gsettings" and argv[1] == "get":
                return subprocess.CompletedProcess(argv, 0, "true\n", "")
            if argv[0] == "gsettings":
                return subprocess.CompletedProcess(argv, 0, "", "")
            return subprocess.CompletedProcess(argv, 0, "(<<true>>,)\n", "")

        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/tool"), \
             patch.object(media, "time", Mock(monotonic=Mock(side_effect=[0, 0, 6, 7]))), \
             patch.object(a11y.subprocess, "run", side_effect=stale_run):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "reduced-motion", root)
            self.assertEqual(result["status"], "failed")
            self.assertEqual(
                _read_execution(root, "reduced-motion")["observations"]["reason"],
                "portal-did-not-reflect-reduced-motion-toggle",
            )

        # Unknown accessibility case remains unverified.
        with tempfile.TemporaryDirectory() as tmp:
            result = desktop.execute(BINDING, "accessibility", "unknown-case", Path(tmp))
            self.assertEqual(result["status"], "unverified")

    def test_overflow_and_reduced_motion_require_graphical_session_and_never_pass_empty_session(self):
        seen_sessions: list[dict] = []
        animations = "true"

        def recording_session_env(session: dict) -> dict:
            seen_sessions.append(dict(session))
            if "id" not in session:
                raise KeyError("id")
            return dict(session)

        def fake_run(argv, **_kwargs):
            nonlocal animations
            if argv[:2] == ["gsettings", "get"]:
                return subprocess.CompletedProcess(argv, 0, f"{animations}\n", "")
            if argv[:2] == ["gsettings", "set"]:
                animations = argv[-1]
                return subprocess.CompletedProcess(argv, 0, "", "")
            return subprocess.CompletedProcess(argv, 0, f"(<<{animations}>>,)\n", "")

        # When graphical_session() returns a populated session, neither driver passes {} to session_environment.
        with tempfile.TemporaryDirectory() as tmp, \
             patch.object(a11y, "session_environment", side_effect=recording_session_env), \
             patch.object(a11y.shutil, "which", return_value="/usr/bin/tool"), \
             patch.object(a11y.subprocess, "run", side_effect=fake_run):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "reduced-motion", root)
            self.assertEqual(result["status"], "unverified")
            self.assertEqual(
                _read_execution(root, "reduced-motion")["observations"]["reason"],
                "installed-app-reduced-motion-animation-observation-not-yet-wired",
            )
            self.assertTrue(seen_sessions)
            self.assertTrue(all(s.get("id") == "1" for s in seen_sessions))

        # When graphical_session() raises CaseUnavailable, both drivers fail closed to unverified (never KeyError).
        for case in ("overflow-and-large-text", "reduced-motion"):
            with tempfile.TemporaryDirectory() as tmp, \
                 patch.object(a11y, "graphical_session", side_effect=CaseUnavailable("no-graphical-session")):
                result = a11y.execute(BINDING, "accessibility", case, Path(tmp))
                self.assertEqual(result["status"], "unverified")

    def test_atspi_text_attributes_parses_webkitgtk_semicolon_string_and_rejects_missing_keys(self):
        webkit_str = (
            "style:normal;direction:ltr;size:11pt;invisible:false;weight:400;"
            "fg-color:28,27,26;editable:false;language:en;family-name:Inter;indent:0"
        )
        parsed = a11y.parse_atspi_attributes(webkit_str)
        self.assertEqual(parsed["family-name"], "Inter")
        self.assertEqual(parsed["size"], "11pt")
        self.assertEqual(parsed["fg-color"], "28,27,26")
        self.assertEqual(parsed["weight"], "400")

        rich_api = _make_api([
            FakeNode(
                API.ROLE_HEADING,
                "Starting Painted Wolf Code",
                text="Starting Painted Wolf Code",
                attrs=webkit_str,
                role_name="paragraph",
            ),
        ])
        with tempfile.TemporaryDirectory() as tmp, patch.object(ui, "load_api", return_value=rich_api):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "atspi-text-attributes", root)
            self.assertEqual(result["status"], "passed")
            obs = _read_execution(root, "atspi-text-attributes")["observations"]
            self.assertEqual(obs["rich_sample_count"], 1)

        # Missing required key in semicolon string must still fail closed.
        missing_weight = "style:normal;size:11pt;fg-color:28,27,26;family-name:Inter"
        poor_api = _make_api([
            FakeNode(
                API.ROLE_HEADING,
                "Starting Painted Wolf Code",
                text="Starting Painted Wolf Code",
                attrs=missing_weight,
                role_name="paragraph",
            ),
        ])
        with tempfile.TemporaryDirectory() as tmp, patch.object(ui, "load_api", return_value=poor_api):
            root = Path(tmp)
            result = a11y.execute(BINDING, "accessibility", "atspi-text-attributes", root)
            self.assertEqual(result["status"], "failed")
            self.assertEqual(
                _read_execution(root, "atspi-text-attributes")["observations"]["reason"],
                "atspi-text-attributes-missing-required-keys",
            )

    def test_dconf_service_runner_home_error_updates_activation_env_restarts_and_retries(self):
        with tempfile.TemporaryDirectory() as tmp:
            real_home = Path(tmp) / "paintedwolf-test"
            real_home.mkdir(parents=True, exist_ok=True)
            session = {"id": "3", "Type": "x11", "Desktop": "GNOME", "User": "1002", "DISPLAY": ":0"}
            calls: list[list[str]] = []
            gsettings_attempts = 0
            recovery: dict = {}

            def fake_run(argv, **_kwargs):
                nonlocal gsettings_attempts
                calls.append(list(argv))
                if argv[0] == "gsettings" and argv[1] == "set":
                    gsettings_attempts += 1
                    if gsettings_attempts == 1:
                        return subprocess.CompletedProcess(
                            argv,
                            0,
                            "",
                            '(process:30600): dconf-WARNING **: failed to commit changes to dconf: '
                            'Cannot open dconf database: Failed to open file "/home/runner/.config/dconf/user": Permission denied',
                        )
                    return subprocess.CompletedProcess(argv, 0, "", "")
                return subprocess.CompletedProcess(argv, 0, "", "")

            with patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=fake_run):
                stderr = a11y._gsettings_set(
                    session,
                    "org.gnome.desktop.interface",
                    "text-scaling-factor",
                    "1.5",
                    binding=BINDING,
                    recovery_out=recovery,
                )

            self.assertEqual(stderr, "")
            self.assertEqual(gsettings_attempts, 2)
            self.assertTrue(recovery["attempted"])
            self.assertTrue(recovery["recovered"])
            self.assertEqual(recovery["stale_path"], "/home/runner/.config/dconf/user")
            self.assertEqual(recovery["dbus_update_rc"], 0)
            self.assertEqual(recovery["systemctl_set_env_rc"], 0)
            self.assertEqual(recovery["systemctl_restart_dconf_rc"], 0)
            self.assertEqual(recovery["retry_returncode"], 0)
            self.assertTrue((real_home / ".config" / "dconf").is_dir())
            self.assertIn(
                [
                    "/usr/bin/dbus-update-activation-environment",
                    "--systemd",
                    f"HOME={real_home}",
                    f"XDG_CONFIG_HOME={real_home / '.config'}",
                ],
                calls,
            )
            self.assertIn(
                [
                    "/usr/bin/systemctl",
                    "--user",
                    "set-environment",
                    f"HOME={real_home}",
                    f"XDG_CONFIG_HOME={real_home / '.config'}",
                ],
                calls,
            )
            self.assertIn(["/usr/bin/systemctl", "--user", "restart", "dconf.service"], calls)

    def test_dconf_write_falls_back_to_pkill_when_systemctl_restart_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            real_home = Path(tmp) / "paintedwolf-test"
            real_home.mkdir(parents=True, exist_ok=True)
            session = {"id": "3", "Type": "x11", "Desktop": "GNOME", "User": "1002", "DISPLAY": ":0"}
            calls: list[list[str]] = []
            dconf_attempts = 0

            def fake_run(argv, **_kwargs):
                nonlocal dconf_attempts
                calls.append(list(argv))
                if argv[0] == "dconf" and argv[1] == "write":
                    dconf_attempts += 1
                    if dconf_attempts == 1:
                        return subprocess.CompletedProcess(
                            argv,
                            1,
                            "",
                            'error: Cannot open dconf database: Failed to open file "/home/runner/.config/dconf/user": Permission denied',
                        )
                    return subprocess.CompletedProcess(argv, 0, "", "")
                if argv[0].endswith("dbus-update-activation-environment") and "--systemd" in argv:
                    return subprocess.CompletedProcess(argv, 1, "", "no systemd")
                if argv[0].endswith("systemctl") and "restart" in argv:
                    return subprocess.CompletedProcess(argv, 1, "", "Failed to connect to bus")
                return subprocess.CompletedProcess(argv, 0, "", "")

            with patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=fake_run):
                result = a11y._dconf_write(
                    session,
                    "/org/gnome/desktop/interface/text-scaling-factor",
                    "1.5",
                    binding=BINDING,
                )

            self.assertEqual(result["returncode"], 0)
            self.assertTrue(result["dconf_env_recovered"])
            self.assertTrue(result["dconf_env_recovery"]["recovered"])
            self.assertEqual(result["dconf_env_recovery"]["systemctl_restart_dconf_rc"], 1)
            self.assertEqual(result["dconf_env_recovery"]["pkill_dconf_rc"], 0)
            self.assertEqual(dconf_attempts, 2)
            self.assertIn(
                [
                    "/usr/bin/dbus-update-activation-environment",
                    f"HOME={real_home}",
                    f"XDG_CONFIG_HOME={real_home / '.config'}",
                ],
                calls,
            )
            self.assertIn(["/usr/bin/pkill", "-u", "1002", "-x", "dconf-service"], calls)

    def test_dconf_recovery_refused_outside_disposable_rehearsal_boundary(self):
        with tempfile.TemporaryDirectory() as tmp:
            ordinary_home = Path(tmp) / "alice"
            ordinary_home.mkdir(parents=True, exist_ok=True)
            session = {"id": "3", "Type": "x11", "Desktop": "GNOME", "User": "1002", "DISPLAY": ":0"}
            calls: list[list[str]] = []

            def fake_run(argv, **_kwargs):
                calls.append(list(argv))
                return subprocess.CompletedProcess(
                    argv,
                    1,
                    "",
                    'error: Cannot open dconf database: Failed to open file "/home/runner/.config/dconf/user": Permission denied',
                )

            # Ordinary graphical session (no owned disposable guest marker): execute() fails closed before any command.
            with patch.object(
                a11y,
                "require_owned_guest",
                side_effect=FileNotFoundError("/etc/paintedwolf-qualification.json"),
            ), patch.object(a11y.subprocess, "run", side_effect=fake_run):
                result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", Path(tmp) / "out")
            self.assertEqual(result["status"], "failed")
            self.assertEqual(calls, [])

            # Direct _gsettings_set in ordinary session refuses activation-env mutation and dconf-service signaling.
            with patch.object(
                a11y,
                "require_owned_guest",
                side_effect=FileNotFoundError("/etc/paintedwolf-qualification.json"),
            ), patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(ordinary_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=fake_run):
                with self.assertRaises(FileNotFoundError):
                    a11y._gsettings_set(
                        session,
                        "org.gnome.desktop.interface",
                        "text-scaling-factor",
                        "1.5",
                        binding=BINDING,
                    )
            self.assertEqual(calls, [["gsettings", "set", "org.gnome.desktop.interface", "text-scaling-factor", "1.5"]])
            self.assertFalse((ordinary_home / ".config" / "dconf").exists())

            # Missing binding refuses recovery in _dconf_write.
            calls.clear()
            with patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(ordinary_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=fake_run):
                with self.assertRaises(ValueError):
                    a11y._dconf_write(session, "/org/gnome/desktop/interface/text-scaling-factor", "1.5")
            self.assertEqual(calls, [["dconf", "write", "/org/gnome/desktop/interface/text-scaling-factor", "1.5"]])

            # Mismatched session UID (process UID != session User) refuses activation-env mutation and pkill.
            calls.clear()
            with patch.object(a11y.os, "getuid", return_value=1000), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(ordinary_home))), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=fake_run):
                with self.assertRaises(ValueError):
                    a11y._ensure_dconf_session_environment(session, binding=BINDING, restart_service=True)
            self.assertEqual(calls, [])

    def test_already_valid_settings_and_genuine_permission_refusals_do_not_trigger_recovery(self):
        with tempfile.TemporaryDirectory() as tmp:
            real_home = Path(tmp) / "paintedwolf-test"
            real_home.mkdir(parents=True, exist_ok=True)
            session = {"id": "3", "Type": "x11", "Desktop": "GNOME", "User": "1002", "DISPLAY": ":0"}
            calls: list[list[str]] = []

            # 1. Already-valid clean writes never invoke activation-env updates or service restart.
            def clean_run(argv, **_kwargs):
                calls.append(list(argv))
                return subprocess.CompletedProcess(argv, 0, "", "")

            recovery: dict = {}
            with patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=clean_run):
                stderr = a11y._gsettings_set(
                    session,
                    "org.gnome.desktop.interface",
                    "text-scaling-factor",
                    "1.0",
                    binding=BINDING,
                    recovery_out=recovery,
                )
                dconf_res = a11y._dconf_write(
                    session,
                    "/org/gnome/desktop/interface/text-scaling-factor",
                    "1.0",
                    binding=BINDING,
                )
            self.assertEqual(stderr, "")
            self.assertEqual(recovery, {})
            self.assertFalse(dconf_res["dconf_env_recovered"])
            self.assertNotIn("dconf_env_recovery", dconf_res)
            self.assertEqual(len(calls), 2)

            # 2. Genuine permission refusal on the session account's OWN dconf database does NOT trigger recovery.
            calls.clear()
            own_db_path = real_home / ".config" / "dconf" / "user"

            def own_permission_refusal_run(argv, **_kwargs):
                calls.append(list(argv))
                if argv[0] == "gsettings":
                    return subprocess.CompletedProcess(
                        argv,
                        0,
                        "",
                        f'dconf-WARNING **: failed to commit changes to dconf: '
                        f'Cannot open dconf database: Failed to open file "{own_db_path}": Permission denied',
                    )
                return subprocess.CompletedProcess(
                    argv,
                    1,
                    "",
                    f'error: Cannot open dconf database: Failed to open file "{own_db_path}": Permission denied',
                )

            recovery = {}
            with patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=own_permission_refusal_run):
                a11y._gsettings_set(
                    session,
                    "org.gnome.desktop.interface",
                    "text-scaling-factor",
                    "1.5",
                    binding=BINDING,
                    recovery_out=recovery,
                )
                dconf_res = a11y._dconf_write(
                    session,
                    "/org/gnome/desktop/interface/text-scaling-factor",
                    "1.5",
                    binding=BINDING,
                )
            self.assertEqual(recovery, {})
            self.assertEqual(dconf_res["returncode"], 1)
            self.assertFalse(dconf_res["dconf_env_recovered"])
            self.assertNotIn("dconf_env_recovery", dconf_res)
            self.assertEqual(len(calls), 2)

            # 3. Generic permission refusal without a foreign path does NOT trigger recovery.
            calls.clear()

            def generic_refusal_run(argv, **_kwargs):
                calls.append(list(argv))
                return subprocess.CompletedProcess(argv, 1, "", "error: Cannot open dconf database: Permission denied")

            with patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=generic_refusal_run):
                dconf_res = a11y._dconf_write(
                    session,
                    "/org/gnome/desktop/interface/text-scaling-factor",
                    "1.5",
                    binding=BINDING,
                )
            self.assertEqual(dconf_res["returncode"], 1)
            self.assertFalse(dconf_res["dconf_env_recovered"])
            self.assertEqual(len(calls), 1)

    def test_stale_activation_recovery_captures_actual_outcomes_and_preserves_scale_restore(self):
        with tempfile.TemporaryDirectory() as tmp:
            real_home = Path(tmp) / "paintedwolf-test"
            real_home.mkdir(parents=True, exist_ok=True)
            session = {"id": "3", "Type": "x11", "Desktop": "GNOME", "User": "1002", "DISPLAY": ":0"}

            # 1. Failed retry after recovery reports dconf_env_recovered=False and captures actual outcome.
            def persistent_failure_run(argv, **_kwargs):
                if argv[0] == "dconf" and argv[1] == "write":
                    return subprocess.CompletedProcess(
                        argv,
                        1,
                        "",
                        'error: Cannot open dconf database: Failed to open file "/home/runner/.config/dconf/user": Permission denied',
                    )
                return subprocess.CompletedProcess(argv, 0, "", "")

            with patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=persistent_failure_run):
                failed_res = a11y._dconf_write(
                    session,
                    "/org/gnome/desktop/interface/text-scaling-factor",
                    "1.5",
                    binding=BINDING,
                )
            self.assertEqual(failed_res["returncode"], 1)
            self.assertFalse(failed_res["dconf_env_recovered"])
            self.assertTrue(failed_res["dconf_env_recovery"]["attempted"])
            self.assertFalse(failed_res["dconf_env_recovery"]["recovered"])
            self.assertEqual(failed_res["dconf_env_recovery"]["retry_returncode"], 1)

            # 2. End-to-end disposable session: stale activation on first write recovers, passes, and restores typed 1.25 scale.
            default_api = _make_api([
                FakeNode(API.ROLE_HEADING, "Chats", text="Chats", attrs={"size": "8pt"}, extents=(99, 325, 33, 17)),
                FakeNode(API.ROLE_PUSH_BUTTON, "New chat", extents=(91, 272, 250, 34)),
            ])
            large_api = _make_api([
                FakeNode(API.ROLE_HEADING, "Chats", text="Chats", attrs={"size": "12pt"}, extents=(99, 347, 45, 24)),
                FakeNode(API.ROLE_PUSH_BUTTON, "New chat", extents=(91, 291, 250, 42)),
            ])
            state = {"scale": "1.25", "stale": True}

            def disposable_stale_run(argv, **_kwargs):
                if argv[:2] == ["gsettings", "get"]:
                    return subprocess.CompletedProcess(argv, 0, f"{state['scale']}\n", "")
                if argv[:2] == ["gsettings", "set"]:
                    if state["stale"]:
                        return subprocess.CompletedProcess(
                            argv,
                            0,
                            "",
                            '(process:30600): dconf-WARNING **: failed to commit changes to dconf: '
                            'Cannot open dconf database: Failed to open file "/home/runner/.config/dconf/user": Permission denied',
                        )
                    state["scale"] = argv[-1]
                    return subprocess.CompletedProcess(argv, 0, "", "")
                if argv and argv[0].endswith("systemctl") and "restart" in argv:
                    state["stale"] = False
                    return subprocess.CompletedProcess(argv, 0, "", "")
                if argv and argv[0] == "gdbus":
                    return subprocess.CompletedProcess(argv, 0, f"(<<{state['scale']}>>,)\n", "")
                return subprocess.CompletedProcess(argv, 0, "", "")

            out_root = Path(tmp) / "out-disposable"
            with patch.object(a11y, "graphical_session", return_value=session), \
                 patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=disposable_stale_run), \
                 patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
                 patch.object(ui, "load_api", side_effect=[default_api, large_api]):
                result = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", out_root)

            self.assertEqual(result["status"], "passed")
            self.assertEqual(state["scale"], "1.25")
            obs = _read_execution(out_root, "overflow-and-large-text")["observations"]
            self.assertTrue(obs["default_scale_probe"]["dconf_env_recovery"]["recovered"])
            self.assertEqual(
                obs["default_scale_probe"]["dconf_env_recovery"]["stale_path"],
                "/home/runner/.config/dconf/user",
            )
            self.assertEqual(obs["restore_scale_probe"]["expected"], 1.25)
            self.assertTrue(obs["restore_scale_probe"]["gsettings_matched"])

    def test_overflow_and_large_text_recovers_stale_portal_env_and_fails_closed_if_stuck(self):
        with tempfile.TemporaryDirectory() as tmp:
            real_home = Path(tmp) / "paintedwolf-test"
            real_home.mkdir()
            session = {"id": "4", "User": "1002", "Type": "x11", "Desktop": "GNOME"}
            default_api = _make_api([
                FakeNode(API.ROLE_HEADING, "Chats", text="Chats", attrs={"size": "9pt"}, extents=(99, 347, 37, 17)),
                FakeNode(API.ROLE_PUSH_BUTTON, "New chat", extents=(91, 291, 250, 34)),
            ])
            large_api = _make_api([
                FakeNode(API.ROLE_HEADING, "Chats", text="Chats", attrs={"size": "12pt"}, extents=(99, 347, 45, 24)),
                FakeNode(API.ROLE_PUSH_BUTTON, "New chat", extents=(91, 291, 250, 42)),
            ])
            state = {"scale": "1.0", "portal_stale": True, "allow_recover": True}
            recorded_commands: list[tuple[list[str], dict[str, str]]] = []

            def stale_portal_run(argv, **kwargs):
                recorded_commands.append((list(argv), dict(kwargs.get("env") or {})))
                if argv[:2] == ["gsettings", "get"]:
                    return subprocess.CompletedProcess(argv, 0, f"{state['scale']}\n", "")
                if argv[:2] == ["gsettings", "set"]:
                    state["scale"] = argv[-1]
                    return subprocess.CompletedProcess(argv, 0, "", "")
                if argv and argv[0].endswith("systemctl") and "restart" in argv:
                    if state["allow_recover"] and any("xdg-desktop-portal" in a for a in argv):
                        state["portal_stale"] = False
                    return subprocess.CompletedProcess(argv, 0, "", "")
                if argv and argv[0] == "gdbus":
                    shown = "1.0" if state["portal_stale"] else state["scale"]
                    return subprocess.CompletedProcess(argv, 0, f"(<<{shown}>>,)\n", "")
                return subprocess.CompletedProcess(argv, 0, "", "")

            out_ok = Path(tmp) / "out-ok"
            with patch.object(a11y, "graphical_session", return_value=session), \
                 patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=stale_portal_run), \
                 patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0), \
                 patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
                 patch.object(ui, "load_api", side_effect=[default_api, large_api]):
                res_ok = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", out_ok)

            self.assertEqual(res_ok["status"], "passed")
            obs_ok = _read_execution(out_ok, "overflow-and-large-text")["observations"]
            large_probe = obs_ok["large_scale_probe"]
            self.assertTrue(large_probe["gsettings_matched"])
            self.assertTrue(large_probe["portal_matched"])
            self.assertEqual(large_probe["portal_read"], "(<<1.5>>,)")
            self.assertTrue(large_probe["portal_env_recovery"]["recovered"])
            systemctl_cmds = [argv for argv, _ in recorded_commands if argv and argv[0].endswith("systemctl")]
            self.assertTrue(systemctl_cmds)
            for argv in systemctl_cmds:
                self.assertIn("--user", argv)
                if "restart" in argv:
                    self.assertIn(argv[-1], ("dconf.service", *a11y._PORTAL_SERVICES))
            for argv, env in recorded_commands:
                if argv and (argv[0].endswith("systemctl") or argv[0].endswith("dbus-update-activation-environment")):
                    self.assertEqual(env.get("HOME"), str(real_home))
                    self.assertEqual(env.get("XDG_CONFIG_HOME"), str(real_home / ".config"))
                    self.assertEqual(env.get("DBUS_SESSION_BUS_ADDRESS"), "unix:path=/run/user/1002/bus")

            # Negative control: if portal still stays stuck after restart, fail closed as unverified.
            state.update({"scale": "1.0", "portal_stale": True, "allow_recover": False})
            out_bad = Path(tmp) / "out-bad"
            with patch.object(a11y, "graphical_session", return_value=session), \
                 patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=stale_portal_run), \
                 patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0), \
                 patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
                 patch.object(ui, "load_api", side_effect=[default_api]):
                res_bad = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", out_bad)

            self.assertEqual(res_bad["status"], "unverified")
            obs_bad = _read_execution(out_bad, "overflow-and-large-text")["observations"]
            self.assertEqual(obs_bad["reason"], "desktop-settings-did-not-persist-text-scale")
            self.assertFalse(obs_bad["failure_observations"]["large_scale_probe"]["portal_env_recovery"]["recovered"])

    def test_portal_recovery_fails_closed_if_portal_dies_and_preserves_dconf_recovery(self):
        with tempfile.TemporaryDirectory() as tmp:
            real_home = Path(tmp) / "paintedwolf-test"
            real_home.mkdir()
            session = {"id": "4", "User": "1002", "Type": "x11", "Desktop": "GNOME"}
            default_api = _make_api([
                FakeNode(API.ROLE_HEADING, "Chats", text="Chats", attrs={"size": "9pt"}, extents=(99, 347, 37, 17)),
                FakeNode(API.ROLE_PUSH_BUTTON, "New chat", extents=(91, 291, 250, 34)),
            ])
            # Negative control: portal is initially stale, then fails/disappears after restart -> must fail closed.
            state = {"scale": "1.0", "portal_restarted": False}

            def dying_portal_run(argv, **_kwargs):
                if argv[:2] == ["gsettings", "get"]:
                    return subprocess.CompletedProcess(argv, 0, f"{state['scale']}\n", "")
                if argv[:2] == ["gsettings", "set"]:
                    state["scale"] = argv[-1]
                    return subprocess.CompletedProcess(argv, 0, "", "")
                if argv and argv[0].endswith("systemctl") and "restart" in argv:
                    if any("xdg-desktop-portal" in a for a in argv):
                        state["portal_restarted"] = True
                    return subprocess.CompletedProcess(argv, 0, "", "")
                if argv and argv[0] == "gdbus":
                    if state["portal_restarted"]:
                        return subprocess.CompletedProcess(argv, 1, "", "Error: org.freedesktop.portal.Desktop unavailable")
                    return subprocess.CompletedProcess(argv, 0, "(<<1.0>>,)\n", "")
                return subprocess.CompletedProcess(argv, 0, "", "")

            out_dead = Path(tmp) / "out-dead"
            with patch.object(a11y, "graphical_session", return_value=session), \
                 patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=dying_portal_run), \
                 patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0), \
                 patch.object(a11y, "_SCALE_SETTLE_TIMEOUT_S", 0.0), \
                 patch.object(ui, "load_api", side_effect=[default_api]):
                res_dead = a11y.execute(BINDING, "accessibility", "overflow-and-large-text", out_dead)

            self.assertEqual(res_dead["status"], "unverified")
            obs_dead = _read_execution(out_dead, "overflow-and-large-text")["observations"]
            self.assertEqual(obs_dead["reason"], "desktop-settings-did-not-persist-text-scale")
            dead_probe = obs_dead["failure_observations"]["large_scale_probe"]
            self.assertFalse(dead_probe["portal_matched"])
            self.assertFalse(dead_probe["portal_env_recovery"]["recovered"])

            # Combined path: dconf activation error recovery followed by stale-portal recovery preserves both records.
            combo = {"scale": "1.0", "dconf_fixed": False, "portal_stale": True}

            def combined_run(argv, **_kwargs):
                if argv[:2] == ["gsettings", "get"]:
                    return subprocess.CompletedProcess(argv, 0, f"{combo['scale']}\n", "")
                if argv[:2] == ["gsettings", "set"]:
                    if not combo["dconf_fixed"]:
                        return subprocess.CompletedProcess(
                            argv, 0, "",
                            "dconf-WARNING: failed to commit changes to dconf: Cannot open dconf database: Failed to create file '/home/runner/.config/dconf/user.TMP': Permission denied",
                        )
                    combo["scale"] = argv[-1]
                    return subprocess.CompletedProcess(argv, 0, "", "")
                if argv and argv[0].endswith("systemctl") and "restart" in argv:
                    if argv[-1] == "dconf.service":
                        combo["dconf_fixed"] = True
                    if any("xdg-desktop-portal" in a for a in argv):
                        combo["portal_stale"] = False
                    return subprocess.CompletedProcess(argv, 0, "", "")
                if argv and argv[0] == "gdbus":
                    shown = "1.0" if combo["portal_stale"] else combo["scale"]
                    return subprocess.CompletedProcess(argv, 0, f"(<<{shown}>>,)\n", "")
                return subprocess.CompletedProcess(argv, 0, "", "")

            with patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=combined_run), \
                 patch.object(a11y, "_SCALE_PROPAGATION_TIMEOUT_S", 0.0):
                probe = a11y._set_and_verify_text_scale(session, "1.5", 1.5, binding=BINDING)

            self.assertTrue(probe["gsettings_matched"])
            self.assertTrue(probe["portal_matched"])
            self.assertEqual(probe["portal_read"], "(<<1.5>>,)")
            self.assertTrue(probe["dconf_env_recovery"]["recovered"])
            self.assertTrue(probe["portal_env_recovery"]["recovered"])

    def test_stale_dconf_activation_path_matches_glib_unicode_curly_quotes(self):
        with tempfile.TemporaryDirectory() as tmp:
            real_home = Path(tmp) / "paintedwolf-test"
            real_home.mkdir()
            glib_stderr = (
                "error: GDBus.Error:org.gtk.GDBus.UnmappedGError.Quark._g_2dfile_2derror_2dquark.Code2: "
                "Cannot open dconf database: Failed to open file "
                "\u201c/home/runner/.config/dconf/user\u201d: Permission denied"
            )
            self.assertEqual(
                a11y._stale_dconf_activation_path(glib_stderr, real_home),
                "/home/runner/.config/dconf/user",
            )
            # Also verify full _dconf_write recovery path triggers on GLib curly-quoted stderr.
            session = {"id": "5", "Type": "x11", "Desktop": "GNOME", "User": "1002", "DISPLAY": ":0"}
            state = {"stale": True}

            def curly_quote_run(argv, **_kwargs):
                if argv[:2] == ["dconf", "write"]:
                    if state["stale"]:
                        return subprocess.CompletedProcess(argv, 1, "", glib_stderr)
                    return subprocess.CompletedProcess(argv, 0, "", "")
                if argv and argv[0].endswith("systemctl") and "restart" in argv:
                    state["stale"] = False
                    return subprocess.CompletedProcess(argv, 0, "", "")
                return subprocess.CompletedProcess(argv, 0, "", "")

            with patch.object(a11y.os, "getuid", return_value=1002), \
                 patch.object(a11y.pwd, "getpwuid", return_value=SimpleNamespace(pw_dir=str(real_home))), \
                 patch.object(a11y, "session_environment", return_value={"DBUS_SESSION_BUS_ADDRESS": "unix:path=/run/user/1002/bus"}), \
                 patch.object(a11y.shutil, "which", side_effect=lambda name: f"/usr/bin/{name}"), \
                 patch.object(a11y.subprocess, "run", side_effect=curly_quote_run):
                recovered = a11y._dconf_write(
                    session,
                    "/org/gnome/desktop/interface/text-scaling-factor",
                    "1.5",
                    binding=BINDING,
                )
            self.assertEqual(recovered["returncode"], 0)
            self.assertTrue(recovered["dconf_env_recovered"])
            self.assertEqual(
                recovered["dconf_env_recovery"]["stale_path"],
                "/home/runner/.config/dconf/user",
            )

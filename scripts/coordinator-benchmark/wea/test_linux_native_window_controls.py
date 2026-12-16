"""Controls for Linux X11 focus ownership and fresh screenshot custody."""

from contextlib import ExitStack, contextmanager, redirect_stdout
import io
import json
from pathlib import Path
import subprocess
from types import SimpleNamespace
import struct
import sys
import tempfile
import unittest
from unittest.mock import Mock, patch

from wea import desktop_driver, native_den_linux as den


def _png(width, height):
    return b"\x89PNG\r\n\x1a\n" + struct.pack(">I", 13) + b"IHDR" + struct.pack(">II", width, height)


def _response(returncode=0, stdout="", stderr=""):
    return SimpleNamespace(returncode=returncode, stdout=stdout, stderr=stderr)


class TestLinuxNativeWindowControls(unittest.TestCase):
    def test_key_dispatch_checks_the_foreground_xid_after_focusing(self):
        for failure in (None, "xdotool absent", "focus failed", "focus changed", "focused lookup failed", "key failed"):
            with self.subTest(failure=failure):
                def run(command, **_):
                    operation = command[1]
                    if operation == "windowfocus":
                        self.assertEqual(command, ["xdotool", "windowfocus", "--sync", "321"])
                        return _response(1, stderr="focus denied") if failure == "focus failed" else _response()
                    if operation == "getwindowfocus":
                        return _response(int(failure == "focused lookup failed"), "322\n" if failure == "focus changed" else "321\n")
                    self.assertEqual(command, ["xdotool", "key", "--window", "321", "Return"])
                    return _response(int(failure == "key failed"))

                with patch.object(den.shutil, "which", return_value=None if failure == "xdotool absent" else "/bin/xdotool"), \
                        patch.object(den.subprocess, "run", side_effect=run) as invoked:
                    receipt = den._send_x11_key(321, "Return")
                self.assertEqual(receipt["sent"], failure is None)
                commands = [c.args[0][1] for c in invoked.call_args_list]
                expected = {
                    "xdotool absent": [], "focus failed": ["windowfocus"],
                    "focus changed": ["windowfocus", "getwindowfocus"], "focused lookup failed": ["windowfocus", "getwindowfocus"],
                }
                self.assertEqual(commands, expected.get(failure, ["windowfocus", "getwindowfocus", "key"]))

    def test_capture_replaces_the_destination_only_with_fresh_valid_bytes(self):
        for result in ("import", "xwd+convert", "none"):
            with self.subTest(result=result), tempfile.TemporaryDirectory() as tmp:
                dest = Path(tmp) / "den.png"
                old = _png(222, 333)
                fresh = _png(900, 600)
                dest.write_bytes(old)

                def run(command, **_):
                    executable = command[0]
                    if executable == "import":
                        self.assertEqual(command[1:3], ["-window", "0x141"])
                        if result == "import":
                            Path(command[-1]).write_bytes(fresh)
                        elif result == "none":
                            Path(command[-1]).write_bytes(fresh)
                        return _response(1 if result == "none" else 0)
                    if executable == "xwd":
                        self.assertEqual(command[1:3], ["-id", "0x141"])
                        Path(command[-1]).write_bytes(b"current XWD capture")
                        return _response()
                    self.assertEqual(Path(command[1]).read_bytes(), b"current XWD capture")
                    if result == "xwd+convert":
                        Path(command[-1]).write_bytes(fresh)
                    return _response()

                with patch.object(den.shutil, "which", side_effect=lambda name: f"/bin/{name}"), \
                        patch.object(den.subprocess, "run", side_effect=run):
                    receipt = den._capture_x11_window_png(321, dest)
                self.assertEqual(receipt["tool"], result)
                self.assertEqual(receipt["valid_png"], result != "none")
                self.assertEqual(dest.read_bytes(), old if result == "none" else fresh)
                self.assertEqual(list(Path(tmp).iterdir()), [dest])
                if result != "none":
                    self.assertEqual((receipt["width"], receipt["height"]), (900, 600))
                else:
                    self.assertEqual(receipt["sha256"], "")

    def test_window_search_requires_geometry_verification_to_be_available(self):
        with patch.object(den.shutil, "which", side_effect=lambda name: "/bin/xdotool" if name == "xdotool" else None), \
                patch.object(den.subprocess, "run") as run:
            self.assertFalse(den._is_viewable_x11_window(123))
            with self.assertRaisesRegex(RuntimeError, "xwininfo_not_found"):
                den._find_x11_window_for_pid(321)
        run.assert_not_called()

    def test_accessibility_observation_is_bounded_to_the_selected_process(self):
        def node(name, *, pid=901, children=(), focused=False, role="application", geometry=True):
            component = SimpleNamespace(get_extents=lambda _: SimpleNamespace(x=20, y=30, width=80, height=40)) if geometry else None
            return Mock(get_name=Mock(return_value=name), get_process_id=Mock(return_value=pid),
                        get_child_count=Mock(return_value=len(children)), get_child_at_index=Mock(side_effect=children.__getitem__),
                        get_state_set=Mock(return_value=SimpleNamespace(contains=lambda _: focused)), get_role_name=Mock(return_value=role),
                        get_component_iface=Mock(return_value=component),
                        get_action_iface=Mock(return_value=Mock(get_n_actions=Mock(return_value=1), do_action=Mock(return_value=True))))

        foreign_button = node("Save approvals", focused=True, role="push button", pid=902)
        foreign = node("Other Den", pid=902, children=(foreign_button,))
        button = node("Save approvals", focused=True, role="push button")
        hidden = node("Draft", geometry=False, role="label")
        selected = node("Owned Den", children=(button, hidden, None))
        desktop = node("desktop", children=(None, foreign, selected))
        atspi = SimpleNamespace(get_desktop=lambda _: desktop, StateType=SimpleNamespace(FOCUSED="focused"),
                                CoordType=SimpleNamespace(WINDOW="window"))
        gi = SimpleNamespace(require_version=Mock())
        with patch.dict(sys.modules, {"gi": gi, "gi.repository": SimpleNamespace(Atspi=atspi)}):
            focused, focus_id = den._probe_atspi_focus(901)
            self.assertNotIn("focused_name", focused)
            self.assertNotIn("focused_key", focused)
            self.assertEqual(focused["focused_role"], "push button")
            self.assertEqual(focused["focused_center"], [60, 50])
            self.assertNotIn("app_name", focused)
            self.assertEqual(den._probe_atspi(901), focused)
            button.get_name.return_value = "Cancel approvals"
            focused_changed, focus_id_changed = den._probe_atspi_focus(901)
            self.assertEqual(focused_changed["focused_role"], "push button")
            self.assertNotEqual(focus_id_changed, focus_id)
            button.get_name.return_value = "Save approvals"
            collected = den._collect_atspi_nodes(901, max_nodes=3)
            self.assertEqual(collected, [
                {"role": "application", "center": [60, 50]},
                {"role": "push button", "center": [60, 50]},
                {"role": "label", "center": None},
            ])
            hit = den._activate_atspi_match(901, [" APPROVALS "])
            self.assertTrue(hit["invoked"])
            self.assertEqual(hit["center"], [60, 50])
            self.assertEqual(hit["role"], "push button")
            self.assertNotIn("name", hit)
            exact = den._activate_atspi_button(901, " save approvals ", invoke=False)
            self.assertEqual((exact["found"], exact["invoked"], exact["method"]), (True, False, "atspi_locate"))
            self.assertNotIn("name", exact)
            button.get_action_iface.return_value.do_action.assert_called_once_with(0)
            foreign_button.get_action_iface.assert_not_called()
            self.assertEqual(den._probe_atspi(903)["reason"], "pid_not_in_atspi_desktop")
            self.assertEqual(den._collect_atspi_nodes(903), [])
            self.assertFalse(den._activate_atspi_match(901, ["missing"])["found"])
            self.assertFalse(den._activate_atspi_button(901, "approvals")["found"])
            button.get_state_set.return_value = SimpleNamespace(contains=lambda _: False)
            unfocused, unfocused_id = den._probe_atspi_focus(901)
            self.assertEqual(unfocused["focused_role"], "")
            self.assertIsNone(unfocused["focused_center"])
            self.assertEqual(unfocused_id, "")

    def test_tauri_receipt_requires_observed_navigation_and_scoped_readback(self):
        for fault in (None, "static UI", "no native chat", "cold engine"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp).resolve(strict=True)
                out = root / "evidence"
                app = root / "den"
                app.write_bytes(b"fixture app")
                seed = root / "seed.db"
                seed.write_bytes(b"fixture DB")
                seed.with_name(seed.name + "-wal").write_bytes(b"fixture WAL")
                proc = Mock(pid=901, poll=Mock(return_value=None))
                cleanup = []

                @contextmanager
                def serve(engine, config, resources):
                    self.assertEqual(engine, root / "engine")
                    self.assertEqual(resources, root / "resources")
                    self.assertEqual((config / "store.db").read_bytes(), b"fixture DB")
                    self.assertEqual((config / "store.db-wal").read_bytes(), b"fixture WAL")
                    try:
                        yield SimpleNamespace(pid=902), "http://127.0.0.1:41234", "fixture-token"
                    finally:
                        cleanup.append("engine")

                def shot(xid, dest):
                    self.assertEqual(xid, 900)
                    width = 800 if fault == "static UI" or dest.stem.endswith(("-before", "-step2")) else 801
                    dest.write_bytes(_png(width, 600))
                    return {"tool": "fixture", **den.parse_png_info(dest)}

                def start(cmd, *, env, **_):
                    self.assertEqual(cmd, [str(app)])
                    self.assertEqual(env["LYCAON_ATTACH_ONLY"], "1")
                    self.assertEqual(env["LYCAON_E2E_API_URL"], "http://127.0.0.1:41234")
                    return proc

                steps = []

                def button(pid, label, *, invoke):
                    self.assertEqual(pid, proc.pid)
                    steps.append(label)
                    if label in ("Disable tips", "Balanced"):
                        return {"found": False}
                    if label == "Widen window to restore sidebar":
                        return {"found": True, "invoked": False}
                    return {"found": True, "invoked": False, "center": [50, 80]}

                def match(pid, hints, *, invoke):
                    self.assertEqual(pid, proc.pid)
                    self.assertTrue(invoke)
                    steps.extend(hints)
                    if fault == "no native chat" and hints == ["TB10 chat"]:
                        return {"found": False}
                    return {"found": True, "invoked": False, "center": [50, 80]}

                def api(url, token, path):
                    self.assertEqual((url, token), ("http://127.0.0.1:41234", "fixture-token"))
                    if fault == "cold engine" and path == "/health":
                        raise OSError("health unavailable")
                    if path == "/v1/preflight":
                        return {"probes": [{"tier": "catastrophic", "id": "engine", "code": "STARTUP"}]}
                    return {"path": path, "id": "session"}

                boot = {"engine_url": "http://127.0.0.1:41234", "engine_pid": 0,
                        "ready": fault != "cold engine", "health": None}
                fixtures = {
                    "collect_provenance": Mock(return_value={}),
                    "_serve_seeded_profile": Mock(side_effect=serve),
                    "_stop_owned_process": Mock(side_effect=lambda _: cleanup.append("app")),
                    "_find_x11_window_for_pid": Mock(return_value=900),
                    "_wait_for_spawned_engine": Mock(return_value=boot),
                    "_capture_x11_window_png": Mock(side_effect=shot),
                    "_probe_atspi_focus": Mock(return_value=({"available": True, "observed": True, "focused_role": "entry", "focused_center": [10, 20]}, "unchanged")),
                    "_advance_layout_choice": Mock(return_value=[{"step": "layout"}]),
                    "_collect_atspi_nodes": Mock(return_value=[{"name": "TB10 chat"}]),
                    "_activate_atspi_button": Mock(side_effect=button),
                    "_activate_atspi_match": Mock(side_effect=match),
                    "_click_x11_window_point": Mock(return_value={"sent": fault != "static UI"}),
                    "_send_x11_key": Mock(return_value={"sent": True}),
                    "_api_readback": Mock(side_effect=api),
                    "read_host_process_table": Mock(return_value={"available": True}),
                }
                with ExitStack() as mocks:
                    mocks.enter_context(patch.multiple(den, **fixtures))
                    mocks.enter_context(patch.object(den.subprocess, "Popen", side_effect=start))
                    mocks.enter_context(patch.object(den.subprocess, "run", return_value=_response()))
                    mocks.enter_context(patch.object(den.shutil, "which", return_value="/bin/xdotool"))
                    mocks.enter_context(patch.object(den.time, "sleep"))
                    receipt = den.run_linux_tauri_native(app, out, seed_store_db=seed, engine_bin=root / "engine",
                                                         engine_root=root / "resources", attach_seeded_engine=True, dismiss_onboarding=True,
                                                         open_project_hint="project", open_session_hint="chat", session_id="session")
                self.assertEqual(receipt["passed"], fault is None, receipt)
                self.assertEqual(receipt["app_pid"], 901)
                self.assertEqual(receipt["engine_pid"], 902)
                self.assertEqual(receipt["chat_opened"], fault not in ("no native chat", "static UI"))
                self.assertEqual(receipt["onboarding_dismiss_confirmed"], fault != "static UI")
                self.assertIn("/chat/project", steps)
                self.assertIn("Saved approvals", steps)
                self.assertEqual(receipt["api_readback"]["session"]["path"], "/v1/sessions/session")
                if fault in ("no native chat", "static UI"):
                    self.assertEqual(receipt["api_readback"]["preflight_stops"], [{"id": "engine", "code": "STARTUP"}])
                self.assertEqual(json.loads((out / "native-den-linux-tauri-receipt.json").read_text()), receipt)
                fixtures["read_host_process_table"].assert_called_once_with([901, 902])
                self.assertEqual(cleanup, ["app", "engine"])

    def test_webkit_parent_requires_its_own_window_and_a_native_focus_change(self):
        for fault in (None, "different PID", "no window", "hidden window", "terminated", "rejected setup", "no focus change"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                startup = {"xid": 0 if fault == "no window" else 487, "pid": 765 if fault == "different PID" else 764,
                           "title": "fixture window", "webkit_version": "4.1"}
                loaded = "terminated fixture" if fault == "terminated" else "loaded"
                setup = {"ok": fault != "rejected setup", "sessionId": "session"}
                def focus_frame(label):
                    return "ready " + json.dumps({"tagName": "INPUT", "ariaLabel": label, "key": "INPUT|" + label})

                before = focus_frame("sensitive-first")
                after = before if fault == "no focus change" else focus_frame("sensitive-second")
                frames = ["log that is not a protocol frame", "window " + json.dumps(startup), loaded,
                          "ready " + json.dumps(setup), before, before, after, 'ready {"active":true}']
                page = Mock(pid=764, stdin=io.StringIO(), stdout=io.StringIO("\n".join(frames)), poll=Mock(return_value=None))
                def capture(xid, dest):
                    self.assertEqual(xid, 487)
                    dest.write_bytes(_png(700, 600))
                    return {"tool": "fixture", **den.parse_png_info(dest)}

                with patch.object(den, "collect_provenance", return_value={}), \
                        patch.object(den.subprocess, "Popen", return_value=page), \
                        patch.object(den, "_is_viewable_x11_window", return_value=fault != "hidden window"), \
                        patch.object(den, "_capture_x11_window_png", side_effect=capture), \
                        patch.object(den, "_probe_atspi", return_value={"observed": True}), \
                        patch.object(den, "_send_x11_key", return_value={"sent": True}) as send, \
                        patch.object(den, "_api_readback", return_value={"id": "session"}) as readback, \
                        patch.object(den.time, "sleep"):
                    receipt = den.run_linux_native_den("http://127.0.0.1:4444", root, api_url="http://127.0.0.1:4445", token="fixture")
                self.assertEqual(receipt["passed"], fault is None)
                if fault in (None, "no focus change"):
                    self.assertEqual(send.call_count, 2)
                    self.assertNotIn("sensitive-", json.dumps(receipt))
                    for field in ("focus_before", "focus_after"):
                        self.assertEqual(receipt[field], {"tagName": "INPUT"})
                    self.assertEqual(page.stdin.getvalue().splitlines(), ["setup", "focus_state", "focus_state", "focus_state", "api_state", "quit"])
                    self.assertEqual(readback.call_args.args, ("http://127.0.0.1:4445", "fixture", "/v1/sessions/session"))
                else:
                    self.assertTrue(receipt["blocked_reason"])
                    send.assert_not_called()
                page.wait.assert_called_once_with(timeout=5)

    def test_webkit_child_protocol_reports_js_results_failures_and_shutdown(self):
        class GLError(Exception):
            message = "JavaScript failed"

        callbacks = {}
        window = Mock(get_window=Mock(return_value=SimpleNamespace(get_xid=lambda: 487)))
        view = Mock()

        def register(name, callback):
            callbacks[name] = callback

        view.connect.side_effect = register

        def evaluate(body, *options):
            callback = options[-1]
            self.assertIn(body, (den.SETUP_JS.replace("WEBKIT_VERSION", "2.50.1"), den.FOCUS_JS))
            if body == den.FOCUS_JS:
                view.call_async_javascript_function_finish.side_effect = GLError()
            else:
                view.call_async_javascript_function_finish.return_value = SimpleNamespace(to_json=lambda _: '{"ok":true}')
            callback(view, "result")

        view.call_async_javascript_function.side_effect = evaluate
        gtk = SimpleNamespace(Window=Mock(return_value=window), main_quit=Mock())

        def main():
            callbacks["load-changed"](view, "other")
            callbacks["load-changed"](view, "finished")
            callback = glib.io_add_watch.call_args.args[2]
            command = io.StringIO("setup\nfocus_state\ninvalid\nquit\n")
            for _ in range(3):
                self.assertTrue(callback(command, None))
            self.assertFalse(callback(command, None))
            callbacks["web-process-terminated"](view, SimpleNamespace(value_nick="crashed"))

        gtk.main = main
        glib = SimpleNamespace(Error=GLError, IOChannel=SimpleNamespace(unix_new=Mock(return_value="stdin")),
                               IO_IN=1, IO_HUP=2, io_add_watch=Mock())
        webkit = SimpleNamespace(WebView=Mock(return_value=view), UserScript=SimpleNamespace(new=Mock(return_value="setup script")),
                                 UserContentInjectedFrames=SimpleNamespace(TOP_FRAME="top"),
                                 UserScriptInjectionTime=SimpleNamespace(START="start"), LoadEvent=SimpleNamespace(FINISHED="finished"),
                                 get_major_version=lambda: 2, get_minor_version=lambda: 50, get_micro_version=lambda: 1)
        gi = SimpleNamespace(require_version=Mock())
        output = io.StringIO()
        with patch.dict(sys.modules, {"gi": gi, "gi.repository": SimpleNamespace(GLib=glib, Gtk=gtk, WebKit2=webkit)}), \
                patch.object(den.sys, "stdin", Mock(fileno=Mock(return_value=0))), redirect_stdout(output):
            self.assertEqual(den.run_page("http://127.0.0.1:4444"), 0)
        lines = output.getvalue().splitlines()
        self.assertEqual(json.loads(lines[0].removeprefix("window "))["xid"], 487)
        self.assertEqual(lines[1], "loaded")
        self.assertEqual([json.loads(line.removeprefix("ready ")) for line in lines[2:5]], [
            {"ok": True}, {"ok": False, "error": "JavaScript failed"}, {"ok": False, "error": "unknown command: invalid"},
        ])
        self.assertEqual(lines[-1], "terminated crashed")
        self.assertEqual(gtk.main_quit.call_count, 2)
        view.load_uri.assert_called_once_with("http://127.0.0.1:4444")

    def test_engine_boot_verifies_the_owned_process_and_local_listening_endpoint(self):
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp)
            log = profile / "tauri.log"
            log.write_text("server listening addr=192.0.2.1:1001\nserver listening addr=127.0.0.1:5010\n"
                           "server listening addr=127.0.0.1:5020\n")
            ps = "unknown\n101 900 unrelated command\n102 901 lycaon-dev serve\n103 900 lycaon-dev serve\n"
            response = io.BytesIO(b'{"status":"ok"}')
            proc = Mock(poll=Mock(return_value=None))
            with patch.object(den.subprocess, "run", return_value=_response(stdout=ps)), \
                    patch.object(den.urllib.request, "urlopen", side_effect=[OSError("not listening yet"), response]) as call, \
                    patch.object(den.time, "sleep"):
                ready = den._wait_for_spawned_engine(900, profile, log, token="fixture", timeout_s=2, proc=proc)
            self.assertEqual(ready, {"ready": True, "engine_url": "http://127.0.0.1:5020", "engine_pid": 103, "health": {"status": "ok"}})
            req = call.call_args.args[0]
            self.assertEqual(req.full_url, "http://127.0.0.1:5020/health")
            self.assertEqual(req.get_header("Authorization"), "Bearer fixture")
            proc.poll.return_value = 1
            proc.returncode = 1
            with self.assertRaisesRegex(RuntimeError, "tauri_app_exited_during_engine_boot"):
                den._wait_for_spawned_engine(900, profile, log, timeout_s=2, proc=proc)
            with patch.object(den.time, "monotonic", side_effect=[0, 1]):
                timed_out = den._wait_for_spawned_engine(900, profile, log, timeout_s=0.5)
            self.assertFalse(timed_out["ready"])
            proc.poll.return_value = None
            proc.wait.side_effect = [subprocess.TimeoutExpired("fixture", 10), 0]
            den._stop_owned_process(proc)
            proc.terminate.assert_called_once()
            proc.kill.assert_called_once()

    def test_tauri_receipt_and_stdout_omit_accessible_names_while_preserving_structural_proof(self):
        markers = [
            "TOKEN_BEFORE_FOCUS_991",
            "TOKEN_AFTER_FOCUS_992",
            "HOME_SENSITIVE_MARKER_111",
            "ONBOARD_MARKER_222",
            "CHOICE_MARKER_333",
            "PROJ_MARKER_444",
            "SESS_MARKER_555",
            "APPR_MARKER_666",
            "SAVED_MARKER_777",
            "CHAT_SENSITIVE_MARKER_888",
        ]
        focused_name = [markers[0]]

        def node(name, *, pid=901, children=(), focused=False, role="push button", x=20, y=30):
            component = SimpleNamespace(get_extents=lambda _: SimpleNamespace(x=x, y=y, width=80, height=40))
            name_fn = name if callable(name) else (lambda n=name: n)
            return Mock(
                get_name=Mock(side_effect=name_fn),
                get_process_id=Mock(return_value=pid),
                get_child_count=Mock(return_value=len(children)),
                get_child_at_index=Mock(side_effect=children.__getitem__),
                get_state_set=Mock(return_value=SimpleNamespace(contains=lambda _: focused)),
                get_role_name=Mock(return_value=role),
                get_component_iface=Mock(return_value=component),
                get_action_iface=Mock(return_value=Mock(get_n_actions=Mock(return_value=1), do_action=Mock(return_value=True))),
            )

        children = (
            node(lambda: focused_name[0], focused=True, role="push button", x=10, y=10),
            node(f"Workspace note {markers[2]}", role="label", x=30, y=40),
            node(f"How do you want to work? {markers[3]}", role="heading", x=40, y=50),
            node(f"Files and chat {markers[4]}", role="radio button", x=50, y=60),
            node("Continue", role="push button", x=60, y=70),
            node("Get started", role="push button", x=70, y=80),
            node("All projects", role="push button", x=80, y=90),
            node(f"/chat/project {markers[5]}", role="link", x=90, y=100),
            node(f"TB10 chat {markers[6]}", role="link", x=100, y=110),
            node("Workers", role="push button", x=110, y=120),
            node("Settings", role="push button", x=120, y=130),
            node(f"Approvals {markers[7]}", role="link", x=130, y=140),
            node(f"Saved approvals {markers[8]}", role="tab", x=140, y=150),
            node(f"Transcript entry {markers[9]}", role="paragraph", x=150, y=160),
        )
        app_node = node(markers[9], role="application", children=children, x=0, y=0)
        desktop = node("desktop", role="desktop frame", children=(app_node,))
        atspi = SimpleNamespace(
            get_desktop=lambda _: desktop,
            StateType=SimpleNamespace(FOCUSED="focused"),
            CoordType=SimpleNamespace(WINDOW="window"),
        )
        gi = SimpleNamespace(require_version=Mock())

        for focus_moves in (True, False):
            with self.subTest(focus_moves=focus_moves), tempfile.TemporaryDirectory() as tmp:
                focused_name[0] = markers[0]
                root = Path(tmp).resolve(strict=True)
                out_dir = root / "tauri-out"
                app = root / "painted-wolf-code"
                app.write_bytes(b"fixture app")
                proc = Mock(pid=901, poll=Mock(return_value=None))
                shot_n = [0]

                def send_key(xid, key_name="Tab"):
                    if focus_moves and key_name == "Tab":
                        focused_name[0] = markers[1]
                    return {"sent": True, "key": key_name, "window_id": xid}

                def shot(xid, dest):
                    shot_n[0] += 1
                    dest.write_bytes(_png(800 + shot_n[0], 600))
                    return {"tool": "fixture", **den.parse_png_info(dest)}

                boot = {"engine_url": "http://127.0.0.1:41234", "engine_pid": 902, "ready": True, "health": {"status": "ok"}}
                stdout_buf = io.StringIO()
                with patch.dict(sys.modules, {"gi": gi, "gi.repository": SimpleNamespace(Atspi=atspi)}), \
                        patch.object(den, "collect_provenance", return_value={}), \
                        patch.object(den, "_stop_owned_process"), \
                        patch.object(den, "_find_x11_window_for_pid", return_value=900), \
                        patch.object(den, "_wait_for_spawned_engine", return_value=boot), \
                        patch.object(den, "_capture_x11_window_png", side_effect=shot), \
                        patch.object(den, "_send_x11_key", side_effect=send_key), \
                        patch.object(den, "read_host_process_table", return_value={"available": True}), \
                        patch.object(den.subprocess, "Popen", return_value=proc), \
                        patch.object(den.time, "sleep"), \
                        patch.object(
                            desktop_driver,
                            "run_linux_tauri_native",
                            side_effect=lambda *a, **kw: den.run_linux_tauri_native(
                                *a,
                                dismiss_onboarding=True,
                                open_project_hint="project",
                                open_session_hint="chat",
                                **kw,
                            ),
                        ), \
                        redirect_stdout(stdout_buf):
                    rc = desktop_driver.main([
                        "--mode", "linux-tauri-native",
                        "--app-bin", str(app),
                        "--out", str(out_dir),
                    ])

                self.assertEqual(rc, 0)
                stdout_text = stdout_buf.getvalue()
                receipt_text = (out_dir / "native-den-linux-tauri-receipt.json").read_text(encoding="utf-8")
                receipt = json.loads(receipt_text)
                self.assertEqual(json.loads(stdout_text), receipt)
                self.assertTrue(receipt["passed"])
                self.assertEqual(receipt["atspi_focus_changed"], focus_moves)
                self.assertTrue(receipt["onboarding_dismiss_confirmed"])
                self.assertTrue(receipt["chat_opened"])

                for marker in markers:
                    self.assertNotIn(marker, receipt_text)
                    self.assertNotIn(marker, stdout_text)

                for array_key in ("atspi_home_nodes", "atspi_chat_nodes"):
                    self.assertTrue(receipt[array_key], array_key)
                    for entry in receipt[array_key]:
                        self.assertEqual(set(entry.keys()), {"role", "center"})

                for probe_key in ("atspi_before", "atspi_after_step1", "atspi_after", "atspi_observed"):
                    self.assertNotIn("focused_name", receipt[probe_key])
                    self.assertNotIn("focused_key", receipt[probe_key])
                    self.assertEqual(receipt[probe_key]["focused_role"], "push button")
                    self.assertEqual(receipt[probe_key]["focused_center"], [50, 30])

                for event_list_key in ("onboarding_dismiss_events", "navigation_events"):
                    self.assertTrue(receipt[event_list_key], event_list_key)
                    for ev in receipt[event_list_key]:
                        self.assertNotIn("name", ev)

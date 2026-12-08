"""Unit and broken-app negative-control tests for input/ime-and-dead-keys driver."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_ime_dead_keys
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"kind": "deb", "arch": "x86_64", "version": "1.1.0"},
}


class _FakeEntry:
    def __init__(self, role: int, *, visible: bool = True, focus_ok: bool = True, text_error: bool = False):
        self._role = role
        self._visible = visible
        self._focus_ok = focus_ok
        self._text_error = text_error
        self.text = ""
        self.focused = False

    def getRole(self) -> int:
        return self._role

    def queryComponent(self):
        def grab():
            if self._focus_ok:
                self.focused = True
                return True
            return False

        return SimpleNamespace(grabFocus=grab)

    def queryAction(self):
        def do_action(_idx: int):
            self.focused = True
            return True

        return SimpleNamespace(nActions=1, doAction=do_action)

    def queryText(self):
        if self._text_error:
            raise RuntimeError("text-interface-unavailable")
        return SimpleNamespace(getText=lambda _start, _end: self.text)


class _FakeApp:
    def __init__(
        self,
        *,
        session: dict | None = None,
        health_status: int = 200,
        poll_rc: int | None = None,
        capture_complete: bool | None = True,
        enter_error: Exception | None = None,
    ):
        self._health = health_status
        self._poll_rc = poll_rc
        self._enter_error = enter_error
        self.observations = {
            "session": session if session is not None else {"Type": "x11", "Display": ":99"},
            "output_limit": False,
        }
        if capture_complete is not None:
            self.observations["capture_complete"] = capture_complete
        self.process = SimpleNamespace(poll=lambda: self._poll_rc, returncode=self._poll_rc)
        self.stopped = False

    def __enter__(self):
        if self._enter_error is not None:
            raise self._enter_error
        return self

    def __exit__(self, *args):
        return False

    def request(self, method: str, path: str) -> dict:
        return {"status": self._health}

    def stop(self) -> None:
        self.stopped = True

    def streams(self) -> dict[str, bytes]:
        return {"app-stdout": b"", "app-stderr": b""}


class _FakeUI:
    ROLE_ENTRY = 1
    ROLE_TEXT = 2
    ROLE_DOCUMENT_WEB = 3

    def __init__(self, app: _FakeApp, entries: list[_FakeEntry]):
        self.app = app
        self.entries = entries
        self.api = SimpleNamespace(
            ROLE_ENTRY=self.ROLE_ENTRY,
            ROLE_TEXT=self.ROLE_TEXT,
            ROLE_DOCUMENT_WEB=self.ROLE_DOCUMENT_WEB,
        )

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def windows(self, deadline=None):
        yield ({"pid": 42}, object())

    def descendants(self, window, deadline=None):
        yield from self.entries

    def visible(self, node) -> bool:
        return getattr(node, "_visible", True)


class ImeDeadKeysDriverTests(unittest.TestCase):
    def _run_case(
        self,
        *,
        app: _FakeApp | None = None,
        entries: list[_FakeEntry] | None = None,
        ime_present: bool = True,
        ime_service: str = "org.freedesktop.IBus",
        xdotool_present: bool = True,
        compose_mode: str = "composed",
        preedit_mode: str = "composed",
        window_ok: bool = True,
        session_env: dict[str, str] | None = None,
    ) -> dict:
        app = app or _FakeApp()
        entry = _FakeEntry(_FakeUI.ROLE_ENTRY)
        ui_entries = entries if entries is not None else [entry]
        target_entry = ui_entries[0] if ui_entries else entry

        key_buffer: list[str] = []

        def fake_subprocess_run(cmd, **kwargs):
            if cmd[0] == "gdbus":
                bus_arg = cmd[-1]
                has_owner = ime_present and bus_arg == ime_service
                return SimpleNamespace(returncode=0, stdout=b"(true,)\n" if has_owner else b"(false,)\n", stderr=b"")
            if cmd[0] == "pgrep":
                return SimpleNamespace(returncode=1, stdout=b"", stderr=b"")
            if cmd[0] == "xdotool":
                keysym = cmd[-1]
                key_buffer.append(keysym)
                if key_buffer[-2:] == ["dead_acute", "e"]:
                    if compose_mode == "composed":
                        target_entry.text += "\u00e9"
                    elif compose_mode == "raw":
                        target_entry.text += "'e"
                elif key_buffer[-2:] == ["dead_tilde", "n"]:
                    if compose_mode == "composed":
                        target_entry.text += "\u00f1"
                    elif compose_mode == "raw":
                        target_entry.text += "~n"
                elif key_buffer[-5:] == ["ctrl+shift+u", "0", "0", "e", "8"]:
                    if preedit_mode == "premature_commit":
                        target_entry.text += "\u00e8"
                    elif preedit_mode == "preedit_visible":
                        target_entry.text += "u00e8"
                elif key_buffer[-6:] == ["ctrl+shift+u", "0", "0", "e", "8", "Return"]:
                    if preedit_mode == "composed":
                        target_entry.text += "\u00e8"
                    elif preedit_mode == "preedit_visible":
                        target_entry.text = target_entry.text[: -len("u00e8")] + "\u00e8"
                    elif preedit_mode == "raw":
                        target_entry.text += "u00e8"
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")
            return SimpleNamespace(returncode=1, stdout=b"", stderr=b"unexpected")

        def fake_which(name: str):
            if name == "xdotool" and not xdotool_present:
                return None
            return f"/usr/bin/{name}"

        win_return = {"visible": window_ok, "defunct": not window_ok, "sensitive": window_ok}
        env_patch = session_env if session_env is not None else {"DISPLAY": ":99", "GTK_IM_MODULE": "ibus"}

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.object(desktop_ime_dead_keys, "InstalledApp", return_value=app),
                mock.patch.object(desktop_ime_dead_keys, "session_environment", return_value=env_patch),
                mock.patch.object(desktop_ime_dead_keys, "interactive_window", return_value=win_return),
                mock.patch.object(desktop_ime_dead_keys, "DesktopUI", side_effect=lambda a: _FakeUI(a, ui_entries)),
                mock.patch.object(desktop_ime_dead_keys.shutil, "which", side_effect=fake_which),
                mock.patch.object(desktop_ime_dead_keys.subprocess, "run", side_effect=fake_subprocess_run),
                mock.patch.object(desktop_ime_dead_keys.time, "sleep", return_value=None),
            ):
                result = desktop_ime_dead_keys.execute_ime_dead_keys_case(BINDING, "input", "ime-and-dead-keys", root)
            doc = json.loads((root / "input" / "ime-and-dead-keys" / "execution.json").read_text())
            return {**result, "observations": doc["observations"]}

    def test_full_pass_with_active_ibus_dead_key_compose_and_ime_preedit(self):
        out = self._run_case()
        self.assertEqual(out["status"], "passed")
        self.assertEqual(out["observations"]["ime_daemon"]["backend"], "ibus")
        self.assertEqual(out["observations"]["sub_assertions"]["dead_key_compose"], "passed")
        self.assertEqual(out["observations"]["sub_assertions"]["ime_preedit_and_commit"], "passed")
        self.assertEqual(len(out["observations"]["dead_key_probes"]), 2)
        self.assertTrue(out["observations"]["ime_preedit"]["committed"])
        self.assertTrue(out["observations"]["ime_preedit"]["preedit_distinct_from_committed"])
        self.assertEqual(out["observations"]["ime_preedit"]["during_preedit"], "")
        self.assertEqual(out["observations"]["ime_preedit"]["after_commit"], "\u00e8")

    def test_preedit_must_be_distinct_from_committed_text(self):
        # Uncommitted preedit text (e.g. "u00e8") replaced by committed "\u00e8" on Return passes.
        distinct = self._run_case(preedit_mode="preedit_visible")
        self.assertEqual(distinct["status"], "passed")
        self.assertEqual(distinct["observations"]["ime_preedit"]["during_preedit"], "u00e8")
        self.assertEqual(distinct["observations"]["ime_preedit"]["after_commit"], "\u00e8")
        self.assertTrue(distinct["observations"]["ime_preedit"]["preedit_distinct_from_committed"])

        # If text is already committed during preedit before Return (during_preedit == after_commit), fail closed.
        premature = self._run_case(preedit_mode="premature_commit")
        self.assertEqual(premature["status"], "failed")
        self.assertIn("not distinct from committed text", premature["observations"]["reason"])

    def test_honest_unverified_when_ime_daemon_or_compose_unavailable(self):
        # Bare runner: no IBus/Fcitx5 running -> unverified
        no_ime = self._run_case(ime_present=False)
        self.assertEqual(no_ime["status"], "unverified")
        self.assertEqual(no_ime["observations"]["reason"], "ime-daemon-or-compose-unavailable")

        # Wayland without compositor-governed key-event device (refuses wtype!) -> unverified
        wayland_app = _FakeApp(session={"Type": "wayland"})
        wl = self._run_case(app=wayland_app, session_env={"XDG_SESSION_TYPE": "wayland", "GTK_IM_MODULE": "ibus"})
        self.assertEqual(wl["status"], "unverified")
        self.assertEqual(wl["observations"]["reason"], "ime-daemon-or-compose-unavailable")

        # Missing xdotool on X11 -> unverified
        no_xdotool = self._run_case(xdotool_present=False)
        self.assertEqual(no_xdotool["status"], "unverified")
        self.assertEqual(no_xdotool["observations"]["reason"], "ime-daemon-or-compose-unavailable")

        # Pre-launch CaseUnavailable with capture_complete=None MUST preserve unverified
        pre_launch = self._run_case(
            app=_FakeApp(capture_complete=None, enter_error=CaseUnavailable("no-graphical-session"))
        )
        self.assertEqual(pre_launch["status"], "unverified")
        self.assertEqual(pre_launch["observations"]["reason"], "no-graphical-session")

        # Dead-key compose passes but IME preedit is inactive -> honest partial unverified
        partial = self._run_case(preedit_mode="inactive")
        self.assertEqual(partial["status"], "unverified")
        self.assertEqual(partial["observations"]["sub_assertions"]["dead_key_compose"], "passed")
        self.assertIn("unverified", partial["observations"]["sub_assertions"]["ime_preedit_and_commit"])

    def test_broken_app_negative_controls_fail_closed(self):
        # Raw uncomposed dead-key fallback ('e instead of é) -> failed
        raw_dead = self._run_case(compose_mode="raw")
        self.assertEqual(raw_dead["status"], "failed")
        self.assertIn("raw uncomposed", raw_dead["observations"]["reason"])

        # Dead-key dropped silently -> failed
        dropped_dead = self._run_case(compose_mode="drop")
        self.assertEqual(dropped_dead["status"], "failed")

        # Raw uncomposed IME preedit (u00e8 instead of è) -> failed
        raw_ime = self._run_case(preedit_mode="raw")
        self.assertEqual(raw_ime["status"], "failed")
        self.assertIn("raw uncomposed", raw_ime["observations"]["reason"])

        # Missing AT-SPI editable entry -> failed
        no_entry = self._run_case(entries=[])
        self.assertEqual(no_entry["status"], "failed")

        # Unhealthy engine -> failed
        unhealthy = self._run_case(app=_FakeApp(health_status=503))
        self.assertEqual(unhealthy["status"], "failed")

        # Crashed app -> failed
        crashed = self._run_case(app=_FakeApp(poll_rc=-11))
        self.assertEqual(crashed["status"], "failed")

        # Window defunct / focus lost -> failed
        defunct = self._run_case(window_ok=False)
        self.assertEqual(defunct["status"], "failed")

        # Incomplete capture after app.stop() on passing run -> failed
        incomplete = self._run_case(app=_FakeApp(capture_complete=False))
        self.assertEqual(incomplete["status"], "failed")
        self.assertEqual(incomplete["observations"]["reason"], "installed-app-capture-incomplete-or-output-limit")

    def test_detect_ime_daemon_pgrep_fallback_and_fcitx5(self):
        # pgrep fallback when gdbus is absent and GTK_IM_MODULE is configured
        def fake_which(name: str):
            return "/usr/bin/pgrep" if name == "pgrep" else None

        def fake_run(cmd, **kwargs):
            return SimpleNamespace(returncode=0 if cmd[-1] == "fcitx5" else 1, stdout=b"", stderr=b"")

        with (
            mock.patch.object(desktop_ime_dead_keys.shutil, "which", side_effect=fake_which),
            mock.patch.object(desktop_ime_dead_keys.subprocess, "run", side_effect=fake_run),
        ):
            info = desktop_ime_dead_keys._detect_ime_daemon({"GTK_IM_MODULE": "fcitx"})
        self.assertEqual(info["backend"], "fcitx5")
        self.assertEqual(info["detection"], "process")

    def test_send_keysyms_errors_and_entry_helpers(self):
        with self.assertRaises(CaseUnavailable):
            desktop_ime_dead_keys._send_keysyms({"DISPLAY": ":99"}, "unsupported", ("e",))

        with mock.patch.object(
            desktop_ime_dead_keys.subprocess,
            "run",
            return_value=SimpleNamespace(returncode=1, stderr=b"bad display"),
        ):
            with self.assertRaises(CaseFailed):
                desktop_ime_dead_keys._send_keysyms({"DISPLAY": ":99"}, "xdotool-keysym", ("dead_acute",))

        # _focus_entry falls back to queryAction when grabFocus returns False
        entry = _FakeEntry(_FakeUI.ROLE_ENTRY, focus_ok=False)
        desktop_ime_dead_keys._focus_entry(entry)
        self.assertTrue(entry.focused)

        # _read_entry_text fails closed when queryText raises
        bad_entry = _FakeEntry(_FakeUI.ROLE_ENTRY, text_error=True)
        with self.assertRaises(CaseFailed):
            desktop_ime_dead_keys._read_entry_text(bad_entry)

    def test_find_editable_entry_skips_document_web_ancestor_and_selects_entry(self):
        doc_web = _FakeEntry(_FakeUI.ROLE_DOCUMENT_WEB, text_error=True)
        broken_entry = _FakeEntry(_FakeUI.ROLE_ENTRY, text_error=True)
        real_text = _FakeEntry(_FakeUI.ROLE_TEXT)
        fake_ui = _FakeUI(_FakeApp(), [doc_web, broken_entry, real_text])
        selected = desktop_ime_dead_keys._find_editable_entry(fake_ui)
        self.assertIs(selected, real_text)

        # Document-web or non-queryText entries fail closed rather than returning a non-editable container
        doc_only_ui = _FakeUI(_FakeApp(), [doc_web, broken_entry])
        with self.assertRaises(CaseFailed):
            desktop_ime_dead_keys._find_editable_entry(doc_only_ui)

    def test_unknown_case_and_desktop_dispatcher_routing(self):
        with tempfile.TemporaryDirectory() as tmp:
            unknown = desktop_ime_dead_keys.execute_ime_dead_keys_case(BINDING, "input", "other", Path(tmp))
            self.assertEqual(unknown["status"], "unverified")

            sentinel = {"status": "passed", "id": "sentinel"}
            with mock.patch.object(desktop, "execute_ime_dead_keys_case", return_value=sentinel) as mocked:
                out = desktop.execute(BINDING, "input", "ime-and-dead-keys", Path(tmp))
            self.assertEqual(out, sentinel)
            mocked.assert_called_once()

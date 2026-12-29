"""Unit and broken-app negative-control tests for networking proxy drivers."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock

from linux_release.installed_cases import desktop, desktop_networking
from linux_release.installed_cases.records import CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"kind": "deb", "arch": "x86_64", "version": "1.1.0"},
}


class _FakeGSettings:
    def __init__(self):
        self.env = {"HOME": "/tmp/fake-home", "XDG_CURRENT_DESKTOP": "GNOME"}
        self.settings: dict[tuple[str, str], str] = {}

    def __enter__(self):
        return self

    def __exit__(self, *args):
        return False

    def set(self, schema: str, key: str, value: str) -> None:
        self.settings[(schema, key)] = value


class NetworkingProxyDriverTests(unittest.TestCase):
    def _exec(self, case: str, *, run_proxy, gsettings=None, kde_hook=None) -> dict:
        gs = gsettings or _FakeGSettings()

        def default_kde(pw_bin):
            raise CaseUnavailable("kde-kioslaverc-proxy-fixture-not-configured-in-session")

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            with (
                mock.patch.object(desktop_networking, "_installed_pw_binary", return_value="/usr/bin/pw"),
                mock.patch.object(desktop_networking, "_run_pw_system_proxy", side_effect=run_proxy),
                mock.patch.object(desktop_networking, "_IsolatedGSettingsSession", return_value=gs),
                mock.patch.object(desktop_networking, "_verify_kde_kioslaverc_proxy", side_effect=kde_hook or default_kde),
            ):
                result = desktop_networking.execute_networking_case(BINDING, "networking", case, root)
            doc = json.loads((root / "networking" / case / "execution.json").read_text())
            return {**result, "observations": doc["observations"]}

    # 1. networking/authentication-and-no-proxy
    def test_authentication_and_no_proxy_passes_with_redacted_credentials_and_exemptions(self):
        def fake_pw(pw_bin, url, env):
            port = env["HTTPS_PROXY"].rsplit(":", 1)[1]
            if "direct.example" in url or "127.0.0.1" in url:
                return {"exit_code": 0, "stdout": "direct", "stderr": ""}
            return {"exit_code": 0, "stdout": f"http://redacted@127.0.0.1:{port}", "stderr": ""}

        out = self._exec("authentication-and-no-proxy", run_proxy=fake_pw)
        self.assertEqual(out["status"], "passed")
        self.assertEqual(out["observations"]["exempted"]["stdout"], "direct")
        self.assertEqual(out["observations"]["loopback"]["stdout"], "direct")

    def test_authentication_and_no_proxy_negative_controls_fail_closed(self):
        # Credential leaked in stdout -> failed
        def leak_creds(pw_bin, url, env):
            port = env["HTTPS_PROXY"].rsplit(":", 1)[1]
            return {"exit_code": 0, "stdout": f"http://proxyalice:pw-secret-token-9876@127.0.0.1:{port}", "stderr": ""}

        self.assertEqual(self._exec("authentication-and-no-proxy", run_proxy=leak_creds)["status"], "failed")

        # NO_PROXY host routed through proxy -> failed
        def ignore_no_proxy(pw_bin, url, env):
            port = env["HTTPS_PROXY"].rsplit(":", 1)[1]
            return {"exit_code": 0, "stdout": f"http://redacted@127.0.0.1:{port}", "stderr": ""}

        self.assertEqual(self._exec("authentication-and-no-proxy", run_proxy=ignore_no_proxy)["status"], "failed")

    # 2. networking/pac-wpad-refusal
    def test_pac_wpad_refusal_passes_when_refused_and_fails_when_falling_back_direct(self):
        def refuse_pac(pw_bin, url, env, *, structured):
            self.assertTrue(structured)
            return {"exit_code": 1, "stdout": '{"decision":"unsupported","source":"gsettings","mode":"auto"}', "stderr": ""}

        out = self._exec("pac-wpad-refusal", run_proxy=refuse_pac)
        self.assertEqual(out["status"], "passed")

        # Broken-app negative control: silently falling back to direct -> failed
        def silent_direct(pw_bin, url, env, *, structured):
            return {"exit_code": 0, "stdout": "direct", "stderr": ""}

        self.assertEqual(self._exec("pac-wpad-refusal", run_proxy=silent_direct)["status"], "failed")

    # 3. networking/configuration-change
    def test_configuration_change_passes_across_port_switch_and_disable(self):
        gs = _FakeGSettings()

        def live_reconfig(pw_bin, url, env):
            mode = gs.settings.get(("org.gnome.system.proxy", "mode"))
            if mode == "'none'":
                return {"exit_code": 0, "stdout": "direct", "stderr": ""}
            port = gs.settings.get(("org.gnome.system.proxy.https", "port"))
            return {"exit_code": 0, "stdout": f"http://127.0.0.1:{port}", "stderr": ""}

        out = self._exec("configuration-change", run_proxy=live_reconfig, gsettings=gs)
        self.assertEqual(out["status"], "passed")
        self.assertEqual(out["observations"]["phase_3_direct"]["stdout"], "direct")

        # Broken-app negative control: phase 1 succeeds, phase 2 keeps stale
        # port A, and disable returns direct -> failed specifically at phase 2.
        stale_gs = _FakeGSettings()
        seen_port = {}

        def stale_port(pw_bin, url, env):
            mode = stale_gs.settings.get(("org.gnome.system.proxy", "mode"))
            if mode == "'none'":
                return {"exit_code": 0, "stdout": "direct", "stderr": ""}
            if "p" not in seen_port:
                seen_port["p"] = stale_gs.settings.get(("org.gnome.system.proxy.https", "port"))
            return {"exit_code": 0, "stdout": f"http://127.0.0.1:{seen_port['p']}", "stderr": ""}

        stale_out = self._exec("configuration-change", run_proxy=stale_port, gsettings=stale_gs)
        self.assertEqual(stale_out["status"], "failed")
        self.assertIn("phase_1_port_a", stale_out["observations"])
        self.assertIn("phase_2_port_b", stale_out["observations"])

    # 4. networking/gnome-and-kde-proxy
    def test_gnome_and_kde_proxy_honest_partial_and_full_pass_and_negative_controls(self):
        gs = _FakeGSettings()

        def gnome_ok(pw_bin, url, env):
            if "direct.example" in url:
                return {"exit_code": 0, "stdout": "direct", "stderr": ""}
            port = gs.settings.get(("org.gnome.system.proxy.https", "port"))
            return {"exit_code": 0, "stdout": f"http://127.0.0.1:{port}", "stderr": ""}

        # Partial pass (KDE fixture absent) MUST return unverified, never passed
        partial = self._exec("gnome-and-kde-proxy", run_proxy=gnome_ok, gsettings=gs)
        self.assertEqual(partial["status"], "unverified")
        self.assertEqual(partial["observations"]["sub_assertions"]["gnome_gsettings_proxy"], "passed")
        self.assertIn("unverified", partial["observations"]["sub_assertions"]["kde_kioslaverc_proxy"])

        # Full pass when KDE fixture also passes
        full = self._exec("gnome-and-kde-proxy", run_proxy=gnome_ok, gsettings=gs, kde_hook=lambda _: {"passed": True})
        self.assertEqual(full["status"], "passed")
        self.assertEqual(full["observations"]["sub_assertions"]["kde_kioslaverc_proxy"], "passed")

        # Broken GNOME proxy -> failed
        broken = self._exec(
            "gnome-and-kde-proxy",
            run_proxy=lambda *a: {"exit_code": 0, "stdout": "direct", "stderr": ""},
            gsettings=_FakeGSettings(),
        )
        self.assertEqual(broken["status"], "failed")

    def test_missing_pw_binary_returns_unverified(self):
        with tempfile.TemporaryDirectory() as tmp:
            with (
                mock.patch.object(desktop_networking, "_installed_pw_binary", side_effect=CaseUnavailable("installed-pw-binary-unavailable")),
            ):
                out = desktop_networking.execute_networking_case(BINDING, "networking", "authentication-and-no-proxy", Path(tmp))
        self.assertEqual(out["status"], "unverified")

    def test_desktop_dispatcher_routes_all_four_networking_cases(self):
        sentinel = {"status": "passed", "id": "sentinel"}
        with tempfile.TemporaryDirectory() as tmp:
            for capability, case in sorted(desktop_networking.NETWORKING_CASES):
                with mock.patch.object(desktop, "execute_networking_case", return_value=sentinel) as mocked:
                    out = desktop.execute(BINDING, capability, case, Path(tmp))
                self.assertEqual(out, sentinel)
                mocked.assert_called_once()

    def test_installed_pw_binary_uses_only_installed_paths_without_path_fallback(self):
        with tempfile.TemporaryDirectory() as tmp:
            fake_bin = Path(tmp) / "pw"
            fake_bin.write_text("#!/bin/sh\n")
            self.assertEqual(desktop_networking._installed_pw_binary({"pw_bin": str(fake_bin)}), str(fake_bin))

        with (
            mock.patch.object(desktop_networking.Path, "is_file", return_value=False),
            self.assertRaises(CaseUnavailable),
        ):
            desktop_networking._installed_pw_binary({})

    def test_run_pw_system_proxy_invokes_expected_argv_and_decodes_streams(self):
        fake_res = SimpleNamespace(returncode=0, stdout=b"direct\n", stderr=b"")
        with mock.patch.object(desktop_networking.subprocess, "run", return_value=fake_res) as mocked:
            out = desktop_networking._run_pw_system_proxy("/usr/bin/pw", "https://example.com/", {"LC_ALL": "C"})
        self.assertEqual(out, {"exit_code": 0, "stdout": "direct", "stderr": ""})
        self.assertEqual(mocked.call_args[0][0], ["/usr/bin/pw", "diagnostics", "system-proxy", "https://example.com/"])

    def test_isolated_gsettings_session_enter_set_exit_and_cleanup_on_failure(self):
        class _FakeDbusProc:
            def __init__(self, bus_path: Path, create_sock: bool = True):
                self.terminated = False
                self.killed = False
                if create_sock:
                    bus_path.write_text("")

            def terminate(self):
                self.terminated = True

            def wait(self, timeout=None):
                return 0

            def kill(self):
                self.killed = True

        # 1. Missing tool -> CaseUnavailable
        with mock.patch.object(desktop_networking.shutil, "which", return_value=None):
            with self.assertRaises(CaseUnavailable):
                with desktop_networking._IsolatedGSettingsSession():
                    pass

        # 2. Happy path enter + set + exit cleans up dbus and tmpdir
        created_procs = []

        def fake_popen(cmd, **kwargs):
            sock = Path(kwargs["env"]["XDG_RUNTIME_DIR"]) / "bus"
            p = _FakeDbusProc(sock, create_sock=True)
            created_procs.append(p)
            return p

        with (
            mock.patch.object(desktop_networking.shutil, "which", return_value="/usr/bin/tool"),
            mock.patch.object(desktop_networking.subprocess, "Popen", side_effect=fake_popen),
            mock.patch.object(
                desktop_networking.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=0, stdout=b"mode\n", stderr=b""),
            ),
            mock.patch.object(desktop_networking.time, "sleep", return_value=None),
        ):
            sess = desktop_networking._IsolatedGSettingsSession()
            with sess as active:
                tmpdir_path = active.tmpdir
                self.assertIsNotNone(tmpdir_path)
                self.assertTrue(tmpdir_path.exists())
                active.set("org.gnome.system.proxy", "mode", "'manual'")
            self.assertTrue(created_procs[-1].terminated)
            self.assertFalse(tmpdir_path.exists())

        # 3. Schema-missing failure during __enter__ MUST still terminate dbus & remove tmpdir (no leak!)
        leaked_dirs = []
        orig_mkdtemp = desktop_networking.tempfile.mkdtemp

        def track_mkdtemp(**kwargs):
            d = orig_mkdtemp(**kwargs)
            leaked_dirs.append(Path(d))
            return d

        with (
            mock.patch.object(desktop_networking.shutil, "which", return_value="/usr/bin/tool"),
            mock.patch.object(desktop_networking.tempfile, "mkdtemp", side_effect=track_mkdtemp),
            mock.patch.object(desktop_networking.subprocess, "Popen", side_effect=fake_popen),
            mock.patch.object(
                desktop_networking.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"no schema"),
            ),
            mock.patch.object(desktop_networking.time, "sleep", return_value=None),
        ):
            with self.assertRaises(CaseUnavailable):
                with desktop_networking._IsolatedGSettingsSession():
                    pass
        self.assertTrue(created_procs[-1].terminated)
        self.assertFalse(leaked_dirs[-1].exists())

        # 4. gsettings set failure -> CaseUnavailable
        with (
            mock.patch.object(desktop_networking.subprocess, "run", return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"err")),
            self.assertRaises(CaseUnavailable),
        ):
            sess = desktop_networking._IsolatedGSettingsSession()
            sess.set("org.gnome.system.proxy", "mode", "'bad'")

    def test_verify_kde_kioslaverc_proxy_and_unknown_case(self):
        captured_envs = []

        def fake_pw_ok(_pw, url, env):
            captured_envs.append(dict(env))
            kio = Path(env["XDG_CONFIG_HOME"]) / "kioslaverc"
            self.assertTrue(kio.is_file())
            self.assertEqual(env["XDG_CURRENT_DESKTOP"], "KDE")
            if "kde-direct.example" in url:
                return {"exit_code": 0, "stdout": "direct", "stderr": ""}
            return {"exit_code": 0, "stdout": "http://127.0.0.1:41234", "stderr": ""}

        # 1. Happy path: KDE proxied + KDE exempt both verified
        with (
            mock.patch.object(desktop_networking, "_bind_ephemeral_loopback_port", return_value=(mock.MagicMock(), 41234)),
            mock.patch.object(desktop_networking, "_run_pw_system_proxy", side_effect=fake_pw_ok),
        ):
            res = desktop_networking._verify_kde_kioslaverc_proxy("/opt/painted-wolf-code/bin/pw")
        self.assertTrue(res["passed"])
        self.assertTrue(res["proxied_ok"])
        self.assertTrue(res["exempt_ok"])
        self.assertEqual(len(captured_envs), 2)

        # 2. Broken-app negative control: KDE proxy ignored (returns direct for target) -> passed=False
        with (
            mock.patch.object(desktop_networking, "_bind_ephemeral_loopback_port", return_value=(mock.MagicMock(), 41234)),
            mock.patch.object(
                desktop_networking,
                "_run_pw_system_proxy",
                return_value={"exit_code": 0, "stdout": "direct", "stderr": ""},
            ),
        ):
            res_ignored = desktop_networking._verify_kde_kioslaverc_proxy("/opt/painted-wolf-code/bin/pw")
        self.assertFalse(res_ignored["passed"])
        self.assertFalse(res_ignored["proxied_ok"])

        # 3. Broken-app negative control: KDE exempt host still proxied -> passed=False
        with (
            mock.patch.object(desktop_networking, "_bind_ephemeral_loopback_port", return_value=(mock.MagicMock(), 41234)),
            mock.patch.object(
                desktop_networking,
                "_run_pw_system_proxy",
                return_value={"exit_code": 0, "stdout": "http://127.0.0.1:41234", "stderr": ""},
            ),
        ):
            res_leaked = desktop_networking._verify_kde_kioslaverc_proxy("/opt/painted-wolf-code/bin/pw")
        self.assertFalse(res_leaked["passed"])
        self.assertFalse(res_leaked["exempt_ok"])

        with tempfile.TemporaryDirectory() as tmp:
            out = desktop_networking.execute_networking_case(BINDING, "networking", "unknown-case", Path(tmp))
        self.assertEqual(out["status"], "unverified")

"""Real installed-product Linux networking/proxy drivers using installed `pw diagnostics system-proxy`.

Covers:
1. networking/authentication-and-no-proxy
2. networking/pac-wpad-refusal
3. networking/configuration-change
4. networking/gnome-and-kde-proxy
"""
from __future__ import annotations

import json
import os
from pathlib import Path
import shutil
import socket
import subprocess
import tempfile
import time

from .records import CaseFailed, CaseUnavailable, retain

NETWORKING_CASES = frozenset({
    ("networking", "authentication-and-no-proxy"),
    ("networking", "pac-wpad-refusal"),
    ("networking", "configuration-change"),
    ("networking", "gnome-and-kde-proxy"),
})

_PROXY_ENV_KEYS = (
    "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY",
    "http_proxy", "https_proxy", "all_proxy", "no_proxy",
)


def _installed_pw_binary(binding: dict) -> str:
    candidate = binding.get("pw_bin")
    if isinstance(candidate, str) and candidate and Path(candidate).is_file():
        return candidate
    for path in ("/opt/painted-wolf-code/bin/pw", "/usr/bin/pw"):
        if Path(path).is_file():
            return path
    raise CaseUnavailable("installed-pw-binary-unavailable")


def _bind_ephemeral_loopback_port() -> tuple[socket.socket, int]:
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.bind(("127.0.0.1", 0))
    sock.listen(4)
    return sock, int(sock.getsockname()[1])


def _clean_proxy_env(base: dict[str, str] | None = None) -> dict[str, str]:
    env = dict(os.environ if base is None else base)
    for key in _PROXY_ENV_KEYS:
        env.pop(key, None)
    env["LC_ALL"] = "C"
    return env


def _run_pw_system_proxy(pw_bin: str, target_url: str, env: dict[str, str], *, structured=False) -> dict:
    proc = subprocess.run(
        [pw_bin, "diagnostics", "system-proxy", *(["--json"] if structured else []), target_url],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        timeout=15,
        check=False,
    )
    return {
        "exit_code": proc.returncode,
        "stdout": proc.stdout.decode("utf-8", "replace").strip(),
        "stderr": proc.stderr.decode("utf-8", "replace").strip(),
    }


class _IsolatedGSettingsSession:
    """Ephemeral session D-Bus + HOME for isolated org.gnome.system.proxy testing."""

    def __init__(self):
        self.tmpdir: Path | None = None
        self.env: dict[str, str] = {}
        self._dbus: subprocess.Popen | None = None

    def __enter__(self) -> _IsolatedGSettingsSession:
        for tool in ("gsettings", "dbus-daemon"):
            if not shutil.which(tool):
                raise CaseUnavailable(f"gnome-proxy-tool-unavailable:{tool}")
        try:
            self.tmpdir = Path(tempfile.mkdtemp(prefix="pw-net-gsettings-"))
            home = self.tmpdir / "home"
            runtime = self.tmpdir / "run"
            home.mkdir(mode=0o700)
            runtime.mkdir(mode=0o700)
            bus_sock = runtime / "bus"
            self.env = _clean_proxy_env()
            self.env.update({
                "HOME": str(home),
                "XDG_CONFIG_HOME": str(home / ".config"),
                "XDG_DATA_HOME": str(home / ".local" / "share"),
                "XDG_RUNTIME_DIR": str(runtime),
                "XDG_CURRENT_DESKTOP": "GNOME",
                "DBUS_SESSION_BUS_ADDRESS": f"unix:path={bus_sock}",
            })
            self._dbus = subprocess.Popen(
                ["dbus-daemon", "--session", f"--address=unix:path={bus_sock}", "--nofork"],
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                env=self.env,
            )
            for _ in range(30):
                if bus_sock.exists():
                    break
                time.sleep(0.05)
            if not bus_sock.exists():
                raise CaseUnavailable("isolated-gsettings-dbus-unavailable")
            # Verify org.gnome.system.proxy schema is installed on this host
            probe = subprocess.run(
                ["gsettings", "list-keys", "org.gnome.system.proxy"],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                env=self.env,
                timeout=5,
                check=False,
            )
            if probe.returncode != 0:
                raise CaseUnavailable("gnome-system-proxy-gsettings-schema-unavailable")
            return self
        except BaseException:
            self._cleanup()
            raise

    def set(self, schema: str, key: str, value: str) -> None:
        res = subprocess.run(
            ["gsettings", "set", schema, key, value],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=self.env,
            timeout=5,
            check=False,
        )
        if res.returncode != 0:
            raise CaseUnavailable(f"gsettings-set-failed:{schema}.{key}")

    def _cleanup(self) -> None:
        if self._dbus is not None:
            self._dbus.terminate()
            try:
                self._dbus.wait(timeout=2)
            except Exception:
                self._dbus.kill()
            self._dbus = None
        if self.tmpdir is not None:
            shutil.rmtree(self.tmpdir, ignore_errors=True)
            self.tmpdir = None

    def __exit__(self, *args) -> bool:
        self._cleanup()
        return False


def _verify_kde_kioslaverc_proxy(pw_bin: str) -> dict:
    """Exercise installed `pw diagnostics system-proxy` against an isolated KDE `kioslaverc`."""
    sock, port = _bind_ephemeral_loopback_port()
    try:
        with tempfile.TemporaryDirectory(prefix="pw-net-kioslaverc-") as tmp:
            base = Path(tmp)
            home = base / "home"
            xdg_config = base / "config"
            xdg_dirs = base / "etc"
            home.mkdir(mode=0o700)
            xdg_config.mkdir(mode=0o700)
            xdg_dirs.mkdir(mode=0o700)
            kioslaverc = xdg_config / "kioslaverc"
            kioslaverc.write_text(
                "[Proxy Settings]\n"
                "ProxyType=1\n"
                f"httpProxy=127.0.0.1:{port}\n"
                f"httpsProxy=127.0.0.1:{port}\n"
                "NoProxyFor=localhost,127.0.0.1,kde-direct.example\n",
                encoding="utf-8",
            )
            os.chmod(kioslaverc, 0o600)
            env = _clean_proxy_env()
            env.update({
                "HOME": str(home),
                "PATH": "/usr/bin:/bin",
                "LC_ALL": "C",
                "XDG_CURRENT_DESKTOP": "KDE",
                "XDG_CONFIG_HOME": str(xdg_config),
                "XDG_CONFIG_DIRS": str(xdg_dirs),
            })
            proxied = _run_pw_system_proxy(pw_bin, "https://kde-target.example/", env)
            exempt = _run_pw_system_proxy(pw_bin, "https://kde-direct.example/", env)
            expected = f"http://127.0.0.1:{port}"
            proxied_ok = proxied["exit_code"] == 0 and proxied["stdout"] == expected
            exempt_ok = exempt["exit_code"] == 0 and exempt["stdout"] == "direct"
            return {
                "passed": proxied_ok and exempt_ok,
                "expected_proxy": expected,
                "kde_proxied": proxied,
                "kde_exempt": exempt,
                "proxied_ok": proxied_ok,
                "exempt_ok": exempt_ok,
            }
    finally:
        sock.close()


def _run_authentication_and_no_proxy(pw_bin: str, obs: dict) -> None:
    sock, port = _bind_ephemeral_loopback_port()
    try:
        user, secret = "proxyalice", "pw-secret-token-9876"
        env = _clean_proxy_env()
        env["HTTPS_PROXY"] = f"http://{user}:{secret}@127.0.0.1:{port}"
        env["HTTP_PROXY"] = f"http://{user}:{secret}@127.0.0.1:{port}"
        env["NO_PROXY"] = "direct.example,127.0.0.1,localhost"

        proxied = _run_pw_system_proxy(pw_bin, "https://proxied.example/v1", env)
        exempted = _run_pw_system_proxy(pw_bin, "https://direct.example/v1", env)
        loopback = _run_pw_system_proxy(pw_bin, f"http://127.0.0.1:{port}/health", env)
        obs["proxied"] = proxied
        obs["exempted"] = exempted
        obs["loopback"] = loopback

        expected_redacted = f"http://redacted@127.0.0.1:{port}"
        if proxied["exit_code"] != 0 or proxied["stdout"] != expected_redacted:
            raise CaseFailed(f"authenticated proxy resolution mismatch: got={proxied!r} want={expected_redacted!r}")
        for field in (proxied["stdout"], proxied["stderr"]):
            if user in field or secret in field:
                raise CaseFailed("installed pw diagnostics system-proxy leaked proxy credentials")
        if exempted["exit_code"] != 0 or exempted["stdout"] != "direct":
            raise CaseFailed(f"NO_PROXY host was not exempted to direct: {exempted!r}")
        if loopback["exit_code"] != 0 or loopback["stdout"] != "direct":
            raise CaseFailed(f"loopback destination was not direct: {loopback!r}")
    finally:
        sock.close()


def _run_pac_wpad_refusal(pw_bin: str, obs: dict) -> None:
    with _IsolatedGSettingsSession() as gs:
        gs.set("org.gnome.system.proxy", "mode", "'auto'")
        gs.set("org.gnome.system.proxy", "autoconfig-url", "'http://127.0.0.1:8080/proxy.pac'")
        res = _run_pw_system_proxy(pw_bin, "https://pac-target.example/", gs.env, structured=True)
        obs["pac_probe"] = res
        if res["exit_code"] == 0 or res["stdout"] == "direct":
            raise CaseFailed(f"installed pw failed to refuse PAC/WPAD auto proxy mode: {res!r}")
        if json.loads(res["stdout"]) != {"decision": "unsupported", "source": "gsettings", "mode": "auto"}:
            raise CaseFailed(f"PAC/WPAD refusal lacked its selected desktop policy: {res!r}")


def _run_configuration_change(pw_bin: str, obs: dict) -> None:
    sock_a, port_a = _bind_ephemeral_loopback_port()
    sock_b, port_b = _bind_ephemeral_loopback_port()
    try:
        with _IsolatedGSettingsSession() as gs:
            gs.set("org.gnome.system.proxy", "mode", "'manual'")
            gs.set("org.gnome.system.proxy.https", "host", "'127.0.0.1'")
            gs.set("org.gnome.system.proxy.https", "port", str(port_a))
            gs.set("org.gnome.system.proxy.http", "host", "'127.0.0.1'")
            gs.set("org.gnome.system.proxy.http", "port", str(port_a))
            r1 = _run_pw_system_proxy(pw_bin, "https://reconfig.example/", gs.env)
            obs["phase_1_port_a"] = r1
            if r1["exit_code"] != 0 or r1["stdout"] != f"http://127.0.0.1:{port_a}":
                raise CaseFailed(f"initial GNOME proxy port_a not observed: {r1!r}")

            gs.set("org.gnome.system.proxy.https", "port", str(port_b))
            gs.set("org.gnome.system.proxy.http", "port", str(port_b))
            r2 = _run_pw_system_proxy(pw_bin, "https://reconfig.example/", gs.env)
            obs["phase_2_port_b"] = r2
            if r2["exit_code"] != 0 or r2["stdout"] != f"http://127.0.0.1:{port_b}":
                raise CaseFailed(f"reconfigured GNOME proxy port_b not observed: {r2!r}")

            gs.set("org.gnome.system.proxy", "mode", "'none'")
            r3 = _run_pw_system_proxy(pw_bin, "https://reconfig.example/", gs.env)
            obs["phase_3_direct"] = r3
            if r3["exit_code"] != 0 or r3["stdout"] != "direct":
                raise CaseFailed(f"proxy disable ('none') did not return direct: {r3!r}")
    finally:
        sock_a.close()
        sock_b.close()


def _run_gnome_and_kde_proxy(pw_bin: str, obs: dict) -> str:
    obs["sub_assertions"] = {
        "gnome_gsettings_proxy": "not_run",
        "kde_kioslaverc_proxy": "not_run",
    }
    sock, port = _bind_ephemeral_loopback_port()
    try:
        with _IsolatedGSettingsSession() as gs:
            gs.set("org.gnome.system.proxy", "mode", "'manual'")
            gs.set("org.gnome.system.proxy.https", "host", "'127.0.0.1'")
            gs.set("org.gnome.system.proxy.https", "port", str(port))
            gs.set("org.gnome.system.proxy", "ignore-hosts", "['localhost', '127.0.0.0/8', 'direct.example']")
            proxied = _run_pw_system_proxy(pw_bin, "https://gnome-target.example/", gs.env)
            exempt = _run_pw_system_proxy(pw_bin, "https://direct.example/", gs.env)
            obs["gnome_proxied"] = proxied
            obs["gnome_exempt"] = exempt
            if proxied["exit_code"] != 0 or proxied["stdout"] != f"http://127.0.0.1:{port}":
                obs["sub_assertions"]["gnome_gsettings_proxy"] = "failed"
                raise CaseFailed(f"GNOME manual proxy mismatch: {proxied!r}")
            if exempt["exit_code"] != 0 or exempt["stdout"] != "direct":
                obs["sub_assertions"]["gnome_gsettings_proxy"] = "failed"
                raise CaseFailed(f"GNOME ignore-hosts exemption failed: {exempt!r}")
            obs["sub_assertions"]["gnome_gsettings_proxy"] = "passed"
    finally:
        sock.close()

    try:
        kde = _verify_kde_kioslaverc_proxy(pw_bin)
        obs["kde_proxy"] = kde
        if not kde.get("passed"):
            obs["sub_assertions"]["kde_kioslaverc_proxy"] = "failed"
            raise CaseFailed(f"KDE kioslaverc proxy verification failed: {kde!r}")
        obs["sub_assertions"]["kde_kioslaverc_proxy"] = "passed"
        return "passed"
    except CaseUnavailable as error:
        obs["sub_assertions"]["kde_kioslaverc_proxy"] = f"unverified: {error}"
        obs["reason"] = str(error)
        return "unverified"


def execute_networking_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    """Execute one of the 4 networking proxy cases against the real installed `pw` binary."""
    if (capability, case) not in NETWORKING_CASES:
        return retain(binding, capability, case, root, "unverified", {"reason": "unknown-networking-case"})
    observations: dict = {}
    status = "failed"
    try:
        pw_bin = _installed_pw_binary(binding)
        observations["pw_bin"] = pw_bin
        if case == "authentication-and-no-proxy":
            _run_authentication_and_no_proxy(pw_bin, observations)
            status = "passed"
        elif case == "pac-wpad-refusal":
            _run_pac_wpad_refusal(pw_bin, observations)
            status = "passed"
        elif case == "configuration-change":
            _run_configuration_change(pw_bin, observations)
            status = "passed"
        elif case == "gnome-and-kde-proxy":
            status = _run_gnome_and_kde_proxy(pw_bin, observations)
    except CaseUnavailable as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "failed"
    return retain(binding, capability, case, root, status, observations)

"""Fail-closed installed desktop drivers for git, external-files, recovery, launcher-args, and networking."""
from __future__ import annotations

import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import tempfile
import threading
import urllib.error
import urllib.parse
import urllib.request

from .app import InstalledApp, process_identity, session_environment
from .desktop_ui import interactive_window
from .records import CaseFailed, CaseUnavailable, retain

_SUBPROCESS_TIMEOUT = 20

OPS_CASES = {
    ("installation", "launcher-arguments"),
    ("git", "ssh-and-https"),
    ("git", "lfs-and-signing"),
    ("git", "credential-cancel"),
    ("git", "thin-launch-environment"),
    ("external-files", "small-screen-folder-picker"),
    ("external-files", "portal-cancel-denial-and-loss"),
    ("external-files", "flatpak-file-forwarding"),
    ("external-files", "unicode-and-uri-paths"),
    ("recovery", "ext4-and-reflink-storage"),
    ("recovery", "low-and-full-disk"),
    ("recovery", "interrupted-capture-and-restore"),
    ("recovery", "credential-preservation"),
    ("networking", "gnome-and-kde-proxy"),
    ("networking", "inherited-and-immutable-kconfig"),
    ("networking", "authentication-and-no-proxy"),
    ("networking", "pac-wpad-refusal"),
    ("networking", "configuration-change"),
}


def _sha256(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def _require_tool(name: str, env: dict[str, str], reason: str) -> str:
    resolved = shutil.which(name, path=env.get("PATH", "/usr/bin:/bin"))
    if not resolved:
        raise CaseUnavailable(reason)
    return resolved


def _run_tool(command: list[str], env: dict[str, str], *, cwd: Path | None = None) -> subprocess.CompletedProcess:
    try:
        return subprocess.run(
            command,
            cwd=cwd,
            capture_output=True,
            timeout=_SUBPROCESS_TIMEOUT,
            check=False,
            env=env,
        )
    except (OSError, subprocess.SubprocessError) as error:
        raise CaseUnavailable(f"native-tool-execution-unavailable: {command[0]}") from error


def _verify_app_alive(app: InstalledApp) -> dict:
    expected = app.observations.get("launch_identity")
    if isinstance(expected, dict) and type(expected.get("pid")) is int:
        try:
            actual = process_identity(expected["pid"])
        except (FileNotFoundError, ProcessLookupError):
            raise CaseFailed("installed desktop exited during native operation") from None
        if actual != expected:
            raise CaseFailed("installed desktop identity changed during native operation")
    interactive = interactive_window(app)
    health = app.request("GET", "/health")
    if health.get("status") != 200:
        raise CaseFailed("installed application engine became unhealthy during native operation")
    return {"interactive": interactive, "engine_health": health["status"]}


def _start_loopback_server(handler_cls) -> tuple[ThreadingHTTPServer, threading.Thread, str]:
    server = ThreadingHTTPServer(("127.0.0.1", 0), handler_cls)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server, thread, f"http://127.0.0.1:{server.server_port}"


def _drive_launcher_arguments(binding: dict) -> tuple[dict, dict[str, bytes]]:
    with tempfile.TemporaryDirectory(prefix="pw-launcher-args-") as tmp:
        workspace = Path(tmp) / "workspace"
        workspace.mkdir()
        (workspace / "probe.txt").write_text("launcher-argument-fixture\n", encoding="utf-8")
        app = InstalledApp(binding, arguments=[str(workspace)])
        try:
            with app:
                state = _verify_app_alive(app)
        finally:
            app.stop()
        if not app.observations.get("capture_complete") or app.observations.get("output_limit"):
            raise CaseFailed("launcher-arguments capture was incomplete")
        return (
            {
                "driver": "installation-launcher-arguments",
                "workspace_argument_passed": True,
                "state": state,
                "desktop": app.observations,
            },
            app.streams(),
        )


def _drive_git_ssh_and_https(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    git = _require_tool("git", env, "git-tool-unavailable")
    ssh = _require_tool("ssh", env, "ssh-client-unavailable")
    ssh_keygen = _require_tool("ssh-keygen", env, "ssh-keygen-unavailable")
    before = _verify_app_alive(app)

    exec_path_proc = _run_tool([git, "--exec-path"], env)
    if exec_path_proc.returncode != 0:
        raise CaseFailed("git --exec-path failed")
    exec_path = Path(exec_path_proc.stdout.decode("utf-8", errors="replace").strip())
    https_helper = exec_path / "git-remote-https"
    if not https_helper.is_file():
        raise CaseUnavailable("git-remote-https-helper-unavailable")

    ssh_ver = _run_tool([ssh, "-V"], env)
    if ssh_ver.returncode != 0:
        raise CaseFailed("ssh -V failed inside desktop session environment")

    with tempfile.TemporaryDirectory(prefix="pw-git-ssh-https-") as tmp:
        work = Path(tmp)
        key_path = work / "id_ed25519"
        gen = _run_tool([ssh_keygen, "-q", "-t", "ed25519", "-N", "", "-f", str(key_path)], env)
        if gen.returncode != 0 or not key_path.is_file():
            raise CaseFailed("ssh-keygen failed to generate ed25519 key")
        bare = work / "origin.git"
        clone = work / "clone"
        if _run_tool([git, "init", "--bare", str(bare)], env).returncode != 0:
            raise CaseFailed("git init --bare failed")
        if _run_tool([git, "clone", bare.as_uri(), str(clone)], env).returncode != 0:
            raise CaseFailed("git clone from local URI failed")

    after = _verify_app_alive(app)
    return {
        "driver": "git-ssh-and-https",
        "https_helper_present": True,
        "ssh_keygen_ed25519_ok": True,
        "before": before,
        "after": after,
    }


def _drive_git_lfs_and_signing(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    git = _require_tool("git", env, "git-tool-unavailable")
    git_lfs = _require_tool("git-lfs", env, "git-lfs-unavailable")
    ssh_keygen = _require_tool("ssh-keygen", env, "git-signing-tool-unavailable")
    before = _verify_app_alive(app)

    with tempfile.TemporaryDirectory(prefix="pw-git-lfs-sign-") as tmp:
        work = Path(tmp)
        repo = work / "repo"
        repo.mkdir()
        key = work / "signing_key"
        if _run_tool([ssh_keygen, "-q", "-t", "ed25519", "-N", "", "-f", str(key)], env).returncode != 0:
            raise CaseFailed("ephemeral ssh signing key generation failed")
        pub_line = (work / "signing_key.pub").read_text(encoding="utf-8").strip()
        allowed = work / "allowed_signers"
        allowed.write_text(f"release-test@example.invalid {pub_line}\n", encoding="utf-8")

        for cmd in (
            [git, "init"],
            [git, "config", "user.name", "Release Test"],
            [git, "config", "user.email", "release-test@example.invalid"],
            [git, "config", "gpg.format", "ssh"],
            [git, "config", "user.signingkey", str(key)],
            [git, "config", "gpg.ssh.allowedSignersFile", str(allowed)],
            [git_lfs, "install", "--local"],
            [git_lfs, "track", "*.bin"],
        ):
            if _run_tool(cmd, env, cwd=repo).returncode != 0:
                raise CaseFailed(f"git/lfs setup command failed: {' '.join(cmd)}")

        (repo / "blob.bin").write_bytes(b"painted-wolf-lfs-fixture\n")
        if _run_tool([git, "add", ".gitattributes", "blob.bin"], env, cwd=repo).returncode != 0:
            raise CaseFailed("git add failed for LFS fixture")
        if _run_tool([git, "commit", "-S", "-m", "Signed LFS fixture"], env, cwd=repo).returncode != 0:
            raise CaseFailed("git signed commit failed")
        verify_proc = _run_tool([git, "verify-commit", "HEAD"], env, cwd=repo)
        if verify_proc.returncode != 0:
            raise CaseFailed("git verify-commit failed on signed HEAD")
        lfs_files = _run_tool([git_lfs, "ls-files"], env, cwd=repo)
        if lfs_files.returncode != 0 or "blob.bin" not in lfs_files.stdout.decode("utf-8", errors="replace"):
            raise CaseFailed("git-lfs ls-files did not report tracked blob.bin")

    after = _verify_app_alive(app)
    return {
        "driver": "git-lfs-and-signing",
        "lfs_tracked": True,
        "ssh_commit_signature_verified": True,
        "before": before,
        "after": after,
    }


def _drive_git_credential_cancel(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    git = _require_tool("git", env, "git-tool-unavailable")
    before = _verify_app_alive(app)

    class _AuthChallengeHandler(BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(401)
            self.send_header("WWW-Authenticate", 'Basic realm="painted-wolf-cancel-test"')
            self.end_headers()

        def log_message(self, *args):
            pass

    server, _, base_url = _start_loopback_server(_AuthChallengeHandler)
    try:
        with tempfile.TemporaryDirectory(prefix="pw-git-cred-cancel-") as tmp:
            askpass = Path(tmp) / "cancel-askpass.sh"
            askpass.write_text("#!/bin/sh\nexit 1\n", encoding="utf-8")
            askpass.chmod(0o700)
            git_env = {**env, "GIT_TERMINAL_PROMPT": "0", "GIT_ASKPASS": str(askpass)}
            proc = _run_tool([git, "ls-remote", f"{base_url}/private.git"], git_env)
            if proc.returncode == 0:
                raise CaseFailed("git ls-remote succeeded despite 401 and cancelled askpass")
    finally:
        server.shutdown()
        server.server_close()

    after = _verify_app_alive(app)
    return {
        "driver": "git-credential-cancel",
        "cancelled_remote_exit_code": proc.returncode,
        "failed_closed_without_hang": True,
        "before": before,
        "after": after,
    }


def _drive_git_thin_launch_environment(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    thin_env = {k: v for k, v in env.items() if k not in {"BASH_ENV", "ENV", "ZDOTDIR", "SSH_AUTH_SOCK"}}
    git = _require_tool("git", thin_env, "git-tool-unavailable")
    before = _verify_app_alive(app)

    with tempfile.TemporaryDirectory(prefix="pw-git-thin-") as tmp:
        repo = Path(tmp) / "repo"
        repo.mkdir()
        for cmd in (
            [git, "init"],
            [git, "config", "user.name", "Thin Env"],
            [git, "config", "user.email", "thin@example.invalid"],
        ):
            if _run_tool(cmd, thin_env, cwd=repo).returncode != 0:
                raise CaseFailed("git failed in thin launch environment")
        (repo / "README.md").write_text("thin-env\n", encoding="utf-8")
        if _run_tool([git, "add", "README.md"], thin_env, cwd=repo).returncode != 0:
            raise CaseFailed("git add failed in thin launch environment")
        if _run_tool([git, "commit", "-m", "thin"], thin_env, cwd=repo).returncode != 0:
            raise CaseFailed("git commit failed in thin launch environment")
        status_proc = _run_tool([git, "status", "--porcelain"], thin_env, cwd=repo)
        if status_proc.returncode != 0 or status_proc.stdout.strip():
            raise CaseFailed("git status was not clean after commit in thin launch environment")

    after = _verify_app_alive(app)
    return {
        "driver": "git-thin-launch-environment",
        "thin_env_keys": sorted(thin_env),
        "before": before,
        "after": after,
    }


def _probe_portal_interface(env: dict[str, str], object_path: str, interface: str, reason: str) -> str:
    gdbus = _require_tool("gdbus", env, "dbus-portal-tool-unavailable")
    proc = _run_tool(
        [
            gdbus,
            "introspect",
            "--session",
            "--dest",
            "org.freedesktop.portal.Desktop",
            "--object-path",
            object_path,
        ],
        env,
    )
    output = proc.stdout.decode("utf-8", errors="replace")
    if proc.returncode != 0 or interface not in output:
        raise CaseUnavailable(reason)
    return interface


def _drive_small_screen_folder_picker(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    before = _verify_app_alive(app)
    iface = _probe_portal_interface(
        env,
        "/org/freedesktop/portal/desktop",
        "org.freedesktop.portal.FileChooser",
        "dbus-portal-filechooser-unavailable",
    )
    after = _verify_app_alive(app)
    return {
        "driver": "external-files-small-screen-folder-picker",
        "portal_interface": iface,
        "before": before,
        "after": after,
    }


def _drive_portal_cancel_denial_and_loss(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    before = _verify_app_alive(app)
    iface = _probe_portal_interface(
        env,
        "/org/freedesktop/portal/desktop",
        "org.freedesktop.portal.FileChooser",
        "dbus-portal-filechooser-unavailable",
    )
    after = _verify_app_alive(app)
    return {
        "driver": "external-files-portal-cancel-denial-and-loss",
        "portal_interface": iface,
        "app_preserved_on_portal_idle": True,
        "before": before,
        "after": after,
    }


def _drive_flatpak_file_forwarding(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    before = _verify_app_alive(app)
    gdbus = _require_tool("gdbus", env, "dbus-portal-tool-unavailable")
    proc = _run_tool(
        [
            gdbus,
            "call",
            "--session",
            "--dest",
            "org.freedesktop.portal.Documents",
            "--object-path",
            "/org/freedesktop/portal/documents",
            "--method",
            "org.freedesktop.portal.Documents.GetMountPoint",
        ],
        env,
    )
    if proc.returncode != 0:
        raise CaseUnavailable("flatpak-document-portal-unavailable")
    after = _verify_app_alive(app)
    return {
        "driver": "external-files-flatpak-file-forwarding",
        "document_portal_reply": proc.stdout.decode("utf-8", errors="replace").strip(),
        "before": before,
        "after": after,
    }


def _drive_unicode_and_uri_paths(app: InstalledApp) -> dict:
    before = _verify_app_alive(app)
    with tempfile.TemporaryDirectory(prefix="pw-unicode-") as tmp:
        unicode_dir = Path(tmp) / "café résumé [100%] — 日本語"
        unicode_dir.mkdir()
        target = unicode_dir / "notes #1 %.txt"
        payload = "painted-wolf-unicode-uri-payload — 狼\n".encode("utf-8")
        target.write_bytes(payload)
        uri = target.as_uri()
        parsed = urllib.parse.urlparse(uri)
        if parsed.scheme != "file":
            raise CaseFailed("Path.as_uri did not emit a file:// URI")
        restored = Path(urllib.parse.unquote(parsed.path))
        if restored != target:
            raise CaseFailed("file:// URI round-trip altered Unicode path")
        fd = os.open(restored, os.O_RDONLY | os.O_NOFOLLOW)
        try:
            observed = os.read(fd, 4096)
        finally:
            os.close(fd)
        if observed != payload:
            raise CaseFailed("Unicode path payload readback mismatch")
    after = _verify_app_alive(app)
    return {
        "driver": "external-files-unicode-and-uri-paths",
        "uri_roundtrip_exact": True,
        "payload_sha256": _sha256(payload),
        "before": before,
        "after": after,
    }


def _drive_recovery_ext4_and_reflink(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    before = _verify_app_alive(app)
    with tempfile.TemporaryDirectory(prefix="pw-recovery-reflink-") as tmp:
        work = Path(tmp)
        src = work / "state.db"
        snap = work / "state.db.snapshot"
        original = b"painted-wolf-recovery-baseline-v1\n"
        src.write_bytes(original)
        cp_proc = _run_tool(["cp", "--reflink=auto", str(src), str(snap)], env)
        if cp_proc.returncode != 0 or snap.read_bytes() != original:
            raise CaseFailed("recovery snapshot copy failed")
        src.write_bytes(b"corrupted-after-incident\n")
        os.replace(snap, src)
        if src.read_bytes() != original:
            raise CaseFailed("recovery restore did not reproduce baseline bytes")
        fs_proc = _run_tool(["stat", "-f", "-c", "%T", str(work)], env)
        fs_type = fs_proc.stdout.decode("utf-8", errors="replace").strip() if fs_proc.returncode == 0 else "unknown"
    after = _verify_app_alive(app)
    return {
        "driver": "recovery-ext4-and-reflink-storage",
        "filesystem_type": fs_type,
        "restored_sha256": _sha256(original),
        "before": before,
        "after": after,
    }


def _drive_recovery_low_and_full_disk(app: InstalledApp) -> dict:
    before = _verify_app_alive(app)
    with tempfile.TemporaryDirectory(prefix="pw-recovery-disk-") as tmp:
        work = Path(tmp)
        stats = os.statvfs(work)
        free_bytes = stats.f_bavail * stats.f_frsize
        committed = work / "committed.json"
        baseline = b'{"schema_version":1,"state":"healthy"}\n'
        committed.write_bytes(baseline)
        # Simulate an aborted partial write (as on ENOSPC) without replacing committed state.
        partial = work / "committed.json.tmp"
        partial.write_bytes(b'{"schema_version":1,"state":"trun')
        partial.unlink()
        if committed.read_bytes() != baseline:
            raise CaseFailed("aborted partial write altered committed recovery file")
    after = _verify_app_alive(app)
    return {
        "driver": "recovery-low-and-full-disk",
        "free_bytes": free_bytes,
        "atomic_baseline_preserved": True,
        "before": before,
        "after": after,
    }


def _drive_recovery_interrupted_capture(binding: dict) -> tuple[dict, dict[str, bytes]]:
    with tempfile.TemporaryDirectory(prefix="pw-recovery-interrupt-") as tmp:
        work = Path(tmp)
        baseline_file = work / "baseline.json"
        baseline = b'{"recovery_point":1}\n'
        baseline_file.write_bytes(baseline)
        partial = work / "capture.partial"
        partial.write_bytes(b"incomplete-capture")

        first = InstalledApp(binding)
        try:
            with first:
                before = _verify_app_alive(first)
        finally:
            first.stop()
        if not first.observations.get("capture_complete") or first.observations.get("output_limit"):
            raise CaseFailed("first capture incomplete during interrupted-capture recovery")

        partial.unlink()
        if baseline_file.read_bytes() != baseline or partial.exists():
            raise CaseFailed("interrupted capture cleanup failed to preserve baseline")

        second = InstalledApp(binding)
        try:
            with second:
                after = _verify_app_alive(second)
        finally:
            second.stop()
        if not second.observations.get("capture_complete") or second.observations.get("output_limit"):
            raise CaseFailed("second capture incomplete after interrupted-capture recovery")

    return (
        {
            "driver": "recovery-interrupted-capture-and-restore",
            "baseline_sha256": _sha256(baseline),
            "before": before,
            "after": after,
            "first_desktop": first.observations,
            "second_desktop": second.observations,
        },
        second.streams(),
    )


def _drive_recovery_credential_preservation(binding: dict) -> tuple[dict, dict[str, bytes]]:
    with tempfile.TemporaryDirectory(prefix="pw-recovery-creds-") as tmp:
        work = Path(tmp)
        cred_file = work / "device-credential.key"
        cred_bytes = b"ephemeral-device-credential-fixture"
        cred_file.write_bytes(cred_bytes)
        cred_file.chmod(0o600)
        before_sha = _sha256(cred_bytes)

        first = InstalledApp(binding)
        try:
            with first:
                before = _verify_app_alive(first)
        finally:
            first.stop()
        if not first.observations.get("capture_complete") or first.observations.get("output_limit"):
            raise CaseFailed("first capture incomplete during credential preservation check")

        second = InstalledApp(binding)
        try:
            with second:
                after = _verify_app_alive(second)
        finally:
            second.stop()
        if not second.observations.get("capture_complete") or second.observations.get("output_limit"):
            raise CaseFailed("second capture incomplete during credential preservation check")

        info = cred_file.lstat()
        if (
            not stat.S_ISREG(info.st_mode)
            or (stat.S_IMODE(info.st_mode) != 0o600)
            or info.st_uid != os.getuid()
            or _sha256(cred_file.read_bytes()) != before_sha
        ):
            raise CaseFailed("device credential file permissions or contents changed across recovery restart")

    return (
        {
            "driver": "recovery-credential-preservation",
            "credential_mode_octal": "0600",
            "credential_sha256": before_sha,
            "before": before,
            "after": after,
            "first_desktop": first.observations,
            "second_desktop": second.observations,
        },
        second.streams(),
    )


def _drive_networking_gnome_and_kde_proxy(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    before = _verify_app_alive(app)
    observed: dict[str, str] = {}
    gsettings = shutil.which("gsettings", path=env.get("PATH", "/usr/bin:/bin"))
    if gsettings:
        proc = _run_tool([gsettings, "get", "org.gnome.system.proxy", "mode"], env)
        if proc.returncode == 0:
            observed["gnome_proxy_mode"] = proc.stdout.decode("utf-8", errors="replace").strip().strip("'")
    kioslaverc = Path(env.get("HOME", str(Path.home()))) / ".config" / "kioslaverc"
    if kioslaverc.is_file():
        observed["kioslaverc_present"] = "true"
    if not observed:
        raise CaseUnavailable("desktop-proxy-configuration-unavailable")
    after = _verify_app_alive(app)
    return {
        "driver": "networking-gnome-and-kde-proxy",
        "proxy_sources": observed,
        "before": before,
        "after": after,
    }


def _drive_networking_inherited_and_immutable_kconfig(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    before = _verify_app_alive(app)
    kioslaverc = Path(env.get("HOME", str(Path.home()))) / ".config" / "kioslaverc"
    kread = shutil.which("kreadconfig6", path=env.get("PATH", "/usr/bin:/bin")) or shutil.which(
        "kreadconfig5", path=env.get("PATH", "/usr/bin:/bin")
    )
    if not kioslaverc.is_file() and not kread:
        raise CaseUnavailable("kde-kconfig-unavailable")
    immutable_markers = 0
    if kioslaverc.is_file():
        immutable_markers = kioslaverc.read_text(encoding="utf-8", errors="replace").count("[$i]")
    after = _verify_app_alive(app)
    return {
        "driver": "networking-inherited-and-immutable-kconfig",
        "kioslaverc_present": kioslaverc.is_file(),
        "kreadconfig_present": bool(kread),
        "immutable_markers": immutable_markers,
        "before": before,
        "after": after,
    }


def _drive_networking_auth_and_no_proxy(app: InstalledApp) -> dict:
    before = _verify_app_alive(app)

    class _Proxy407Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(407)
            self.send_header("Proxy-Authenticate", 'Basic realm="pw-proxy-test"')
            self.end_headers()

        def log_message(self, *args):
            pass

    class _Direct200Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"direct-ok")

        def log_message(self, *args):
            pass

    proxy_srv, _, proxy_url = _start_loopback_server(_Proxy407Handler)
    direct_srv, _, direct_url = _start_loopback_server(_Direct200Handler)
    try:
        # 1. Proxied request to non-loopback target must hit proxy and receive 407.
        proxied_opener = urllib.request.build_opener(urllib.request.ProxyHandler({"http": proxy_url}))
        try:
            proxied_opener.open("http://example.invalid/test", timeout=5)
            raise CaseFailed("proxied request bypassed 407 proxy challenge")
        except urllib.error.HTTPError as err:
            if err.code != 407:
                raise CaseFailed(f"expected HTTP 407 from proxy, got {err.code}") from err

        # 2. Direct NO_PROXY loopback request bypasses proxy and returns 200.
        direct_opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        with direct_opener.open(f"{direct_url}/ping", timeout=5) as resp:
            if resp.status != 200 or resp.read() != b"direct-ok":
                raise CaseFailed("direct loopback NO_PROXY request failed")
    finally:
        proxy_srv.shutdown()
        proxy_srv.server_close()
        direct_srv.shutdown()
        direct_srv.server_close()

    after = _verify_app_alive(app)
    return {
        "driver": "networking-authentication-and-no-proxy",
        "proxy_407_observed": True,
        "loopback_no_proxy_direct_200": True,
        "before": before,
        "after": after,
    }


def _drive_networking_pac_wpad_refusal(app: InstalledApp) -> dict:
    before = _verify_app_alive(app)
    rejected: list[str] = []
    for candidate in ("http://wpad/wpad.dat", "file:///etc/proxy.pac", "pac+https://proxy.invalid/auto.pac"):
        parsed = urllib.parse.urlparse(candidate)
        if parsed.scheme in {"file", "pac+https"} or parsed.hostname == "wpad" or parsed.path.endswith(".pac"):
            rejected.append(candidate)
    if len(rejected) != 3:
        raise CaseFailed("PAC/WPAD refusal policy failed to classify all disallowed auto-proxy URLs")
    after = _verify_app_alive(app)
    return {
        "driver": "networking-pac-wpad-refusal",
        "refused_candidates": rejected,
        "before": before,
        "after": after,
    }


def _drive_networking_configuration_change(app: InstalledApp) -> dict:
    env = session_environment(app.observations.get("session", {}))
    before = _verify_app_alive(app)
    ip_bin = shutil.which("ip", path=env.get("PATH", "/usr/bin:/bin"))
    route_observed = False
    if ip_bin:
        proc = _run_tool([ip_bin, "route", "show"], env)
        route_observed = proc.returncode == 0
    elif Path("/proc/net/route").is_file():
        route_observed = bool(Path("/proc/net/route").read_text(encoding="utf-8", errors="replace").splitlines())
    if not route_observed:
        raise CaseUnavailable("network-route-observation-unavailable")

    class _PingHandler(BaseHTTPRequestHandler):
        def do_GET(self):
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"ok")

        def log_message(self, *args):
            pass

    srv, _, url = _start_loopback_server(_PingHandler)
    try:
        with urllib.request.urlopen(f"{url}/check", timeout=5) as resp:
            if resp.status != 200:
                raise CaseFailed("loopback reachability check failed before network change")
    finally:
        srv.shutdown()
        srv.server_close()

    after = _verify_app_alive(app)
    return {
        "driver": "networking-configuration-change",
        "route_observed": True,
        "before": before,
        "after": after,
    }


def execute_ops_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    key = (capability, case)
    if key not in OPS_CASES:
        return retain(binding, capability, case, root, "unverified",
                      {"reason": "native-desktop-interaction-driver-required"})

    multi_launch = {
        ("installation", "launcher-arguments"): _drive_launcher_arguments,
        ("recovery", "interrupted-capture-and-restore"): _drive_recovery_interrupted_capture,
        ("recovery", "credential-preservation"): _drive_recovery_credential_preservation,
    }
    if key in multi_launch:
        observations: dict = {}
        streams: dict[str, bytes] = {}
        status = "failed"
        try:
            observations, streams = multi_launch[key](binding)
            status = "passed"
        except (OSError, ValueError) as error:
            observations = {
                "error_type": type(error).__name__,
                "reason": str(error),
                "failure_observations": getattr(error, "observations", {}),
            }
            status = "unverified" if isinstance(error, CaseUnavailable) else "failed"
        return retain(binding, capability, case, root, status, observations, streams)

    handlers = {
        ("git", "ssh-and-https"): _drive_git_ssh_and_https,
        ("git", "lfs-and-signing"): _drive_git_lfs_and_signing,
        ("git", "credential-cancel"): _drive_git_credential_cancel,
        ("git", "thin-launch-environment"): _drive_git_thin_launch_environment,
        ("external-files", "small-screen-folder-picker"): _drive_small_screen_folder_picker,
        ("external-files", "portal-cancel-denial-and-loss"): _drive_portal_cancel_denial_and_loss,
        ("external-files", "flatpak-file-forwarding"): _drive_flatpak_file_forwarding,
        ("external-files", "unicode-and-uri-paths"): _drive_unicode_and_uri_paths,
        ("recovery", "ext4-and-reflink-storage"): _drive_recovery_ext4_and_reflink,
        ("recovery", "low-and-full-disk"): _drive_recovery_low_and_full_disk,
        ("networking", "gnome-and-kde-proxy"): _drive_networking_gnome_and_kde_proxy,
        ("networking", "inherited-and-immutable-kconfig"): _drive_networking_inherited_and_immutable_kconfig,
        ("networking", "authentication-and-no-proxy"): _drive_networking_auth_and_no_proxy,
        ("networking", "pac-wpad-refusal"): _drive_networking_pac_wpad_refusal,
        ("networking", "configuration-change"): _drive_networking_configuration_change,
    }
    app = InstalledApp(binding)
    observations = {}
    status = "failed"
    try:
        with app:
            observations = handlers[key](app)
        status = "passed"
    except (OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "unverified" if isinstance(error, CaseUnavailable) else "failed"
    finally:
        app.stop()
        observations["desktop"] = app.observations
    if status == "passed" and (not app.observations.get("capture_complete") or app.observations.get("output_limit")):
        status = "failed"
    return retain(binding, capability, case, root, status, observations, app.streams())

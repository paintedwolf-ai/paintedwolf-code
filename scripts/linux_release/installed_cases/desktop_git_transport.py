"""Real installed-product drivers for git/credential-cancel and git/ssh-and-https.

Strictly executes the sealed installed git binary (`<install_root>/engine-root/gitengine/bin/git`)
under stripped `PATH=/usr/bin:/bin` with both the resolved binary path and `--exec-path` verified
strictly inside `install_root` (zero `$PATH` fallback).

Per Decision 095:
- `git/credential-cancel` retains the bundled-Git CLI 401/askpass cancel proof, absence of saved
  credentials, and subsequent successful clone as explicit sub-assertions, while honestly returning
  `unverified` until an installed-app credential-cancellation witness is wired.
- `git/ssh-and-https` separates plain HTTP loopback clone, real HTTPS/TLS transport, and SSH
  transport sub-assertions, and returns `passed` only when all four sub-assertions pass.
"""
from __future__ import annotations

from functools import partial
from http.server import BaseHTTPRequestHandler, SimpleHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import pwd
import secrets
import shlex
import shutil
import socket
import ssl
import stat
import subprocess
import tempfile
import threading
import time

from .app import InstalledApp
from .desktop_ui import DesktopUI, interactive_window
from .process import run
from .records import CaseFailed, CaseUnavailable, retain
from .ui_adapter import dismiss_first_run_gate

GIT_TRANSPORT_CASES = frozenset({
    ("git", "credential-cancel"),
    ("git", "ssh-and-https"),
})

THIN_PATH = "/usr/bin:/bin"


def _resolve_install_root(binding: dict) -> Path:
    raw = binding.get("install_root") or "/opt/painted-wolf-code"
    return Path(raw).resolve()


def _installed_git_binary(binding: dict) -> tuple[Path, Path]:
    """Resolve the sealed installed git binary strictly inside install_root."""
    install_root = _resolve_install_root(binding)
    sealed = install_root / "engine-root" / "gitengine" / "bin" / "git"
    if not sealed.exists() and not sealed.is_symlink():
        raise CaseUnavailable("installed-sealed-git-unavailable")
    resolved = sealed.resolve()
    if not resolved.is_relative_to(install_root):
        raise CaseFailed(f"sealed git binary escaped install_root: {resolved} not under {install_root}")
    if not resolved.is_file():
        raise CaseFailed(f"sealed git binary is not a regular file: {resolved}")
    return resolved, install_root


def _thin_git_env(home: Path, *, extra: dict[str, str] | None = None) -> dict[str, str]:
    env = {
        "HOME": str(home),
        "PATH": THIN_PATH,
        "LC_ALL": "C",
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_CONFIG_GLOBAL": "/dev/null",
        "GIT_TERMINAL_PROMPT": "0",
        "NO_PROXY": "127.0.0.1,localhost",
        "no_proxy": "127.0.0.1,localhost",
    }
    if extra:
        env.update(extra)
    return env


def _run_sealed_git(
    git_bin: Path,
    args: list[str],
    env: dict[str, str],
    *,
    cwd: Path | None = None,
    timeout: float = 15.0,
) -> dict:
    try:
        proc = subprocess.run(
            [str(git_bin), *args],
            cwd=str(cwd) if cwd is not None else None,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=timeout,
            check=False,
        )
        return {
            "exit_code": proc.returncode,
            "timed_out": False,
            "stdout": proc.stdout.decode("utf-8", "replace").strip(),
            "stderr": proc.stderr.decode("utf-8", "replace").strip(),
        }
    except subprocess.TimeoutExpired:
        return {"exit_code": -1, "timed_out": True, "stdout": "", "stderr": "timeout"}
    except OSError as exc:
        raise CaseFailed(f"sealed-git-exec-failed:{type(exc).__name__}") from exc


def _verify_sealed_exec_path(git_bin: Path, install_root: Path, env: dict[str, str]) -> str:
    res = _run_sealed_git(git_bin, ["--exec-path"], env)
    if res["exit_code"] != 0 or res["timed_out"] or not res["stdout"]:
        raise CaseFailed(f"sealed git --exec-path failed: {res!r}")
    exec_path = Path(res["stdout"]).resolve()
    if not exec_path.is_relative_to(install_root):
        raise CaseFailed(
            f"sealed git --exec-path escaped install_root: {exec_path} not under {install_root}"
        )
    return str(exec_path)


class _DaemonThreadingHTTPServer(ThreadingHTTPServer):
    daemon_threads = True


class _UnauthorizedServer:
    """Loopback HTTP server always returning 401 Basic auth challenge."""

    def __init__(self):
        self._lock = threading.Lock()
        self.requests = 0
        self._server: _DaemonThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None
        self.port = 0

    def __enter__(self) -> _UnauthorizedServer:
        parent = self

        class _Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                with parent._lock:
                    parent.requests += 1
                self.send_response(401)
                self.send_header("WWW-Authenticate", 'Basic realm="pw-credential-cancel"')
                self.send_header("Content-Length", "0")
                self.end_headers()

            def log_message(self, format, *args):
                return

        self._server = _DaemonThreadingHTTPServer(("127.0.0.1", 0), _Handler)
        self.port = int(self._server.server_address[1])
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
        self._thread.start()
        return self

    def __exit__(self, *args) -> bool:
        if self._server is not None:
            self._server.shutdown()
            self._server.server_close()
        if self._thread is not None:
            self._thread.join(timeout=2)
        return False


class _StaticHttpServer:
    """Loopback HTTP/HTTPS server serving a temporary bare git repository directory."""

    def __init__(self, directory: Path, *, ssl_context: ssl.SSLContext | None = None):
        self.directory = directory
        self._ssl_context = ssl_context
        self._server: _DaemonThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None
        self.port = 0

    def __enter__(self) -> _StaticHttpServer:
        class _QuietHandler(SimpleHTTPRequestHandler):
            def log_message(self, format, *args):
                return

        handler = partial(_QuietHandler, directory=str(self.directory))
        self._server = _DaemonThreadingHTTPServer(("127.0.0.1", 0), handler)
        try:
            if self._ssl_context is not None:
                self._server.socket = self._ssl_context.wrap_socket(self._server.socket, server_side=True)
            self.port = int(self._server.server_address[1])
            self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)
            self._thread.start()
        except Exception:
            self._server.server_close()
            self._server = None
            raise
        return self

    def __exit__(self, *args) -> bool:
        if self._server is not None:
            self._server.shutdown()
            self._server.server_close()
        if self._thread is not None:
            self._thread.join(timeout=2)
        return False


def _seed_bare_repo(
    git_bin: Path,
    env: dict[str, str],
    base: Path,
    label: str,
) -> tuple[Path, str]:
    """Seed a real local bare repository with a unique canary commit and dumb-HTTP metadata."""
    work = base / f"seed-{label}"
    bare = base / f"srv-{label}" / "repo.git"
    work.mkdir()
    bare.parent.mkdir()
    canary = f"pw-git-{label}-canary-{secrets.token_hex(6)}\n"
    for args, cwd in (
        (["init", "--quiet", "-b", "main"], work),
        (["config", "user.name", "PW Test"], work),
        (["config", "user.email", "pw-test@example.invalid"], work),
    ):
        r = _run_sealed_git(git_bin, args, env, cwd=cwd)
        if r["exit_code"] != 0 or r["timed_out"]:
            raise CaseFailed(f"failed seeding git fixture ({args}): {r!r}")
    (work / "canary.txt").write_text(canary, encoding="utf-8")
    for args, cwd in (
        (["add", "canary.txt"], work),
        (["commit", "--quiet", "-m", "seed"], work),
        (["clone", "--quiet", "--bare", str(work), str(bare)], base),
        (["update-server-info"], bare),
    ):
        r = _run_sealed_git(git_bin, args, env, cwd=cwd)
        if r["exit_code"] != 0 or r["timed_out"]:
            raise CaseFailed(f"failed preparing bare git fixture ({args}): {r!r}")
    return bare, canary


def _clone_http_loopback(
    git_bin: Path,
    env: dict[str, str],
    bare: Path,
    dest: Path,
    expected_canary: str,
) -> tuple[dict, bool]:
    with _StaticHttpServer(bare.parent) as srv:
        clone_res = _run_sealed_git(
            git_bin,
            ["clone", "--quiet", f"http://127.0.0.1:{srv.port}/repo.git", str(dest)],
            env,
            timeout=15.0,
        )
    canary_path = dest / "canary.txt"
    cloned_canary = canary_path.read_text(encoding="utf-8") if canary_path.is_file() else ""
    ok = (
        clone_res["exit_code"] == 0
        and not clone_res["timed_out"]
        and cloned_canary == expected_canary
    )
    return clone_res, ok


def _verify_app_credential_cancel(binding: dict, git_bin: Path, install_root: Path) -> dict:
    """Exercise a 401-protected remote via installed GUI Pull/Push and verify clean cancellation."""
    if not isinstance(binding.get("launcher"), dict):
        raise CaseUnavailable("installed-app-credential-cancel-witness-unwired")
    with tempfile.TemporaryDirectory(prefix="pw-git-app-credcancel-") as tmp:
        base = Path(tmp)
        repo = base / "repo"
        repo.mkdir()
        home = base / "home"
        home.mkdir(mode=0o700)
        env = _thin_git_env(home)
        for args in (
            ["init", "--quiet", "-b", "main"],
            ["config", "user.name", "PW Test"],
            ["config", "user.email", "pw-test@example.invalid"],
        ):
            r = _run_sealed_git(git_bin, args, env, cwd=repo)
            if r["exit_code"] != 0 or r["timed_out"]:
                raise CaseFailed(f"failed seeding app credential-cancel repo ({args}): {r!r}")
        (repo / "readme.txt").write_text("credential cancel fixture\n", encoding="utf-8")
        for args in (["add", "readme.txt"], ["commit", "--quiet", "-m", "init"]):
            r = _run_sealed_git(git_bin, args, env, cwd=repo)
            if r["exit_code"] != 0 or r["timed_out"]:
                raise CaseFailed(f"failed committing app credential-cancel repo ({args}): {r!r}")

        obs: dict = {}
        app = InstalledApp(binding)
        with _UnauthorizedServer() as srv:
            remote_url = f"http://127.0.0.1:{srv.port}/repo.git"
            for args in (
                ["remote", "add", "origin", remote_url],
                ["config", "branch.main.remote", "origin"],
                ["config", "branch.main.merge", "refs/heads/main"],
                ["update-ref", "refs/remotes/origin/main", "HEAD"],
            ):
                r = _run_sealed_git(git_bin, args, env, cwd=repo)
                if r["exit_code"] != 0 or r["timed_out"]:
                    raise CaseFailed(f"failed configuring 401 remote ({args}): {r!r}")
            try:
                with app:
                    obs["interactive_window"] = interactive_window(app)
                    health = app.request("GET", "/health")
                    obs["engine_health_before"] = health["status"]
                    if health["status"] != 200:
                        raise CaseFailed(f"installed app engine unhealthy before credential cancel: {health['status']}")
                    with DesktopUI(app) as ui:
                        obs["onboarding"] = dismiss_first_run_gate(ui)
                        opened = run(binding, "pw", ["open", str(repo)], timeout=30)
                        if opened["exit_code"] or opened["timed_out"] or opened["output_limit"]:
                            raise CaseFailed("installed CLI refused credential-cancel fixture repo")
                        try:
                            ui.click("Create project")
                        except CaseUnavailable:
                            pass
                        try:
                            ui.click("Git")
                        except CaseUnavailable:
                            pass
                        clicked = None
                        for btn in ("Pull", "Push"):
                            try:
                                ui.click(btn)
                                clicked = btn
                                break
                            except CaseUnavailable:
                                continue
                        if clicked is None:
                            raise CaseUnavailable("installed-gui-git-remote-action-unavailable")
                        obs["trigger_button"] = clicked
                        deadline = time.monotonic() + 15.0
                        while time.monotonic() < deadline and srv.requests < 1:
                            time.sleep(0.1)
                        obs["http_requests"] = srv.requests
                        if srv.requests < 1:
                            raise CaseFailed("installed GUI remote action did not contact the 401 HTTP fixture")
                        cancel_btn = None
                        for label in ("Cancel", "Decline", "Keep"):
                            try:
                                ui.click(label)
                                cancel_btn = label
                                break
                            except CaseUnavailable:
                                continue
                        obs["user_cancellation_observed"] = cancel_btn is not None
                        if cancel_btn is not None:
                            obs["cancel_button"] = cancel_btn
                    post_health = app.request("GET", "/health")
                    obs["engine_health_after"] = post_health["status"]
                    if post_health["status"] != 200:
                        raise CaseFailed(f"installed app engine unhealthy after credential cancel: {post_health['status']}")
                    user_home = Path.home()
                    leaked = [
                        name
                        for name in (".git-credentials", ".netrc")
                        if (user_home / name).exists()
                    ]
                    obs["leaked_credential_files"] = leaked
                    if leaked:
                        raise CaseFailed(f"installed app wrote credential files after 401 cancel: {leaked!r}")
                    if not obs["user_cancellation_observed"]:
                        obs["non_interactive_401_observed"] = True
                        raise CaseUnavailable(
                            "installed-app-interactive-credential-cancel-prompt-unavailable"
                        )
                    obs["matching_operation_terminated"] = True
                    followup_bare, followup_canary = _seed_bare_repo(git_bin, env, base, "app-postcancel")
                    followup_res, followup_ok = _clone_http_loopback(
                        git_bin, env, followup_bare, base / "app-postcancel-clone", followup_canary
                    )
                    obs["followup_operation"] = followup_res
                    obs["followup_succeeded"] = bool(followup_ok)
                    if not followup_ok:
                        raise CaseFailed(f"post-cancel followup git operation failed: {followup_res!r}")
                    obs["passed"] = True
                    return obs
            finally:
                app.stop()


def _expected_canary_from_bare(git_bin: Path, bare_repo: Path, env: dict[str, str]) -> str:
    res = _run_sealed_git(git_bin, ["--git-dir", str(bare_repo), "show", "HEAD:canary.txt"], env, timeout=10.0)
    if res["exit_code"] != 0 or res["timed_out"] or not res["stdout"]:
        raise CaseFailed(f"failed reading canary from bare git fixture: {res!r}")
    return res["stdout"]


_TLS_CERT_REFUSAL_MARKERS = (
    "ssl certificate problem",
    "certificate verification failed",
    "certificate verify failed",
    "certificate signer not trusted",
    "self-signed certificate",
    "self signed certificate",
    "unable to get local issuer certificate",
    "unable to verify the first certificate",
    "unknown ca",
    "certificate signed by unknown authority",
)

_SSH_HOST_KEY_REFUSAL_MARKERS = (
    "host key verification failed",
    "remote host identification has changed",
)


def _is_tls_cert_refusal(stderr: str) -> bool:
    lower = stderr.lower()
    return any(marker in lower for marker in _TLS_CERT_REFUSAL_MARKERS)


def _is_ssh_host_key_refusal(stderr: str) -> bool:
    lower = stderr.lower()
    return any(marker in lower for marker in _SSH_HOST_KEY_REFUSAL_MARKERS)


def _verify_https_transport(git_bin: Path, bare_repo: Path, env: dict[str, str]) -> dict:
    """Verify sealed git HTTPS/TLS clone with GIT_SSL_CAINFO and untrusted-CA refusal."""
    openssl_bin = shutil.which("openssl")
    if not openssl_bin:
        raise CaseUnavailable("local-https-tls-fixture-unavailable")
    expected_canary = _expected_canary_from_bare(git_bin, bare_repo, env)
    with tempfile.TemporaryDirectory(prefix="pw-git-https-") as tmp:
        base = Path(tmp)
        os.chmod(base, 0o700)
        cert_path = base / "cert.pem"
        key_path = base / "key.pem"
        gen = subprocess.run(
            [
                openssl_bin,
                "req",
                "-x509",
                "-newkey",
                "rsa:2048",
                "-keyout",
                str(key_path),
                "-out",
                str(cert_path),
                "-days",
                "1",
                "-nodes",
                "-subj",
                "/CN=127.0.0.1",
                "-addext",
                "subjectAltName=IP:127.0.0.1",
            ],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=15,
            check=False,
        )
        if gen.returncode != 0 or not cert_path.is_file() or not key_path.is_file():
            raise CaseUnavailable("local-https-tls-fixture-unavailable")
        os.chmod(key_path, 0o600)

        ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        ctx.load_cert_chain(certfile=str(cert_path), keyfile=str(key_path))
        untrusted_dest = base / "untrusted"
        trusted_dest = base / "trusted"
        with _StaticHttpServer(bare_repo.parent, ssl_context=ctx) as srv:
            url = f"https://127.0.0.1:{srv.port}/repo.git"
            untrusted_res = _run_sealed_git(
                git_bin,
                ["clone", "--quiet", url, str(untrusted_dest)],
                env,
                timeout=15.0,
            )
            trusted_env = {**env, "GIT_SSL_CAINFO": str(cert_path)}
            trusted_res = _run_sealed_git(
                git_bin,
                ["clone", "--quiet", url, str(trusted_dest)],
                trusted_env,
                timeout=15.0,
            )
        untrusted_refused = (
            untrusted_res["exit_code"] != 0
            and not untrusted_res["timed_out"]
            and _is_tls_cert_refusal(untrusted_res["stderr"])
            and not (untrusted_dest / ".git").exists()
        )
        canary_file = trusted_dest / "canary.txt"
        cloned_canary = canary_file.read_text(encoding="utf-8").strip() if canary_file.is_file() else ""
        trusted_ok = (
            trusted_res["exit_code"] == 0
            and not trusted_res["timed_out"]
            and cloned_canary == expected_canary.strip()
        )
        return {
            "passed": bool(untrusted_refused and trusted_ok),
            "untrusted_refused": untrusted_refused,
            "trusted_clone_ok": trusted_ok,
            "untrusted_exit_code": untrusted_res["exit_code"],
            "untrusted_stderr": untrusted_res["stderr"],
            "trusted_exit_code": trusted_res["exit_code"],
        }


def _find_sshd_binary() -> str | None:
    found = shutil.which("sshd")
    if found:
        return found
    for candidate in ("/usr/sbin/sshd", "/sbin/sshd"):
        if os.path.isfile(candidate) and os.access(candidate, os.X_OK):
            return candidate
    return None


def _pick_loopback_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


def _wait_tcp_ready(port: int, proc: subprocess.Popen, timeout: float = 5.0) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            return False
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=0.2):
                return True
        except OSError:
            time.sleep(0.05)
    return False


def _sealed_upload_pack_command(git_bin: Path) -> str:
    """Return an explicit --upload-pack command strictly using the sealed git binary."""
    sibling = git_bin.parent / "git-upload-pack"
    if sibling.is_file():
        return shlex.quote(str(sibling))
    if not git_bin.is_file():
        raise CaseUnavailable("sealed-git-upload-pack-unavailable")
    return f"{shlex.quote(str(git_bin))} upload-pack"


def _verify_ssh_transport(git_bin: Path, bare_repo: Path, env: dict[str, str]) -> dict:
    """Verify sealed git SSH clone + wrong-host-key refusal against an ephemeral loopback sshd."""
    sshd_bin = _find_sshd_binary()
    ssh_bin = shutil.which("ssh")
    keygen_bin = shutil.which("ssh-keygen")
    if not sshd_bin or not ssh_bin or not keygen_bin:
        raise CaseUnavailable("local-sshd-fixture-unavailable")
    upload_pack_cmd = _sealed_upload_pack_command(git_bin)
    expected_canary = _expected_canary_from_bare(git_bin, bare_repo, env)
    user = pwd.getpwuid(os.getuid()).pw_name
    with tempfile.TemporaryDirectory(prefix="pw-git-ssh-") as tmp:
        base = Path(tmp)
        os.chmod(base, 0o700)
        host_key = base / "host_ed25519"
        wrong_host_key = base / "wrong_host_ed25519"
        client_key = base / "client_ed25519"
        for key_path in (host_key, wrong_host_key, client_key):
            kg = subprocess.run(
                [keygen_bin, "-t", "ed25519", "-N", "", "-f", str(key_path), "-q"],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                timeout=10,
                check=False,
            )
            if kg.returncode != 0 or not key_path.is_file():
                raise CaseUnavailable("local-sshd-fixture-unavailable")
            os.chmod(key_path, 0o600)

        auth_keys = base / "authorized_keys"
        auth_keys.write_text((client_key.with_suffix(".pub")).read_text(encoding="utf-8"), encoding="utf-8")
        os.chmod(auth_keys, 0o600)

        port = _pick_loopback_port()
        host_pub = (host_key.with_suffix(".pub")).read_text(encoding="utf-8").strip().split()
        wrong_pub = (wrong_host_key.with_suffix(".pub")).read_text(encoding="utf-8").strip().split()
        known_hosts = base / "known_hosts"
        known_hosts.write_text(f"[127.0.0.1]:{port} {host_pub[0]} {host_pub[1]}\n", encoding="utf-8")
        os.chmod(known_hosts, 0o600)
        wrong_known_hosts = base / "known_hosts_wrong"
        wrong_known_hosts.write_text(f"[127.0.0.1]:{port} {wrong_pub[0]} {wrong_pub[1]}\n", encoding="utf-8")
        os.chmod(wrong_known_hosts, 0o600)

        sshd_cfg = base / "sshd_config"
        sshd_cfg.write_text(
            "\n".join([
                f"Port {port}",
                "AddressFamily inet",
                "ListenAddress 127.0.0.1",
                f"HostKey {host_key}",
                f"PidFile {base / 'sshd.pid'}",
                f"AuthorizedKeysFile {auth_keys}",
                "PubkeyAuthentication yes",
                "PasswordAuthentication no",
                "KbdInteractiveAuthentication no",
                "UsePAM no",
                "StrictModes no",
                f"AllowUsers {user}",
                "",
            ]),
            encoding="utf-8",
        )
        os.chmod(sshd_cfg, 0o600)

        def _ssh_cmd(kh_path: Path) -> str:
            return shlex.join([
                ssh_bin,
                "-i",
                str(client_key),
                "-o",
                "IdentitiesOnly=yes",
                "-o",
                "StrictHostKeyChecking=yes",
                "-o",
                f"UserKnownHostsFile={kh_path}",
                "-o",
                "GlobalKnownHostsFile=/dev/null",
                "-o",
                "BatchMode=yes",
                "-o",
                "ConnectTimeout=5",
                "-F",
                "/dev/null",
            ])

        repo_url = f"ssh://{user}@127.0.0.1:{port}{bare_repo}"
        wrong_dest = base / "ssh-wrong-host"
        dest = base / "ssh-cloned"
        proc = subprocess.Popen(
            [sshd_bin, "-D", "-e", "-f", str(sshd_cfg)],
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        try:
            if not _wait_tcp_ready(port, proc, timeout=5.0):
                raise CaseUnavailable("local-sshd-fixture-unavailable")
            wrong_host_res = _run_sealed_git(
                git_bin,
                ["clone", "--quiet", "--upload-pack", upload_pack_cmd, repo_url, str(wrong_dest)],
                {**env, "GIT_SSH_COMMAND": _ssh_cmd(wrong_known_hosts)},
                timeout=15.0,
            )
            clone_res = _run_sealed_git(
                git_bin,
                ["clone", "--quiet", "--upload-pack", upload_pack_cmd, repo_url, str(dest)],
                {**env, "GIT_SSH_COMMAND": _ssh_cmd(known_hosts)},
                timeout=15.0,
            )
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=3)
            else:
                proc.wait(timeout=3)

        wrong_host_refused = (
            wrong_host_res["exit_code"] != 0
            and not wrong_host_res["timed_out"]
            and _is_ssh_host_key_refusal(wrong_host_res["stderr"])
            and not (wrong_dest / ".git").exists()
        )
        canary_file = dest / "canary.txt"
        cloned_canary = canary_file.read_text(encoding="utf-8").strip() if canary_file.is_file() else ""
        trusted_clone_ok = (
            clone_res["exit_code"] == 0
            and not clone_res["timed_out"]
            and cloned_canary == expected_canary.strip()
        )
        return {
            "passed": bool(wrong_host_refused and trusted_clone_ok),
            "wrong_host_key_refused": wrong_host_refused,
            "trusted_clone_ok": trusted_clone_ok,
            "wrong_host_exit_code": wrong_host_res["exit_code"],
            "wrong_host_stderr": wrong_host_res["stderr"],
            "exit_code": clone_res["exit_code"],
            "timed_out": bool(wrong_host_res["timed_out"] or clone_res["timed_out"]),
            "port": port,
        }


def _run_credential_cancel(binding: dict, git_bin: Path, install_root: Path, obs: dict) -> str:
    obs["sub_assertions"] = {
        "sealed_exec_path": "not_run",
        "bundled_git_cli_askpass_cancel": "not_run",
        "no_saved_credentials": "not_run",
        "subsequent_operation_succeeded": "not_run",
        "installed_app_credential_cancel": "not_run",
    }
    with tempfile.TemporaryDirectory(prefix="pw-git-credcancel-") as tmp:
        base = Path(tmp)
        home = base / "home"
        home.mkdir(mode=0o700)
        base_env = _thin_git_env(home)
        obs["exec_path"] = _verify_sealed_exec_path(git_bin, install_root, base_env)
        obs["sub_assertions"]["sealed_exec_path"] = "passed"

        askpass_log = base / "askpass.log"
        askpass = base / "askpass.sh"
        askpass.write_text(
            f"#!/bin/sh\necho called >> {shlex.quote(str(askpass_log))}\nexit 1\n",
            encoding="utf-8",
        )
        os.chmod(askpass, stat.S_IRWXU)

        dest = base / "clone-dest"
        with _UnauthorizedServer() as srv:
            env = _thin_git_env(home, extra={"GIT_ASKPASS": str(askpass)})
            clone_res = _run_sealed_git(
                git_bin,
                ["clone", "--quiet", f"http://127.0.0.1:{srv.port}/repo.git", str(dest)],
                env,
                timeout=15.0,
            )
        http_requests = srv.requests
        obs["http_requests"] = http_requests
        obs["clone"] = clone_res

        calls = (
            len(askpass_log.read_text(encoding="utf-8").splitlines())
            if askpass_log.is_file()
            else 0
        )
        obs["askpass_calls"] = calls

        if clone_res["timed_out"]:
            obs["sub_assertions"]["bundled_git_cli_askpass_cancel"] = "failed"
            raise CaseFailed("sealed git hung on cancelled credential prompt")
        if clone_res["exit_code"] == 0:
            obs["sub_assertions"]["bundled_git_cli_askpass_cancel"] = "failed"
            raise CaseFailed("sealed git unexpectedly succeeded against 401 Unauthorized server")
        if http_requests < 1:
            obs["sub_assertions"]["bundled_git_cli_askpass_cancel"] = "failed"
            raise CaseFailed("sealed git never contacted the 401 HTTP fixture")
        if calls < 1 or calls > 4:
            obs["sub_assertions"]["bundled_git_cli_askpass_cancel"] = "failed"
            raise CaseFailed(f"GIT_ASKPASS cancel call count out of bounds: {calls}")
        if (dest / ".git").exists():
            obs["sub_assertions"]["bundled_git_cli_askpass_cancel"] = "failed"
            raise CaseFailed("cancelled clone left a .git repository behind")
        obs["sub_assertions"]["bundled_git_cli_askpass_cancel"] = "passed"

        saved_files = [str(p.relative_to(home)) for p in sorted(home.rglob("*")) if p.is_file()]
        obs["saved_credential_files"] = saved_files
        if saved_files:
            obs["sub_assertions"]["no_saved_credentials"] = "failed"
            raise CaseFailed(f"cancelled credential flow wrote files under HOME: {saved_files!r}")
        obs["sub_assertions"]["no_saved_credentials"] = "passed"

        bare, canary = _seed_bare_repo(git_bin, base_env, base, "postcancel")
        followup_dest = base / "postcancel-clone"
        followup_res, followup_ok = _clone_http_loopback(
            git_bin, base_env, bare, followup_dest, canary
        )
        obs["subsequent_clone"] = followup_res
        if not followup_ok:
            obs["sub_assertions"]["subsequent_operation_succeeded"] = "failed"
            raise CaseFailed(f"subsequent sealed git clone after cancel failed: {followup_res!r}")
        obs["sub_assertions"]["subsequent_operation_succeeded"] = "passed"

        try:
            app_res = _verify_app_credential_cancel(binding, git_bin, install_root)
            obs["installed_app_credential_cancel"] = app_res
            if not app_res.get("passed"):
                obs["sub_assertions"]["installed_app_credential_cancel"] = "failed"
                raise CaseFailed(f"installed app credential cancellation failed: {app_res!r}")
            obs["sub_assertions"]["installed_app_credential_cancel"] = "passed"
            return "passed"
        except CaseUnavailable as error:
            obs["sub_assertions"]["installed_app_credential_cancel"] = f"unverified: {error}"
            obs["reason"] = str(error)
            return "unverified"


def _run_ssh_and_https(git_bin: Path, install_root: Path, obs: dict) -> str:
    obs["sub_assertions"] = {
        "sealed_exec_path": "not_run",
        "http_loopback_clone": "not_run",
        "https_tls_transport_probe": "not_run",
        "ssh_transport_probe": "not_run",
    }
    with tempfile.TemporaryDirectory(prefix="pw-git-transport-") as tmp:
        base = Path(tmp)
        home = base / "home"
        home.mkdir(mode=0o700)
        env = _thin_git_env(home)
        obs["exec_path"] = _verify_sealed_exec_path(git_bin, install_root, env)
        obs["sub_assertions"]["sealed_exec_path"] = "passed"

        bare, canary = _seed_bare_repo(git_bin, env, base, "transport")
        clone_dest = base / "cloned"
        clone_res, clone_ok = _clone_http_loopback(git_bin, env, bare, clone_dest, canary)
        obs["http_clone"] = clone_res
        if not clone_ok:
            obs["sub_assertions"]["http_loopback_clone"] = "failed"
            raise CaseFailed(
                f"sealed git HTTP loopback clone failed or mismatched canary: {clone_res!r}"
            )
        obs["sub_assertions"]["http_loopback_clone"] = "passed"

        unverified_reasons: list[str] = []
        for key, obs_key, probe in (
            ("https_tls_transport_probe", "https_tls_transport", _verify_https_transport),
            ("ssh_transport_probe", "ssh_transport", _verify_ssh_transport),
        ):
            try:
                res = probe(git_bin, bare, env)
                obs[obs_key] = res
                if not res.get("passed"):
                    obs["sub_assertions"][key] = "failed"
                    raise CaseFailed(f"sealed git {key} failed: {res!r}")
                obs["sub_assertions"][key] = "passed"
            except CaseUnavailable as error:
                obs["sub_assertions"][key] = f"unverified: {error}"
                unverified_reasons.append(str(error))

        if unverified_reasons:
            obs["reason"] = "; ".join(unverified_reasons)
            return "unverified"
        return "passed"


def execute_git_transport_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    """Execute git/credential-cancel or git/ssh-and-https against the sealed installed git binary."""
    if (capability, case) not in GIT_TRANSPORT_CASES:
        return retain(
            binding, capability, case, root, "unverified", {"reason": "unknown-git-transport-case"}
        )
    observations: dict = {}
    status = "failed"
    try:
        git_bin, install_root = _installed_git_binary(binding)
        observations["git_bin"] = str(git_bin)
        observations["install_root"] = str(install_root)
        if case == "credential-cancel":
            status = _run_credential_cancel(binding, git_bin, install_root, observations)
        elif case == "ssh-and-https":
            status = _run_ssh_and_https(git_bin, install_root, observations)
    except CaseUnavailable as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "failed"
    return retain(binding, capability, case, root, status, observations)

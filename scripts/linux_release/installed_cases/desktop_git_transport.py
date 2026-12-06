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
import secrets
import shlex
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
    """Loopback HTTP server serving a temporary bare git repository directory."""

    def __init__(self, directory: Path):
        self.directory = directory
        self._server: _DaemonThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None
        self.port = 0

    def __enter__(self) -> _StaticHttpServer:
        class _QuietHandler(SimpleHTTPRequestHandler):
            def log_message(self, format, *args):
                return

        handler = partial(_QuietHandler, directory=str(self.directory))
        self._server = _DaemonThreadingHTTPServer(("127.0.0.1", 0), handler)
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


def _verify_https_transport(git_bin: Path, bare_repo: Path, env: dict[str, str]) -> dict:
    """Hook for local ephemeral HTTPS/TLS transport verification (with GIT_SSL_CAINFO)."""
    raise CaseUnavailable("local-https-tls-fixture-unavailable")


def _verify_ssh_transport(git_bin: Path, bare_repo: Path, env: dict[str, str]) -> dict:
    """Hook for local ephemeral sshd transport verification."""
    raise CaseUnavailable("local-sshd-fixture-unavailable")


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

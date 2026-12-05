"""Real installed-product drivers for git/credential-cancel and git/ssh-and-https.

Strictly executes the sealed installed git binary (`<install_root>/engine-root/gitengine/bin/git`)
under stripped `PATH=/usr/bin:/bin` with `--exec-path` verified strictly inside `install_root`
(never falls back to arbitrary `$PATH` `git`).
"""
from __future__ import annotations

from functools import partial
from http.server import BaseHTTPRequestHandler, SimpleHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import secrets
import stat
import subprocess
import tempfile
import threading

from .records import CaseFailed, CaseUnavailable, retain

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
    candidate = binding.get("git_bin")
    if isinstance(candidate, str) and candidate:
        path = Path(candidate).resolve()
        if not path.is_file():
            raise CaseUnavailable("installed-sealed-git-unavailable")
        if not path.is_relative_to(install_root):
            raise CaseFailed(f"git binary escaped install_root: {path} not under {install_root}")
        return path, install_root
    sealed = install_root / "engine-root" / "gitengine" / "bin" / "git"
    if sealed.is_file():
        return sealed.resolve(), install_root
    raise CaseUnavailable("installed-sealed-git-unavailable")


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
        raise CaseUnavailable(f"sealed-git-exec-failed:{type(exc).__name__}") from exc


def _verify_sealed_exec_path(git_bin: Path, install_root: Path, env: dict[str, str]) -> str:
    res = _run_sealed_git(git_bin, ["--exec-path"], env)
    if res["exit_code"] != 0 or res["timed_out"] or not res["stdout"]:
        raise CaseFailed(f"sealed git --exec-path failed: {res!r}")
    exec_path = Path(res["stdout"]).resolve()
    if not exec_path.is_relative_to(install_root):
        raise CaseFailed(f"sealed git --exec-path escaped install_root: {exec_path} not under {install_root}")
    return str(exec_path)


class _UnauthorizedServer:
    """Loopback HTTP server always returning 401 Basic auth challenge."""

    def __init__(self):
        self.requests = 0
        self._server: ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None
        self.port = 0

    def __enter__(self) -> _UnauthorizedServer:
        parent = self

        class _Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                parent.requests += 1
                self.send_response(401)
                self.send_header("WWW-Authenticate", 'Basic realm="pw-credential-cancel"')
                self.send_header("Content-Length", "0")
                self.end_headers()

            def log_message(self, format, *args):
                return

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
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
        self._server: ThreadingHTTPServer | None = None
        self._thread: threading.Thread | None = None
        self.port = 0

    def __enter__(self) -> _StaticHttpServer:
        class _QuietHandler(SimpleHTTPRequestHandler):
            def log_message(self, format, *args):
                return

        handler = partial(_QuietHandler, directory=str(self.directory))
        self._server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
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


def _verify_ssh_transport(git_bin: Path, bare_repo: Path, env: dict[str, str]) -> dict:
    """Hook for local ephemeral sshd transport verification."""
    raise CaseUnavailable("local-sshd-fixture-unavailable")


def _run_credential_cancel(git_bin: Path, install_root: Path, obs: dict) -> None:
    with tempfile.TemporaryDirectory(prefix="pw-git-credcancel-") as tmp:
        base = Path(tmp)
        home = base / "home"
        home.mkdir(mode=0o700)
        base_env = _thin_git_env(home)
        obs["exec_path"] = _verify_sealed_exec_path(git_bin, install_root, base_env)

        askpass_log = base / "askpass.log"
        askpass = base / "askpass.sh"
        askpass.write_text(
            f"#!/bin/sh\necho called >> {askpass_log}\nexit 1\n",
            encoding="utf-8",
        )
        os.chmod(askpass, stat.S_IRWXU)

        with _UnauthorizedServer() as srv:
            env = _thin_git_env(home, extra={"GIT_ASKPASS": str(askpass)})
            dest = base / "clone-dest"
            clone_res = _run_sealed_git(
                git_bin,
                ["clone", "--quiet", f"http://127.0.0.1:{srv.port}/repo.git", str(dest)],
                env,
                timeout=15.0,
            )
            obs["http_requests"] = srv.requests
            obs["clone"] = clone_res

        calls = len(askpass_log.read_text(encoding="utf-8").splitlines()) if askpass_log.is_file() else 0
        obs["askpass_calls"] = calls

        if clone_res["timed_out"]:
            raise CaseFailed("sealed git hung on cancelled credential prompt")
        if clone_res["exit_code"] == 0:
            raise CaseFailed("sealed git unexpectedly succeeded against 401 Unauthorized server")
        if srv.requests < 1:
            raise CaseFailed("sealed git never contacted the 401 HTTP fixture")
        if calls < 1 or calls > 4:
            raise CaseFailed(f"GIT_ASKPASS cancel call count out of bounds: {calls}")
        if (dest / ".git").exists():
            raise CaseFailed("cancelled clone left a .git repository behind")


def _run_ssh_and_https(git_bin: Path, install_root: Path, obs: dict) -> str:
    obs["sub_assertions"] = {
        "sealed_exec_path": "not_run",
        "http_loopback_clone": "not_run",
        "ssh_transport_probe": "not_run",
    }
    with tempfile.TemporaryDirectory(prefix="pw-git-transport-") as tmp:
        base = Path(tmp)
        home = base / "home"
        home.mkdir(mode=0o700)
        env = _thin_git_env(home)
        obs["exec_path"] = _verify_sealed_exec_path(git_bin, install_root, env)
        obs["sub_assertions"]["sealed_exec_path"] = "passed"

        # Seed a real local bare repository with a unique canary commit and dumb-HTTP metadata.
        work = base / "seed"
        bare = base / "srv" / "repo.git"
        work.mkdir()
        bare.parent.mkdir()
        canary = f"pw-git-transport-canary-{secrets.token_hex(6)}\n"
        for args, cwd in (
            (["init", "--quiet", "-b", "main"], work),
            (["config", "user.name", "PW Test"], work),
            (["config", "user.email", "pw-test@example.invalid"], work),
        ):
            r = _run_sealed_git(git_bin, args, env, cwd=cwd)
            if r["exit_code"] != 0:
                raise CaseFailed(f"failed seeding git fixture ({args}): {r!r}")
        (work / "canary.txt").write_text(canary, encoding="utf-8")
        for args, cwd in (
            (["add", "canary.txt"], work),
            (["commit", "--quiet", "-m", "seed"], work),
            (["clone", "--quiet", "--bare", str(work), str(bare)], base),
            (["update-server-info"], bare),
        ):
            r = _run_sealed_git(git_bin, args, env, cwd=cwd)
            if r["exit_code"] != 0:
                raise CaseFailed(f"failed preparing bare git fixture ({args}): {r!r}")

        clone_dest = base / "cloned"
        with _StaticHttpServer(bare.parent) as srv:
            clone_res = _run_sealed_git(
                git_bin,
                ["clone", "--quiet", f"http://127.0.0.1:{srv.port}/repo.git", str(clone_dest)],
                env,
                timeout=15.0,
            )
        obs["http_clone"] = clone_res
        cloned_canary = (clone_dest / "canary.txt").read_text(encoding="utf-8") if (clone_dest / "canary.txt").is_file() else ""
        if clone_res["exit_code"] != 0 or clone_res["timed_out"] or cloned_canary != canary:
            obs["sub_assertions"]["http_loopback_clone"] = "failed"
            raise CaseFailed(f"sealed git HTTP loopback clone failed or mismatched canary: {clone_res!r}")
        obs["sub_assertions"]["http_loopback_clone"] = "passed"

        try:
            ssh_res = _verify_ssh_transport(git_bin, bare, env)
            obs["ssh_transport"] = ssh_res
            if not ssh_res.get("passed"):
                obs["sub_assertions"]["ssh_transport_probe"] = "failed"
                raise CaseFailed(f"sealed git SSH transport verification failed: {ssh_res!r}")
            obs["sub_assertions"]["ssh_transport_probe"] = "passed"
            return "passed"
        except CaseUnavailable as error:
            obs["sub_assertions"]["ssh_transport_probe"] = f"unverified: {error}"
            obs["reason"] = str(error)
            return "unverified"


def execute_git_transport_case(binding: dict, capability: str, case: str, root: Path) -> dict:
    """Execute git/credential-cancel or git/ssh-and-https against the sealed installed git binary."""
    if (capability, case) not in GIT_TRANSPORT_CASES:
        return retain(binding, capability, case, root, "unverified", {"reason": "unknown-git-transport-case"})
    observations: dict = {}
    status = "failed"
    try:
        git_bin, install_root = _installed_git_binary(binding)
        observations["git_bin"] = str(git_bin)
        observations["install_root"] = str(install_root)
        if case == "credential-cancel":
            _run_credential_cancel(git_bin, install_root, observations)
            status = "passed"
        elif case == "ssh-and-https":
            status = _run_ssh_and_https(git_bin, install_root, observations)
    except CaseUnavailable as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "failed"
    return retain(binding, capability, case, root, status, observations)

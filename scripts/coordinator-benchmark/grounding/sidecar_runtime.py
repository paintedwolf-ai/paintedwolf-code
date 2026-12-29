"""Sidecar binary identity, process lifecycle, and session transport."""

from __future__ import annotations

from dataclasses import asdict, dataclass
import hashlib
import io
import json
import os
import pathlib
import platform as py_platform
import secrets
import signal
import socket
import subprocess
import threading
import time
from typing import TYPE_CHECKING, Any, Mapping, Sequence
import urllib.error
import urllib.parse
import urllib.request
import uuid
from .delivery_log import DeliveryLog, ProductRecord
from .sidecar_processes import ProcessIdentity, sidecar_tree, signal_owned, stop_owned

if TYPE_CHECKING:
    from .friction_probe import FrictionSnapshot


HARNESS_ROOT: pathlib.Path = pathlib.Path(__file__).resolve().parents[3]


def _git_head(repo_dir: pathlib.Path) -> str:
    """Return `git rev-parse HEAD` for `repo_dir`, or 'unavailable'."""
    try:
        proc = subprocess.run(
            ["git", "-C", str(repo_dir), "rev-parse", "HEAD"],
            capture_output=True,
            text=True,
            timeout=5,
            check=False,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            return proc.stdout.strip()
    except (OSError, subprocess.SubprocessError):
        pass
    return "unavailable"


def _is_within(child: pathlib.Path, parent: pathlib.Path) -> bool:
    try:
        child.resolve().relative_to(parent.resolve())
        return True
    except ValueError:
        return False


def commit_workspace(workspace, message, *, name="Grounding Fixture", email="fixture@example.invalid"):
    """Commit the prepared fixture without altering developer git configuration."""
    for cmd in (
        ["git", "init", "-q"],
        ["git", "add", "."],
        ["git", "-c", f"user.name={name}", "-c", f"user.email={email}", "commit", "-qm", message],
    ):
        subprocess.run(cmd, cwd=workspace, check=True)


@dataclass(frozen=True)
class EngineBinaryProvenance:
    """Exact provenance of the D1 engine binary executed by the sidecar lane."""

    path: str
    sha256: str
    go_buildid: str
    platform: str
    arch: str

    def to_dict(self) -> dict[str, str]:
        return {
            "path": self.path,
            "sha256": self.sha256,
            "go_buildid": self.go_buildid,
            "platform": self.platform,
            "arch": self.arch,
        }


@dataclass(frozen=True)
class SidecarRunManifest:
    """Decision 009/010 run manifest binding D1 executable, roots, commits, and harness head.

    Never contains API tokens or credentials.
    """

    product_root: str
    product_commit: str
    harness_head: str
    resolved_config_root: str
    resolved_engine_root: str
    engine_bin: str
    engine_sha256: str
    engine_buildid: str
    platform: str
    arch: str
    process_cwd: str
    listen_addr: str = ""
    scratch_db_path: str = ""
    manual_boundary_verified: bool = False

    def to_dict(self) -> dict[str, Any]:
        return {
            "product_root": self.product_root,
            "product_commit": self.product_commit,
            "harness_head": self.harness_head,
            "resolved_config_root": self.resolved_config_root,
            "resolved_engine_root": self.resolved_engine_root,
            "engine_bin": self.engine_bin,
            "engine_sha256": self.engine_sha256,
            "engine_buildid": self.engine_buildid,
            "platform": self.platform,
            "arch": self.arch,
            "process_cwd": self.process_cwd,
            "listen_addr": self.listen_addr,
            "scratch_db_path": self.scratch_db_path,
            "manual_boundary_verified": self.manual_boundary_verified,
        }


def inspect_engine_binary(
    engine_bin: str | pathlib.Path,
    *,
    expected_sha256: str = "",
) -> EngineBinaryProvenance:
    """Compute SHA-256, Go build ID (if available), and host platform for `--engine-bin`."""
    bin_path = pathlib.Path(engine_bin).resolve()
    if not bin_path.is_file():
        raise FileNotFoundError(f"Engine binary not found: {bin_path}")

    hasher = hashlib.sha256()
    with bin_path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(65536), b""):
            hasher.update(chunk)
    digest = hasher.hexdigest()

    if expected_sha256 and digest.lower() != expected_sha256.strip().lower():
        raise ValueError(
            f"Engine binary SHA-256 mismatch for {bin_path}: "
            f"got {digest}, expected {expected_sha256.strip().lower()}"
        )

    buildid = "unavailable"
    try:
        proc = subprocess.run(
            ["go", "tool", "buildid", str(bin_path)],
            capture_output=True,
            text=True,
            timeout=5,
            check=False,
        )
        if proc.returncode == 0 and proc.stdout.strip():
            buildid = proc.stdout.strip()
    except (OSError, subprocess.SubprocessError):
        buildid = "unavailable"

    return EngineBinaryProvenance(
        path=str(bin_path),
        sha256=digest,
        go_buildid=buildid,
        platform=py_platform.system().lower(),
        arch=py_platform.machine().lower(),
    )


def probe_free_port(host: str = "127.0.0.1") -> int:
    """Bind an ephemeral loopback socket to reserve a free TCP port."""
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind((host, 0))
        return int(sock.getsockname()[1])


@dataclass(frozen=True)
class ScriptedTurn:
    """One scripted manual-model turn: either tool calls, prose content, or both."""

    content: str = ""
    tool_calls: tuple[dict[str, Any], ...] = ()
    surface: str = "coordinator_closeout"

    def __post_init__(self) -> None:
        if not isinstance(self.tool_calls, tuple):
            object.__setattr__(self, "tool_calls", tuple(self.tool_calls))


@dataclass(frozen=True)
class SidecarRunArtifact:
    """Complete joined capture from one sidecar run, keeping delivery log separate."""

    session_id: str
    engine_provenance: EngineBinaryProvenance | None
    raw_pending_requests: tuple[dict[str, Any], ...]
    scripted_responses: tuple[dict[str, Any], ...]
    delivered_tool_messages: tuple[dict[str, Any], ...]
    delivery_log: DeliveryLog
    product_records: tuple[ProductRecord, ...]
    product_closeouts: tuple[dict[str, Any], ...]
    friction_before: FrictionSnapshot | None = None
    friction_after: FrictionSnapshot | None = None
    run_manifest: SidecarRunManifest | None = None

    def to_dict(self) -> dict[str, Any]:
        return {
            "version": 1,
            "session_id": self.session_id,
            "run_manifest": self.run_manifest.to_dict() if self.run_manifest else None,
            "engine_provenance": self.engine_provenance.to_dict() if self.engine_provenance else None,
            "raw_pending_requests": list(self.raw_pending_requests),
            "scripted_responses": list(self.scripted_responses),
            "delivered_tool_messages": list(self.delivered_tool_messages),
            "delivery_log": self.delivery_log.to_dict(),
            "product_records": [
                {
                    "handle": r.handle,
                    "kind": r.kind,
                    "session_id": r.session_id,
                    "worker_leg": r.worker_leg,
                    "source_revision": r.source_revision,
                    "delivered_ranges": [rng.to_dict() for rng in r.delivered_ranges],
                    "body_sha256": r.effective_body_sha256(),
                    "path": r.path,
                    "url": r.url,
                    "artifact_id": r.artifact_id,
                    "shape": r.shape,
                    "trust": r.trust,
                }
                for r in self.product_records
            ],
            "product_closeouts": list(self.product_closeouts),
            "friction_before": self.friction_before.to_dict() if self.friction_before else None,
            "friction_after": self.friction_after.to_dict() if self.friction_after else None,
        }


def _named_refusal(method: str, path: str, refusal: urllib.error.HTTPError) -> urllib.error.HTTPError:
    """Name the request and the whole answer in the error, and leave the answer readable."""
    answer = refusal.read()
    text = f"{refusal.reason}: {method} {path}: {answer.decode('utf-8', errors='replace')}"
    return urllib.error.HTTPError(refusal.url, refusal.code, text, refusal.headers, io.BytesIO(answer))


class SidecarSessionClient:
    """Pure-stdlib HTTP client for the D1 manual-model harness and session API."""

    def __init__(self, base_url: str, token: str = "", *, timeout: float = 15.0) -> None:
        self.base_url = base_url.rstrip("/")
        self.token = token
        self.timeout = timeout

    def _headers(self) -> dict[str, str]:
        headers = {"Accept": "application/json", "Content-Type": "application/json"}
        if self.token:
            headers["Authorization"] = f"Bearer {self.token}"
        return headers

    def request(
        self,
        path: str,
        body: Mapping[str, Any] | None = None,
        *,
        method: str | None = None,
        missing: bool = False,
    ) -> Any:
        url = f"{self.base_url}{path}"
        data = json.dumps(body).encode("utf-8") if body is not None else None
        req_method = method or ("POST" if data is not None else "GET")
        max_attempts = 8
        for attempt in range(max_attempts):
            req = urllib.request.Request(url, data=data, headers=self._headers(), method=req_method)
            try:
                with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                    raw = resp.read().decode("utf-8")
                    return json.loads(raw) if raw.strip() else {}
            except urllib.error.HTTPError as exc:
                if missing and exc.code == 404:
                    return None
                if exc.code == 429 and attempt + 1 < max_attempts:
                    retry_after = exc.headers.get("Retry-After") if exc.headers else None
                    try:
                        delay = float(retry_after) if retry_after else min(10.0, 1.5 * (attempt + 1))
                    except ValueError:
                        delay = min(10.0, 1.5 * (attempt + 1))
                    time.sleep(max(0.5, min(delay, 30.0)))
                    continue
                raise _named_refusal(req_method, path, exc) from exc

    def health(self) -> Any:
        return self.request("/health")

    def disable_auto_llm(self) -> Any:
        return self.request("/harness/llm/auto", {"enabled": False}, missing=True)

    def probe_manual_boundary(self) -> dict[str, Any]:
        """Confirm `/harness/llm/pending` is reachable before submitting any prompt."""
        payload = self.request("/harness/llm/pending")
        if not isinstance(payload, dict):
            raise RuntimeError(f"Unexpected /harness/llm/pending response: {payload!r}")
        return payload

    def get_pending(self, session_id: str) -> dict[str, Any] | None:
        q = urllib.parse.urlencode({"session_id": session_id})
        payload = self.request(f"/harness/llm/pending?{q}")
        if isinstance(payload, dict) and payload.get("id"):
            return payload
        if isinstance(payload, dict) and isinstance(payload.get("pending"), list) and payload["pending"]:
            return payload["pending"][0]
        return None

    def wait_pending(
        self, session_id: str, *, timeout: float = 15.0, poll_interval: float = 0.05
    ) -> dict[str, Any]:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            pending = self.get_pending(session_id)
            if pending is not None:
                return pending
            time.sleep(poll_interval)
        raise TimeoutError(f"Timed out waiting for /harness/llm/pending for session {session_id}")

    def respond(
        self,
        request_id: str,
        *,
        content: str = "",
        tool_calls: Sequence[Mapping[str, Any]] = (),
    ) -> dict[str, Any]:
        payload: dict[str, Any] = {"id": request_id}
        if content:
            payload["content"] = content
        if tool_calls:
            payload["tool_calls"] = list(tool_calls)
        self.request("/harness/llm/respond", payload)
        return payload

    def create_project(self, project_dir: str | pathlib.Path) -> dict[str, Any]:
        return self.request("/v1/projects", {"roots": [{"path": str(project_dir)}]})

    def create_session(self, project_id: str, *, posture: str = "build") -> dict[str, Any]:
        session = self.request("/v1/sessions", {"project_id": project_id, "posture": posture})
        sid = session["id"]
        self.request("/harness/model-limit", {"session_id": sid, "limit": 32}, missing=True)
        return session

    def wait_session_ready(self, session_id: str, *, timeout: float = 30.0) -> dict[str, Any]:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            state = self.request(f"/v1/sessions/{session_id}")
            status = state.get("status")
            if status == "idle":
                return state
            if status != "preparing":
                raise RuntimeError(f"Session {session_id} preparation ended in status={status!r}")
            time.sleep(0.1)
        raise TimeoutError(f"Timed out waiting for session {session_id} to become idle")

    def send_prompt(self, session_id: str, text: str) -> dict[str, Any]:
        return self.request(
            f"/v1/sessions/{session_id}/prompts",
            {"operation_id": str(uuid.uuid4()), "text": text},
        )

    def wait_settled(
        self,
        session_id: str,
        submission_id: str = "",
        *,
        timeout: float = 30.0,
        poll_interval: float = 0.05,
    ) -> dict[str, Any]:
        """Wait for exact turn/submission settlement before reading store.db/API."""
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            if submission_id:
                obs = self.request(
                    f"/harness/execution/{session_id}/{submission_id}", missing=True
                )
                if isinstance(obs, dict) and obs.get("settled") is True:
                    return obs
            state = self.request(f"/v1/sessions/{session_id}", missing=True)
            if isinstance(state, dict) and state.get("status") == "idle":
                if not submission_id:
                    return state
            time.sleep(poll_interval)
        raise TimeoutError(
            f"Timed out waiting for session {session_id} (submission={submission_id!r}) to settle"
        )

    def get_messages(self, session_id: str) -> Any:
        return self.request(f"/v1/sessions/{session_id}/messages")


class IsolatedSidecarProcess:
    """Launch an explicit D1 `--engine-bin` bound strictly to `--product-root`.

    Follows `smoke.py` + `application_environment.py` (Decisions 009, 010, 011):
    - Strips all ambient `LYCAON_*` environment variables
    - Uses exact shipped flags `[engine_bin, "serve", "--db", store_db_path]`
    - Sets `LYCAON_ADDR`, `LYCAON_API_TOKEN`, `LYCAON_CONFIG_DIR`, `LYCAON_CONFIG_ROOT`,
      `LYCAON_ENGINE_ROOT`, `LYCAON_DEV=1`, `LYCAON_HARNESS=1`, `LYCAON_LLM_MOCK=1`,
      `LYCAON_LLM_MANUAL=1`
    - Rejects any D2 harness root leak
    - Verifies `/health`, disables `/harness/llm/auto`, and probes `/harness/llm/pending`
    - Never logs credential/token values
    """

    def __init__(
        self,
        engine_bin: str | pathlib.Path,
        *,
        product_root: str | pathlib.Path,
        config_dir: str | pathlib.Path,
        workspace_dir: str | pathlib.Path,
        expected_sha256: str = "",
        config_root: str | pathlib.Path | None = None,
        engine_root: str | pathlib.Path | None = None,
        token: str | None = None,
        extra_env: Mapping[str, str] | None = None,
        harness_root: str | pathlib.Path = HARNESS_ROOT,
        trace_friction: bool = False,
    ) -> None:
        self.engine_bin = pathlib.Path(engine_bin).resolve()
        self.product_root = pathlib.Path(product_root).resolve()
        self.harness_root = pathlib.Path(harness_root).resolve()
        self.config_dir = pathlib.Path(config_dir).resolve()
        self.workspace_dir = pathlib.Path(workspace_dir).resolve()
        self.token = token or secrets.token_hex(24)
        self.trace_friction = bool(trace_friction)
        self.extra_env = dict(extra_env or {})
        self.port: int = 0
        self.pid: int | None = None
        self.process: subprocess.Popen[bytes] | None = None
        self.manual_boundary_verified: bool = False
        self._saved_signal_handlers: dict[int, Any] = {}
        self._interrupt_deferred = False
        self._pending_interrupt: int | None = None
        self._engine_identity: ProcessIdentity | None = None
        self._companion_identities: dict[int, ProcessIdentity] = {}

        if not self.product_root.is_dir():
            raise FileNotFoundError(f"D1 product_root directory not found: {self.product_root}")

        self.resolved_config_root = (
            pathlib.Path(config_root).resolve()
            if config_root is not None
            else (self.product_root / "lycaon").resolve()
        )
        self.resolved_engine_root = (
            pathlib.Path(engine_root).resolve()
            if engine_root is not None
            else (self.product_root / "lycaon-den" / "src-tauri" / "engine-root").resolve()
        )

        for label, candidate in (
            ("product_root", self.product_root),
            ("resolved_config_root", self.resolved_config_root),
            ("resolved_engine_root", self.resolved_engine_root),
        ):
            if _is_within(candidate, self.harness_root):
                raise ValueError(
                    f"D2 harness root leak detected: {label}={candidate} lies inside "
                    f"harness_root={self.harness_root}"
                )

        if not _is_within(self.resolved_config_root, self.product_root):
            raise ValueError(
                f"resolved_config_root={self.resolved_config_root} must reside inside "
                f"product_root={self.product_root}"
            )
        if not (
            _is_within(self.resolved_engine_root, self.product_root)
            or _is_within(self.resolved_engine_root, self.engine_bin.parent)
        ):
            raise ValueError(
                f"resolved_engine_root={self.resolved_engine_root} must reside inside "
                f"product_root={self.product_root} or engine_bin directory={self.engine_bin.parent}"
            )

        self.provenance: EngineBinaryProvenance = inspect_engine_binary(
            self.engine_bin, expected_sha256=expected_sha256
        )

    @property
    def base_url(self) -> str:
        return f"http://127.0.0.1:{self.port}"

    @property
    def store_db_path(self) -> pathlib.Path:
        return self.config_dir / "store.db"

    def build_command(self) -> list[str]:
        """Return exact D1 `lycaon-dev serve --db <scratch_db>` invocation (Decision 011)."""
        return [str(self.engine_bin), "serve", "--db", str(self.store_db_path)]

    def build_process_env(self, port: int | None = None) -> dict[str, str]:
        """Build clean isolated environment stripping ambient `LYCAON_*` vars (Decision 010)."""
        listen_port = port if port is not None else self.port
        env = {k: v for k, v in os.environ.items() if not k.startswith("LYCAON_")}
        env.update(
            {
                "LYCAON_CONFIG_DIR": str(self.config_dir),
                "LYCAON_CONFIG_ROOT": str(self.resolved_config_root),
                "LYCAON_ENGINE_ROOT": str(self.resolved_engine_root),
                "LYCAON_ADDR": f"127.0.0.1:{listen_port}",
                "LYCAON_API_TOKEN": self.token,
                "LYCAON_DEV": "1",
                "LYCAON_HARNESS": "1",
                "LYCAON_LOG_LEVEL": "debug",
                "LYCAON_LLM_MOCK": "1",
                "LYCAON_LLM_MANUAL": "1",
                "LYCAON_COMMAND_PATH": env.get("PATH", ""),
            }
        )
        env.update(self.extra_env)
        return env

    def build_run_manifest(self) -> SidecarRunManifest:
        """Build the Decision 009/010 run manifest (never includes tokens)."""
        return SidecarRunManifest(
            product_root=str(self.product_root),
            product_commit=_git_head(self.product_root),
            harness_head=_git_head(self.harness_root),
            resolved_config_root=str(self.resolved_config_root),
            resolved_engine_root=str(self.resolved_engine_root),
            engine_bin=self.provenance.path,
            engine_sha256=self.provenance.sha256,
            engine_buildid=self.provenance.go_buildid,
            platform=self.provenance.platform,
            arch=self.provenance.arch,
            process_cwd=str(self.product_root),
            listen_addr=f"127.0.0.1:{self.port}" if self.port else "",
            scratch_db_path=str(self.store_db_path),
            manual_boundary_verified=self.manual_boundary_verified,
        )

    def start(self, *, ready_timeout: float | None = None) -> SidecarSessionClient:
        if self.process is not None:
            raise RuntimeError("Stop the owned sidecar before starting another")
        try:
            self._interrupt_deferred = True
            if threading.current_thread() is threading.main_thread():
                for signum in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
                    self._saved_signal_handlers[signum] = signal.getsignal(signum)
                    signal.signal(signum, self._interrupt)
            self._interrupt_deferred = False
            self._deliver_interrupt()
            return self._start(ready_timeout)
        except BaseException:
            self._close(deliver_interrupt=False)
            raise

    def _interrupt(self, signum: int, _frame: Any) -> None:
        if self._interrupt_deferred:
            if self._pending_interrupt is None:
                self._pending_interrupt = signum
            return
        raise SystemExit(128 + signum)

    def _deliver_interrupt(self) -> None:
        if self._pending_interrupt is not None:
            signum, self._pending_interrupt = self._pending_interrupt, None
            raise SystemExit(128 + signum)

    def _start(self, ready_timeout: float | None) -> SidecarSessionClient:
        if ready_timeout is None:
            ready_timeout = 90.0 if self.trace_friction else 60.0
        self.config_dir.mkdir(parents=True, exist_ok=True)
        self.workspace_dir.mkdir(parents=True, exist_ok=True)
        self.port = probe_free_port()
        log_path = self.config_dir / "sidecar.log"
        self.log_path = log_path
        env = self.build_process_env(self.port)
        cmd = self.build_command()
        if self.trace_friction:
            from .friction_probe import build_exact_binary_debugger_prefix

            cmd = [*build_exact_binary_debugger_prefix(self.config_dir), *cmd]
        # Publish ownership before a runner signal can unwind launch.
        self._interrupt_deferred = True
        try:
            with log_path.open("wb") as log_fh:
                self.process = subprocess.Popen(
                    cmd,
                    cwd=str(self.product_root),
                    env=env,
                    stdout=log_fh,
                    stderr=subprocess.STDOUT,
                    start_new_session=True,
                )
            self.pid = self.process.pid
            # Persist ownership metadata without any token/credential
            (self.config_dir / "ownership.json").write_text(
                json.dumps(
                    {
                        "pid": self.pid,
                        "listen_addr": f"127.0.0.1:{self.port}",
                        "scratch_db_path": str(self.store_db_path),
                    },
                    indent=2,
                    sort_keys=True,
                ),
                encoding="utf-8",
            )
        finally:
            self._interrupt_deferred = False
        self._deliver_interrupt()
        client = SidecarSessionClient(self.base_url, self.token)
        deadline = time.monotonic() + ready_timeout
        while time.monotonic() < deadline:
            if self.process.poll() is not None:
                raise RuntimeError(
                    f"Sidecar exited prematurely with code {self.process.returncode}; see {log_path}"
                )
            try:
                client.health()
                self.manual_boundary_verified = self._verify_model_boundary(client)
                self._record_sidecar_tree()
                return client
            except urllib.error.HTTPError as exc:
                if exc.code in {408, 429, 500, 502, 503, 504}:
                    time.sleep(0.1)
                    continue
                raise
            except (urllib.error.URLError, OSError):
                time.sleep(0.1)
        raise TimeoutError(f"Sidecar failed to become ready on {self.base_url}/health within {ready_timeout}s")

    def stop(self) -> None:
        self._close(deliver_interrupt=True)

    def _close(self, *, deliver_interrupt: bool) -> None:
        self._interrupt_deferred = True
        try:
            self._stop_owned_process()
        finally:
            for signum, handler in self._saved_signal_handlers.items():
                signal.signal(signum, handler)
            self._saved_signal_handlers.clear()
            self._interrupt_deferred = False
        if deliver_interrupt:
            self._deliver_interrupt()
        self._pending_interrupt = None

    def _record_sidecar_tree(self) -> None:
        if self.process is None or (not self.trace_friction and py_platform.system() != "Darwin"):
            return
        inferior = None
        if self.trace_friction and self.log_path.is_file():
            from .friction_probe import parse_friction_trace_log

            inferior, _ = parse_friction_trace_log(
                self.log_path.read_text(encoding="utf-8", errors="replace")
            )
        engine, children = sidecar_tree(self.process.pid, self.build_command(), inferior)
        if engine is None:
            return
        self._engine_identity = engine
        self._companion_identities.update((child.pid, child) for child in children)
        ownership_path = self.config_dir / "ownership.json"
        if ownership_path.is_file():
            ownership = json.loads(ownership_path.read_text(encoding="utf-8"))
            ownership["engine"] = asdict(engine)
            ownership["companions"] = [asdict(child) for child in self._companion_identities.values()]
            ownership_path.write_text(
                json.dumps(ownership, indent=2, sort_keys=True), encoding="utf-8"
            )

    def _stop_owned_process(self) -> None:
        process = self.process
        if process is None:
            return

        try:
            self._record_sidecar_tree()
            if self.trace_friction and self._engine_identity is not None:
                signal_owned(self._engine_identity, signal.SIGTERM)
        finally:
            try:
                if process.poll() is None:
                    process.terminate()
                    try:
                        process.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        process.kill()
                        process.wait(timeout=5)
            finally:
                try:
                    # LLDB can detach without delivering the inferior's pending signal.
                    if self.trace_friction and self._engine_identity is not None:
                        stop_owned([self._engine_identity])
                finally:
                    stop_owned(list(self._companion_identities.values()), wait_first=True)
            self._engine_identity = None
            self._companion_identities.clear()
            self.process = None

    def _verify_model_boundary(self, client: SidecarSessionClient) -> bool:
        client.disable_auto_llm()
        client.probe_manual_boundary()
        return True

    def __enter__(self) -> SidecarSessionClient:
        return self.start()

    def __exit__(self, exc_type: Any, _exc: Any, _traceback: Any) -> None:
        self._close(deliver_interrupt=exc_type is None)

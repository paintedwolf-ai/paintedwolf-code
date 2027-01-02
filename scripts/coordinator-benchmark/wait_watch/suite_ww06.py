"""WW06 live sidecar qualification suite: C19 cold restart and C20 D5 observation."""
from __future__ import annotations

import argparse
import json
import os
import pathlib
import platform
import secrets
import socket
import subprocess
import sys
import time
import uuid
from typing import Any

BENCHMARK_DIR = pathlib.Path(__file__).resolve().parent.parent
REPO_ROOT = BENCHMARK_DIR.parent.parent
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))
if str(REPO_ROOT / "scripts") not in sys.path:
    sys.path.insert(0, str(REPO_ROOT / "scripts"))

import smoke  # noqa: E402
import smoke_workers  # noqa: E402
from application_environment import application_environment, sidecar_overrides  # noqa: E402
from capture_storage import checkpoint_closed_store, ledger_path  # noqa: E402
from portable_command.harness import (  # noqa: E402
    SSECollector,
    create_isolated_session,
)
from portable_command.provenance import resolve_engine_binary  # noqa: E402
from progress import save  # noqa: E402

from vocab_catalog import load_wire_enum_group  # noqa: E402
from wait_watch.barriers import BarrierTimeoutError, ProcessBarrier, TimerGuard  # noqa: E402
from wait_watch.driver import WaitWatchApplication, WaitWatchDriver, _git_head, _host_identity  # noqa: E402
from wait_watch.observers import (  # noqa: E402
    AdmissionObserver,
    DenObserver,
    RenderedInputObserver,
    SourceObserver,
    StorageObserver,
    canonical_sha256,
    Correlation,
    correlate_observers,
)

WW06_SIDECAR_SLOTS = (
    "C19-cold-sidecar-restart",
    "C20-stop-command-observation",
)


def _write_json(path: pathlib.Path, payload: dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(payload, indent=2, sort_keys=True) + "\n", encoding="utf-8")


class RestartableSidecarApplication(WaitWatchApplication):
    """WaitWatchApplication that can stop, checkpoint SQLite, and cold-restart on the exact same store.db."""

    def __init__(self, directory: pathlib.Path, engine_bin: pathlib.Path) -> None:
        self._engine_bin = pathlib.Path(engine_bin).resolve()
        self._restart_count = 0
        orig = smoke.engine_path
        smoke.engine_path = lambda _root: self._engine_bin
        try:
            super().__init__(directory)
        finally:
            smoke.engine_path = orig

    def cold_restart(self) -> dict[str, Any]:
        """Terminate the running sidecar, checkpoint store.db, and start a fresh process on the same DB."""
        old_pid = self.process.pid if self.process is not None else None
        self.close(cleanup=False)
        if self.process is not None:
            checkpoint_closed_store(ledger_path(self.directory), self.process)

        self._restart_count += 1
        self.token = secrets.token_hex(24)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            self.port = sock.getsockname()[1]
        self.url = f"http://127.0.0.1:{self.port}"
        log_path = self.directory / f"sidecar-restart-{self._restart_count}.log"
        self.log = log_path.open("w")
        env = application_environment(
            sidecar_overrides(self, REPO_ROOT, manual_mode='1')
        )
        self.process = subprocess.Popen(
            [str(self._engine_bin), "serve", "--db", str(ledger_path(self.directory))],
            cwd=REPO_ROOT,
            env=env,
            stdout=self.log,
            stderr=subprocess.STDOUT,
        )
        save(self.directory / "ownership.json", {"pid": self.process.pid, "port": self.port})
        self.ready()
        return {
            "restart_index": self._restart_count,
            "old_pid": old_pid,
            "new_pid": self.process.pid,
            "port": self.port,
            "log_path": str(log_path),
        }


def _poll_storage(
    db_path: pathlib.Path,
    session_id: str,
    predicate: Any,
    *,
    phase: str,
    timeout_s: float,
    dump_state: Any,
    detail: str,
) -> Any:
    guard = TimerGuard(timeout_s, phase=phase, verdict="incomplete", dump_state=dump_state)

    def _check() -> Any:
        snap = StorageObserver(db_path, clock_domain="system").snapshot(session_id)
        return predicate(snap)

    return guard.poll(_check, detail=detail)


def _wait_session_idle(
    app: RestartableSidecarApplication,
    session_id: str,
    *,
    phase: str,
    timeout_s: float,
    dump_state: Any,
    drain_followups: bool = False,
) -> None:
    """Require positive evidence that every prompt submission in the session has settled."""
    guard = TimerGuard(timeout_s, phase=phase, verdict="incomplete", dump_state=dump_state)
    terminal = load_wire_enum_group("PromptSubmissionStatus", "terminal")
    drained = 0
    seen_req_ids: set[str] = set()

    def _settled() -> bool:
        nonlocal drained
        snap = StorageObserver(ledger_path(app.directory), clock_domain="system").snapshot(session_id)
        subs = snap.get("tables", {}).get("prompt_submissions") or []
        if not subs:
            return False
        if all(s.get("status") in terminal for s in subs):
            return True
        if drain_followups and drained < 3:
            extra = smoke_workers.pending(app, session_id)
            if isinstance(extra, dict) and extra.get("id") and extra["id"] not in seen_req_ids:
                seen_req_ids.add(str(extra["id"]))
                drained += 1
                app.request("/harness/llm/respond", {"id": extra["id"], "content": "Acknowledged."})
        return False

    guard.poll(_settled, detail=f"prompt_submissions for session {session_id} did not settle before next step")


def _pid_alive(pid: int | None) -> bool | None:
    if not pid or pid <= 0:
        return None
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        return True


def _fire_notices(messages: list[dict[str, Any]], handle: str) -> list[dict[str, Any]]:
    """Messages in which the host tells of unread results of a subscription."""
    return [m for m in messages if f"Subscription {handle} has " in str(m.get("content") or "")]



def _message_identity(msg: dict[str, Any], index: int) -> str:
    """Stable identity key for a message in /harness/llm/pending (prefers product message id)."""
    mid = msg.get("id")
    if isinstance(mid, str) and mid.strip():
        return f"id:{mid.strip()}"
    role = str(msg.get("role") or "")
    content = str(msg.get("content") or "")
    return f"idx:{index}:{role}:{canonical_sha256(content)[:16]}"


def _message_identities(pending_req: dict[str, Any]) -> set[str]:
    msgs = pending_req.get("messages") or []
    return {_message_identity(m, idx) for idx, m in enumerate(msgs) if isinstance(m, dict)}


def _new_messages_since(pending_req: dict[str, Any], prior_ids: set[str]) -> list[dict[str, Any]]:
    msgs = pending_req.get("messages") or []
    out: list[dict[str, Any]] = []
    for idx, m in enumerate(msgs):
        if not isinstance(m, dict):
            continue
        if _message_identity(m, idx) not in prior_ids:
            out.append(m)
    return out


def _confirmed_cold_restart(restart_info: dict[str, Any]) -> bool:
    before, after = restart_info.get("old_pid"), restart_info.get("new_pid")
    return isinstance(before, int) and isinstance(after, int) and before > 0 and after > 0 and before != after


def _check_cold_restart_delivery(
    deliveries: list[dict[str, Any]], presentation_id: str, checks: dict[str, Any], errors: list[str],
) -> None:
    """The subscription fired once, and that fire, stored before the restart, is the one that was read."""
    checks["delivery_count"] = len(deliveries)
    if len(deliveries) != 1:
        errors.append(f"expected exactly 1 delivery across cold restart, got {len(deliveries)}")
        return
    delivery = deliveries[0]
    checks["same_delivery_read_after_restart"] = (
        bool(presentation_id) and delivery.get("presentation_id") == presentation_id and bool(delivery.get("shown_ref"))
    )
    if not checks["same_delivery_read_after_restart"]:
        errors.append(f"delivery {presentation_id!r} from before the restart was not the one read: {delivery}")


def _run_c19_cold_sidecar_restart(engine_bin: pathlib.Path, slot_dir: pathlib.Path, timeout_s: float) -> dict[str, Any]:
    """C19-cold-sidecar-restart: a fire stored before a cold restart is told and read once after it."""
    app_dir = slot_dir / "app"
    project_dir = slot_dir / "project"
    barrier_dir = project_dir / ".ww06-c19-barrier"
    raw_dir = slot_dir / "raw"
    project_dir.mkdir(parents=True, exist_ok=True)
    raw_dir.mkdir(parents=True, exist_ok=True)
    (project_dir / "README.md").write_text("# WW06 C19 cold sidecar restart fixture\n", encoding="utf-8")

    marker = f"ww06-c19-{uuid.uuid4().hex[:8]}"
    barrier = ProcessBarrier(barrier_dir, exit_code=17, marker=marker, payload=f"{marker}:done\n")
    source_obs = SourceObserver(clock_domain="system")
    admission_obs = AdmissionObserver(clock_domain="system")
    rendered_obs = RenderedInputObserver(clock_domain="system")
    den_obs = DenObserver(status="not_run", os_name=platform.system())

    app = RestartableSidecarApplication(app_dir, engine_bin)
    sse_path = raw_dir / "events.jsonl"
    sse = None
    session_id = ""
    project_id = ""
    watch_handle = ""
    presentation_id = ""
    cmd_handle = ""
    restart_info: dict[str, Any] = {}
    errors: list[str] = []
    checks: dict[str, Any] = {}

    try:
        app.ready()
        sse = SSECollector(app.url, app.token, sse_path)
        sse.start()
        session_id, project_id, _, _ = create_isolated_session(app, project_dir, {"profile": "implement", "turns": [1, 2, 3]})
        sub1 = str(uuid.uuid4())
        app.request(f"/v1/sessions/{session_id}/prompts", {"operation_id": sub1, "text": "WW06 C19 cold restart turn 1."})

        driver = WaitWatchDriver(app, session_id, rendered_observer=rendered_obs, source_observer=source_obs, timeout_s=timeout_s, sse_path=sse_path)

        # 1. Launch background barrier command.
        cmd_str = barrier.command_string(relative_to=project_dir, background=True)
        _, cmd_res, cmd_handle = driver.call_command(cmd_str)
        source_obs.record_event("command_launched", handle=cmd_handle, outcome=(cmd_res or {}).get("outcome"))
        barrier.wait_reached(timeout_s=timeout_s, dump_state=driver._dump_state)
        source_obs.record_event("barrier_reached", handle=cmd_handle, pid=barrier.child_pid)

        # 2. Subscribe to the end of the command, collected, then finish turn 1 cleanly.
        _, watch_res, watch_handle = driver.call_subscribe(
            "--deliver collect \"$db/records.db\" "
            f"\"SELECT id, exit_code FROM process_details WHERE id = '{cmd_handle}' AND ended_at IS NOT NULL\""
        )
        source_obs.record_event("subscribed", watch_handle=watch_handle, outcome=(watch_res or {}).get("outcome"))
        if not watch_handle:
            raise BarrierTimeoutError(
                "subscribe did not print a handle", phase="c19.subscribe", diagnostics={"subscribe_result": watch_res},
            )

        post_watch_req = driver.await_pending("c19:finish_turn1")
        baseline_msg_ids = _message_identities(post_watch_req)
        driver.finish_turn(post_watch_req, f"Armed watch {watch_handle} for {cmd_handle}.")

        # 3. Release barrier while session is idle so the fire is stored, unread, before restart.
        rel_info = barrier.release()
        source_obs.record_event("barrier_released", handle=cmd_handle, **rel_info)
        barrier.wait_child_exited(timeout_s=min(10.0, timeout_s))

        unread = _poll_storage(
            ledger_path(app_dir),
            session_id,
            lambda snap: next(
                (
                    d for d in (snap.get("tables", {}).get("watch_query_deliveries") or [])
                    if d.get("handle") == watch_handle and d.get("offered_at") and not d.get("shown_at")
                ),
                None,
            ),
            phase="c19.wait_unread_fire_before_restart",
            timeout_s=timeout_s,
            dump_state=driver._dump_state,
            detail=f"no unread delivery of {watch_handle} stored before restart",
        )
        presentation_id = str(unread.get("presentation_id") or "")
        source_obs.record_event("unread_fire_stored", presentation_id=presentation_id)
        checks["unread_fire_before_restart"] = bool(presentation_id)

        # 4. Cold-restart sidecar on the exact same store.db.
        if sse is not None:
            sse.close()
            sse = None
        restart_info = app.cold_restart()
        checks["confirmed_cold_restart"] = _confirmed_cold_restart(restart_info)
        if not checks["confirmed_cold_restart"]:
            errors.append(f"fresh sidecar process was not observed: {restart_info}")
        source_obs.record_event("sidecar_cold_restarted", **restart_info)
        sse_after_path = raw_dir / "events-after-restart.jsonl"
        sse = SSECollector(app.url, app.token, sse_after_path)
        sse.start()

        # 5. Send a follow-up user turn after cold restart; inspect ONLY newly presented messages.
        sub2 = str(uuid.uuid4())
        app.request(f"/v1/sessions/{session_id}/prompts", {"operation_id": sub2, "text": "WW06 C19 collect after cold restart."})
        driver2 = WaitWatchDriver(app, session_id, rendered_observer=rendered_obs, source_observer=source_obs, timeout_s=timeout_s, sse_path=sse_after_path)
        resumed_req = driver2.await_pending("c19:post_restart_pending")
        notices = _fire_notices(_new_messages_since(resumed_req, baseline_msg_ids), watch_handle)
        rendered_obs.record_pending(
            resumed_req,
            presentation_kind="new_model_presentation",
            session_id=session_id,
            handle=watch_handle,
            occurrence_id=presentation_id,
        )
        checks["told_once_after_restart"] = len(notices) == 1
        if not checks["told_once_after_restart"]:
            errors.append(f"the turn after the restart tells of {watch_handle} {len(notices)} times")
        _, read_res, read_parsed = driver2.call_wait(f"wait {watch_handle}", timeout_ms=int(timeout_s * 1000))
        read_stdout = str(read_parsed.get("stdout") or "")
        read_report: dict[str, Any] = {}
        try:
            parsed_stdout = json.loads(read_stdout)
            if isinstance(parsed_stdout, dict):
                read_report = parsed_stdout
        except ValueError:
            pass
        satisfied_after_restart = (
            read_report.get("handle") == watch_handle
            and read_report.get("mode") == "satisfied"
            and read_report.get("complete") is True
            and int(read_report.get("total_count") or 0) >= 1
        )
        checks["read_after_restart"] = read_parsed.get("status") == 0 and (
            f'"{cmd_handle}"' in read_stdout or satisfied_after_restart
        )
        if not checks["read_after_restart"]:
            errors.append(f"wait {watch_handle} did not print the fire: {read_res}")

        answered_req = driver2.await_pending("c19:post_read_pending")
        turn2_msg_ids = _message_identities(answered_req)
        driver2.finish_turn(answered_req, "Confirmed single delivery after cold restart.")

        # Send one more turn: nothing new may tell of the fire again.
        sub3 = str(uuid.uuid4())
        app.request(f"/v1/sessions/{session_id}/prompts", {"operation_id": sub3, "text": "WW06 C19 verify zero duplicate."})
        third_req = driver2.await_pending("c19:verify_no_duplicate")
        repeated = _fire_notices(_new_messages_since(third_req, turn2_msg_ids), watch_handle)
        rendered_obs.record_pending(
            third_req,
            presentation_kind="new_model_presentation",
            session_id=session_id,
            handle=watch_handle,
            occurrence_id=presentation_id,
        )
        checks["not_told_again"] = not repeated
        if repeated:
            errors.append(f"the next turn tells of {watch_handle} again")
        driver2.finish_turn(third_req, "Zero duplicate confirmed.")

        admission_obs.capture_http(app, session_id=session_id, project_id=project_id, submission_ids=[sub1, sub2, sub3])
        app.request(f"/v1/sessions/{session_id}/abort", {})
    except BarrierTimeoutError as exc:
        errors.append(f"barrier_timeout:{exc.phase}:{exc}")
    except Exception as exc:
        errors.append(f"exception:{type(exc).__name__}:{exc}")
    finally:
        if barrier.is_reached() and not barrier.release_path.is_file():
            try:
                barrier.release()
            except Exception:
                pass
        if sse is not None:
            sse.close()
        app.close(cleanup=False)

    if app.process is not None:
        checkpoint_closed_store(ledger_path(app_dir), app.process)
    storage_snap = StorageObserver(ledger_path(app_dir), clock_domain="system").snapshot(session_id or None)
    deliveries = [
        d for d in (storage_snap.get("tables", {}).get("watch_query_deliveries") or []) if d.get("handle") == watch_handle
    ]
    _check_cold_restart_delivery(deliveries, presentation_id, checks, errors)

    source_obs.set_facts({**barrier.source_facts(), "watch_handle": watch_handle, "restart": restart_info})
    observers = correlate_observers(
        source=source_obs.snapshot(),
        storage=storage_snap,
        admission=admission_obs.snapshot(),
        rendered_input=rendered_obs.snapshot(),
        den=den_obs.snapshot(),
        correlation=Correlation(session_id=session_id, handle=watch_handle, workspace_id=project_id, clock_domain="system"),
    )
    verdict = "pass" if not errors else "fail"
    bundle = {
        "schema_version": 1,
        "slot_id": "C19-cold-sidecar-restart",
        "family": "C19",
        "lane": "sidecar",
        "verdict": verdict,
        "checks": checks,
        "errors": errors,
        "observers": observers,
    }
    _write_json(slot_dir / "evidence.json", bundle)
    return bundle


def _run_c20_stop_command_observation(engine_bin: pathlib.Path, slot_dir: pathlib.Path, timeout_s: float) -> dict[str, Any]:
    """C20-stop-command-observation: record unjoined command outcome under Stop as observation-only linked to paintedwolf-portable-command-stop (D5)."""
    app_dir = slot_dir / "app"
    project_dir = slot_dir / "project"
    barrier_dir = project_dir / ".ww06-c20-cmd-obs-barrier"
    raw_dir = slot_dir / "raw"
    project_dir.mkdir(parents=True, exist_ok=True)
    raw_dir.mkdir(parents=True, exist_ok=True)
    (project_dir / "README.md").write_text("# WW06 C20 unjoined command observation fixture (D5)\n", encoding="utf-8")

    marker = f"ww06-c20-obs-{uuid.uuid4().hex[:8]}"
    barrier = ProcessBarrier(barrier_dir, exit_code=0, marker=marker, payload=f"{marker}:obs\n")
    source_obs = SourceObserver(clock_domain="system")
    admission_obs = AdmissionObserver(clock_domain="system")
    rendered_obs = RenderedInputObserver(clock_domain="system")
    den_obs = DenObserver(status="not_run", os_name=platform.system())

    app = RestartableSidecarApplication(app_dir, engine_bin)
    sse_path = raw_dir / "events.jsonl"
    sse = None
    session_id = ""
    project_id = ""
    cmd_handle = ""
    observation: dict[str, Any] = {
        "observation_only": True,
        "d5_policy": "C20 grades the session-tree Stop fence only; continued-program Stop contract belongs to ST01-ST03.",
        "linked_milestone": "paintedwolf-portable-command-stop",
    }
    errors: list[str] = []

    try:
        app.ready()
        sse = SSECollector(app.url, app.token, sse_path)
        sse.start()
        session_id, project_id, _, _ = create_isolated_session(app, project_dir, {"profile": "implement", "turns": [1, 2]})
        sub1 = str(uuid.uuid4())
        app.request(f"/v1/sessions/{session_id}/prompts", {"operation_id": sub1, "text": "WW06 C20 unjoined command observation."})

        driver = WaitWatchDriver(app, session_id, rendered_observer=rendered_obs, source_observer=source_obs, timeout_s=timeout_s, sse_path=sse_path)
        cmd_str = barrier.command_string(relative_to=project_dir, background=True)
        _, cmd_res, cmd_handle = driver.call_command(cmd_str, progress_label="WW06 C20 unjoined command")
        reached = barrier.wait_reached(timeout_s=timeout_s, dump_state=driver._dump_state)
        observation["command_handle"] = cmd_handle
        observation["command_launch_outcome"] = (cmd_res or {}).get("outcome")
        observation["child_pid"] = barrier.child_pid
        observation["pid_alive_before_stop"] = _pid_alive(barrier.child_pid)
        source_obs.record_event("unjoined_command_reached", handle=cmd_handle, sentinel=reached)

        # Issue real Stop API call while unjoined command is still running.
        stop_resp = app.request(f"/v1/sessions/{session_id}/abort", {})
        observation["stop_acknowledged"] = stop_resp is not None
        time.sleep(1.0)
        observation["pid_alive_after_stop"] = _pid_alive(barrier.child_pid)

        snap = StorageObserver(ledger_path(app_dir), clock_domain="system").snapshot(session_id)
        progs = snap.get("tables", {}).get("invocation_programs") or []
        observation["invocation_program_states_after_stop"] = [
            {"id": p.get("id"), "state": p.get("state"), "status_code": p.get("status_code")} for p in progs
        ]
        derived_watches = [
            {"handle": r.get("handle"), "state": r.get("state"), "outcome": r.get("terminal_outcome")}
            for r in (snap.get("tables", {}).get("watch_registrations") or [])
        ]
        observation["watch_states_after_stop"] = derived_watches
        admission_obs.capture_http(app, session_id=session_id, project_id=project_id, submission_ids=[sub1])
    except BarrierTimeoutError as exc:
        errors.append(f"barrier_timeout:{exc.phase}:{exc}")
    except Exception as exc:
        errors.append(f"exception:{type(exc).__name__}:{exc}")
    finally:
        if barrier.is_reached() and not barrier.release_path.is_file():
            try:
                barrier.release()
                barrier.wait_child_exited(timeout_s=5.0)
            except Exception:
                pass
        if sse is not None:
            sse.close()
        app.close(cleanup=False)

    if app.process is not None:
        checkpoint_closed_store(ledger_path(app_dir), app.process)
    storage_snap = StorageObserver(ledger_path(app_dir), clock_domain="system").snapshot(session_id or None)
    source_obs.set_facts({**barrier.source_facts(), "observation": observation})
    observers = correlate_observers(
        source=source_obs.snapshot(),
        storage=storage_snap,
        admission=admission_obs.snapshot(),
        rendered_input=rendered_obs.snapshot(),
        den=den_obs.snapshot(),
        correlation=Correlation(session_id=session_id, handle=cmd_handle, workspace_id=project_id, clock_domain="system"),
    )
    # Per D5, command outcome under Stop carries no product fail verdict; only harness execution errors fail.
    verdict = "pass" if not errors else "fail"
    bundle = {
        "schema_version": 1,
        "slot_id": "C20-stop-command-observation",
        "family": "C20",
        "lane": "sidecar",
        "observation_only": True,
        "linked_milestone": "paintedwolf-portable-command-stop",
        "verdict": verdict,
        "observation": observation,
        "errors": errors,
        "observers": observers,
    }
    _write_json(slot_dir / "evidence.json", bundle)
    return bundle


SLOT_RUNNERS = {
    "C19-cold-sidecar-restart": _run_c19_cold_sidecar_restart,
    "C20-stop-command-observation": _run_c20_stop_command_observation,
}


def run_suite(
    *,
    engine: pathlib.Path | str | None,
    out_dir: pathlib.Path | str,
    slots: list[str] | tuple[str, ...] = WW06_SIDECAR_SLOTS,
    timeout_s: float = 30.0,
) -> dict[str, Any]:
    if not slots or len(set(slots)) != len(slots):
        raise ValueError("select at least one WW06 sidecar slot, each only once")
    out_path = pathlib.Path(out_dir).resolve()
    out_path.mkdir(parents=True, exist_ok=True)
    engine_bin, engine_meta = resolve_engine_binary(REPO_ROOT, engine)

    started_ms = time.monotonic() * 1000.0
    slot_results: dict[str, dict[str, Any]] = {}
    for slot_id in slots:
        runner = SLOT_RUNNERS[slot_id]
        slot_out = out_path / slot_id
        slot_out.mkdir(parents=True, exist_ok=True)
        res = runner(engine_bin, slot_out, timeout_s)
        slot_results[slot_id] = {
            "slot_id": slot_id,
            "family": res.get("family"),
            "lane": res.get("lane"),
            "verdict": res.get("verdict"),
            "observation_only": bool(res.get("observation_only", False)),
            "linked_milestone": res.get("linked_milestone", ""),
            "checks": res.get("checks", {}),
            "details": res.get("details"),
            "observation": res.get("observation"),
            "errors": res.get("errors", []),
            "evidence_path": str(slot_out / "evidence.json"),
        }

    all_passed = all(r["verdict"] == "pass" for r in slot_results.values())
    summary = {
        "schema_version": 1,
        "card": "WW06",
        "candidate_head": _git_head(REPO_ROOT),
        "host": _host_identity(),
        "engine_bin": str(engine_bin),
        "engine_meta": engine_meta,
        "elapsed_ms": round(time.monotonic() * 1000.0 - started_ms, 2),
        "all_passed": all_passed,
        "slots": slot_results,
    }
    summary["sha256"] = canonical_sha256(summary)
    _write_json(out_path / "ww06-summary.json", summary)
    return summary


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="suite_ww06",
        description="Run WW06 live sidecar slots (C19 cold restart, C20 D5 observation).",
    )
    parser.add_argument("--engine", type=pathlib.Path, required=True, help="Path to built lycaon-dev engine binary.")
    parser.add_argument("--out", type=pathlib.Path, required=True, help="Output directory for per-slot evidence and ww06-summary.json.")
    parser.add_argument("--slot", action="append", choices=WW06_SIDECAR_SLOTS, help="Optional subset of WW06 sidecar slots to run.")
    parser.add_argument("--timeout", type=float, default=30.0, help="Explicit short timer guard per phase in seconds (default: 30).")
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    slots = args.slot if args.slot else list(WW06_SIDECAR_SLOTS)
    if len(set(slots)) != len(slots):
        parser.error("each WW06 sidecar slot may be selected only once")
    summary = run_suite(engine=args.engine, out_dir=args.out, slots=slots, timeout_s=args.timeout)
    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0 if summary["all_passed"] else 1


if __name__ == "__main__":
    raise SystemExit(main())

#!/usr/bin/env python3
"""WW04 sidecar qualification suite: command handoff (C12).

CLI entrypoint:
    python3 scripts/coordinator-benchmark/wait_watch/suite_ww04.py --engine <lycaon-dev> --out <dir>

Writes per-slot evidence bundles under <out>/<slot_id>/evidence-bundle.json and a combined
<out>/ww04-summary.json report.
"""
from __future__ import annotations

import argparse
import json
import pathlib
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

from application_environment import application_environment, sidecar_overrides  # noqa: E402
from capture_storage import checkpoint_closed_store, ledger_path  # noqa: E402
from portable_command.handle_await import parse_content_json  # noqa: E402
from portable_command.harness import SSECollector, create_isolated_session  # noqa: E402
from portable_command.provenance import resolve_engine_binary  # noqa: E402
from progress import save  # noqa: E402

from wait_watch.barriers import BarrierTimeoutError  # noqa: E402
from wait_watch.checker import SuiteSummary, SCHEMA_VERSION  # noqa: E402
from wait_watch.driver import (  # noqa: E402
    WaitWatchApplication,
    WaitWatchDriver,
    _git_head,
    _host_identity,
    _make_wait_watch_app_factory,
)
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
from wait_watch.ww04_evidence import _has_two_distinct_bg_jobs  # noqa: E402

WW04_SLOTS = (
    "C12-bash-command-handoff",
)


def _new_slot_dirs(out_root: pathlib.Path, slot_id: str) -> tuple[pathlib.Path, pathlib.Path, pathlib.Path, pathlib.Path]:
    slot_dir = (out_root / slot_id).resolve()
    app_dir = slot_dir / "app"
    project_dir = slot_dir / "project"
    raw_dir = slot_dir / "raw"
    project_dir.mkdir(parents=True, exist_ok=True)
    raw_dir.mkdir(parents=True, exist_ok=True)
    (project_dir / "README.md").write_text(f"# WW04 fixture {slot_id}\n", encoding="utf-8")
    return slot_dir, app_dir, project_dir, raw_dir


def _finalize_slot_bundle(
    *,
    slot_id: str,
    slot_dir: pathlib.Path,
    app_dir: pathlib.Path,
    sse_path: pathlib.Path,
    session_id: str,
    project_id: str,
    started_ms: float,
    seed: int,
    checks: dict[str, bool],
    details: dict[str, Any],
    source_obs: SourceObserver,
    admission_obs: AdmissionObserver,
    rendered_obs: RenderedInputObserver,
    den_obs: DenObserver,
    barrier_error: dict[str, Any] | None,
) -> dict[str, Any]:
    candidate_head = _git_head(REPO_ROOT)
    host = _host_identity()
    run_id = f"{candidate_head[:12]}-{host['os'].lower()}-{slot_id}-s{seed}-{uuid.uuid4().hex[:8]}"

    admission_obs.load_sse_jsonl(sse_path)
    admission_obs.load_phase_records(app_dir / "sidecar.log", session_id=session_id or None)
    storage_snap = StorageObserver(ledger_path(app_dir), clock_domain="system").snapshot(session_id or None)

    source_obs.set_facts({"slot_id": slot_id, "checks": checks, "details": details})
    source_snap = source_obs.snapshot()
    admission_snap = admission_obs.snapshot()
    rendered_snap = rendered_obs.snapshot()
    den_snap = den_obs.snapshot()

    observers = correlate_observers(
        source=source_snap,
        storage=storage_snap,
        admission=admission_snap,
        rendered_input=rendered_snap,
        den=den_snap,
        correlation=Correlation(
            session_id=session_id,
            job_id="",
            handle=str(details.get("primary_handle") or ""),
            invocation_id=str(details.get("primary_invocation_id") or ""),
            workspace_id=project_id,
            occurrence_id=str(details.get("primary_occurrence_id") or ""),
            claim_id="",
            turn=rendered_snap.get("new_model_presentation_count", 0),
            revision=1,
            event_seq=len(source_obs.events),
            clock_domain="system",
        ),
    )

    elapsed_ms = round(time.monotonic() * 1000.0 - started_ms, 2)
    passed = barrier_error is None and bool(checks) and all(checks.values())
    verdict = "pass" if passed else ("incomplete" if barrier_error is not None else "fail")

    bundle: dict[str, Any] = {
        "schema_version": SCHEMA_VERSION,
        "run_id": run_id,
        "candidate_head": candidate_head,
        "host": host,
        "lane": "sidecar",
        "clock_domain": "system",
        "case_id": slot_id,
        "seed": seed,
        "elapsed_ms": elapsed_ms,
        "checks": checks,
        "details": details,
        "barrier_error": barrier_error,
        "verdict": verdict,
        "observers": observers,
        "sha256_digests": {
            "source": source_snap["sha256"],
            "storage": storage_snap.get("sha256", ""),
            "admission": admission_snap["sha256"],
            "rendered_input": rendered_snap["sha256"],
            "den": den_snap["sha256"],
            "checks": canonical_sha256(checks),
        },
    }
    save(slot_dir / "evidence-bundle.json", bundle)
    return bundle


class RestartableWaitWatchApplication(WaitWatchApplication):
    """WaitWatchApplication that supports in-place cold restart on the same store.db and config dir."""

    def cold_restart(self, engine_bin: pathlib.Path | str | None) -> None:
        if self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=30)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait()
        self.log.close()
        checkpoint_closed_store(ledger_path(self.directory), self.process)

        binary, _ = resolve_engine_binary(REPO_ROOT, engine_bin)
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            self.port = sock.getsockname()[1]
        self.url = f"http://127.0.0.1:{self.port}"
        self.log = (self.directory / "sidecar.log").open("a", encoding="utf-8")
        env = application_environment(
            sidecar_overrides(self, REPO_ROOT, manual_mode='1' if self.manual else '0')
        )
        self.process = subprocess.Popen(
            [str(binary), "serve", "--db", str(ledger_path(self.directory))],
            cwd=REPO_ROOT,
            env=env,
            stdout=self.log,
            stderr=subprocess.STDOUT,
        )
        save(self.directory / "ownership.json", {"pid": self.process.pid, "port": self.port})
        self.ready()


def run_slot_c12(
    out_root: pathlib.Path,
    *,
    engine_bin: pathlib.Path | str | None,
    seed: int,
    timeout_s: float,
) -> dict[str, Any]:
    """C12-bash-command-handoff: real Bash background group &, fast exit, two jobs, quoted ampersand."""
    slot_id = "C12-bash-command-handoff"
    slot_dir, app_dir, project_dir, raw_dir = _new_slot_dirs(out_root, slot_id)
    started_ms = time.monotonic() * 1000.0

    source_obs = SourceObserver(clock_domain="system")
    admission_obs = AdmissionObserver(clock_domain="system")
    rendered_obs = RenderedInputObserver(clock_domain="system")
    den_obs = DenObserver(status="not_run", os_name=_host_identity()["os"])

    app_factory = _make_wait_watch_app_factory(engine_bin, WaitWatchApplication)
    application = app_factory(app_dir)
    sse_path = raw_dir / "events.jsonl"
    sse = None
    session_id = ""
    project_id = ""
    barrier_error: dict[str, Any] | None = None
    checks: dict[str, bool] = {
        "quoted_ampersand_stays_foreground": False,
        "fast_exit_bg_handled": False,
        "two_bg_jobs_launched": False,
        "shell_status_separate_from_delivery": False,
    }
    details: dict[str, Any] = {}

    try:
        application.ready()
        sse = SSECollector(application.url, application.token, sse_path)
        sse.start()
        session_id, project_id, _, _ = create_isolated_session(
            application, project_dir, {"profile": "implement", "turns": [1, 2, 3]}
        )
        sub_id = str(uuid.uuid4())
        application.request(
            f"/v1/sessions/{session_id}/prompts",
            {"operation_id": sub_id, "text": "Run WW04 C12 Bash command handoff checks."},
        )
        driver = WaitWatchDriver(
            application,
            session_id,
            rendered_observer=rendered_obs,
            source_observer=source_obs,
            timeout_s=timeout_s,
            sse_path=sse_path,
        )

        # 1. Quoted ampersand must NOT create a background job (initial command initializes progress checklist).
        _, q_res, q_handle = driver.call_command("printf 'quoted & literal\\n'", progress_label="C12 bash command handoff")
        q_parsed = parse_content_json(q_res)
        details["quoted_ampersand"] = {"handle": q_handle, "outcome": (q_res or {}).get("outcome"), "bg_jobs": q_parsed.get("background_jobs")}
        checks["quoted_ampersand_stays_foreground"] = (
            not q_handle and not q_parsed.get("background_jobs")
            and q_parsed.get("status") == 0 and q_parsed.get("stdout") == "quoted & literal\n"
        )

        # 2. Fast-exit background command using Bash brace group `{ ...; } &`.
        _, fast_res, fast_handle = driver.call_command('{ echo fast_bg_done; } & echo "pid=$!"')
        fast_parsed = parse_content_json(fast_res)
        fast_stdout = str(fast_parsed.get("stdout") or "")
        fast_bg_jobs = fast_parsed.get("background_jobs") or []
        fast_status = fast_parsed.get("status")
        details["fast_bg"] = {
            "handle": fast_handle,
            "outcome": (fast_res or {}).get("outcome"),
            "status": fast_status,
            "stdout": fast_stdout,
            "bg_jobs": fast_bg_jobs,
        }
        checks["fast_exit_bg_handled"] = bool(fast_handle and fast_bg_jobs) and fast_status == 0

        # 3. Two background jobs launched via real Bash brace groups `{ ...; } & { ...; } &`.
        _, two_res, two_handle = driver.call_command(
            "{ sleep 0.1; echo job_one; } & { sleep 0.2; echo job_two; } &"
        )
        two_parsed = parse_content_json(two_res)
        bg_jobs = two_parsed.get("background_jobs") or []
        details["two_bg_jobs"] = {"primary_handle": two_handle, "outcome": (two_res or {}).get("outcome"), "bg_jobs": bg_jobs}
        details["primary_handle"] = two_handle
        if _has_two_distinct_bg_jobs(bg_jobs):
            checks["two_bg_jobs_launched"] = True

        # 4. Wait on launched handles and verify shell foreground status is separate from background delivery.
        wait_handles = [j["handle"] for j in bg_jobs if isinstance(j, dict) and j.get("handle")]
        if not wait_handles and two_handle:
            wait_handles = [two_handle]
        if wait_handles:
            _, _, wait_parsed = driver.call_wait(
                [{"kind": "process_done", "handles": wait_handles}],
                until_complete=True,
                timeout_ms=int(timeout_s * 1000),
                reason="WW04 C12 wait for bg group",
            )
            details["wait_parsed"] = wait_parsed
        end_req = driver.await_pending("c12:final_pending")
        rendered_obs.record_pending(end_req, presentation_kind="new_model_presentation", handle=two_handle)
        end_blob = json.dumps(end_req.get("messages") or [], default=str)
        driver.finish_turn(end_req, "C12 Bash command handoff verified.")

        # Independently verify foreground shell status (exit_code=0, pid= in stdout without watch- pollution)
        # is separate from background job handoff / SQLite derived watch & program records.
        snap_c12 = StorageObserver(ledger_path(app_dir), clock_domain="system").snapshot(session_id)
        c12_tables = snap_c12.get("tables") or {}
        c12_progs = c12_tables.get("invocation_programs") or []
        c12_watches = c12_tables.get("watch_registrations") or []
        bg_handles_observed = {
            h for h in [fast_handle, two_handle, *wait_handles]
            if h and (
                h in end_blob
                or any(h in str(p) for p in c12_progs)
                or any(h == str(w.get("derived_command_handle") or "") for w in c12_watches)
            )
        }
        fg_status_clean = (
            fast_status == 0
            and "pid=" in fast_stdout
            and ("watch-" not in fast_stdout)
        )
        details["shell_status_separation"] = {
            "fg_status_clean": fg_status_clean,
            "bg_handles_independently_observed": sorted(bg_handles_observed),
            "derived_watch_count": len([w for w in c12_watches if w.get("derived_command_handle")]),
            "program_row_count": len(c12_progs),
        }
        if fg_status_clean and bool(fast_bg_jobs) and bool(bg_handles_observed):
            checks["shell_status_separate_from_delivery"] = True

        admission_obs.capture_http(application, session_id=session_id, project_id=project_id, submission_ids=[sub_id])
        application.request(f"/v1/sessions/{session_id}/abort", {})
    except BarrierTimeoutError as exc:
        barrier_error = exc.to_dict()
    finally:
        if sse is not None:
            sse.close()
        application.close(cleanup=False)

    proc = getattr(application, "process", None)
    if proc is not None:
        checkpoint_closed_store(ledger_path(app_dir), proc)

    return _finalize_slot_bundle(
        slot_id=slot_id,
        slot_dir=slot_dir,
        app_dir=app_dir,
        sse_path=sse_path,
        session_id=session_id,
        project_id=project_id,
        started_ms=started_ms,
        seed=seed,
        checks=checks,
        details=details,
        source_obs=source_obs,
        admission_obs=admission_obs,
        rendered_obs=rendered_obs,
        den_obs=den_obs,
        barrier_error=barrier_error,
    )


SLOT_RUNNERS = {
    "C12-bash-command-handoff": run_slot_c12,
}


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="suite_ww04.py",
        description="Run WW04 live sidecar slot C12 against lycaon-dev.",
    )
    parser.add_argument("--engine", type=pathlib.Path, required=True, help="Path to lycaon-dev binary.")
    parser.add_argument("--out", type=pathlib.Path, required=True, help="Output directory for slot evidence and ww04-summary.json.")
    parser.add_argument("--slots", nargs="+", choices=WW04_SLOTS, default=list(WW04_SLOTS), help="Subset of WW04 slots to execute.")
    parser.add_argument("--seed", type=int, default=1, help="Deterministic fixture seed (default: 1).")
    parser.add_argument("--timeout", type=float, default=30.0, help="Per-phase timeout guard in seconds (default: 30).")
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    args = parser.parse_args(argv)
    if len(set(args.slots)) != len(args.slots):
        parser.error("each WW04 sidecar slot may be selected only once")
    out_root = args.out.resolve()
    out_root.mkdir(parents=True, exist_ok=True)

    results: dict[str, Any] = {}
    all_passed = True
    for slot_id in args.slots:
        runner = SLOT_RUNNERS[slot_id]
        bundle = runner(out_root, engine_bin=args.engine, seed=args.seed, timeout_s=args.timeout)
        verdict = bundle.get("verdict", "fail")
        if verdict != "pass":
            all_passed = False
        results[slot_id] = {
            "verdict": verdict,
            "run_id": bundle.get("run_id", ""),
            "elapsed_ms": bundle.get("elapsed_ms", 0),
            "checks": bundle.get("checks", {}),
            "evidence_path": str(out_root / slot_id / "evidence-bundle.json"),
        }

    summary = SuiteSummary(
        schema_version=SCHEMA_VERSION,
        card="WW04",
        candidate_head=_git_head(REPO_ROOT),
        host=_host_identity(),
        engine=str(args.engine),
        all_passed=all_passed,
        slots=results,
    )
    summary_path = out_root / "ww04-summary.json"
    save(summary_path, summary)
    print(json.dumps(summary, indent=2, sort_keys=True))
    return 0 if all_passed else 1


if __name__ == "__main__":
    raise SystemExit(main())

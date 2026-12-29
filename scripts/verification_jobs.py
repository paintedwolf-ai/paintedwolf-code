"""Detached verification commands with a blocking completion handle."""

import json
import math
import os
import re
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import time
import uuid

from artifact_paths import artifact_root
from verification_lifecycle.digest import deliver, job_digest
from verification_lifecycle.provenance import historical_evidence_record, request_selection
from verification_plan import EXIT_UNVERIFIED, outcome_exit
from verification_state import read_json, read_state, write_json


def job_directory(root, job_id):
    if len(job_id) != 32 or any(c not in "0123456789abcdef" for c in job_id):
        raise ValueError("invalid verification job id")
    directory = artifact_root(root) / "jobs" / job_id
    if not (directory / "job.json").is_file():
        raise ValueError(f"unknown verification job: {job_id}")
    return directory


def completion_command(arguments):
    if not arguments or arguments[0] != "--on-complete":
        return None, arguments
    if len(arguments) < 3:
        raise ValueError("--on-complete requires a JSON argument array followed by a verification target")
    command = json.loads(arguments[1])
    if not isinstance(command, list) or not command or not all(isinstance(a, str) and a and "\0" not in a for a in command):
        raise ValueError("--on-complete requires a nonempty JSON array of command arguments")
    return command, arguments[2:]


def _lock_held(directory, name):
    lock_path = directory / name
    if not lock_path.is_file() or os.name == "nt":
        return False
    import fcntl
    try:
        with lock_path.open("a+") as stream:
            try:
                fcntl.flock(stream.fileno(), fcntl.LOCK_EX | fcntl.LOCK_NB)
            except BlockingIOError:
                return True
            fcntl.flock(stream.fileno(), fcntl.LOCK_UN)
    except OSError:
        return True
    return False


def _job_locks_held(directory):
    return _lock_held(directory, "completion.lock") or _lock_held(directory, "notification.lock")


def prune_jobs(jobs_dir, keep=100):
    if not jobs_dir.is_dir():
        return
    try:
        entries = sorted((p for p in jobs_dir.iterdir() if p.is_dir() and (p / "job.json").is_file()),
                         key=lambda p: (p / "job.json").stat().st_mtime, reverse=True)
        for old in entries[keep:]:
            if (old / "result.json").is_file() and not _job_locks_held(old):
                shutil.rmtree(old, ignore_errors=True)
    except OSError:
        pass


def submit(root, binary, arguments, script, callback=None):
    job_id = uuid.uuid4().hex
    jobs_dir = artifact_root(root) / "jobs"
    prune_jobs(jobs_dir)
    directory = jobs_dir / job_id
    directory.mkdir(parents=True, mode=0o700)
    write_json(directory / "job.json", {"job_id": job_id, "arguments": arguments,
                                       "submitted_at": time.time(), "on_complete": callback})
    # The worker acknowledges only after holding the completion lock.
    options = {"start_new_session": True} if os.name != "nt" else {
        "creationflags": subprocess.CREATE_NEW_PROCESS_GROUP | subprocess.DETACHED_PROCESS}
    with (directory / "output.log").open("ab", buffering=0) as log:
        child = subprocess.Popen([sys.executable, script, "job-supervise", "--", str(directory),
                                  binary, str(Path(root).resolve()), *arguments],
                                 stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=log, **options)
        ready = child.stdout.readline()
        child.stdout.close()
    if ready != b"ready\n":
        child.wait()
        raise ValueError(f"verification job failed to start; inspect {directory / 'output.log'}")
    print(json.dumps({"job_id": job_id, "pid": child.pid, "state": "submitted",
                      "wait": f"./task --wait {job_id}", "log": str(directory / "output.log")}))
    return 0


def _project_evidence(evidence_path, names, arguments):
    fallback_names = list(names) if names else ["check-fast"]
    fallback_selection = request_selection(arguments)
    raw = read_state(evidence_path)
    raw_names = raw.get("names")
    raw_selection = raw.get("selection")
    return historical_evidence_record(
        raw_names if isinstance(raw_names, list) and raw_names and all(isinstance(n, str) for n in raw_names) else fallback_names,
        raw_selection if isinstance(raw_selection, list) and all(isinstance(s, str) for s in raw_selection) else fallback_selection,
        source_commit=raw["source_commit"] if isinstance(raw.get("source_commit"), str) and raw["source_commit"] else None,
        source_tree=raw["source_tree"] if isinstance(raw.get("source_tree"), str) and raw["source_tree"] else None,
        receipt=raw["receipt"] if isinstance(raw.get("receipt"), str) and raw["receipt"] else None,
    )


def supervise(directory, binary, root, arguments, script, lock_file, names=None):
    directory = Path(directory)
    notification_lock = None
    with (directory / "completion.lock").open("a+") as completion:
        lock_file(completion)
        print("ready", flush=True)
        sys.stdout.close()
        child = None
        code = 2
        error = None
        with (directory / "output.log").open("ab", buffering=0) as log:
            evidence_path = directory / "evidence.json"
            try:
                # Retain the completion lock if the supervisor dies before its command.
                options = {"pass_fds": (completion.fileno(),)} if os.name != "nt" else {}
                child_env = {**os.environ, "PW_TEST_JOB_EVIDENCE_PATH": str(evidence_path)}
                child = subprocess.Popen([sys.executable, script, "task", "--", binary, root, *arguments],
                                         cwd=root, env=child_env, stdin=subprocess.DEVNULL, stdout=log, stderr=log, **options)
                code = child.wait()
            except KeyboardInterrupt:
                if child is not None:
                    child.send_signal(signal.SIGTERM)
                    child.wait()
                code = 130
            except OSError as failure:
                error = str(failure)
            evidence = _project_evidence(evidence_path, names, arguments)
            result = {**evidence, "job_id": directory.name,
                      "state": "completed" if error is None else "unverified",
                      "exit_code": code if code >= 0 else 128 - code,
                      "finished_at": time.time(), "log": str(directory / "output.log")}
            if error:
                result["reason"] = error
            write_json(directory / "result.json", result)
        callback = read_json(directory / "job.json").get("on_complete")
        if callback:
            # Acquire the notification lock before releasing the completion lock so waiters proceed without races.
            notification_lock = (directory / "notification.lock").open("a+")
            lock_file(notification_lock)
    if notification_lock is not None:
        try:
            with (directory / "notification.log").open("ab", buffering=0) as log:
                try:
                    delivered = subprocess.run([*callback, json.dumps(result)], cwd=root, stdin=subprocess.DEVNULL,
                                               stdout=log, stderr=log, timeout=30, check=False)
                    notification = {"exit_code": delivered.returncode}
                except (OSError, subprocess.TimeoutExpired) as failure:
                    notification = {"exit_code": 2, "reason": str(failure)}
                write_json(directory / "notification.json", notification)
        finally:
            notification_lock.close()
    return 0


def unavailable_result(directory, reason):
    return {"job_id": directory.name, "state": "unverified", "exit_code": EXIT_UNVERIFIED,
            "reason": reason, "log": str(directory / "output.log")}


def completed_result(directory):
    try:
        result = read_json(directory / "result.json")
    except FileNotFoundError:
        return unavailable_result(directory, "Verification supervisor exited without a result")
    except (OSError, ValueError):
        return unavailable_result(directory, "Verification result could not be read")
    if not isinstance(result, dict):
        return unavailable_result(directory, "Verification result has an invalid shape")
    code, finished = result.get("exit_code"), result.get("finished_at")
    valid = (result.get("job_id") == directory.name and result.get("state") in ("completed", "unverified")
             and type(code) is int and 0 <= code <= 255
             and type(finished) in {int, float} and finished > 0
             and (type(finished) is int or math.isfinite(finished))
             and (result["state"] != "unverified" or code != 0)
             and result.get("log") == str(directory / "output.log"))
    return result if valid else unavailable_result(directory, "Verification result has an invalid shape")


def wait(root, job_id, lock_file):
    directory = job_directory(root, job_id)
    # The completion lock stays held until the command exits.
    try:
        with (directory / "completion.lock").open("r+") as completion:
            lock_file(completion)
            result = completed_result(directory)
    except OSError:
        result = unavailable_result(directory, "Verification completion lock could not be read")
    result = dict(result)
    # The caller reads the runner's verdict; the tool's own code stays visible.
    result["task_exit_code"] = result["exit_code"]
    result["exit_code"] = outcome_exit(result["task_exit_code"], result.get("state") == "completed")
    print(json.dumps(result), flush=True)
    # Stdout stays one JSON document for callers that parse it.
    if result["exit_code"]:
        deliver(job_digest(directory, result), sys.stderr)
    return result["exit_code"]


# A settled job is successful only when its terminal record and wait verdict agree.

def _code(value):
    return type(value) is int and 0 <= value <= 255


def _finished(value):
    return type(value) in (int, float) and value > 0 and (
        type(value) is int or math.isfinite(value))


class ManagedCaseOutcome(RuntimeError):
    def __init__(self, wait_exit, result, terminal, *, consistent):
        result = result if isinstance(result, dict) else {}
        terminal = terminal if isinstance(terminal, dict) else {}
        state = result.get('state')
        task = result.get('task_exit_code')
        code = terminal.get('exit_code')
        self.facts = {
            'type': 'ManagedCaseOutcome',
            'wait_exit_code': wait_exit if _code(wait_exit) else None,
            'task_exit_code': task if _code(task) else None,
            'terminal_exit_code': code if _code(code) else None,
            'state': state if state in ('completed', 'unverified') else 'unknown',
            'consistent': consistent,
            'outcome': 'failed' if consistent and wait_exit == 1 else 'unverified',
        }
        super().__init__('managed task did not pass; structured verdict retained')


def require_case_success(wait_exit, result, terminal):
    """Require coherent successful wait/terminal facts, without asserting quiescence.

    The caller must separately establish terminal-record authority and completion
    lock release. A settled failed or cancelled task still cannot pass this check.
    """
    consistent = False
    if isinstance(result, dict) and isinstance(terminal, dict):
        job = terminal.get('job_id')
        code = terminal.get('exit_code')
        state = terminal.get('state')
        consistent = (
            isinstance(job, str) and re.fullmatch('[a-f0-9]{32}', job) is not None
            and isinstance(terminal.get('log'), str) and bool(terminal['log'])
            and state in ('completed', 'unverified') and _code(code)
            and _finished(terminal.get('finished_at')) and _finished(result.get('finished_at'))
            and not (state == 'unverified' and code == 0)
            and all(result.get(key) == terminal.get(key) for key in ('job_id', 'log', 'state', 'finished_at'))
            and _code(result.get('task_exit_code')) and result['task_exit_code'] == code
            and _code(result.get('exit_code')) and _code(wait_exit)
            and result['exit_code'] == wait_exit == outcome_exit(code, state == 'completed')
        )
    if not consistent or wait_exit != 0:
        raise ManagedCaseOutcome(wait_exit, result, terminal, consistent=consistent)

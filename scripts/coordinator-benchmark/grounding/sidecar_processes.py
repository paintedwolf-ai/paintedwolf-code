"""Capture and stop only processes belonging to an isolated sidecar launch."""
from __future__ import annotations

from dataclasses import dataclass
import os
from pathlib import Path
import re
import signal
import subprocess
import time


_PS_ROW = re.compile(r"^\s*(\d+)\s+(\d+)\s+(.{24})\s+(\S.*)$")


@dataclass(frozen=True)
class ProcessIdentity:
    pid: int
    parent: int
    started: str
    command: str

    def matches(self, live: ProcessIdentity | None) -> bool:
        return live is not None and (self.pid, self.started, self.command) == (
            live.pid, live.started, live.command,
        )


def _processes(pid: int | None = None) -> dict[int, ProcessIdentity]:
    selectors = ["-p", str(pid)] if pid is not None else ["-ax"]
    result = subprocess.run(
        ["ps", "-ww", *selectors, "-o", "pid=,ppid=,lstart=,command="],
        env={**os.environ, "LC_ALL": "C"}, capture_output=True, text=True, timeout=4,
    )
    if result.returncode != 0 and (pid is None or result.stderr.strip()):
        raise RuntimeError(f"Could not inspect owned sidecar processes: {result.stderr.strip()}")
    matches = (_PS_ROW.fullmatch(row) for row in result.stdout.splitlines())
    return {
        int(match[1]): ProcessIdentity(int(match[1]), int(match[2]), match[3], match[4])
        for match in matches if match
    }


def _descends_from(process: ProcessIdentity, ancestor: int, listing: dict[int, ProcessIdentity]) -> bool:
    seen = {process.pid}
    while process.parent in listing and process.parent not in seen:
        if process.parent == ancestor:
            return True
        process = listing[process.parent]
        seen.add(process.pid)
    return False


def sidecar_tree(
    launch_pid: int, engine_argv: list[str], inferior_pid: int | None,
) -> tuple[ProcessIdentity | None, list[ProcessIdentity]]:
    """Match the issued database command and the debugger receipt or launch lineage."""
    listing = _processes()
    command = " ".join(engine_argv)
    engines = [
        row for row in listing.values()
        if row.command == command and (
            row.pid in (launch_pid, inferior_pid)
            or _descends_from(row, launch_pid, listing)
        )
    ]
    if len(engines) != 1:
        return None, []
    engine = engines[0]
    children = [
        row for row in listing.values() if row.parent == engine.pid and (
            row.command == f"{engine_argv[0]} internal-process-reaper"
            or (row.command.startswith("/usr/bin/log stream ")
                and f"processID == {engine.pid} AND" in row.command)
        )
    ]
    debugger_server = listing.get(engine.parent)
    if debugger_server is not None and Path(debugger_server.command.split(maxsplit=1)[0]).name == "debugserver":
        children.append(debugger_server)
    return engine, children


def signal_owned(process: ProcessIdentity, signum: signal.Signals) -> None:
    if process.matches(_processes(process.pid).get(process.pid)):
        try:
            os.kill(process.pid, signum)
        except ProcessLookupError:
            pass


def _wait_for_exit(processes: list[ProcessIdentity], seconds: float) -> list[ProcessIdentity]:
    deadline = time.monotonic() + seconds
    while processes:
        listing = _processes()
        processes = [process for process in processes if process.matches(listing.get(process.pid))]
        if not processes or time.monotonic() >= deadline:
            break
        time.sleep(0.05)
    return processes


def stop_owned(processes: list[ProcessIdentity], *, wait_first: bool = False) -> None:
    """Allow the engine's reaper time to exit before cleaning any surviving children."""
    if wait_first:
        processes = _wait_for_exit(processes, 2)
    for process in processes:
        signal_owned(process, signal.SIGTERM)
    processes = _wait_for_exit(processes, 2)
    for process in processes:
        signal_owned(process, signal.SIGKILL)
    survivors = _wait_for_exit(processes, 2)
    if survivors:
        raise RuntimeError(f"Owned sidecar PIDs survived cleanup: {[p.pid for p in survivors]}")

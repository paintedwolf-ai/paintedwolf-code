"""Interrupt the installed migration while its unpublished snapshot holds a leased corpus file."""
from __future__ import annotations

from pathlib import Path
import fcntl
import os
import signal
import time
from uuid import UUID

from .app import engine_image, process_identity
from .crash import kill_engine
from .records import CaseFailed, CaseUnavailable


def captured_engines(app, generation, expected):
    candidates = []
    for process in Path('/proc').iterdir():
        if not process.name.isdecimal():
            continue
        try:
            if process.stat().st_uid != os.getuid() or (process / 'comm').read_text().strip() != 'pw':
                continue
            identity = process_identity(int(process.name))
            lineage = identity
            for _ in range(5):
                if lineage['parent_pid'] == app.process.pid:
                    if engine_image(identity['pid']) == expected and process_identity(identity['pid']) == identity:
                        candidates.append(identity)
                    break
                if lineage['parent_pid'] <= 1:
                    break
                lineage = process_identity(lineage['parent_pid'])
        except (FileNotFoundError, ProcessLookupError):
            continue
    parents = [p for p in candidates if p['parent_pid'] not in {c['pid'] for c in candidates}]
    if len(parents) != 1:
        raise CaseUnavailable('interrupted capture has no unique installed engine for this launch')
    primary = parents[0]
    app._verify_engine_lineage(primary, generation)
    workers = [p for p in candidates if p != primary]
    if any(p['parent_pid'] != primary['pid'] for p in workers):
        raise CaseUnavailable('interrupted capture engine process lineage is ambiguous')
    return [*workers, primary]


def interrupt(app, artifact: Path, recovery: Path):
    generation = app._selected_generation()
    image = app._expected_image_identity('bin/pw', generation)
    lease_break = False

    def requested(_signal, _frame):
        nonlocal lease_break
        lease_break = True

    previous_handler = signal.signal(signal.SIGIO, requested)
    try:
        with artifact.open('r+b') as lease:
            fcntl.fcntl(lease, fcntl.F_SETOWN, os.getpid())
            fcntl.fcntl(lease, fcntl.F_SETLEASE, fcntl.F_WRLCK)
            try:
                app.launch()
                deadline = time.monotonic() + 40
                while not lease_break and time.monotonic() < deadline:
                    app.require_running()
                    time.sleep(0.025)
                staged = list(recovery.glob('.backup-snapshot-*'))
                if not lease_break or len(staged) != 1 or fcntl.fcntl(lease, fcntl.F_GETLEASE) == fcntl.F_WRLCK:
                    raise CaseUnavailable('installed capture did not reach the leased corpus artifact')
                snapshot = staged[0].name.removeprefix('.backup-snapshot-')
                if str(UUID(snapshot)) != snapshot or (recovery / snapshot).exists() or (recovery / 'pending.json').exists():
                    raise CaseFailed('interrupted capture was already published')
                owners = captured_engines(app, generation, image)
                exits = [kill_engine(owner) for owner in owners]
                if not staged[0].is_dir() or (recovery / snapshot).exists() or (recovery / 'pending.json').exists():
                    raise CaseFailed('capture did not remain unpublished after interruption')
                return staged[0], {'stage': staged[0].name, 'lease_break_observed': True, 'engine_exits': exits}
            finally:
                fcntl.fcntl(lease, fcntl.F_SETLEASE, fcntl.F_UNLCK)
    finally:
        signal.signal(signal.SIGIO, previous_handler)
        app.stop()

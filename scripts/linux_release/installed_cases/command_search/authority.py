"""Session-bound progress and no-open witnesses for disposable hosted fixtures."""
from __future__ import annotations

from contextlib import contextmanager
import ctypes
import os
import struct

from ..conversation_gui import _wait_session_idle
from ..conversation_workflow import snapshot, submit_step
from ..records import CaseFailed, CaseUnavailable
from .fixture import inspect_receipt, run_turn_step


def rejection(result, code, status):
    receipt = inspect_receipt(result, expected_tool="command", expect="refused",
                              expected_codes={code}, require_receipts=True)
    receipt["receipt_ok"] = (
        receipt["receipt_ok"] and receipt["outcome"] == receipt["invocation_status"] == receipt["program_state"] == "rejected"
        and receipt["invoked"] is True and receipt["codes"] == [code] and receipt["stop_code"] == code
        and type(receipt["status_code"]) is int and receipt["status_code"] == status
    )
    return receipt


@contextmanager
def progress_control(turn, provider, command, seen):
    denied = turn.workspace / "fzf-denied.txt"
    if os.path.lexists(denied):
        raise CaseFailed("progress control requires a fresh destination")
    result, seen = run_turn_step(turn, provider, {"name": "command", "arguments": {
        "command": f"{command} > {denied.name}"}}, seen, via_gui=True)
    refusal = rejection(result, "PROGRESS_MISSING", 1)
    if not refusal["receipt_ok"] or os.path.lexists(denied):
        raise CaseFailed("progress gate failed to deny the initial redirect")
    label = "Verify native no-match redirection"
    used = set()

    def step(args, state):
        row = submit_step(turn, provider, "update_progress", args, used, _wait_session_idle)
        data = snapshot(turn.app, turn.session_id, turn.observations["project_id"], label)
        item = data["progress"]
        if not (row["outcome"] == "completed" and row["idle"] and data.get("id")
                and item.get("id") and item.get("run_id") == data["id"] and item.get("state") == state):
            raise CaseFailed("progress did not settle in the fixture workflow")
        return item

    pending = step({"replace": [{"label": label}]}, "pending")
    evidence = {"refusal": refusal, "pending": pending}
    yield seen, evidence
    done = step({"update": [{"id": pending["id"], "state": "done"}]}, "done")
    if (done["id"] != pending["id"] or done["run_id"] != pending["run_id"]
            or done["version"] <= pending["version"] or os.path.lexists(denied)):
        raise CaseFailed("progress control changed identity or created the refused destination")
    evidence.update(done=done, denied_path_absent=True)


@contextmanager
def no_decoy_access(path):
    """Require IN_OPEN and IN_ACCESS controls around the completed command receipt."""
    libc = ctypes.CDLL(None, use_errno=True)
    init = getattr(libc, "inotify_init1", None)
    fd = init(os.O_NONBLOCK | os.O_CLOEXEC) if init else -1
    if fd < 0:
        raise CaseUnavailable("Linux decoy access monitor unavailable")
    try:
        opened, accessed = 0x20, 0x01
        mask = opened | accessed | 0x2 | 0x4 | 0x400 | 0x800
        wd = libc.inotify_add_watch(fd, os.fsencode(path), mask)
        if wd < 0:
            raise CaseUnavailable("cannot watch the disposable option file")

        def events():
            try:
                raw = os.read(fd, 65536)
            except BlockingIOError:
                return []
            return list(struct.iter_unpack("=iIII", raw))

        def control():
            if path.is_symlink() or path.read_bytes() != b"--scheme=path\n":
                raise CaseFailed("outside option file changed")
            if events() != [(wd, opened, 0, 0), (wd, accessed, 0, 0)]:
                raise CaseUnavailable("decoy read control could not be verified")

        control()
        yield
        if events():
            raise CaseFailed("unexpected activity on outside option file")
        control()
    finally:
        os.close(fd)

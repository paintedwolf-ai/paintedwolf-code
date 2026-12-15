"""Linked-checkout fixture, PATH probe, receipt inspection, and sequential turn helpers."""
from __future__ import annotations

from dataclasses import dataclass
import os
from pathlib import Path
import subprocess
import threading
import time
import uuid

from ..app import InstalledApp
from ..profile_observer import invocations as observe_invocations
from ..provider import ProviderFixture
from .observation import next_result, payload
from ..records import CaseFailed, CaseUnavailable
from ..ui_adapter import GuiToolTurn
from ..workflow import ToolTurn, accepted, wait_settled

FORBIDDEN_PATH_BINARIES = ("fzf", "ctags", "readtags")
LINKED_TARGET_REL = "pkg/crossbar_target.go"
LINKED_OTHER_REL = "pkg/other_helper.go"
PRIMARY_DECOY_MARKER = "PrimaryDecoyMarker"
LINKED_TARGET_MARKER = "LinkedTargetMarker"
PRIMARY_DECOY_SYMBOL = "SearchSourcePrimaryDecoy"
LINKED_TARGET_SYMBOL = "SearchSourceLinkedTarget"
UNSAVED_DRAFT_SYMBOL = "SearchSourceUnsavedDraft"


@dataclass(frozen=True)
class LinkedCheckoutFixture:
    root: Path
    primary: Path
    linked: Path
    target_rel: str
    other_rel: str
    primary_decoy_opts: Path


class SequentialProviderFixture(ProviderFixture):
    """Serve one planned tool call at a time through ProviderFixture + ToolTurn/GuiToolTurn."""

    def __init__(self, *, gui: bool = False):
        super().__init__([{"name": "command", "arguments": {"command": "/usr/bin/true"}}])
        self._step_lock = threading.Lock()
        self.answers_utility = True
        self.gui_purpose = bool(gui)

    def select(self, call: dict) -> None:
        if (set(call) != {"name", "arguments"} or not isinstance(call["name"], str)
                or not call["name"] or not isinstance(call["arguments"], dict)):
            raise ValueError("sequential command-search fixture call has an invalid typed shape")
        with self._step_lock:
            self.calls = [call]

    def completion(self, request: dict) -> dict:
        with self._step_lock:
            name = self.calls[0]["name"]
            available = {row["function"]["name"] for row in request.get("tools", [])}
            if name not in available and "request_tools" in available:
                planned = self.calls
                self.calls = [{"name": "request_tools", "arguments": {"need": name}}]
                try:
                    response = super().completion(request)
                finally:
                    self.calls = planned
            else:
                response = super().completion(request)
            for call in response["choices"][0]["message"].get("tool_calls", []):
                call["id"] = "search-" + uuid.uuid4().hex
            return response


def open_turn(app: InstalledApp, provider: SequentialProviderFixture, project: Path):
    """Select ToolTurn when private API is available, else AT-SPI GuiToolTurn."""
    if app.observations.get("private_api_available") is False:
        provider.gui_purpose = True
        return GuiToolTurn(app, provider, project), True
    return ToolTurn(app, provider, project), False


def _git(cwd: Path, *args: str) -> None:
    subprocess.run(
        ["git", "-C", str(cwd), *args],
        check=True,
        capture_output=True,
        text=True,
        timeout=30,
        env={"PATH": os.environ.get("PATH", "/usr/bin:/bin"), "LC_ALL": "C.UTF-8"},
    )


def prepare_linked_checkout_fixture(root: Path) -> LinkedCheckoutFixture:
    """Create a primary git repo with a decoy file and a linked worktree with the target."""
    root = root.resolve()
    primary = root / "primary"
    linked = root / "linked"
    primary.mkdir(parents=True, exist_ok=False)
    _git(primary, "init", "-b", "main")
    _git(primary, "config", "user.name", "Installed Qualification")
    _git(primary, "config", "user.email", "qualification@paintedwolf.local")

    decoy_target = primary / LINKED_TARGET_REL
    decoy_target.parent.mkdir(parents=True, exist_ok=True)
    decoy_target.write_text(
        f"package pkg\n\n// {PRIMARY_DECOY_MARKER}\nfunc {PRIMARY_DECOY_SYMBOL}() int {{ return 101 }}\n",
        encoding="utf-8",
    )
    decoy_opts = primary / "decoy.opts"
    decoy_opts.write_text("--scheme=path\n", encoding="utf-8")
    _git(primary, "add", LINKED_TARGET_REL, "decoy.opts")
    _git(primary, "commit", "-m", "primary decoy baseline")

    _git(primary, "worktree", "add", "-b", "linked-branch", str(linked))
    linked_target = linked / LINKED_TARGET_REL
    linked_target.write_text(
        f"package pkg\n\n// {LINKED_TARGET_MARKER}\nfunc {LINKED_TARGET_SYMBOL}() int {{ return 202 }}\n",
        encoding="utf-8",
    )
    linked_other = linked / LINKED_OTHER_REL
    linked_other.write_text(
        "package pkg\n\nfunc HelperOther() int { return 0 }\n",
        encoding="utf-8",
    )
    _git(linked, "add", LINKED_TARGET_REL, LINKED_OTHER_REL)
    _git(linked, "commit", "-m", "linked checkout target")
    return LinkedCheckoutFixture(
        root=root,
        primary=primary,
        linked=linked,
        target_rel=LINKED_TARGET_REL,
        other_rel=LINKED_OTHER_REL,
        primary_decoy_opts=decoy_opts,
    )


def extract_observed_path(content: str) -> str | None:
    """Extract the non-empty PATH value emitted by `printf 'OBSERVED_PATH=%s\\n' "$PATH"`."""
    if not isinstance(content, str):
        return None
    if "[command#" in content:
        content = payload(content).get("stdout") or ""
    for line in content.splitlines():
        if line.startswith("OBSERVED_PATH="):
            value = line.split("=", 1)[1].strip()
            return value if value else None
    return None


def verify_path_absent(
    observed_path: str | None,
    *,
    cwd: Path,
    forbidden: tuple[str, ...] = FORBIDDEN_PATH_BINARIES,
) -> dict:
    """Verify positive PATH evidence with >=1 existing directory and no forbidden binaries.

    POSIX PATH rules apply: empty segments (e.g. `:/usr/bin`, `/usr/bin:`, `a::b`) and
    relative segments are resolved against `cwd`. Missing/empty PATH never passes.
    """
    found: dict[str, list[str]] = {name: [] for name in forbidden}
    if not isinstance(observed_path, str) or not observed_path.strip():
        return {
            "observed_path": observed_path,
            "marker_present": False,
            "checked_dir_count": 0,
            "existing_dir_count": 0,
            "found": found,
            "absent": False,
            "reason": "missing-or-empty-observed-path",
        }
    base_cwd = cwd.resolve()
    checked_dirs: list[str] = []
    existing_dir_count = 0
    for raw_entry in observed_path.split(os.pathsep):
        directory = base_cwd if raw_entry == "" else (
            Path(raw_entry) if Path(raw_entry).is_absolute() else (base_cwd / raw_entry)
        ).resolve()
        checked_dirs.append(str(directory))
        if not directory.is_dir():
            continue
        existing_dir_count += 1
        for name in forbidden:
            candidate = directory / name
            if candidate.is_file() and os.access(candidate, os.X_OK):
                found[name].append(str(candidate))
    has_forbidden = any(paths for paths in found.values())
    absent = bool(checked_dirs) and existing_dir_count >= 1 and not has_forbidden
    reason = None
    if has_forbidden:
        reason = "forbidden-search-binary-on-path"
    elif existing_dir_count < 1:
        reason = "no-existing-directory-on-observed-path"
    return {
        "observed_path": observed_path,
        "marker_present": True,
        "checked_dir_count": len(checked_dirs),
        "existing_dir_count": existing_dir_count,
        "found": found,
        "absent": absent,
        "reason": reason,
    }


def path_evidence(check: dict) -> dict:
    return {**{k: check[k] for k in ("absent", "marker_present", "checked_dir_count", "existing_dir_count", "reason")},
            "found": sorted(name for name, paths in check["found"].items() if paths)}


def inspect_receipt(
    result: dict,
    *,
    expected_tool: str,
    expect: str,
    expected_status_code: int | None = None,
    expected_codes: frozenset[str] = frozenset(),
    require_receipts: bool = True,
    require_activity: bool = False,
) -> dict:
    """Strictly validate tool identity, terminal state, receipts, and refusal codes."""
    if expect not in {"completed", "nonzero_exit", "refused"}:
        raise ValueError(f"unsupported receipt expectation: {expect!r}")
    if expect == "refused" and not expected_codes:
        raise ValueError("refusal receipt inspection requires explicit expected_codes")
    if expect == "nonzero_exit" and (expected_status_code is None or expected_status_code == 0):
        raise ValueError("nonzero_exit receipt inspection requires a non-zero expected_status_code")

    tool = result.get("tool")
    call_id = result.get("tool_call_id")
    outcome = result.get("outcome")
    codes = [c for c in (result.get("codes") or []) if isinstance(c, str)][:16]
    invocation = result.get("invocation") if isinstance(result.get("invocation"), dict) else None
    program = result.get("command_program") if isinstance(result.get("command_program"), dict) else None

    invoked = invocation.get("invoked") if invocation is not None else None
    invocation_status = invocation.get("status") if invocation is not None else None
    program_id = program.get("id") if program is not None else None
    program_state = program.get("state") if program is not None else None
    status_code = program.get("status_code") if program is not None else None
    stop_code = program.get("stop_code") if program is not None and isinstance(program.get("stop_code"), str) else ""
    activities = program.get("activities") if program is not None and isinstance(program.get("activities"), list) else []

    identity_ok = (
        tool == expected_tool
        and isinstance(call_id, str) and bool(call_id)
        and outcome in {"completed", "rejected", "error"}
        and (invocation is None or invocation.get("tool") == expected_tool)
        and (invocation is None or invocation.get("tool_call_id") == call_id)
    )
    receipts_present = True
    if require_receipts:
        receipts_present = invocation is not None and isinstance(invoked, bool)
        if expected_tool == "command":
            receipts_present = (
                receipts_present
                and program is not None
                and isinstance(program_id, str) and bool(program_id)
                and isinstance(program_state, str) and bool(program_state)
            )
    count = (program or {}).get("activity_count", len(activities))
    activity_ok = (not require_activity) or (type(count) is int and count > 0)

    if expect == "completed":
        want_code = 0 if expected_status_code is None else expected_status_code
        terminal_ok = (
            outcome == "completed"
            and not codes
            and (invocation is None or (invoked is True and invocation_status == "completed"))
            and (program is None or (program_state == "completed" and status_code == want_code and not stop_code))
        )
    elif expect == "nonzero_exit":
        terminal_ok = (
            outcome == "completed"
            and not codes
            and (invocation is None or invoked is True)
            and (program is None or (program_state == "completed" and status_code == expected_status_code and not stop_code))
        )
    else:
        matched_code = bool(set(codes) & expected_codes) or (stop_code in expected_codes)
        settled = (
            outcome in {"rejected", "error"}
            or (program is not None and program_state in {"failed", "refused", "completed"} and stop_code in expected_codes)
        )
        nonzero_if_program = program is None or (isinstance(status_code, int) and status_code != 0)
        terminal_ok = matched_code and settled and nonzero_if_program

    receipt_ok = identity_ok and receipts_present and activity_ok and terminal_ok
    return {
        "tool": tool,
        "tool_call_id": call_id,
        "outcome": outcome,
        "codes": codes,
        "has_invocation_receipt": invocation is not None,
        "invoked": invoked,
        "invocation_status": invocation_status,
        "has_command_program_receipt": program is not None,
        "program_state": program_state,
        "status_code": status_code,
        "stop_code": stop_code,
        "activity_count": count,
        "program_id": program_id,
        "invocation_id": (invocation or {}).get("id"),
        "identity_ok": identity_ok,
        "receipts_present": receipts_present,
        "activity_ok": activity_ok,
        "terminal_ok": terminal_ok,
        "receipt_ok": receipt_ok,
    }


def run_turn_step(
    turn,
    provider: SequentialProviderFixture,
    call: dict,
    seen_count: int,
    *,
    via_gui: bool,
    timeout: float = 60.0,
) -> tuple[dict, int]:
    """Submit one sequential tool call on an open ToolTurn or GuiToolTurn."""
    if not 0 < timeout <= 300:
        raise ValueError("command-search step timeout exceeds its bound")
    before = ({r["message_id"] for r in observe_invocations(turn.app, turn.session_id, [call["name"]])}
              if via_gui else set())
    provider.select(call)
    turn.submit()
    deadline = time.monotonic() + timeout
    if via_gui:
        while time.monotonic() < deadline:
            turn.app.require_running()
            row = next_result(turn, call, before)
            if row is not None:
                return row, seen_count + 1
            time.sleep(0.1)
        raise CaseUnavailable("installed command-search GUI tool step timed out")
    while time.monotonic() < deadline:
        results = turn.results()
        if len(results) > seen_count:
            wait_settled(turn.app, turn.session_id)
            return results[seen_count], len(results)
        session = accepted(turn.app, "GET", "/v1/sessions/" + turn.session_id, None, {200})
        if session.get("status") == "error":
            raise CaseFailed("installed command-search session entered error before producing a tool result")
        time.sleep(0.1)
    raise CaseUnavailable("installed command-search tool step timed out")


def stage_unsaved_draft(
    app: InstalledApp,
    project_id: str,
    session_id: str,
    rel_path: str,
    draft_content: str,
) -> dict:
    """Open an editor document and persist an unsaved draft without modifying disk."""
    project = accepted(app, "GET", f"/v1/projects/{project_id}", None, {200})
    roots = project.get("roots")
    if not isinstance(roots, list) or not roots or not isinstance(roots[0], dict):
        raise CaseUnavailable("installed project did not expose its attached root for draft staging")
    root_id = roots[0].get("id")
    if not isinstance(root_id, str) or not root_id:
        raise CaseUnavailable("installed project root identity is missing")
    client_id = "installed-command-search"
    opened = accepted(
        app,
        "POST",
        f"/v1/projects/{project_id}/editor-documents?session_id={session_id}",
        {"client_id": client_id, "root_id": root_id, "path": rel_path},
        {200, 201},
    )
    document_id = opened["id"]
    updated = accepted(
        app,
        "PUT",
        f"/v1/projects/{project_id}/editor-documents/{document_id}",
        {
            "client_id": client_id,
            "operation_id": str(uuid.uuid4()),
            "expected_revision": opened["revision"],
            "content": draft_content,
            "eol": "lf",
            "mixed_eol": False,
            "history_vector": None,
            "session_id": session_id,
        },
        {200},
    )
    return {
        "document_id": document_id,
        "root_id": root_id,
        "revision": updated.get("revision"),
        "dirty": updated.get("dirty") is True,
    }


def discard_unsaved_draft(app: InstalledApp, project_id: str, document_id: str) -> None:
    """Best-effort discard of a staged unsaved draft after verification."""
    try:
        app.request(
            "POST",
            f"/v1/projects/{project_id}/editor-documents/{document_id}/discard",
            {"client_id": "installed-command-search", "operation_id": str(uuid.uuid4())},
        )
    except Exception:
        pass

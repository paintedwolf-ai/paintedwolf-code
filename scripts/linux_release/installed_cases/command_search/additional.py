"""Independent installed command, PTY and delegated worker observations."""
from __future__ import annotations

from pathlib import Path
import re
import tempfile

from ..app import InstalledApp
from ..desktop_ui import interactive_window
from ..records import CaseFailed, CaseUnavailable
from .fixture import (
    SequentialProviderFixture, _git, extract_observed_path, inspect_receipt, open_turn,
    path_evidence, prepare_linked_checkout_fixture, run_turn_step, verify_path_absent,
)
from .observation import command_stdout, payload
from .editor import CASE_DRAFT, CASE_FRESH, DraftDelegation, inspect_checkout, _closed, crossbar_control
from .worker import Delegation, drive_worker

CASE_WORKER = "a10-delegated-checkout"
CASE_PTY = "a13-native-fzf-select-cancel"
CASE_DOCS = "a14-documented-compositions"
PATH_COMMAND = 'printf "OBSERVED_PATH=%s\\n" "$PATH"'


def _call(turn, provider, via_gui, records, name, args, status=0):
    result, _ = run_turn_step(turn, provider, {"name": name, "arguments": args}, len(records), via_gui=via_gui)
    receipt = inspect_receipt(
        result, expected_tool=name, expect="completed" if status == 0 else "nonzero_exit",
        expected_status_code=status, require_activity=name == "command",
    )
    records.append(receipt)
    if not receipt["receipt_ok"]:
        raise CaseFailed("installed call failed receipt validation")
    if name == "command":
        return command_stdout(result)
    return payload(result.get("content"))


def _prepare_examples(fixture):
    root = fixture.linked
    _git(root, "rm", "--", fixture.target_rel)
    (root / "demo.c").write_text("int SearchSource(void){return 1;}\n")
    (root / "SearchSource.c").write_text("int Decoy(void){return 2;}\n")
    (root / "tags").write_text('Decoy\tSearchSource.c\t1;"\tf\tline:1\nSearchSource\tdemo.c\t1;"\tf\tline:1\n')
    tracked = ["cross\nbar.c", "cross'bar space.c"]
    for path in [*tracked, "crossbar-untracked.c"]:
        (root / path).touch()
    _git(root, "add", "--", *tracked)
    _git(root, "commit", "-m", "tracked argument boundaries")


def _documented(call, evidence):
    cases = []
    for producer, kind in (("readtags", "f"), ("readtags --project-tags", "function")):
        stream = producer + r" -ne -l | fzf -d '\t' -n 1 "
        cases.extend([
            (stream + "-f 'srchsrc'", f'SearchSource\tdemo.c\t1;"\tkind:{kind}\tline:1\n', 0),
            (stream + "--accept-nth 2 -f 'srchsrc'", "demo.c\n", 0),
            (producer + """ -F '(list $input ":" $line #t)' - SearchSource""", "demo.c:1\n", 0),
        ])
    cases.extend([
        (r"git ls-files -z | fzf --read0 --print0 -f 'crsbr' | xargs -0 -n 1 printf '<%s>\n'",
         "<cross\nbar.c>\n<cross'bar space.c>\n", 0),
        ("readtags --project-tags -ne -l | fzf --nth=1 -f 'no_such_tag'", "", 1),
        ("readtags --project-tags -ne -l | fzf --nth=1 -f 'srchsrc' | head -n 1", cases[3][1], 0),
        (r"printf 'A\tdup\nA\tdup\nB\tmiss\n' | fzf -d '\t' -n 2 --accept-nth 1 -f dup", "A\nA\n", 0),
    ])
    evidence["examples"] = []
    for cmd, expected, status in cases:
        actual = call("command", {"command": cmd}, status)
        evidence["examples"].append({"command": cmd, "matches": actual == expected, "status": status})
        if actual != expected:
            raise CaseFailed("installed composition changed output or argument boundaries")


def _terminal(call, evidence, *, cancel):
    opened = call("terminal_open", {"command": "fzf", "observe": "delta"})
    tid = opened.get("id")
    if not isinstance(tid, str) or not tid or opened.get("running") is not True:
        raise CaseFailed("native fzf did not open a running terminal")
    chunks = []
    expected = 130 if cancel else 0
    observations = {"id": tid, "cancel": cancel}
    evidence.setdefault("terminals", []).append(observations)

    def record(row):
        part = row.get("delta") or row
        if (row.get("id") != tid or part.get("id", tid) != tid or part.get("truncated")
                or part.get("evicted_bytes") or part.get("page_continuation")):
            raise CaseFailed("incomplete or unrelated terminal observation")
        chunks.append(part.get("text", ""))
        return part

    def read():
        return record(call("terminal_read", {"id": tid, "idle_ms": 100, "timeout_ms": 2000, "max_bytes": 16384}))

    try:
        record(opened)
        part = record(call("terminal_send", {"id": tid, "input": "crsbr", "observe": "delta"}))
        clear = "\x1b[2J\x1b[H"

        def target():
            frame = plain("".join(chunks).rsplit(clear, 1)[-1]).replace("\r\n", "\n")
            return re.fullmatch(r"> crsbr\n  1/[1-9][0-9]*\n>  pkg/crossbar_target\.go", frame) is not None

        for _ in range(3):
            if target():
                break
            part = read()
        if part.get("running") is not True or not target():
            raise CaseFailed("native finder did not show the filtered target")
        observations.update(screen_target="pkg/crossbar_target.go", screen_query="crsbr")
        if not cancel:
            if call("command", {"command": "printf 'alpha\\nbeta\\n' | fzf -f alpha"}) != "alpha\n":
                raise CaseFailed("pure filter failed during interactive selection")
            observations["concurrent_filter"] = True
        boundary = len(chunks)
        part = record(call("terminal_send", {"id": tid, "input": "\x1b" if cancel else "\r", "observe": "delta"}))
        for _ in range(4):
            if part.get("running") is False:
                break
            part = read()
        if part.get("running") is not False or part.get("exit_code") != expected:
            raise CaseFailed("native terminal did not settle at the expected status")
        # HostSession.settleLocked emits clear/home plus accepted bytes. Abort
        # closes the stream without emitting any selection or ANSI trailer.
        final = "".join(chunks[boundary:])
        matches = final == ("" if cancel else clear + "pkg/crossbar_target.go\n")
        observations.update(selection_matches=matches, exit_code=expected, final_bytes=len(final.encode()))
        if not matches:
            raise CaseFailed("native terminal emitted unexpected final bytes")
    finally:
        closed = call("terminal_close", {"id": tid})
        observations["closed"] = closed.get("closed") is True and closed.get("id") == tid
        if not observations["closed"] or closed.get("exit_code") != expected:
            raise CaseFailed("terminal cleanup or exit status mismatch")


def plain(text):
    return re.sub(r"\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07|\x1b[@-Z\\-_]", "", text)


def observe(binding, case):
    """Retain subcase evidence on failures without projecting unsupported coverage."""
    gaps = {
        CASE_WORKER: ["catalog_temperature", "worker_editor_draft"],
        CASE_FRESH: ["catalog_temperature", "delegated_checkout"],
        CASE_DRAFT: ["catalog_temperature", "different_branch_isolation"],
        CASE_PTY: ["alternate_screen_restore", "callback_permissions", "listener", "resize", "preview", "multi_select"],
        CASE_DOCS: ["logical_limits", "stage_failures", "ordinary_optimized_comparison", "indexed_work_counters"],
    }
    evidence = {"case": case, "receipts": [], "partial": True, "not_covered": gaps.get(case, [])}
    with tempfile.TemporaryDirectory() as path:
        fixture = prepare_linked_checkout_fixture(Path(path))
        if case == CASE_DOCS:
            _prepare_examples(fixture)
        provider = {CASE_DRAFT: DraftDelegation, CASE_WORKER: Delegation}.get(case, SequentialProviderFixture)()
        app = InstalledApp(binding)
        status = "failed"
        try:
            with provider, app:
                evidence["interactive_window_ready"] = bool(interactive_window(app))
                turn, gui = open_turn(app, provider, fixture.linked)
                with turn:
                    evidence.update(via_gui=gui, project_id=turn.observations["project_id"], coordinator=turn.session_id)
                    def call(name, args, status=0):
                        return _call(turn, provider, gui, evidence["receipts"], name, args, status)
                    observed = call("command", {"command": PATH_COMMAND})
                    check = verify_path_absent(extract_observed_path(observed), cwd=turn.workspace)
                    evidence["path_check"] = path_evidence(check)
                    if not check["absent"]:
                        raise CaseFailed("external command search dependency present or PATH unknown")
                    if case in (CASE_DRAFT, CASE_FRESH, CASE_WORKER) and not gui:
                        raise CaseUnavailable("this observer requires an owned GUI")
                    if case == CASE_WORKER:
                        evidence["catalog_temperature"] = "unverified"
                        evidence["crossbar_closed_before"] = _closed(turn.app)
                        drive_worker(turn, provider, evidence)
                        crossbar_control(turn.app, evidence)
                    elif case in (CASE_DRAFT, CASE_FRESH):
                        inspect_checkout(turn, provider, call, evidence, edit=case == CASE_DRAFT)
                    elif case == CASE_DOCS:
                        _documented(call, evidence)
                    elif case == CASE_PTY:
                        _terminal(call, evidence, cancel=False)
                        _terminal(call, evidence, cancel=True)
                    else:
                        raise ValueError("unexpected installed search case")
            status = "passed"
        except ValueError as error:
            status = "unverified" if isinstance(error, CaseUnavailable) else "failed"
            evidence["error_type"] = type(error).__name__
            evidence["error"] = str(error)[:256]
            evidence["completed_steps"] = len(evidence["receipts"])
        finally:
            app.stop()
        evidence.update(capture_complete=app.observations.get("capture_complete"), provider_error_count=len(provider.errors))
        evidence["provider_errors"] = list(provider.errors)
        evidence["provider_refusal_shapes"] = list(provider.refusals)[:4]
        if isinstance(provider, Delegation):
            evidence["delegation_refusals"] = list(provider.delegation_refusals)
            evidence["delegation_requests"] = provider.observations[-16:]
        if app.observations.get("output_limit") or not evidence["capture_complete"] or provider.errors:
            status = "failed"
        return status, evidence, {}

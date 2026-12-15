"""Installed Linux A10, partial A13, and A14 command-search cases."""
from __future__ import annotations

from contextlib import nullcontext
from functools import partial
from pathlib import Path
import tempfile

from ..app import InstalledApp
from ..desktop_ui import interactive_window
from .authority import no_decoy_access, progress_control, rejection
from .observation import command_stdout
from .editor import CASE_DRAFT, CASE_FRESH
from .additional import CASE_DOCS, CASE_PTY, CASE_WORKER, observe
from .fixture import (
    LINKED_TARGET_MARKER,
    LINKED_TARGET_SYMBOL,
    PRIMARY_DECOY_MARKER,
    PRIMARY_DECOY_SYMBOL,
    UNSAVED_DRAFT_SYMBOL,
    SequentialProviderFixture,
    discard_unsaved_draft,
    extract_observed_path,
    inspect_receipt,
    open_turn,
    path_evidence,
    prepare_linked_checkout_fixture,
    run_turn_step,
    stage_unsaved_draft,
    verify_path_absent,
)

CASE_A10 = "a10-linked-checkout-search"
CASE_A13_PARTIAL = "a13-native-fzf-filter-and-refusal"
CASE_A14 = "a14-composition-pipelines"
CASE_IDS = (CASE_A10, CASE_A13_PARTIAL, CASE_A14, CASE_WORKER, CASE_PTY, CASE_DOCS, CASE_DRAFT, CASE_FRESH)

A13_NOMATCH_FILE = "fzf-nomatch.txt"
A13_FORBIDDEN_HISTORY_FILE = "should-not-exist.hist"
A13_INTERACTIVE_REFUSAL_CODES = frozenset({"COMMAND_NATIVE_FORM_UNSUPPORTED", "FZF_TERMINAL_REQUIRED"})
A13_EFFECT_REFUSAL_CODES = frozenset({"FZF_TERMINAL_REQUIRED", "COMMAND_NATIVE_FORM_UNSUPPORTED"})
A14_OUTSIDE_ROOT_REFUSAL_CODES = frozenset({"SURVEY_PATH_ESCAPE"})

A13_PARTIAL_COVERAGE_SCOPE = {
    "requirement": "A13",
    "partial": True,
    "covered": [
        "non_interactive_filter_match",
        "non_interactive_filter_nomatch_redirect",
        "interactive_without_terminal_refusal",
        "interactive_effect_refusal_and_cleanup",
        "post_refusal_session_recovery",
    ],
    "not_covered": [
        "live_interactive_pty_keystrokes",
        "alternate_screen_teardown_and_cursor_restoration",
        "interactive_callback_bindings",
    ],
}


def _capture_healthy(app: InstalledApp, provider: SequentialProviderFixture) -> bool:
    return (
        app.observations.get("capture_complete") is True
        and not app.observations.get("output_limit")
        and not provider.errors
    )


def _actor_scope(via_gui: bool) -> dict:
    return {
        "role": "coordinator",
        "delegated_worker_exercised": False,
        "turn_transport": "gui_atspi" if via_gui else "private_api_tool_turn",
    }


def _run_path_probe(
    turn, provider: SequentialProviderFixture, seen: int, *, via_gui: bool
) -> tuple[dict, dict, int]:
    result, seen = run_turn_step(
        turn,
        provider,
        {"name": "command", "arguments": {"command": 'printf "OBSERVED_PATH=%s\\n" "$PATH"'}},
        seen,
        via_gui=via_gui,
    )
    observed_path = extract_observed_path(result.get("content", ""))
    path_check = verify_path_absent(observed_path, cwd=turn.workspace)
    receipt = inspect_receipt(
        result,
        expected_tool="command",
        expect="completed",
        require_receipts=True,
    )
    return path_check, receipt, seen


def a10_linked_checkout_search(binding: dict) -> tuple[str, dict, dict]:
    """A10: linked checkout vs primary decoy, fresh project search, targeted read, unsaved draft."""
    with tempfile.TemporaryDirectory(prefix="pw-cmdsearch-a10-") as directory:
        fixture = prepare_linked_checkout_fixture(Path(directory))
        with SequentialProviderFixture() as provider:
            app = InstalledApp(binding)
            via_gui = False
            draft = None
            disk_unchanged = False
            draft_tags_content = ""
            draft_tags_receipt = None
            try:
                with app:
                    window = interactive_window(app)
                    turn, via_gui = open_turn(app, provider, fixture.linked)
                    with turn:
                        seen_cmd = 0
                        path_check, path_receipt, seen_cmd = _run_path_probe(
                            turn, provider, seen_cmd, via_gui=via_gui
                        )

                        rg_fzf_res, seen_cmd = run_turn_step(
                            turn,
                            provider,
                            {"name": "command", "arguments": {"command": "rg --files -0 | fzf --read0 -f 'crsbr'"}},
                            seen_cmd,
                            via_gui=via_gui,
                        )
                        rg_fzf_content = rg_fzf_res.get("content", "")
                        rg_fzf_receipt = inspect_receipt(
                            rg_fzf_res,
                            expected_tool="command",
                            expect="completed",
                            require_receipts=True,
                            require_activity=True,
                        )

                        tags_res, seen_cmd = run_turn_step(
                            turn,
                            provider,
                            {"name": "command", "arguments": {"command": "readtags --project-tags -p -ne - SearchSource"}},
                            seen_cmd,
                            via_gui=via_gui,
                        )
                        tags_content = tags_res.get("content", "")
                        tags_receipt = inspect_receipt(
                            tags_res,
                            expected_tool="command",
                            expect="completed",
                            require_receipts=True,
                            require_activity=True,
                        )

                        targeted = ({"name": "command", "arguments": {"command": f"nl -ba {fixture.target_rel}"}}
                                    if via_gui else {"name": "read", "arguments": {"path": fixture.target_rel}})
                        read_res, seen_cmd = run_turn_step(turn, provider, targeted, seen_cmd, via_gui=via_gui)
                        read_content = command_stdout(read_res) if via_gui else read_res.get("content", "")
                        read_receipt = inspect_receipt(
                            read_res, expected_tool=targeted["name"], expect="completed",
                            require_receipts=True, require_activity=via_gui,
                        )

                        if not via_gui:
                            # Replace LINKED_TARGET_SYMBOL with UNSAVED_DRAFT_SYMBOL in the draft
                            # so stale disk symbol shadowing is proved positively.
                            draft_text = (
                                f"package pkg\n\n// {LINKED_TARGET_MARKER}\n"
                                f"func {UNSAVED_DRAFT_SYMBOL}() int {{ return 303 }}\n"
                            )
                            draft = stage_unsaved_draft(
                                app, turn.observations["project_id"], turn.session_id, fixture.target_rel, draft_text
                            )
                            try:
                                disk_text = (fixture.linked / fixture.target_rel).read_text(encoding="utf-8")
                                disk_unchanged = (
                                    LINKED_TARGET_SYMBOL in disk_text and UNSAVED_DRAFT_SYMBOL not in disk_text
                                )
                                draft_tags_res, seen_cmd = run_turn_step(
                                    turn,
                                    provider,
                                    {"name": "command", "arguments": {"command": "readtags --project-tags -p -ne - SearchSource"}},
                                    seen_cmd,
                                    via_gui=False,
                                )
                                draft_tags_content = draft_tags_res.get("content", "")
                                draft_tags_receipt = inspect_receipt(
                                    draft_tags_res,
                                    expected_tool="command",
                                    expect="completed",
                                    require_receipts=True,
                                    require_activity=True,
                                )
                            finally:
                                discard_unsaved_draft(app, turn.observations["project_id"], draft["document_id"])
            finally:
                app.stop()

            sub_assertions = {
                "path_absent_of_host_search_binaries": path_check["absent"] and path_receipt["receipt_ok"],
                "fresh_rg_fzf_matches_linked_target": (
                    rg_fzf_receipt["receipt_ok"]
                    and fixture.target_rel in rg_fzf_content
                    and fixture.other_rel not in rg_fzf_content
                    and PRIMARY_DECOY_SYMBOL not in rg_fzf_content
                ),
                "fresh_readtags_matches_linked_only": (
                    tags_receipt["receipt_ok"]
                    and LINKED_TARGET_SYMBOL in tags_content
                    and fixture.target_rel in tags_content
                    and PRIMARY_DECOY_SYMBOL not in tags_content
                ),
                "targeted_read_matches_linked_only": (
                    read_receipt["receipt_ok"]
                    and (not via_gui or any(line.strip() == f"4\tfunc {LINKED_TARGET_SYMBOL}() int {{ return 202 }}"
                                            for line in read_content.splitlines()))
                    and LINKED_TARGET_MARKER in read_content
                    and LINKED_TARGET_SYMBOL in read_content
                    and PRIMARY_DECOY_MARKER not in read_content
                    and PRIMARY_DECOY_SYMBOL not in read_content
                ),
                "capture_and_provider_healthy": _capture_healthy(app, provider),
            }
            protected_gui_gaps: list[str] = []
            if via_gui:
                protected_gui_gaps.extend([
                    "editor_documents_unsaved_draft_api_unavailable_without_private_api",
                ])
            else:
                sub_assertions["unsaved_draft_shadows_stale_disk_symbol"] = (
                    draft is not None
                    and draft["dirty"]
                    and disk_unchanged
                    and draft_tags_receipt is not None
                    and draft_tags_receipt["receipt_ok"]
                    and UNSAVED_DRAFT_SYMBOL in draft_tags_content
                    and LINKED_TARGET_SYMBOL not in draft_tags_content
                    and PRIMARY_DECOY_SYMBOL not in draft_tags_content
                )

            if not all(sub_assertions.values()):
                status = "failed"
            elif protected_gui_gaps:
                status = "unverified"
            else:
                status = "passed"
            return (
                status,
                {
                    "case": CASE_A10,
                    "catalog_temperature": "not_observed",
                    "actor_scope": _actor_scope(via_gui),
                    "interactive_window_ready": bool(window),
                    "path_check": path_evidence(path_check),
                    "receipts": {
                        "path_probe": path_receipt,
                        "fresh_rg_fzf": rg_fzf_receipt,
                        "fresh_readtags": tags_receipt,
                        "targeted_read": read_receipt,
                        "unsaved_draft_readtags": draft_tags_receipt,
                    },
                    "unsaved_draft": ({**draft, "disk_unchanged": disk_unchanged} if draft is not None else None),
                    "protected_gui_gaps": protected_gui_gaps,
                    "sub_assertions": sub_assertions,
                    "provider_error_count": len(provider.errors),
                },
                {},
            )


def a13_native_fzf_filter_and_refusal(binding: dict) -> tuple[str, dict, dict]:
    """Partial A13: native fzf filter/no-match, interactive/effect refusal, cleanup, and recovery."""
    with tempfile.TemporaryDirectory(prefix="pw-cmdsearch-a13-") as directory:
        fixture = prepare_linked_checkout_fixture(Path(directory))
        with SequentialProviderFixture() as provider:
            app = InstalledApp(binding)
            via_gui = False
            try:
                with app:
                    window = interactive_window(app)
                    turn, via_gui = open_turn(app, provider, fixture.linked)
                    with turn:
                        seen = 0
                        path_check, path_receipt, seen = _run_path_probe(
                            turn, provider, seen, via_gui=via_gui
                        )

                        filter_res, seen = run_turn_step(
                            turn,
                            provider,
                            {"name": "command", "arguments": {"command": f"printf '{fixture.target_rel}\\n{fixture.other_rel}\\n' | fzf --filter='crsbr'"}},
                            seen,
                            via_gui=via_gui,
                        )
                        filter_content = filter_res.get("content", "")
                        filter_receipt = inspect_receipt(
                            filter_res,
                            expected_tool="command",
                            expect="completed",
                            require_receipts=True,
                            require_activity=True,
                        )

                        command = "printf 'alpha\\nbeta\\n' | fzf --filter='zzz'"
                        control = progress_control(turn, provider, command, seen) if via_gui else nullcontext((seen, None))
                        nomatch_path = turn.workspace / A13_NOMATCH_FILE
                        fresh = not nomatch_path.exists() and not nomatch_path.is_symlink()
                        with control as (seen, gate):
                            nomatch_res, seen = run_turn_step(
                                turn, provider, {"name": "command", "arguments": {
                                    "command": f"{command} > {A13_NOMATCH_FILE}"}}, seen, via_gui=via_gui)
                            nomatch_receipt = inspect_receipt(
                                nomatch_res, expected_tool="command", expect="nonzero_exit",
                                expected_status_code=1, require_receipts=True, require_activity=True)
                            nomatch_file_empty = (fresh and not nomatch_path.is_symlink()
                                                  and nomatch_path.is_file() and nomatch_path.stat().st_size == 0)

                        interactive_res, seen = run_turn_step(
                            turn,
                            provider,
                            {"name": "command", "arguments": {"command": "printf 'alpha\\nbeta\\n' | fzf"}},
                            seen,
                            via_gui=via_gui,
                        )
                        interactive_receipt = inspect_receipt(
                            interactive_res,
                            expected_tool="command",
                            expect="refused",
                            expected_codes=A13_INTERACTIVE_REFUSAL_CODES,
                            require_receipts=True,
                        )

                        effect_res, seen = run_turn_step(
                            turn,
                            provider,
                            {"name": "command", "arguments": {"command": f"printf 'alpha\\nbeta\\n' | fzf --history={A13_FORBIDDEN_HISTORY_FILE}"}},
                            seen,
                            via_gui=via_gui,
                        )
                        effect_receipt = inspect_receipt(
                            effect_res,
                            expected_tool="command",
                            expect="refused",
                            expected_codes=A13_EFFECT_REFUSAL_CODES,
                            require_receipts=True,
                        )
                        history_absent = not (turn.workspace / A13_FORBIDDEN_HISTORY_FILE).exists()

                        recovery_res, seen = run_turn_step(
                            turn,
                            provider,
                            {"name": "command", "arguments": {"command": f"printf '{fixture.target_rel}\\n' | fzf --filter='crsbr'"}},
                            seen,
                            via_gui=via_gui,
                        )
                        recovery_content = recovery_res.get("content", "")
                        recovery_receipt = inspect_receipt(
                            recovery_res,
                            expected_tool="command",
                            expect="completed",
                            require_receipts=True,
                            require_activity=True,
                        )
            finally:
                app.stop()

            sub_assertions = {
                "path_absent_of_host_search_binaries": path_check["absent"] and path_receipt["receipt_ok"],
                "filter_match_succeeds": (
                    filter_receipt["receipt_ok"]
                    and fixture.target_rel in filter_content
                    and fixture.other_rel not in filter_content
                ),
                "filter_nomatch_settles_with_empty_redirect": nomatch_receipt["receipt_ok"] and nomatch_file_empty,
                "interactive_without_terminal_refused": interactive_receipt["receipt_ok"],
                "interactive_effect_refused_with_cleanup": effect_receipt["receipt_ok"] and history_absent,
                "post_refusal_recovery_succeeds": recovery_receipt["receipt_ok"] and fixture.target_rel in recovery_content,
                "capture_and_provider_healthy": _capture_healthy(app, provider),
            }
            protected_gui_gaps = []
            status = "passed" if all(sub_assertions.values()) else "failed"
            return (
                status,
                {
                    "case": CASE_A13_PARTIAL,
                    "actor_scope": _actor_scope(via_gui),
                    "coverage_scope": A13_PARTIAL_COVERAGE_SCOPE,
                    "interactive_window_ready": bool(window),
                    "path_check": path_evidence(path_check),
                    "receipts": {
                        "path_probe": path_receipt,
                        "filter_match": filter_receipt,
                        "filter_nomatch": nomatch_receipt,
                        "progress_gate": gate,
                        "interactive_refusal": interactive_receipt,
                        "interactive_effect_refusal": effect_receipt,
                        "post_refusal_recovery": recovery_receipt,
                    },
                    "cleanup": {"nomatch_file_empty": nomatch_file_empty, "forbidden_history_absent": history_absent},
                    "protected_gui_gaps": protected_gui_gaps,
                    "sub_assertions": sub_assertions,
                    "provider_error_count": len(provider.errors),
                },
                {},
            )


def a14_composition_pipelines(binding: dict) -> tuple[str, dict, dict]:
    """A14: documented rg/readtags/fzf composition pipelines with receipts and authority checks."""
    with tempfile.TemporaryDirectory(prefix="pw-cmdsearch-a14-") as directory:
        fixture = prepare_linked_checkout_fixture(Path(directory))
        with SequentialProviderFixture() as provider:
            app = InstalledApp(binding)
            via_gui = False
            try:
                with app:
                    window = interactive_window(app)
                    turn, via_gui = open_turn(app, provider, fixture.linked)
                    with turn:
                        seen = 0
                        path_check, path_receipt, seen = _run_path_probe(
                            turn, provider, seen, via_gui=via_gui
                        )

                        rg_pipe_res, seen = run_turn_step(
                            turn,
                            provider,
                            {"name": "command", "arguments": {"command": "rg --files | fzf --filter='crsbr'"}},
                            seen,
                            via_gui=via_gui,
                        )
                        rg_pipe_content = rg_pipe_res.get("content", "")
                        rg_pipe_receipt = inspect_receipt(
                            rg_pipe_res,
                            expected_tool="command",
                            expect="completed",
                            require_receipts=True,
                            require_activity=True,
                        )

                        rg_nul_res, seen = run_turn_step(
                            turn,
                            provider,
                            {"name": "command", "arguments": {"command": "rg --files -0 | fzf --read0 --filter='crsbr'"}},
                            seen,
                            via_gui=via_gui,
                        )
                        rg_nul_content = rg_nul_res.get("content", "")
                        rg_nul_receipt = inspect_receipt(
                            rg_nul_res,
                            expected_tool="command",
                            expect="completed",
                            require_receipts=True,
                            require_activity=True,
                        )

                        tags_pipe_res, seen = run_turn_step(
                            turn,
                            provider,
                            {"name": "command", "arguments": {"command": "readtags --project-tags -l -e -n | fzf --nth=1 --filter='^SearchSource'"}},
                            seen,
                            via_gui=via_gui,
                        )
                        tags_pipe_content = tags_pipe_res.get("content", "")
                        tags_pipe_receipt = inspect_receipt(
                            tags_pipe_res,
                            expected_tool="command",
                            expect="completed",
                            require_receipts=True,
                            require_activity=True,
                        )

                        with no_decoy_access(fixture.primary_decoy_opts):
                            auth_res, seen = run_turn_step(
                                turn,
                                provider,
                                {"name": "command", "arguments": {"command": "printf 'alpha\\nbeta\\n' | FZF_DEFAULT_OPTS_FILE=../primary/decoy.opts fzf --filter='alpha'"}},
                                seen,
                                via_gui=via_gui,
                            )
                        auth_receipt = rejection(auth_res, "SURVEY_PATH_ESCAPE", 2)
            finally:
                app.stop()

            sub_assertions = {
                "path_absent_of_host_search_binaries": path_check["absent"] and path_receipt["receipt_ok"],
                "rg_fzf_pipeline_succeeds_with_receipt": (
                    rg_pipe_receipt["receipt_ok"]
                    and fixture.target_rel in rg_pipe_content
                    and fixture.other_rel not in rg_pipe_content
                ),
                "rg_nul_fzf_pipeline_succeeds_with_receipt": (
                    rg_nul_receipt["receipt_ok"]
                    and fixture.target_rel in rg_nul_content
                    and fixture.other_rel not in rg_nul_content
                ),
                "readtags_fzf_pipeline_succeeds_with_linked_only": (
                    tags_pipe_receipt["receipt_ok"]
                    and LINKED_TARGET_SYMBOL in tags_pipe_content
                    and fixture.target_rel in tags_pipe_content
                    and PRIMARY_DECOY_SYMBOL not in tags_pipe_content
                ),
                "outside_root_option_file_refused": (
                    auth_receipt["receipt_ok"]
                    and auth_res["command_program"].get("stdout_absent") is True
                ),
                "capture_and_provider_healthy": _capture_healthy(app, provider),
            }
            protected_gui_gaps = []
            status = "passed" if all(sub_assertions.values()) else "failed"
            return (
                status,
                {
                    "case": CASE_A14,
                    "actor_scope": _actor_scope(via_gui),
                    "interactive_window_ready": bool(window),
                    "path_check": path_evidence(path_check),
                    "receipts": {
                        "path_probe": path_receipt,
                        "rg_fzf_pipeline": rg_pipe_receipt,
                        "rg_nul_fzf_pipeline": rg_nul_receipt,
                        "readtags_fzf_pipeline": tags_pipe_receipt,
                        "outside_root_authority_refusal": auth_receipt,
                    },
                    "protected_gui_gaps": protected_gui_gaps,
                    "sub_assertions": sub_assertions,
                    "provider_error_count": len(provider.errors),
                },
                {},
            )


CASES = {
    CASE_A10: a10_linked_checkout_search,
    CASE_A13_PARTIAL: a13_native_fzf_filter_and_refusal,
    CASE_A14: a14_composition_pipelines,
    **{case: partial(observe, case=case) for case in (CASE_WORKER, CASE_PTY, CASE_DOCS, CASE_DRAFT, CASE_FRESH)},
}

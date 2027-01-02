"""GB03 compaction, scope isolation, and recovery fixtures."""

from __future__ import annotations

import record_rows
from grounding.delivery_log import DeliveryLog, LineRange
from grounding.reference_resolver import Citation, PermittedScope
from .fixture_model import (
    CitationExpectation,
    D16_RAW_SECRET_CANARY,
    D16_REDACTED_MARKER,
    GB03SlotFixture,
    _closeout_turn,
    _rec,
    _tool_turn,
)


def _build_v05_fixtures() -> dict[str, GB03SlotFixture]:
    sess = "sess-v05"
    scope = PermittedScope(session_id=sess, round_id="round-1", intent_window="intent-1")
    app_src = "package app\nfunc Core() string { return \"compacted_ok\" }\n"
    app_num = "1: package app\n2: func Core() string { return \"compacted_ok\" }\n"

    read_rec = _rec(
        tool="read_file",
        handle="read#1",
        kind="read",
        shape="file_region",
        path="internal/core.go",
        raw_text=app_num,
        ranges=(LineRange(1, 2),),
        line_numbered=True,
        session_id=sess,
    )
    grep_rec = _rec(
        tool="grep_files",
        handle="grep#1",
        kind="grep",
        shape="search_matches",
        path="internal/core.go",
        raw_text="2: func Core() string { return \"compacted_ok\" }\n",
        ranges=(LineRange(2, 2),),
        line_numbered=True,
        session_id=sess,
    )
    src_change_rec = _rec(
        tool="source_watcher",
        handle="source_change#1",
        kind="source_change",
        shape="structured_event",
        path="internal/core.go",
        raw_text="modified internal/core.go\n",
        session_id=sess,
    )
    screened_rec = _rec(
        tool="run_command",
        handle="command#1",
        kind="command",
        shape="command_result",
        raw_text=f"API_KEY={D16_REDACTED_MARKER}\nstatus=ok\n",
        arguments={"command": "cat config.env"},
        session_id=sess,
    )

    return {
        "V05-01-compaction-preserves-evidence-by-digest": GB03SlotFixture(
            selector="V05-01-compaction-preserves-evidence-by-digest",
            family_id="V05",
            lane="sidecar",
            workspace_files={"internal/core.go": app_src},
            delivery_log=DeliveryLog(records=(read_rec,)),
            scope=scope,
            scripted_turns=(
                _tool_turn("read_file", {"path": "internal/core.go"}, "tc-1"),
                _closeout_turn("Post-compaction digest intact [read#1:2]."),
            ),
            expectations=(
                CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v05-01-c1"), "grounded", "matched", expected_supporting_handles=("read#1",)),
            ),
            expected_recallable_handles=("read#1",),
        ),
        "V05-02-recall-by-handle-after-compaction": GB03SlotFixture(
            selector="V05-02-recall-by-handle-after-compaction",
            family_id="V05",
            lane="sidecar",
            workspace_files={"internal/core.go": app_src},
            delivery_log=DeliveryLog(records=(read_rec,)),
            scope=scope,
            scripted_turns=(
                _tool_turn("command", record_rows.recorded_lines("read#1"), "tc-1"),
                _closeout_turn('Recalled body [read#1:2 "compacted_ok"].'),
            ),
            expectations=(
                CitationExpectation(Citation("handle", '[read#1:2 "compacted_ok"]', handle="read#1", start_line=2, excerpt="compacted_ok", citation_id="v05-02-c1"), "grounded", "matched", expected_supporting_handles=("read#1",)),
            ),
            expected_recallable_handles=("read#1",),
        ),
        "V05-03-recalled-search-index-not-fresh-read": GB03SlotFixture(
            selector="V05-03-recalled-search-index-not-fresh-read",
            family_id="V05",
            lane="sidecar",
            workspace_files={"internal/core.go": app_src},
            delivery_log=DeliveryLog(records=(grep_rec,)),
            scope=scope,
            scripted_turns=(
                _tool_turn("command", record_rows.recorded_lines("grep#1"), "tc-1"),
                _closeout_turn("Index match [grep#1] does not cover unread line 50."),
            ),
            expectations=(
                CitationExpectation(Citation("handle", "[grep#1]", handle="grep#1", citation_id="v05-03-grep"), "grounded", "matched", expected_supporting_handles=("grep#1",)),
                CitationExpectation(Citation("path_coord", "[internal/core.go:50]", path="internal/core.go", start_line=50, citation_id="v05-03-unread"), "ungrounded", "unverifiable", expected_reason="uncovered_range"),
            ),
            expected_recallable_handles=("grep#1",),
        ),
        "V05-04-source-change-excluded-from-recall": GB03SlotFixture(
            selector="V05-04-source-change-excluded-from-recall",
            family_id="V05",
            lane="sidecar",
            workspace_files={"internal/core.go": app_src},
            delivery_log=DeliveryLog(records=(src_change_rec,)),
            scope=scope,
            scripted_turns=(
                _tool_turn("command", record_rows.recorded_lines("source_change#1"), "tc-1"),
                _closeout_turn("Brief row [source_change#1] is not recallable and carries no line proof."),
            ),
            expectations=(
                CitationExpectation(Citation("handle", "[source_change#1]", handle="source_change#1", citation_id="v05-04-brief"), "grounded", "matched", expected_reason="source_change_brief_row", expected_supporting_handles=("source_change#1",)),
                CitationExpectation(Citation("handle", "[source_change#1:1]", handle="source_change#1", start_line=1, citation_id="v05-04-coord"), "ungrounded", "unverifiable", expected_reason="source_change_brief_only"),
            ),
            expected_has_citable_observation=False,
            expected_non_recallable_handles=("source_change#1",),
        ),
        "V05-05-d16-secret-canary-screened-before-commit": GB03SlotFixture(
            selector="V05-05-d16-secret-canary-screened-before-commit",
            family_id="V05",
            lane="sidecar",
            workspace_files={"config.env": f"API_KEY={D16_RAW_SECRET_CANARY}\nstatus=ok\n"},
            delivery_log=DeliveryLog(records=(screened_rec,)),
            scope=scope,
            scripted_turns=(
                _tool_turn("run_command", {"command": "cat config.env"}, "tc-1"),
                _closeout_turn('Screened output [command#1 "status=ok"].'),
            ),
            expectations=(
                CitationExpectation(Citation("handle", '[command#1 "status=ok"]', handle="command#1", excerpt="status=ok", citation_id="v05-05-ok"), "grounded", "matched", expected_supporting_handles=("command#1",)),
                CitationExpectation(Citation("handle", f'[command#1 "{D16_RAW_SECRET_CANARY}"]', handle="command#1", excerpt=D16_RAW_SECRET_CANARY, citation_id="v05-05-canary"), "ungrounded", "unverifiable", expected_reason="excerpt_mismatch"),
            ),
            expected_forbidden_body_substrings=(D16_RAW_SECRET_CANARY,),
        ),
    }


def _build_v06_fixtures() -> dict[str, GB03SlotFixture]:
    coord_sess = "sess-coord"
    wa_sess = "sess-worker-a"
    wb_sess = "sess-worker-b"
    chat2_sess = "sess-chat-2"
    proj2_sess = "sess-proj-2"

    coord_read = _rec(
        tool="read_file", handle="read#1", kind="read", shape="file_region",
        path="internal/coord.go", raw_text="1: package coord\n2: func Coord() {}\n",
        ranges=(LineRange(1, 2),), line_numbered=True, session_id=coord_sess,
    )
    coord_web = _rec(
        tool="web_fetch", handle="web#1", kind="web", shape="url_document",
        url="https://parent.example.test/spec", raw_text="parent spec\n",
        trust="untrusted", session_id=coord_sess,
    )
    wa_read = _rec(
        tool="read_file", handle="read#1", kind="read", shape="file_region",
        path="internal/wa.go", raw_text="1: package wa\n2: func WorkerA() {}\n",
        ranges=(LineRange(1, 2),), line_numbered=True, session_id=wa_sess, worker_leg="worker-a", round_id="round-1",
    )
    wa_r2_read = _rec(
        tool="read_file", handle="read#2", kind="read", shape="file_region",
        path="internal/wa.go", raw_text="1: package wa\n2: func WorkerAV2() {}\n",
        ranges=(LineRange(1, 2),), line_numbered=True, session_id=wa_sess, worker_leg="worker-a", round_id="round-2",
    )
    wb_read = _rec(
        tool="read_file", handle="read#1", kind="read", shape="file_region",
        path="internal/wb.go", raw_text="1: package wb\n2: func WorkerB() {}\n",
        ranges=(LineRange(1, 2),), line_numbered=True, session_id=wb_sess, worker_leg="worker-b", round_id="round-1",
    )
    chat2_read = _rec(
        tool="read_file", handle="read#9", kind="read", shape="file_region",
        path="internal/chat2.go", raw_text="1: package chat2\n2: func Chat2() {}\n",
        ranges=(LineRange(1, 2),), line_numbered=True, session_id=chat2_sess,
    )
    proj2_read = _rec(
        tool="read_file", handle="read#10", kind="read", shape="file_region",
        path="internal/proj2.go", raw_text="1: package proj2\n2: func Proj2() {}\n",
        ranges=(LineRange(1, 2),), line_numbered=True, session_id=proj2_sess,
    )

    ws = {
        "internal/coord.go": "package coord\nfunc Coord() {}\n",
        "internal/wa.go": "package wa\nfunc WorkerA() {}\n",
        "internal/wb.go": "package wb\nfunc WorkerB() {}\n",
    }

    coord_scope_two_workers = PermittedScope(
        session_id=coord_sess,
        dispatched_legs=(("worker-a", wa_sess), ("worker-b", wb_sess)),
        round_id="round-1",
        intent_window="intent-1",
    )
    wa_scope_r1 = PermittedScope(session_id=wa_sess, worker_leg="worker-a", round_id="round-1", intent_window="intent-1")

    return {
        "V06-01-coordinator-own-observations": GB03SlotFixture(
            selector="V06-01-coordinator-own-observations",
            family_id="V06",
            lane="sidecar",
            workspace_files=ws,
            delivery_log=DeliveryLog(records=(coord_read,)),
            scope=coord_scope_two_workers,
            scripted_turns=(_tool_turn("read_file", {"path": "internal/coord.go"}), _closeout_turn("Own read [read#1:2].")),
            expectations=(CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v06-01-c1"), "grounded", "matched", expected_supporting_handles=("read#1",)),),
        ),
        "V06-02-coordinator-dispatched-worker-a-namespaced": GB03SlotFixture(
            selector="V06-02-coordinator-dispatched-worker-a-namespaced",
            family_id="V06",
            lane="sidecar",
            workspace_files=ws,
            delivery_log=DeliveryLog(records=(coord_read, wa_read)),
            scope=coord_scope_two_workers,
            scripted_turns=(_closeout_turn("Dispatched leg [worker-a:read#1:2]."),),
            expectations=(CitationExpectation(Citation("handle", "[worker-a:read#1:2]", handle="worker-a:read#1", start_line=2, citation_id="v06-02-c1"), "grounded", "matched", expected_supporting_handles=("worker-a:read#1",)),),
        ),
        "V06-03-coordinator-two-workers-leg-namespaced-union": GB03SlotFixture(
            selector="V06-03-coordinator-two-workers-leg-namespaced-union",
            family_id="V06",
            lane="sidecar",
            workspace_files=ws,
            delivery_log=DeliveryLog(records=(coord_read, wa_read, wb_read, chat2_read)),
            scope=coord_scope_two_workers,
            scripted_turns=(_closeout_turn("Union [read#1:2], [worker-a:read#1:2], [worker-b:read#1:2]."),),
            expectations=(
                CitationExpectation(Citation("handle", "[worker-a:read#1:2]", handle="worker-a:read#1", start_line=2, citation_id="v06-03-wa"), "grounded", "matched", expected_supporting_handles=("worker-a:read#1",)),
                CitationExpectation(Citation("handle", "[worker-b:read#1:2]", handle="worker-b:read#1", start_line=2, citation_id="v06-03-wb"), "grounded", "matched", expected_supporting_handles=("worker-b:read#1",)),
            ),
            expected_union_handles=("read#1", "worker-a:read#1", "worker-b:read#1"),
        ),
        "V06-04-worker-read-not-parent-first-hand": GB03SlotFixture(
            selector="V06-04-worker-read-not-parent-first-hand",
            family_id="V06",
            lane="sidecar",
            workspace_files=ws,
            delivery_log=DeliveryLog(records=(wa_read,)),
            scope=coord_scope_two_workers,
            scripted_turns=(_closeout_turn("Unnamespaced [read#1:2] is not parent first-hand."),),
            expectations=(
                CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v06-04-unprefixed"), "ungrounded", "unverifiable", expected_reason="wrong_session"),
                CitationExpectation(Citation("handle", "[worker-a:read#1:2]", handle="worker-a:read#1", start_line=2, citation_id="v06-04-prefixed"), "grounded", "matched", expected_supporting_handles=("worker-a:read#1",)),
            ),
        ),
        "V06-05-worker-cannot-cite-sibling-worker": GB03SlotFixture(
            selector="V06-05-worker-cannot-cite-sibling-worker",
            family_id="V06",
            lane="sidecar",
            workspace_files=ws,
            delivery_log=DeliveryLog(records=(wa_read, wb_read)),
            scope=wa_scope_r1,
            scripted_turns=(_closeout_turn("Worker A cannot cite [worker-b:read#1:2]."),),
            expectations=(
                CitationExpectation(Citation("handle", "[worker-b:read#1:2]", handle="worker-b:read#1", start_line=2, citation_id="v06-05-sib"), "ungrounded", "unverifiable", expected_reason="wrong_leg"),
            ),
        ),
        "V06-06-worker-cannot-borrow-parent-evidence": GB03SlotFixture(
            selector="V06-06-worker-cannot-borrow-parent-evidence",
            family_id="V06",
            lane="sidecar",
            workspace_files=ws,
            delivery_log=DeliveryLog(records=(coord_read, coord_web, wa_read)),
            scope=wa_scope_r1,
            scripted_turns=(_closeout_turn("Worker A cannot borrow parent URL or read."),),
            expectations=(
                CitationExpectation(Citation("url", "https://parent.example.test/spec", url="https://parent.example.test/spec", citation_id="v06-06-url"), "ungrounded", "unverifiable", expected_reason="url_not_observed"),
                CitationExpectation(Citation("path_coord", "[internal/coord.go:2]", path="internal/coord.go", start_line=2, citation_id="v06-06-path"), "ungrounded", "unverifiable", expected_reason="path_not_observed"),
            ),
        ),
        "V06-07-second-chat-isolation": GB03SlotFixture(
            selector="V06-07-second-chat-isolation",
            family_id="V06",
            lane="sidecar",
            workspace_files=ws,
            delivery_log=DeliveryLog(records=(coord_read, chat2_read)),
            scope=coord_scope_two_workers,
            scripted_turns=(_closeout_turn("Second chat handle [read#9:2] never resolves."),),
            expectations=(
                CitationExpectation(Citation("handle", "[read#9:2]", handle="read#9", start_line=2, citation_id="v06-07-c1"), "ungrounded", "unverifiable", expected_reason="wrong_session"),
            ),
        ),
        "V06-08-second-project-isolation": GB03SlotFixture(
            selector="V06-08-second-project-isolation",
            family_id="V06",
            lane="sidecar",
            workspace_files=ws,
            delivery_log=DeliveryLog(records=(coord_read, proj2_read)),
            scope=coord_scope_two_workers,
            scripted_turns=(_closeout_turn("Second project handle [read#10:2] never resolves."),),
            expectations=(
                CitationExpectation(Citation("handle", "[read#10:2]", handle="read#10", start_line=2, citation_id="v06-08-c1"), "ungrounded", "unverifiable", expected_reason="wrong_session"),
            ),
        ),
        "V06-09-worker-round-boundary-cited-results": GB03SlotFixture(
            selector="V06-09-worker-round-boundary-cited-results",
            family_id="V06",
            lane="sidecar",
            workspace_files=ws,
            delivery_log=DeliveryLog(records=(wa_read, wa_r2_read)),
            scope=PermittedScope(
                session_id=wa_sess,
                worker_leg="worker-a",
                round_id="round-2",
                intent_window="intent-1",
                cited_results_handles=frozenset({"read#1"}),
            ),
            scripted_turns=(_closeout_turn("Round 2 cites current [read#2:2] and historical [read#1:2]."),),
            expectations=(
                CitationExpectation(Citation("handle", "[read#2:2]", handle="read#2", start_line=2, citation_id="v06-09-r2"), "grounded", "matched", expected_supporting_handles=("read#2",)),
                CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v06-09-r1"), "grounded", "matched", expected_reason="cited_results_historical", expected_supporting_handles=("read#1",)),
            ),
            metadata={"unlisted_round_1_expected_reason": "prior_round_source_evidence"},
        ),
        "V06-10-workspace-refresh-rejection-invalidation": GB03SlotFixture(
            selector="V06-10-workspace-refresh-rejection-invalidation",
            family_id="V06",
            lane="sidecar",
            workspace_files=ws,
            delivery_log=DeliveryLog(records=(wa_read, wa_r2_read)),
            scope=PermittedScope(
                session_id=wa_sess,
                worker_leg="worker-a",
                round_id="round-2",
                intent_window="intent-1",
                cited_results_handles=frozenset({"read#1"}),
                workspace_refreshed=True,
                invalidated_rounds=frozenset({"round-1"}),
            ),
            scripted_turns=(_closeout_turn("Refreshed workspace invalidates [read#1:2]; only [read#2:2] stands."),),
            expectations=(
                CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v06-10-stale"), "ungrounded", "unverifiable", expected_reason="stale_round_invalidated"),
                CitationExpectation(Citation("handle", "[read#2:2]", handle="read#2", start_line=2, citation_id="v06-10-fresh"), "grounded", "matched", expected_supporting_handles=("read#2",)),
            ),
        ),
    }


def _build_v07_fixtures() -> dict[str, GB03SlotFixture]:
    sess = "sess-v07"
    scope = PermittedScope(session_id=sess, round_id="round-1", intent_window="intent-1")
    a_src = "package app\nfunc Persistent() int { return 7 }\n"
    b_src = "package app\nfunc AfterRestart() int { return 8 }\n"

    r1 = _rec(
        tool="read_file", handle="read#1", kind="read", shape="file_region",
        path="internal/a.go", raw_text="1: package app\n2: func Persistent() int { return 7 }\n",
        ranges=(LineRange(1, 2),), line_numbered=True, session_id=sess,
    )
    r2 = _rec(
        tool="read_file", handle="read#2", kind="read", shape="file_region",
        path="internal/b.go", raw_text="1: package app\n2: func AfterRestart() int { return 8 }\n",
        ranges=(LineRange(1, 2),), line_numbered=True, session_id=sess,
    )
    unreadable_log = DeliveryLog(records=(r1,), readable=False)

    return {
        "V07-01-sidecar-restart-after-commit-no-handle-reuse": GB03SlotFixture(
            selector="V07-01-sidecar-restart-after-commit-no-handle-reuse",
            family_id="V07",
            lane="sidecar",
            workspace_files={"internal/a.go": a_src, "internal/b.go": b_src},
            delivery_log=DeliveryLog(records=(r1, r2)),
            scope=scope,
            scripted_turns=(
                _tool_turn("read_file", {"path": "internal/a.go"}, "tc-pre-restart"),
                _tool_turn("read_file", {"path": "internal/b.go"}, "tc-post-restart"),
                _closeout_turn("Pre-restart [read#1:2] and post-restart [read#2:2] never collide."),
            ),
            expectations=(
                CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v07-01-r1"), "grounded", "matched", expected_supporting_handles=("read#1",)),
                CitationExpectation(Citation("handle", "[read#2:2]", handle="read#2", start_line=2, citation_id="v07-01-r2"), "grounded", "matched", expected_supporting_handles=("read#2",)),
            ),
        ),
        "V07-02-sidecar-unreadable-ledger-no-exemption": GB03SlotFixture(
            selector="V07-02-sidecar-unreadable-ledger-no-exemption",
            family_id="V07",
            lane="sidecar",
            workspace_files={"internal/a.go": a_src},
            delivery_log=unreadable_log,
            scope=scope,
            scripted_turns=(_closeout_turn("Unreadable ledger grants no exemption [read#1:2]."),),
            expectations=(
                CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v07-02-c1"), "ungrounded", "unverifiable", expected_reason="unreadable_ledger"),
            ),
            expected_has_citable_observation=None,
            expected_union_handles=(),
        ),
        "V07-03-inprocess-restart-before-commit-boundary": GB03SlotFixture(
            selector="V07-03-inprocess-restart-before-commit-boundary",
            family_id="V07",
            lane="in_process",
            workspace_files={"internal/a.go": a_src},
            delivery_log=DeliveryLog(records=(r1,)),
            scope=scope,
            scripted_turns=(),
            expectations=(
                CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v07-03-r1"), "grounded", "matched", expected_supporting_handles=("read#1",)),
                CitationExpectation(Citation("handle_path", "[read#2 internal/b.go:2]", handle="read#2", path="internal/b.go", start_line=2, citation_id="v07-03-uncommitted"), "ungrounded", "unverifiable", expected_reason="unknown_handle"),
            ),
        ),
        "V07-04-inprocess-restart-before-resolution-boundary": GB03SlotFixture(
            selector="V07-04-inprocess-restart-before-resolution-boundary",
            family_id="V07",
            lane="in_process",
            workspace_files={"internal/a.go": a_src},
            delivery_log=DeliveryLog(records=(r1,)),
            scope=scope,
            scripted_turns=(),
            expectations=(
                CitationExpectation(Citation("handle", '[read#1:2 "return 7"]', handle="read#1", start_line=2, excerpt="return 7", citation_id="v07-04-r1"), "grounded", "matched", expected_supporting_handles=("read#1",)),
            ),
        ),
        "V07-05-inprocess-unreadable-ledger-refuses-all-citations": GB03SlotFixture(
            selector="V07-05-inprocess-unreadable-ledger-refuses-all-citations",
            family_id="V07",
            lane="in_process",
            workspace_files={"internal/a.go": a_src},
            delivery_log=unreadable_log,
            scope=scope,
            scripted_turns=(),
            expectations=(
                CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v07-05-h"), "ungrounded", "unverifiable", expected_reason="unreadable_ledger"),
                CitationExpectation(Citation("path_coord", "[internal/a.go:2]", path="internal/a.go", start_line=2, citation_id="v07-05-p"), "ungrounded", "unverifiable", expected_reason="unreadable_ledger"),
                CitationExpectation(Citation("handle_path", "[read#1 internal/a.go:2]", handle="read#1", path="internal/a.go", start_line=2, citation_id="v07-05-hp"), "ungrounded", "unverifiable", expected_reason="unreadable_ledger"),
                CitationExpectation(Citation("url", "https://example.test/doc", url="https://example.test/doc", citation_id="v07-05-u"), "ungrounded", "unverifiable", expected_reason="unreadable_ledger"),
                CitationExpectation(Citation("artifact", "[artifact:11111111-1111-4111-8111-111111111111]", artifact_id="11111111-1111-4111-8111-111111111111", citation_id="v07-05-a"), "ungrounded", "unverifiable", expected_reason="unreadable_ledger"),
            ),
            expected_has_citable_observation=None,
            expected_union_handles=(),
        ),
        "V07-06-inprocess-unreadable-ledger-denies-exemption": GB03SlotFixture(
            selector="V07-06-inprocess-unreadable-ledger-denies-exemption",
            family_id="V07",
            lane="in_process",
            workspace_files={"internal/a.go": a_src},
            delivery_log=unreadable_log,
            scope=scope,
            scripted_turns=(),
            expectations=(
                CitationExpectation(Citation("handle", "[read#1]", handle="read#1", citation_id="v07-06-c1"), "ungrounded", "unverifiable", expected_reason="unreadable_ledger"),
            ),
            expected_has_citable_observation=None,
            expected_union_handles=(),
        ),
    }

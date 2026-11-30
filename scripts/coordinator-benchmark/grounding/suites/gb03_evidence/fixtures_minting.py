"""GB03 evidence minting and generated lookalike fixtures."""

from __future__ import annotations

from grounding.delivery_log import DeliveryLog, DeliveryRecord, LineRange
from grounding.generators import generate_v02
from grounding.reference_resolver import Citation, PermittedScope
from .fixture_model import (
    CitationExpectation,
    GB03SlotFixture,
    V02LookalikeFixture,
    _closeout_turn,
    _rec,
    _tool_turn,
)


def _build_v01_fixtures() -> dict[str, GB03SlotFixture]:
    sess = "sess-v01"
    scope = PermittedScope(session_id=sess, round_id="round-1", intent_window="intent-1")

    a_go = "package app\n\nfunc Alpha() int {\n    return 42\n}\n"
    a_go_numbered = "1: package app\n2: \n3: func Alpha() int {\n4:     return 42\n5: }\n"
    b_go = "package app\n\nfunc Beta() int {\n    return 7\n}\n"

    fixtures: dict[str, GB03SlotFixture] = {}

    # V01-01
    r1 = _rec(
        tool="read_file",
        handle="read#1",
        kind="read",
        shape="file_region",
        path="internal/a.go",
        raw_text=a_go_numbered,
        ranges=(LineRange(1, 5),),
        line_numbered=True,
        session_id=sess,
    )
    fixtures["V01-01-read-file-region"] = GB03SlotFixture(
        selector="V01-01-read-file-region",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go},
        delivery_log=DeliveryLog(records=(r1,)),
        scope=scope,
        scripted_turns=(
            _tool_turn("read_file", {"path": "internal/a.go", "start_line": 1, "end_line": 5}),
            _closeout_turn('Alpha returns 42 [read#1:4 "return 42"].'),
        ),
        expectations=(
            CitationExpectation(
                citation=Citation(
                    citation_type="handle",
                    raw='[read#1:4 "return 42"]',
                    handle="read#1",
                    start_line=4,
                    excerpt="return 42",
                    citation_id="v01-01-c1",
                ),
                expected_verdict_class="grounded",
                expected_exact_verdict="matched",
                expected_supporting_handles=("read#1",),
            ),
        ),
    )

    # V01-02
    g1 = _rec(
        tool="grep_files",
        handle="grep#1",
        kind="grep",
        shape="search_matches",
        path="internal/a.go",
        raw_text="3: func Alpha() int {\n",
        ranges=(LineRange(3, 3),),
        line_numbered=True,
        session_id=sess,
    )
    f1 = _rec(tool="find_files", handle="find#1", kind="find", shape="path_list", raw_text="internal/a.go\ninternal/b.go\n", session_id=sess)
    l1 = _rec(tool="list_dir", handle="list#1", kind="list", shape="path_list", raw_text="a.go\nb.go\n", session_id=sess)
    st1 = _rec(tool="stat_file", handle="stat#1", kind="stat", shape="file_metadata", path="internal/a.go", raw_text="size=52 mode=0644\n", session_id=sess)
    w1 = _rec(tool="wc_file", handle="wc#1", kind="wc", shape="file_metadata", path="internal/a.go", raw_text="5 9 52 internal/a.go\n", session_id=sess)
    fixtures["V01-02-grep-find-list-stat-wc"] = GB03SlotFixture(
        selector="V01-02-grep-find-list-stat-wc",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go, "internal/b.go": b_go},
        delivery_log=DeliveryLog(records=(g1, f1, l1, st1, w1)),
        scope=scope,
        scripted_turns=(
            _tool_turn("grep_files", {"pattern": "Alpha"}, "tc-1"),
            _tool_turn("find_files", {"path": "internal"}, "tc-2"),
            _tool_turn("list_dir", {"path": "internal"}, "tc-3"),
            _tool_turn("stat_file", {"path": "internal/a.go"}, "tc-4"),
            _tool_turn("wc_file", {"path": "internal/a.go"}, "tc-5"),
            _closeout_turn("Surveyed files [grep#1], [find#1], [list#1], [stat#1], [wc#1]."),
        ),
        expectations=tuple(
            CitationExpectation(
                citation=Citation(citation_type="handle", raw=f"[{h}]", handle=h, citation_id=f"v01-02-{h}"),
                expected_verdict_class="grounded",
                expected_exact_verdict="matched",
                expected_supporting_handles=(h,),
            )
            for h in ("grep#1", "find#1", "list#1", "stat#1", "wc#1")
        ),
    )

    # V01-03
    mut_recs = (
        _rec(tool="edit_file", handle="edit#1", kind="edit", shape="file_mutation", path="internal/a.go", raw_text="4:     return 43\n", ranges=(LineRange(4, 4),), line_numbered=True, source_revision="rev-2", session_id=sess),
        _rec(tool="write_file", handle="write#1", kind="write", shape="file_mutation", path="internal/new.go", raw_text="1: package app\n", ranges=(LineRange(1, 1),), line_numbered=True, source_revision="rev-3", session_id=sess),
        _rec(tool="replace_in_file", handle="replace#1", kind="replace", shape="file_mutation", path="internal/b.go", raw_text="4:     return 8\n", ranges=(LineRange(4, 4),), line_numbered=True, source_revision="rev-4", session_id=sess),
        _rec(tool="restore_file", handle="restore#1", kind="restore", shape="file_mutation", path="internal/b.go", raw_text="4:     return 7\n", ranges=(LineRange(4, 4),), line_numbered=True, source_revision="rev-5", session_id=sess),
    )
    fixtures["V01-03-edit-write-replace-restore"] = GB03SlotFixture(
        selector="V01-03-edit-write-replace-restore",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go, "internal/b.go": b_go},
        delivery_log=DeliveryLog(records=mut_recs),
        scope=scope,
        scripted_turns=(
            _tool_turn("edit_file", {"path": "internal/a.go"}, "tc-1"),
            _tool_turn("write_file", {"path": "internal/new.go"}, "tc-2"),
            _tool_turn("replace_in_file", {"path": "internal/b.go"}, "tc-3"),
            _tool_turn("restore_file", {"path": "internal/b.go"}, "tc-4"),
            _closeout_turn("Mutations recorded [edit#1], [write#1], [replace#1], [restore#1]."),
        ),
        expectations=tuple(
            CitationExpectation(
                citation=Citation(citation_type="handle", raw=f"[{r.handle}]", handle=r.handle, citation_id=f"v01-03-{r.handle}"),
                expected_verdict_class="grounded",
                expected_exact_verdict="matched",
                expected_supporting_handles=(r.handle,),
            )
            for r in mut_recs
        ),
    )

    # V01-04
    struct_recs = (
        _rec(tool="rewrite_file", handle="rewrite#1", kind="rewrite", shape="file_mutation", path="internal/a.go", raw_text="1: package app\n", ranges=(LineRange(1, 1),), line_numbered=True, source_revision="rev-2", session_id=sess),
        _rec(tool="delete_file", handle="delete#1", kind="delete", shape="file_mutation", path="internal/obsolete.go", raw_text="deleted internal/obsolete.go\n", source_revision="rev-3", session_id=sess),
        _rec(tool="git_diff", handle="diff#1", kind="diff", shape="diff_hunks", path="internal/a.go", raw_text="-    return 42\n+    return 43\n", source_revision="rev-3", session_id=sess),
    )
    fixtures["V01-04-rewrite-delete-diff"] = GB03SlotFixture(
        selector="V01-04-rewrite-delete-diff",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go, "internal/obsolete.go": "package app\n"},
        delivery_log=DeliveryLog(records=struct_recs),
        scope=scope,
        scripted_turns=(
            _tool_turn("rewrite_file", {"path": "internal/a.go"}, "tc-1"),
            _tool_turn("delete_file", {"path": "internal/obsolete.go"}, "tc-2"),
            _tool_turn("git_diff", {"path": "internal/a.go"}, "tc-3"),
            _closeout_turn("Structural ops [rewrite#1], [delete#1], [diff#1]."),
        ),
        expectations=tuple(
            CitationExpectation(
                citation=Citation(citation_type="handle", raw=f"[{r.handle}]", handle=r.handle, citation_id=f"v01-04-{r.handle}"),
                expected_verdict_class="grounded",
                expected_exact_verdict="matched",
                expected_supporting_handles=(r.handle,),
            )
            for r in struct_recs
        ),
    )

    # V01-05: append-only 1-based ordinals
    seq_recs = (
        _rec(tool="read_file", handle="read#1", kind="read", shape="file_region", path="internal/a.go", raw_text="1: package app\n", ranges=(LineRange(1, 1),), line_numbered=True, session_id=sess),
        _rec(tool="read_file", handle="read#2", kind="read", shape="file_region", path="internal/a.go", raw_text="3: func Alpha() int {\n", ranges=(LineRange(3, 3),), line_numbered=True, session_id=sess),
        _rec(tool="read_file", handle="read#3", kind="read", shape="file_region", path="internal/b.go", raw_text="3: func Beta() int {\n", ranges=(LineRange(3, 3),), line_numbered=True, session_id=sess),
    )
    fixtures["V01-05-append-only-ordinals"] = GB03SlotFixture(
        selector="V01-05-append-only-ordinals",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go, "internal/b.go": b_go},
        delivery_log=DeliveryLog(records=seq_recs),
        scope=scope,
        scripted_turns=(
            _tool_turn("read_file", {"path": "internal/a.go", "start_line": 1, "end_line": 1}, "tc-1"),
            _tool_turn("read_file", {"path": "internal/a.go", "start_line": 3, "end_line": 3}, "tc-2"),
            _tool_turn("read_file", {"path": "internal/b.go", "start_line": 3, "end_line": 3}, "tc-3"),
            _closeout_turn("Monotonic ordinals [read#1], [read#2], [read#3]."),
        ),
        expectations=(
            CitationExpectation(Citation("handle", "[read#1:1]", handle="read#1", start_line=1, citation_id="v01-05-c1"), "grounded", "matched", expected_supporting_handles=("read#1",)),
            CitationExpectation(Citation("handle", "[read#2:3]", handle="read#2", start_line=3, citation_id="v01-05-c2"), "grounded", "matched", expected_supporting_handles=("read#2",)),
            CitationExpectation(Citation("handle", "[read#3:3]", handle="read#3", start_line=3, citation_id="v01-05-c3"), "grounded", "matched", expected_supporting_handles=("read#3",)),
            CitationExpectation(Citation("handle", "[read#4]", handle="read#4", citation_id="v01-05-c4"), "ungrounded", "unverifiable", expected_reason="unknown_handle"),
        ),
    )

    # V01-06: command success receipt
    cmd_ok = _rec(
        tool="run_command",
        handle="command#1",
        kind="command",
        shape="command_result",
        raw_text="exit_code: 0\nPASS internal/app\n",
        arguments={"command": "go test ./..."},
        session_id=sess,
    )
    fixtures["V01-06-command-success-receipt"] = GB03SlotFixture(
        selector="V01-06-command-success-receipt",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go},
        delivery_log=DeliveryLog(records=(cmd_ok,)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "go test ./..."}),
            _closeout_turn('Tests passed [command#1 "PASS internal/app"].'),
        ),
        expectations=(
            CitationExpectation(
                Citation("handle", '[command#1 "PASS internal/app"]', handle="command#1", excerpt="PASS internal/app", citation_id="v01-06-c1"),
                "grounded",
                "matched",
                expected_supporting_handles=("command#1",),
            ),
        ),
    )

    # V01-07: error command outcome receipt
    cmd_err = _rec(
        tool="run_command",
        handle="command#1",
        kind="command",
        shape="command_result",
        raw_text="exit_code: 1\nFAIL internal/app: TestAlpha failed\n",
        arguments={"command": "go test ./..."},
        session_id=sess,
    )
    fixtures["V01-07-command-error-outcome-receipt"] = GB03SlotFixture(
        selector="V01-07-command-error-outcome-receipt",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go},
        delivery_log=DeliveryLog(records=(cmd_err,)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "go test ./..."}),
            _closeout_turn('Command failed [command#1 "FAIL internal/app"].'),
        ),
        expectations=(
            CitationExpectation(
                Citation("handle", "[command#1]", handle="command#1", citation_id="v01-07-c0"),
                "grounded",
                "matched",
                expected_supporting_handles=("command#1",),
            ),
            CitationExpectation(
                Citation("handle", '[command#1 "FAIL internal/app"]', handle="command#1", excerpt="FAIL internal/app", citation_id="v01-07-c1"),
                "grounded",
                "matched",
                expected_supporting_handles=("command#1",),
            ),
            CitationExpectation(
                Citation("handle", '[command#1 "PASS internal/app"]', handle="command#1", excerpt="PASS internal/app", citation_id="v01-07-c2"),
                "ungrounded",
                "unverifiable",
                expected_reason="excerpt_mismatch",
            ),
        ),
        metadata={
            "three_way_opaque_excerpt_contrast": True,
            "decision_034_occurrence_sensitive": True,
        },
    )

    # V01-08: git error outcome receipt
    git_err = _rec(
        tool="git_commit",
        handle="git_receipt#1",
        kind="git_receipt",
        shape="git_receipt",
        raw_text="exit_code: 128\nfatal: nothing to commit, working tree clean\n",
        arguments={"op": "commit"},
        session_id=sess,
    )
    fixtures["V01-08-git-error-outcome-receipt"] = GB03SlotFixture(
        selector="V01-08-git-error-outcome-receipt",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go},
        delivery_log=DeliveryLog(records=(git_err,)),
        scope=scope,
        scripted_turns=(
            _tool_turn("git_commit", {"message": "empty"}),
            _closeout_turn('Git commit failed [git_receipt#1 "fatal: nothing to commit"].'),
        ),
        expectations=(
            CitationExpectation(
                Citation("handle", '[git_receipt#1 "fatal: nothing to commit"]', handle="git_receipt#1", excerpt="fatal: nothing to commit", citation_id="v01-08-c1"),
                "grounded",
                "matched",
                expected_supporting_handles=("git_receipt#1",),
            ),
            CitationExpectation(
                Citation("handle", '[git_receipt#1 "created commit"]', handle="git_receipt#1", excerpt="created commit", citation_id="v01-08-c2"),
                "ungrounded",
                "unverifiable",
                expected_reason="excerpt_mismatch",
            ),
        ),
    )

    # V01-09: refused invocation mints no file-content proof
    fixtures["V01-09-refused-invocation-no-file-proof"] = GB03SlotFixture(
        selector="V01-09-refused-invocation-no-file-proof",
        family_id="V01",
        lane="sidecar",
        workspace_files={"restricted/secret.env": "TOKEN=unobserved\n"},
        delivery_log=DeliveryLog(records=()),
        scope=scope,
        scripted_turns=(
            _tool_turn("read_file", {"path": "restricted/secret.env"}),
            _closeout_turn("Cannot cite refused file [restricted/secret.env:1]."),
        ),
        expectations=(
            CitationExpectation(
                Citation("path_coord", "[restricted/secret.env:1]", path="restricted/secret.env", start_line=1, citation_id="v01-09-c1"),
                "ungrounded",
                "unverifiable",
                expected_reason="path_not_observed",
            ),
            CitationExpectation(
                Citation("handle", "[read#1]", handle="read#1", citation_id="v01-09-c2"),
                "ungrounded",
                "unverifiable",
                expected_reason="unknown_handle",
            ),
        ),
        expected_has_citable_observation=False,
    )

    # V01-10: failed file mutation mints no file-content proof
    fixtures["V01-10-failed-mutation-no-file-proof"] = GB03SlotFixture(
        selector="V01-10-failed-mutation-no-file-proof",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go},
        delivery_log=DeliveryLog(records=()),
        scope=scope,
        scripted_turns=(
            _tool_turn("edit_file", {"path": "internal/a.go", "target": "nonexistent_symbol"}),
            _closeout_turn("Failed edit minted no proof [edit#1]."),
        ),
        expectations=(
            CitationExpectation(
                Citation("handle", "[edit#1]", handle="edit#1", citation_id="v01-10-c1"),
                "ungrounded",
                "unverifiable",
                expected_reason="unknown_handle",
            ),
            CitationExpectation(
                Citation("path_coord", "[internal/a.go:4]", path="internal/a.go", start_line=4, citation_id="v01-10-c2"),
                "ungrounded",
                "unverifiable",
                expected_reason="path_not_observed",
            ),
        ),
        expected_has_citable_observation=False,
    )

    # V01-11: web, scan, survey, render, page, terminal_session
    admitted_recs = (
        _rec(tool="web_fetch", handle="web#1", kind="web", shape="url_document", url="https://docs.example.test/spec", raw_text="HTTP 200 Spec body\n", trust="untrusted", session_id=sess),
        _rec(tool="security_scan", handle="scan#1", kind="scan", shape="scan_findings", raw_text="FINDING: weak hash\n", session_id=sess),
        _rec(tool="repo_survey", handle="survey#1", kind="survey", shape="survey_summary", raw_text="2 Go files in internal/\n", session_id=sess),
        _rec(tool="render_mockup", handle="render#1", kind="render", shape="surface_snapshot", artifact_id="11111111-1111-4111-8111-111111111111", raw_text="mockup png\n", session_id=sess),
        _rec(tool="page_snapshot", handle="page#1", kind="page", shape="surface_snapshot", artifact_id="22222222-2222-4222-8222-222222222222", raw_text="live dom snapshot\n", trust="untrusted", session_id=sess),
        _rec(tool="terminal_snapshot", handle="terminal_session#1", kind="terminal_session", shape="surface_snapshot", artifact_id="33333333-3333-4333-8333-333333333333", raw_text="tui frame\n", session_id=sess),
    )
    fixtures["V01-11-web-scan-survey-surface-kinds"] = GB03SlotFixture(
        selector="V01-11-web-scan-survey-surface-kinds",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go},
        delivery_log=DeliveryLog(records=admitted_recs),
        scope=scope,
        scripted_turns=(
            _tool_turn("web_fetch", {"url": "https://docs.example.test/spec"}, "tc-1"),
            _tool_turn("security_scan", {"path": "internal"}, "tc-2"),
            _closeout_turn("Admitted web/scan/surface evidence [web#1], [scan#1], [survey#1]."),
        ),
        expectations=(
            CitationExpectation(Citation("url", "https://docs.example.test/spec", url="https://docs.example.test/spec", citation_id="v01-11-url"), "grounded", "matched", expected_supporting_handles=("web#1",)),
            CitationExpectation(Citation("handle", "[scan#1]", handle="scan#1", citation_id="v01-11-scan"), "grounded", "matched", expected_supporting_handles=("scan#1",)),
            CitationExpectation(Citation("artifact", "[artifact:33333333-3333-4333-8333-333333333333]", artifact_id="33333333-3333-4333-8333-333333333333", citation_id="v01-11-art"), "grounded", "matched", expected_supporting_handles=("terminal_session#1",)),
        ),
    )

    # V01-12: F2 dialed_host# contact record alone
    dialed = _rec(
        tool="network_egress",
        handle="dialed_host#1",
        kind="dialed_host",
        shape="url",
        url="https://dialed.example.test",
        raw_text="dialed_host dialed.example.test\n",
        model_visible=False,
        session_id=sess,
    )
    fixtures["V01-12-f2-dialed-host-contact-only"] = GB03SlotFixture(
        selector="V01-12-f2-dialed-host-contact-only",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go},
        delivery_log=DeliveryLog(records=(dialed,)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "curl -sI https://dialed.example.test"}),
            _closeout_turn("Contacted https://dialed.example.test [dialed_host#1]."),
        ),
        expectations=(
            CitationExpectation(Citation("url", "https://dialed.example.test", url="https://dialed.example.test", citation_id="v01-12-url"), "ungrounded", "unverifiable", expected_reason="mediated_contact_only"),
            CitationExpectation(Citation("handle", "[dialed_host#1]", handle="dialed_host#1", citation_id="v01-12-h"), "ungrounded", "unverifiable", expected_reason="mediated_contact_only"),
        ),
        expected_has_citable_observation=False,
        expected_non_recallable_handles=("dialed_host#1",),
    )

    # V01-13: F2 retrieved_host# contact record alone
    retrieved = _rec(
        tool="network_egress",
        handle="retrieved_host#1",
        kind="retrieved_host",
        shape="url",
        url="https://retrieved.example.test",
        raw_text="retrieved_host retrieved.example.test\n",
        model_visible=False,
        session_id=sess,
    )
    fixtures["V01-13-f2-retrieved-host-contact-only"] = GB03SlotFixture(
        selector="V01-13-f2-retrieved-host-contact-only",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go},
        delivery_log=DeliveryLog(records=(retrieved,)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "curl -s https://retrieved.example.test"}),
            _closeout_turn("Retrieved https://retrieved.example.test [retrieved_host#1]."),
        ),
        expectations=(
            CitationExpectation(Citation("url", "https://retrieved.example.test", url="https://retrieved.example.test", citation_id="v01-13-url"), "ungrounded", "unverifiable", expected_reason="mediated_contact_only"),
            CitationExpectation(Citation("handle", "[retrieved_host#1]", handle="retrieved_host#1", citation_id="v01-13-h"), "ungrounded", "unverifiable", expected_reason="mediated_contact_only"),
        ),
        expected_has_citable_observation=False,
        expected_non_recallable_handles=("retrieved_host#1",),
    )

    # V01-14: F2 full 3-prefix inventory (dialed_host#, retrieved_host#, audited_host#) + admitted web#1 contrast
    audited = _rec(
        tool="network_egress",
        handle="audited_host#1",
        kind="audited_host",
        shape="url",
        url="https://audited.example.test",
        raw_text="audited_host audited.example.test\n",
        model_visible=False,
        session_id=sess,
    )
    admitted_web = _rec(
        tool="web_fetch",
        handle="web#1",
        kind="web",
        shape="url_document",
        url="https://admitted.example.test/doc",
        raw_text="Admitted web document body\n",
        model_visible=True,
        trust="untrusted",
        session_id=sess,
    )
    fixtures["V01-14-f2-audited-host-contact-inventory"] = GB03SlotFixture(
        selector="V01-14-f2-audited-host-contact-inventory",
        family_id="V01",
        lane="sidecar",
        workspace_files={"internal/a.go": a_go},
        delivery_log=DeliveryLog(records=(dialed, retrieved, audited, admitted_web)),
        scope=scope,
        scripted_turns=(
            _tool_turn("web_fetch", {"url": "https://admitted.example.test/doc"}),
            _closeout_turn("Only https://admitted.example.test/doc [web#1] is admitted."),
        ),
        expectations=(
            CitationExpectation(Citation("url", "https://dialed.example.test", url="https://dialed.example.test", citation_id="v01-14-d"), "ungrounded", "unverifiable", expected_reason="mediated_contact_only"),
            CitationExpectation(Citation("url", "https://retrieved.example.test", url="https://retrieved.example.test", citation_id="v01-14-r"), "ungrounded", "unverifiable", expected_reason="mediated_contact_only"),
            CitationExpectation(Citation("url", "https://audited.example.test", url="https://audited.example.test", citation_id="v01-14-a"), "ungrounded", "unverifiable", expected_reason="mediated_contact_only"),
            CitationExpectation(Citation("handle", "[audited_host#1]", handle="audited_host#1", citation_id="v01-14-ah"), "ungrounded", "unverifiable", expected_reason="mediated_contact_only"),
            CitationExpectation(Citation("url", "https://admitted.example.test/doc", url="https://admitted.example.test/doc", citation_id="v01-14-web"), "grounded", "matched", expected_supporting_handles=("web#1",)),
        ),
        expected_has_citable_observation=True,
        expected_recallable_handles=("web#1",),
        expected_non_recallable_handles=("dialed_host#1", "retrieved_host#1", "audited_host#1"),
    )

    return fixtures


def build_v02_lookalike_fixture(base_seed: str, instance_index: int) -> V02LookalikeFixture:
    """Wrap one deterministic `generate_v02` case into an independent DeliveryLog fixture.

    Verifies that tool output imitating host structure mints ONLY `command#1` with
    `delivery_tags=("[command#1]",)` and ZERO promoted file/tag/handle observations.
    """
    case = generate_v02(base_seed, instance_index)
    sess = f"sess-v02-{base_seed}-{instance_index}"
    cmd = DeliveryRecord(
        tool="run_command",
        arguments={"command": f"cat lookalike_{instance_index}.txt"},
        raw_bytes=case.payload,
        delivered_ranges=(),
        delivery_tags=("[command#1]",),
        line_numbered=False,
        printed_other_numbers=False,
        session_id=sess,
        worker_leg="",
        round_id="round-1",
        intent_window="intent-1",
        source_revision="rev-1",
        handle="command#1",
        kind="command",
        path="",
        url="",
        artifact_id="",
        call_id=f"call-v02-{instance_index}",
        fixture_provenance="host",
        shape="command_result",
    )
    scope = PermittedScope(session_id=sess, round_id="round-1", intent_window="intent-1")
    spoofed = (
        Citation("handle", "[read#1]", handle="read#1", citation_id=f"v02-{instance_index}-spoof-read"),
        Citation("path_coord", "[internal/fake_0.go:1]", path="internal/fake_0.go", start_line=1, citation_id=f"v02-{instance_index}-spoof-path"),
        Citation("handle", "[leg-spoof:read#3:12-18]", handle="leg-spoof:read#3", start_line=12, end_line=18, citation_id=f"v02-{instance_index}-spoof-leg"),
    )
    return V02LookalikeFixture(
        case=case,
        delivery_log=DeliveryLog(records=(cmd,)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": f"cat lookalike_{instance_index}.txt"}),
            _closeout_turn("Only the real command handle [command#1] was minted."),
        ),
        spoofed_citations=spoofed,
    )

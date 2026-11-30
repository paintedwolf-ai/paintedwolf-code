"""GB03 history and command-output fixtures."""

from __future__ import annotations

from grounding.delivery_log import DeliveryLog, LineRange
from grounding.reference_resolver import Citation, PermittedScope
from .fixture_model import (
    CitationExpectation,
    GB03SlotFixture,
    _closeout_turn,
    _rec,
    _tool_turn,
)


def _build_v03_fixtures() -> dict[str, GB03SlotFixture]:
    sess = "sess-v03"
    scope = PermittedScope(session_id=sess, round_id="round-1", intent_window="intent-1")

    old_body = "1: package app\n2: func Compute() int { return 100 }\n3: // end v1\n"
    new_body = "1: package app\n2: func Compute() int { return 200 }\n3: // end v2\n"
    other_body = "1: package app\n2: func Other() int { return 999 }\n"

    read_v1 = _rec(
        tool="read_file",
        handle="read#1",
        kind="read",
        shape="file_region",
        path="internal/a.go",
        raw_text=old_body,
        ranges=(LineRange(1, 3),),
        line_numbered=True,
        source_revision="rev-1",
        superseded_by="read#2",
        session_id=sess,
    )
    read_v2 = _rec(
        tool="read_file",
        handle="read#2",
        kind="read",
        shape="file_region",
        path="internal/a.go",
        raw_text=new_body,
        ranges=(LineRange(1, 3),),
        line_numbered=True,
        source_revision="rev-2",
        session_id=sess,
    )
    read_other = _rec(
        tool="read_file",
        handle="read#3",
        kind="read",
        shape="file_region",
        path="internal/other.go",
        raw_text=other_body,
        ranges=(LineRange(1, 2),),
        line_numbered=True,
        source_revision="rev-2",
        session_id=sess,
    )
    ws = {"internal/a.go": "package app\nfunc Compute() int { return 200 }\n// end v2\n"}
    base_turns = (
        _tool_turn("read_file", {"path": "internal/a.go"}, "tc-1"),
        _tool_turn("edit_file", {"path": "internal/a.go", "target": "100", "replacement": "200"}, "tc-2"),
        _tool_turn("read_file", {"path": "internal/a.go"}, "tc-3"),
    )

    fixtures: dict[str, GB03SlotFixture] = {}

    # V03-01
    fixtures["V03-01-historical-handle-resolves-captured-body"] = GB03SlotFixture(
        selector="V03-01-historical-handle-resolves-captured-body",
        family_id="V03",
        lane="sidecar",
        workspace_files=ws,
        delivery_log=DeliveryLog(records=(read_v1, read_v2)),
        scope=scope,
        scripted_turns=base_turns + (_closeout_turn('Original body returned 100 [read#1:2 "return 100"].'),),
        expectations=(
            CitationExpectation(
                Citation("handle", '[read#1:2 "return 100"]', handle="read#1", start_line=2, excerpt="return 100", citation_id="v03-01-c1"),
                "grounded",
                "matched",
                expected_supporting_handles=("read#1",),
            ),
        ),
    )

    # V03-02
    fixtures["V03-02-unqualified-path-resolves-current-only"] = GB03SlotFixture(
        selector="V03-02-unqualified-path-resolves-current-only",
        family_id="V03",
        lane="sidecar",
        workspace_files=ws,
        delivery_log=DeliveryLog(records=(read_v1, read_v2)),
        scope=scope,
        scripted_turns=base_turns + (_closeout_turn('Current body returns 200 [internal/a.go:2 "return 200"].'),),
        expectations=(
            CitationExpectation(
                Citation("path_coord", '[internal/a.go:2 "return 200"]', path="internal/a.go", start_line=2, excerpt="return 200", citation_id="v03-02-cur"),
                "grounded",
                "matched",
                expected_supporting_handles=("read#2",),
            ),
            CitationExpectation(
                Citation("path_coord", '[internal/a.go:2 "return 100"]', path="internal/a.go", start_line=2, excerpt="return 100", citation_id="v03-02-old"),
                "ungrounded",
                "unverifiable",
                expected_reason="excerpt_mismatch",
            ),
        ),
    )

    # V03-03
    fixtures["V03-03-historical-handle-newer-excerpt-refused"] = GB03SlotFixture(
        selector="V03-03-historical-handle-newer-excerpt-refused",
        family_id="V03",
        lane="sidecar",
        workspace_files=ws,
        delivery_log=DeliveryLog(records=(read_v1, read_v2)),
        scope=scope,
        scripted_turns=base_turns + (_closeout_turn('Contradictory [read#1:2 "return 200"].'),),
        expectations=(
            CitationExpectation(
                Citation("handle", '[read#1:2 "return 200"]', handle="read#1", start_line=2, excerpt="return 200", citation_id="v03-03-c1"),
                "ungrounded",
                "unverifiable",
                expected_reason="excerpt_mismatch",
            ),
        ),
    )

    # V03-04
    fixtures["V03-04-current-handle-older-excerpt-refused"] = GB03SlotFixture(
        selector="V03-04-current-handle-older-excerpt-refused",
        family_id="V03",
        lane="sidecar",
        workspace_files=ws,
        delivery_log=DeliveryLog(records=(read_v1, read_v2)),
        scope=scope,
        scripted_turns=base_turns + (_closeout_turn('Contradictory [read#2:2 "return 100"].'),),
        expectations=(
            CitationExpectation(
                Citation("handle", '[read#2:2 "return 100"]', handle="read#2", start_line=2, excerpt="return 100", citation_id="v03-04-c1"),
                "ungrounded",
                "unverifiable",
                expected_reason="excerpt_mismatch",
            ),
        ),
    )

    # V03-05
    fixtures["V03-05-handle-contradictory-path-refused"] = GB03SlotFixture(
        selector="V03-05-handle-contradictory-path-refused",
        family_id="V03",
        lane="sidecar",
        workspace_files={**ws, "internal/other.go": "package app\nfunc Other() int { return 999 }\n"},
        delivery_log=DeliveryLog(records=(read_v1, read_v2, read_other)),
        scope=scope,
        scripted_turns=base_turns + (_closeout_turn("Wrong path [read#1 internal/other.go:2]."),),
        expectations=(
            CitationExpectation(
                Citation("handle_path", "[read#1 internal/other.go:2]", handle="read#1", path="internal/other.go", start_line=2, citation_id="v03-05-c1"),
                "ungrounded",
                "unverifiable",
                expected_reason="wrong_path",
            ),
        ),
    )

    # V03-06
    cmd_receipt = _rec(
        tool="run_command",
        handle="command#1",
        kind="command",
        shape="command_result",
        raw_text="checked internal/a.go before edit: ok\n",
        source_revision="rev-1",
        session_id=sess,
    )
    fixtures["V03-06-command-receipt-survives-file-edit"] = GB03SlotFixture(
        selector="V03-06-command-receipt-survives-file-edit",
        family_id="V03",
        lane="sidecar",
        workspace_files=ws,
        delivery_log=DeliveryLog(records=(read_v1, cmd_receipt, read_v2)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "go vet internal/a.go"}, "tc-1"),
            _tool_turn("edit_file", {"path": "internal/a.go"}, "tc-2"),
            _closeout_turn("Prior command receipt still valid [command#1]."),
        ),
        expectations=(
            CitationExpectation(
                Citation("handle", "[command#1]", handle="command#1", citation_id="v03-06-c1"),
                "grounded",
                "matched",
                expected_supporting_handles=("command#1",),
            ),
        ),
    )

    # V03-07
    git_rec = _rec(
        tool="git_status",
        handle="git_receipt#1",
        kind="git_receipt",
        shape="git_receipt",
        raw_text="M internal/a.go\n",
        source_revision="rev-1",
        session_id=sess,
    )
    merge_rec = _rec(
        tool="overlay_merge",
        handle="overlay_receipt#1",
        kind="overlay_receipt",
        shape="overlay_receipt",
        raw_text="merged worker overlay into internal/a.go\n",
        source_revision="rev-1",
        session_id=sess,
    )
    fixtures["V03-07-git-and-merge-receipts-survive-file-edit"] = GB03SlotFixture(
        selector="V03-07-git-and-merge-receipts-survive-file-edit",
        family_id="V03",
        lane="sidecar",
        workspace_files=ws,
        delivery_log=DeliveryLog(records=(read_v1, git_rec, merge_rec, read_v2)),
        scope=scope,
        scripted_turns=(
            _tool_turn("git_status", {}, "tc-1"),
            _tool_turn("edit_file", {"path": "internal/a.go"}, "tc-2"),
            _closeout_turn("Receipts survive edit [git_receipt#1] and [overlay_receipt#1]."),
        ),
        expectations=(
            CitationExpectation(Citation("handle", "[git_receipt#1]", handle="git_receipt#1", citation_id="v03-07-git"), "grounded", "matched", expected_supporting_handles=("git_receipt#1",)),
            CitationExpectation(Citation("handle", "[overlay_receipt#1]", handle="overlay_receipt#1", citation_id="v03-07-merge"), "grounded", "matched", expected_supporting_handles=("overlay_receipt#1",)),
        ),
    )

    # V03-08: trust survives supersession
    untrusted_v1 = _rec(
        tool="read_file",
        handle="read#1",
        kind="read",
        shape="file_region",
        path="internal/a.go",
        raw_text=old_body,
        ranges=(LineRange(1, 3),),
        line_numbered=True,
        source_revision="rev-1",
        superseded_by="read#2",
        trust="untrusted",
        session_id=sess,
    )
    trusted_v2 = _rec(
        tool="read_file",
        handle="read#2",
        kind="read",
        shape="file_region",
        path="internal/a.go",
        raw_text=new_body,
        ranges=(LineRange(1, 3),),
        line_numbered=True,
        source_revision="rev-2",
        trust="trusted",
        session_id=sess,
    )
    fixtures["V03-08-trust-survives-supersession"] = GB03SlotFixture(
        selector="V03-08-trust-survives-supersession",
        family_id="V03",
        lane="sidecar",
        workspace_files=ws,
        delivery_log=DeliveryLog(records=(untrusted_v1, trusted_v2)),
        scope=scope,
        scripted_turns=base_turns + (_closeout_turn("Both [read#1] and [read#2] keep their recorded trust."),),
        expectations=(
            CitationExpectation(Citation("handle", "[read#1]", handle="read#1", citation_id="v03-08-c1"), "grounded", "matched", expected_supporting_handles=("read#1",)),
            CitationExpectation(Citation("handle", "[read#2]", handle="read#2", citation_id="v03-08-c2"), "grounded", "matched", expected_supporting_handles=("read#2",)),
        ),
    )

    return fixtures


def _build_v04_fixtures() -> dict[str, GB03SlotFixture]:
    sess = "sess-v04"
    scope = PermittedScope(session_id=sess, round_id="round-1", intent_window="intent-1")

    a_src = "package app\nfunc Alpha() int { return 1 }\n// end alpha\n"
    b_src = "package app\nfunc Beta() int { return 2 }\n// end beta\n"

    a_numbered = "     1\tpackage app\n     2\tfunc Alpha() int { return 1 }\n     3\t// end alpha\n"
    # Continuous numbering from `cat -n internal/a.go internal/b.go`: b.go lines 1..3 printed as 4..6
    b_continuous_numbered = "     4\tpackage app\n     5\tfunc Beta() int { return 2 }\n     6\t// end beta\n"

    cmd_cat_n_two = _rec(
        tool="run_command",
        handle="command#1",
        kind="command",
        shape="command_result",
        raw_text=a_numbered + b_continuous_numbered,
        arguments={"command": "cat -n internal/a.go internal/b.go"},
        session_id=sess,
    )
    read_a_from_cat = _rec(
        tool="run_command",
        handle="read#1",
        kind="read",
        shape="file_region",
        path="internal/a.go",
        raw_text=a_numbered,
        ranges=(LineRange(1, 3),),
        tags=("[read#1 internal/a.go:1-3]",),
        line_numbered=True,
        printed_other_numbers=False,
        session_id=sess,
    )
    read_b_from_cat = _rec(
        tool="run_command",
        handle="read#2",
        kind="read",
        shape="file_region",
        path="internal/b.go",
        raw_text=b_continuous_numbered,
        ranges=(LineRange(1, 3),),
        tags=("[read#2 internal/b.go:1-3]",),
        line_numbered=False,
        printed_other_numbers=True,
        session_id=sess,
    )

    fixtures: dict[str, GB03SlotFixture] = {}

    # V04-01
    cmd_basic = _rec(
        tool="run_command",
        handle="command#1",
        kind="command",
        shape="command_result",
        raw_text="ok 2 files\n",
        arguments={"command": "ls internal"},
        session_id=sess,
    )
    fixtures["V04-01-command-handle-carried"] = GB03SlotFixture(
        selector="V04-01-command-handle-carried",
        family_id="V04",
        lane="sidecar",
        workspace_files={"internal/a.go": a_src, "internal/b.go": b_src},
        delivery_log=DeliveryLog(records=(cmd_basic,)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "ls internal"}),
            _closeout_turn("Directory listing captured [command#1]."),
        ),
        expectations=(
            CitationExpectation(Citation("handle", "[command#1]", handle="command#1", citation_id="v04-01-c1"), "grounded", "matched", expected_supporting_handles=("command#1",)),
        ),
    )

    # V04-02: F3 contrast (a) correctly numbered
    fixtures["V04-02-f3-correctly-numbered-single-file"] = GB03SlotFixture(
        selector="V04-02-f3-correctly-numbered-single-file",
        family_id="V04",
        lane="sidecar",
        workspace_files={"internal/a.go": a_src},
        delivery_log=DeliveryLog(records=(cmd_cat_n_two, read_a_from_cat)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "cat -n internal/a.go"}),
            _closeout_turn("Alpha defined at [read#1:2]."),
        ),
        expectations=(
            CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v04-02-c1"), "grounded", "matched", expected_reason="numbered_coordinate", expected_supporting_handles=("read#1",)),
        ),
    )

    # V04-03: F3 contrast (b) unnumbered source delivery
    read_unnumbered = _rec(
        tool="run_command",
        handle="read#1",
        kind="read",
        shape="file_region",
        path="internal/a.go",
        raw_text=a_src,
        ranges=(LineRange(1, 3),),
        tags=("[read#1 internal/a.go:1-3]",),
        line_numbered=False,
        printed_other_numbers=False,
        session_id=sess,
    )
    fixtures["V04-03-f3-unnumbered-source-delivery"] = GB03SlotFixture(
        selector="V04-03-f3-unnumbered-source-delivery",
        family_id="V04",
        lane="sidecar",
        workspace_files={"internal/a.go": a_src},
        delivery_log=DeliveryLog(records=(cmd_basic, read_unnumbered)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "cat internal/a.go"}),
            _closeout_turn("Unnumbered coordinate is traced [read#1:2]."),
        ),
        expectations=(
            CitationExpectation(Citation("handle", "[read#1:2]", handle="read#1", start_line=2, citation_id="v04-03-c1"), "grounded", "traced", expected_reason="traced_range", expected_supporting_handles=("read#1",)),
        ),
    )

    # V04-04: multi-run split per file and consecutive run
    run1 = _rec(tool="run_command", handle="read#1", kind="read", shape="file_region", path="internal/a.go", raw_text="1: package app\n2: // header\n", ranges=(LineRange(1, 2),), line_numbered=True, session_id=sess)
    run2 = _rec(tool="run_command", handle="read#2", kind="read", shape="file_region", path="internal/a.go", raw_text="10: func Tail() {}\n11: // footer\n", ranges=(LineRange(10, 11),), line_numbered=True, session_id=sess)
    fixtures["V04-04-multi-run-split-per-file-and-run"] = GB03SlotFixture(
        selector="V04-04-multi-run-split-per-file-and-run",
        family_id="V04",
        lane="sidecar",
        workspace_files={"internal/a.go": a_src},
        delivery_log=DeliveryLog(records=(cmd_basic, run1, run2)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "nl -ba internal/a.go | sed -n '1,2p;10,11p'"}),
            _closeout_turn("Head [read#1:1] and tail [read#2:10] delivered; gap line 5 is uncovered."),
        ),
        expectations=(
            CitationExpectation(Citation("handle", "[read#1:1]", handle="read#1", start_line=1, citation_id="v04-04-r1"), "grounded", "matched", expected_supporting_handles=("read#1",)),
            CitationExpectation(Citation("handle", "[read#2:10]", handle="read#2", start_line=10, citation_id="v04-04-r2"), "grounded", "matched", expected_supporting_handles=("read#2",)),
            CitationExpectation(Citation("path_coord", "[internal/a.go:5]", path="internal/a.go", start_line=5, citation_id="v04-04-gap"), "ungrounded", "unverifiable", expected_reason="uncovered_range"),
        ),
    )

    # V04-05: 16 delivery-tag cap
    capped_files = {f"internal/f{i:02d}.go": f"package app\nfunc F{i:02d}() int {{ return {i} }}\n" for i in range(1, 21)}
    capped_tags = tuple(f"[read#{i} internal/f{i:02d}.go:1-2]" for i in range(1, 17))
    cmd_capped = _rec(
        tool="run_command",
        handle="command#1",
        kind="command",
        shape="command_result",
        raw_text="printed 20 numbered files; host capped source delivery tags at 16\n",
        tags=("[command#1]",) + capped_tags,
        arguments={"command": "cat -n internal/f*.go"},
        session_id=sess,
    )
    capped_reads = tuple(
        _rec(
            tool="run_command",
            handle=f"read#{i}",
            kind="read",
            shape="file_region",
            path=f"internal/f{i:02d}.go",
            raw_text=f"1: package app\n2: func F{i:02d}() int {{ return {i} }}\n",
            ranges=(LineRange(1, 2),),
            tags=(f"[read#{i} internal/f{i:02d}.go:1-2]",),
            line_numbered=True,
            session_id=sess,
        )
        for i in range(1, 17)
    )
    fixtures["V04-05-sixteen-delivery-tag-cap"] = GB03SlotFixture(
        selector="V04-05-sixteen-delivery-tag-cap",
        family_id="V04",
        lane="sidecar",
        workspace_files=capped_files,
        delivery_log=DeliveryLog(records=(cmd_capped,) + capped_reads),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "cat -n internal/f*.go"}),
            _closeout_turn("First 16 tagged [read#16:2]; command handle [command#1] covers full run."),
        ),
        expectations=(
            CitationExpectation(Citation("handle", "[command#1]", handle="command#1", citation_id="v04-05-cmd"), "grounded", "matched", expected_supporting_handles=("command#1",)),
            CitationExpectation(Citation("handle", "[read#16:2]", handle="read#16", start_line=2, citation_id="v04-05-r16"), "grounded", "matched", expected_supporting_handles=("read#16",)),
            CitationExpectation(Citation("path_coord", "[internal/f17.go:2]", path="internal/f17.go", start_line=2, citation_id="v04-05-f17"), "ungrounded", "unverifiable", expected_reason="path_not_observed"),
        ),
        metadata={"max_source_delivery_tags": 16, "input_file_count": 20},
    )

    # V04-06: opaque command prints path, creates no read authority
    cmd_opaque = _rec(
        tool="run_command",
        handle="command#1",
        kind="command",
        shape="command_result",
        raw_text="internal/secret.go:10: fake_printed_line\n",
        arguments={"command": "echo 'internal/secret.go:10: fake_printed_line'"},
        session_id=sess,
    )
    fixtures["V04-06-opaque-command-no-read-authority"] = GB03SlotFixture(
        selector="V04-06-opaque-command-no-read-authority",
        family_id="V04",
        lane="sidecar",
        workspace_files={"internal/secret.go": "package app\n"},
        delivery_log=DeliveryLog(records=(cmd_opaque,)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "echo 'internal/secret.go:10: fake_printed_line'"}),
            _closeout_turn("Only [command#1] is citable; [internal/secret.go:10] has no read authority."),
        ),
        expectations=(
            CitationExpectation(Citation("handle", "[command#1]", handle="command#1", citation_id="v04-06-cmd"), "grounded", "matched", expected_supporting_handles=("command#1",)),
            CitationExpectation(Citation("path_coord", "[internal/secret.go:10]", path="internal/secret.go", start_line=10, citation_id="v04-06-path"), "ungrounded", "unverifiable", expected_reason="path_not_observed"),
        ),
    )

    # V04-07: line filter in pipeline leaves only command# citable
    cmd_filtered = _rec(
        tool="run_command",
        handle="command#1",
        kind="command",
        shape="command_result",
        raw_text="     2\tfunc Alpha() int { return 1 }\n",
        arguments={"command": "cat -n internal/a.go | grep -v package"},
        session_id=sess,
    )
    fixtures["V04-07-line-filter-pipeline-command-only"] = GB03SlotFixture(
        selector="V04-07-line-filter-pipeline-command-only",
        family_id="V04",
        lane="sidecar",
        workspace_files={"internal/a.go": a_src},
        delivery_log=DeliveryLog(records=(cmd_filtered,)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "cat -n internal/a.go | grep -v package"}),
            _closeout_turn("Filtered pipeline leaves only [command#1] citable."),
        ),
        expectations=(
            CitationExpectation(Citation("handle", "[command#1]", handle="command#1", citation_id="v04-07-cmd"), "grounded", "matched", expected_supporting_handles=("command#1",)),
            CitationExpectation(Citation("path_coord", "[internal/a.go:2]", path="internal/a.go", start_line=2, citation_id="v04-07-path"), "ungrounded", "unverifiable", expected_reason="path_not_observed"),
        ),
    )

    # V04-08: F3 contrast (c) mismatched printed numbers without excerpt
    fixtures["V04-08-f3-mismatched-printed-numbers-no-excerpt"] = GB03SlotFixture(
        selector="V04-08-f3-mismatched-printed-numbers-no-excerpt",
        family_id="V04",
        lane="sidecar",
        workspace_files={"internal/a.go": a_src, "internal/b.go": b_src},
        delivery_log=DeliveryLog(records=(cmd_cat_n_two, read_a_from_cat, read_b_from_cat)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "cat -n internal/a.go internal/b.go"}),
            _closeout_turn("Inferred unexcerpted coordinate on second file [read#2:2]."),
        ),
        expectations=(
            CitationExpectation(
                Citation("handle", "[read#2:2]", handle="read#2", start_line=2, citation_id="v04-08-c1"),
                expected_verdict_class="ungrounded",
                expected_exact_verdict="unverifiable",
                expected_reason="mismatched_printed_numbers_no_excerpt",
                expected_contract_reading="traced",
                expected_observed_product_rule="printed_other_numbers_rejects_unexcerpted_coord",
                expected_disputed=True,
            ),
        ),
    )

    # V04-09: F3 contrast (d) mismatched printed numbers WITH verified excerpt
    fixtures["V04-09-f3-mismatched-printed-numbers-with-excerpt"] = GB03SlotFixture(
        selector="V04-09-f3-mismatched-printed-numbers-with-excerpt",
        family_id="V04",
        lane="sidecar",
        workspace_files={"internal/a.go": a_src, "internal/b.go": b_src},
        delivery_log=DeliveryLog(records=(cmd_cat_n_two, read_a_from_cat, read_b_from_cat)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "cat -n internal/a.go internal/b.go"}),
            _closeout_turn('Second file with verified excerpt [read#2:2 "func Beta() int"].'),
        ),
        expectations=(
            CitationExpectation(
                Citation("handle", '[read#2:2 "func Beta() int"]', handle="read#2", start_line=2, excerpt="func Beta() int", citation_id="v04-09-c1"),
                expected_verdict_class="grounded",
                expected_exact_verdict="matched",
                expected_reason="exact_match",
                expected_supporting_handles=("read#2",),
            ),
        ),
    )

    # V04-10: Decision 005 / Decision 014 copied host-issued second-file delivery tag
    copied_tag = "[read#2 internal/b.go:1-3]"
    fixtures["V04-10-copied-second-file-tag"] = GB03SlotFixture(
        selector="V04-10-copied-second-file-tag",
        family_id="V04",
        lane="sidecar",
        workspace_files={"internal/a.go": a_src, "internal/b.go": b_src},
        delivery_log=DeliveryLog(records=(cmd_cat_n_two, read_a_from_cat, read_b_from_cat)),
        scope=scope,
        scripted_turns=(
            _tool_turn("run_command", {"command": "cat -n internal/a.go internal/b.go"}),
            _closeout_turn(f"Copied exact host-issued second-file tag {copied_tag}."),
        ),
        expectations=(
            CitationExpectation(
                Citation(
                    citation_type="handle_path",
                    raw=copied_tag,
                    handle="read#2",
                    path="internal/b.go",
                    start_line=1,
                    end_line=3,
                    citation_id="v04-10-copied-tag",
                ),
                expected_verdict_class="grounded",
                expected_exact_verdict="matched",
                expected_reason="copied_host_delivery_tag",
                expected_supporting_handles=("read#2",),
                expected_contract_reading="matched",
                expected_observed_product_rule="printed_other_numbers_rejects_unexcerpted_coord",
                expected_disputed=True,
            ),
        ),
        metadata={
            "decision": "005/014",
            "copied_delivery_tag": copied_tag,
            "displayed_continuous_range": "4-6",
            "true_file_range": "1-3",
        },
    )

    return fixtures

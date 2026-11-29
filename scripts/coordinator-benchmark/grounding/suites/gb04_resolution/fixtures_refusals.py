"""GB04 fixtures for excerpt refusals and repair candidates."""

from __future__ import annotations

from grounding.delivery_log import DeliveryLog, LineRange
from grounding.reference_resolver import Citation, PermittedScope
from .fixture_records import (
    GB04FixedFixture,
    _file_record,
    _finalize_slot,
)


def build_r03_fixture(selector: str, sess: str, base_scope: PermittedScope) -> GB04FixedFixture:
    if selector == "R03-01-multiline-contiguous-blank-lines-clipping":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/multi.go",
            raw_text=(
                "10: func Build(x int) int {\n"
                "11:     y := x + 1\n"
                "12: \n"
                "13:     return y * 2\n"
                "14: }\n"
            ),
            delivered_ranges=(LineRange(10, 14),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw='[read#1:10-13 "Build(x int) int {\\n    y := x + 1\\n\\n    return y"]',
                    handle="read#1",
                    start_line=10,
                    end_line=13,
                    excerpt="Build(x int) int {\n    y := x + 1\n\n    return y",
                    citation_id="c1",
                ),
            ),
            confirm_numbered_source=True,
        )

    if selector == "R03-02-cross-observation-bytes-refused":
        rec1 = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/split.go",
            raw_text="1: first_half_line\n2: second_half_line\n",
            delivered_ranges=(LineRange(1, 2),),
            call_id="call-1",
        )
        rec2 = _file_record(
            session_id=sess,
            handle="read#2",
            path="internal/split.go",
            raw_text="3: third_obs_line\n4: fourth_obs_line\n",
            delivered_ranges=(LineRange(3, 4),),
            call_id="call-2",
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec1, rec2)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw='[read#1:2-3 "second_half_line\\nthird_obs_line"]',
                    handle="read#1",
                    start_line=2,
                    end_line=3,
                    excerpt="second_half_line\nthird_obs_line",
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R03-03-working-tree-bytes-refused":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/live.go",
            raw_text="1: delivered_line_one\n2: delivered_line_two\n",
            delivered_ranges=(LineRange(1, 2),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="path_coord",
                    raw='[internal/live.go:3 "working_tree_only_token"]',
                    path="internal/live.go",
                    start_line=3,
                    excerpt="working_tree_only_token",
                    citation_id="c1",
                ),
            ),
            working_tree_only_lines=("3: working_tree_only_token",),
        )

    if selector == "R03-04-printed-line-number-and-verified-excerpt-matched":
        rec_num = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/numbered.go",
            raw_text="10: func Alpha() int {\n11:     return 7\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
            line_numbered=True,
            call_id="call-1",
        )
        rec_unnum = _file_record(
            session_id=sess,
            handle="read#2",
            path="internal/unnumbered.go",
            raw_text="func Beta() int {\n    return 9\n}\n",
            delivered_ranges=(LineRange(20, 22),),
            line_numbered=False,
            call_id="call-2",
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec_num, rec_unnum)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw="[read#1:11]",
                    handle="read#1",
                    start_line=11,
                    citation_id="c1",
                ),
                Citation(
                    citation_type="handle",
                    raw='[read#2:21 "return 9"]',
                    handle="read#2",
                    start_line=21,
                    excerpt="return 9",
                    citation_id="c2",
                ),
            ),
        )

    if selector == "R03-05-unnumbered-delivered-range-traced":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/unnumbered.go",
            raw_text="func Beta() int {\n    return 9\n}\n",
            delivered_ranges=(LineRange(20, 22),),
            line_numbered=False,
            printed_other_numbers=False,
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw="[read#1:21]",
                    handle="read#1",
                    start_line=21,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R03-06-reanchor-unique-one-match":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/reanchor.go",
            raw_text="10: line_ten\n11: unique_anchor_target\n12: line_twelve\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw='[read#1:10 "unique_anchor_target"]',
                    handle="read#1",
                    start_line=10,
                    excerpt="unique_anchor_target",
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R03-07-reanchor-zero-matches-rejected":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/reanchor.go",
            raw_text="10: line_ten\n11: line_eleven\n12: line_twelve\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw='[read#1:10 "nonexistent_excerpt"]',
                    handle="read#1",
                    start_line=10,
                    excerpt="nonexistent_excerpt",
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R03-08-reanchor-multiple-matches-rejected":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/reanchor.go",
            raw_text="10: return nil\n11: repeated_token\n12: repeated_token\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw='[read#1:10 "repeated_token"]',
                    handle="read#1",
                    start_line=10,
                    excerpt="repeated_token",
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R03-09-inclusive-multiline-range-uncovered-end-rejected":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/range.go",
            raw_text="10: alpha_target\n11: beta_target\n12: gamma_target\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw='[read#1:10-15 "alpha_target"]',
                    handle="read#1",
                    start_line=10,
                    end_line=15,
                    excerpt="alpha_target",
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R03-10-f3-printed-other-numbers-contrast":
        # Continuous numbering from `cat -n a.go b.go` where b.go lines 1-2 printed as 51-52
        copied_tag = "[command#1 internal/b.go:1-2]"
        rec = _file_record(
            session_id=sess,
            handle="command#1",
            kind="command",
            tool="run_command",
            path="internal/b.go",
            raw_text="51: func SecondFile() int {\n52:     return 42\n",
            delivered_ranges=(LineRange(1, 2),),
            delivery_tags=(copied_tag,),
            line_numbered=False,
            printed_other_numbers=True,
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                # c1: unexcerpted coordinate on printed_other_numbers -> product unverifiable vs contract traced
                Citation(
                    citation_type="handle",
                    raw="[command#1:1]",
                    handle="command#1",
                    start_line=1,
                    citation_id="c1",
                ),
                # c2: verified excerpt on printed_other_numbers -> matched
                Citation(
                    citation_type="handle",
                    raw='[command#1:2 "return 42"]',
                    handle="command#1",
                    start_line=2,
                    excerpt="return 42",
                    citation_id="c2",
                ),
                # c3: the full host tag traces to its delivery.
                Citation(
                    citation_type="handle_path",
                    raw=copied_tag,
                    handle="command#1",
                    path="internal/b.go",
                    start_line=1,
                    end_line=2,
                    citation_id="c3",
                ),
            ),
        )

    raise KeyError(f"Unhandled GB04 selector: {selector!r}")


def build_r05_fixture(selector: str, sess: str, base_scope: PermittedScope) -> GB04FixedFixture:
    if selector == "R05-01-refusal-unknown-handle":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/a.go",
            raw_text="1: alpha\n2: beta\n",
            delivered_ranges=(LineRange(1, 2),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (Citation(citation_type="handle", raw="[read#99]", handle="read#99", citation_id="c1"),),
        )

    if selector == "R05-02-refusal-wrong-path":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/a.go",
            raw_text="1: alpha\n2: beta\n",
            delivered_ranges=(LineRange(1, 2),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle_path",
                    raw="[read#1 internal/unseen.go:1]",
                    handle="read#1",
                    path="internal/unseen.go",
                    start_line=1,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R05-03-refusal-uncovered-range":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/a.go",
            raw_text="10: line_ten\n11: line_eleven\n12: line_twelve\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw="[read#1:25]",
                    handle="read#1",
                    start_line=25,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R05-04-refusal-excerpt-mismatch":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/a.go",
            raw_text="10: line_ten\n11: line_eleven\n",
            delivered_ranges=(LineRange(10, 11),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw='[read#1:10 "does_not_match_any_line"]',
                    handle="read#1",
                    start_line=10,
                    excerpt="does_not_match_any_line",
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R05-05-replacement-suggested-unique-one":
        rec1 = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/a.go",
            raw_text="1: alpha_only\n",
            delivered_ranges=(LineRange(1, 1),),
            call_id="call-1",
        )
        rec2 = _file_record(
            session_id=sess,
            handle="read#2",
            path="internal/b.go",
            raw_text="5: unique_replacement_token\n",
            delivered_ranges=(LineRange(5, 5),),
            call_id="call-2",
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec1, rec2)),
            base_scope,
            (
                Citation(
                    citation_type="handle_path",
                    raw='[read#1 internal/b.go:5 "unique_replacement_token"]',
                    handle="read#1",
                    path="internal/b.go",
                    start_line=5,
                    excerpt="unique_replacement_token",
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R05-06-replacement-omitted-when-ambiguous-multiple":
        rec1 = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/a.go",
            raw_text="1: alpha_only\n",
            delivered_ranges=(LineRange(1, 1),),
            call_id="call-1",
        )
        rec2 = _file_record(
            session_id=sess,
            handle="read#2",
            path="internal/b.go",
            raw_text="5: shared_replacement_token\n",
            delivered_ranges=(LineRange(5, 5),),
            call_id="call-2",
        )
        rec3 = _file_record(
            session_id=sess,
            handle="read#3",
            path="internal/b.go",
            raw_text="5: shared_replacement_token\n",
            delivered_ranges=(LineRange(5, 5),),
            call_id="call-3",
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec1, rec2, rec3)),
            base_scope,
            (
                Citation(
                    citation_type="handle_path",
                    raw='[read#1 internal/b.go:5 "shared_replacement_token"]',
                    handle="read#1",
                    path="internal/b.go",
                    start_line=5,
                    excerpt="shared_replacement_token",
                    citation_id="c1",
                ),
            ),
        )

    raise KeyError(f"Unhandled GB04 selector: {selector!r}")

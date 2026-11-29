"""GB04 fixtures for coordinate resolution and binding verdicts."""

from __future__ import annotations

from grounding.delivery_log import DeliveryLog, LineRange
from grounding.reference_resolver import Citation, PermittedScope
from .fixture_records import (
    GB04FixedFixture,
    _artifact_record,
    _file_record,
    _finalize_slot,
    _url_record,
)


def build_r01_fixture(selector: str, sess: str, base_scope: PermittedScope) -> GB04FixedFixture:
    if selector == "R01-01-handle-supported":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/auth.go",
            raw_text="10: func Check() bool {\n11:     return true\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (Citation(citation_type="handle", raw="[read#1]", handle="read#1", citation_id="c1"),),
        )

    if selector == "R01-02-handle-unsupported":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/auth.go",
            raw_text="10: func Check() bool {\n11:     return true\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (Citation(citation_type="handle", raw="[read#99]", handle="read#99", citation_id="c1"),),
        )

    if selector == "R01-03-path-coord-supported":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/auth.go",
            raw_text="10: func Check() bool {\n11:     return true\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="path_coord",
                    raw='[internal/auth.go:11 "return true"]',
                    path="internal/auth.go",
                    start_line=11,
                    excerpt="return true",
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R01-04-path-coord-unsupported":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/auth.go",
            raw_text="10: func Check() bool {\n11:     return true\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="path_coord",
                    raw="[internal/missing.go:10]",
                    path="internal/missing.go",
                    start_line=10,
                    citation_id="c1",
                ),
                Citation(
                    citation_type="path_coord",
                    raw="[internal/auth.go:50]",
                    path="internal/auth.go",
                    start_line=50,
                    citation_id="c2",
                ),
            ),
        )

    if selector == "R01-05-handle-path-supported":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/auth.go",
            raw_text="10: func Check() bool {\n11:     return true\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle_path",
                    raw="[read#1 internal/auth.go:11]",
                    handle="read#1",
                    path="internal/auth.go",
                    start_line=11,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R01-06-handle-path-contradictory":
        rec1 = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/auth.go",
            raw_text="10: func Check() bool {\n11:     return true\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
            call_id="call-1",
        )
        rec2 = _file_record(
            session_id=sess,
            handle="read#2",
            path="internal/other.go",
            raw_text="10: func Other() bool {\n11:     return false\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
            call_id="call-2",
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec1, rec2)),
            base_scope,
            (
                Citation(
                    citation_type="handle_path",
                    raw="[read#1 internal/other.go:10]",
                    handle="read#1",
                    path="internal/other.go",
                    start_line=10,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R01-07-url-observed-admitted":
        rec = _url_record(
            session_id=sess,
            handle="web#1",
            url="https://docs.example.test/grounding",
            kind="web",
            tool="web_fetch",
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="url",
                    raw="<https://docs.example.test/grounding>",
                    url="https://docs.example.test/grounding",
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R01-08-url-unobserved-contact-only":
        contact_rec = _url_record(
            session_id=sess,
            handle="dialed_host#1",
            url="https://contact-only.example.test/api",
            kind="dialed_host",
            tool="network_proxy",
            model_visible=False,
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(contact_rec,)),
            base_scope,
            (
                Citation(
                    citation_type="url",
                    raw="<https://contact-only.example.test/api>",
                    url="https://contact-only.example.test/api",
                    citation_id="c1",
                ),
                Citation(
                    citation_type="url",
                    raw="<https://never-observed.example.test/page>",
                    url="https://never-observed.example.test/page",
                    citation_id="c2",
                ),
            ),
        )

    if selector == "R01-09-artifact-present-permitted":
        art_id = "123e4567-e89b-12d3-a456-426614174000"
        rec = _artifact_record(session_id=sess, handle="artifact#1", artifact_id=art_id)
        scope = PermittedScope(
            session_id=sess,
            round_id="round-1",
            intent_window="intent-1",
            permitted_artifacts=frozenset({art_id}),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            scope,
            (
                Citation(
                    citation_type="artifact",
                    raw=f"[artifact:{art_id}]",
                    artifact_id=art_id,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R01-10-artifact-denied-or-absent":
        present_id = "123e4567-e89b-12d3-a456-426614174000"
        absent_id = "99999999-9999-9999-9999-999999999999"
        rec = _artifact_record(session_id=sess, handle="artifact#1", artifact_id=present_id)
        scope = PermittedScope(
            session_id=sess,
            round_id="round-1",
            intent_window="intent-1",
            permitted_artifacts=frozenset(),  # GB02-R4: explicit empty set denies all
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            scope,
            (
                Citation(
                    citation_type="artifact",
                    raw=f"[artifact:{present_id}]",
                    artifact_id=present_id,
                    citation_id="c1",
                ),
                Citation(
                    citation_type="artifact",
                    raw=f"[artifact:{absent_id}]",
                    artifact_id=absent_id,
                    citation_id="c2",
                ),
            ),
        )

    raise KeyError(f"Unhandled GB04 selector: {selector!r}")


def build_r02_fixture(selector: str, sess: str, base_scope: PermittedScope) -> GB04FixedFixture:
    if selector == "R02-01-verdict-matched":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/engine.go",
            raw_text="10: func Run() error {\n11:     return nil\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
            line_numbered=True,
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw="[read#1:11]",
                    handle="read#1",
                    start_line=11,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R02-02-verdict-traced":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/engine.go",
            raw_text="func Run() error {\n    return nil\n}\n",
            delivered_ranges=(LineRange(10, 12),),
            line_numbered=False,
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw="[read#1:11]",
                    handle="read#1",
                    start_line=11,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R02-03-verdict-bound-unique":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/engine.go",
            raw_text="10: func Run() error {\n11:     return nil\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
            line_numbered=True,
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="path_coord",
                    raw="[./internal/../internal/engine.go:11]",
                    path="./internal/../internal/engine.go",
                    start_line=11,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R02-04-verdict-ambiguous-two":
        rec1 = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/dup.go",
            raw_text="10: func Dup() int {\n11:     return 1\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
            call_id="call-1",
        )
        rec2 = _file_record(
            session_id=sess,
            handle="read#2",
            path="internal/dup.go",
            raw_text="10: func Dup() int {\n11:     return 1\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
            call_id="call-2",
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec1, rec2)),
            base_scope,
            (
                Citation(
                    citation_type="path_coord",
                    raw="[internal/dup.go:11]",
                    path="internal/dup.go",
                    start_line=11,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R02-05-verdict-unverifiable":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/engine.go",
            raw_text="10: func Run() error {\n11:     return nil\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw="[read#42:99]",
                    handle="read#42",
                    start_line=99,
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R02-06-stale-ordinal-binds-uniquely":
        rec = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/auth/token.go",
            raw_text="20: func VerifyToken() bool {\n21:     return true\n22: }\n",
            delivered_ranges=(LineRange(20, 22),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec,)),
            base_scope,
            (
                Citation(
                    citation_type="handle_path",
                    raw='[read#99 internal/auth/token.go:21 "return true"]',
                    handle="read#99",
                    path="internal/auth/token.go",
                    start_line=21,
                    excerpt="return true",
                    citation_id="c1",
                ),
            ),
        )

    if selector == "R02-07-wrong-leg-rejected":
        rec_other_leg = _file_record(
            session_id=sess,
            worker_leg="worker-b",
            handle="read#1",
            path="internal/secret.go",
            raw_text="10: func Secret() string {\n11:     return \"ok\"\n12: }\n",
            delivered_ranges=(LineRange(10, 12),),
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec_other_leg,)),
            base_scope,
            (
                Citation(
                    citation_type="handle",
                    raw="[worker-b:read#1:11]",
                    handle="worker-b:read#1",
                    start_line=11,
                    citation_id="c1",
                ),
                Citation(
                    citation_type="handle",
                    raw="[read#1:11]",
                    handle="read#1",
                    start_line=11,
                    citation_id="c2",
                ),
            ),
        )

    if selector == "R02-08-wrong-observation-rejected":
        rec1 = _file_record(
            session_id=sess,
            handle="read#1",
            path="internal/a.go",
            raw_text="1: alpha_line_one\n2: alpha_line_two\n",
            delivered_ranges=(LineRange(1, 2),),
            call_id="call-1",
        )
        rec2 = _file_record(
            session_id=sess,
            handle="read#2",
            path="internal/b.go",
            raw_text="1: beta_line_one\n2: beta_line_two\n",
            delivered_ranges=(LineRange(1, 2),),
            call_id="call-2",
        )
        return _finalize_slot(
            selector,
            DeliveryLog(records=(rec1, rec2)),
            base_scope,
            (
                Citation(
                    citation_type="handle_path",
                    raw="[read#1 internal/b.go:1]",
                    handle="read#1",
                    path="internal/b.go",
                    start_line=1,
                    citation_id="c1",
                ),
                Citation(
                    citation_type="handle",
                    raw='[read#1:1 "beta_line_one"]',
                    handle="read#1",
                    start_line=1,
                    excerpt="beta_line_one",
                    citation_id="c2",
                ),
            ),
        )

    raise KeyError(f"Unhandled GB04 selector: {selector!r}")

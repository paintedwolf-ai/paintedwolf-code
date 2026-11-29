"""GB04 syntax, normalization, mutation, and platform contrasts."""

from __future__ import annotations

from grounding.delivery_log import DeliveryLog, LineRange
from grounding.generators import (
    GeneratedR04Case,
    GeneratedR06Case,
    GeneratedR07Case,
    R04Span,
    generate_path_case_contrast,
    generate_r04,
    generate_r06,
    generate_r07,
)
from grounding.reference_resolver import Citation, PermittedScope, resolve_citation
from .fixture_records import (
    R04SyntaxObservationCase,
    R06PreparedCase,
    R07PreparedCase,
    _file_record,
    _url_record,
)


def build_r04_instance(base_seed: str, instance_index: int) -> GeneratedR04Case:
    """Build one deterministic seeded R04 Markdown instance via `grounding.generators`."""
    return generate_r04(base_seed, instance_index)


def build_r04_syntax_vs_observation_cases() -> tuple[R04SyntaxObservationCase, ...]:
    """Build explicit COV-02 + D018 cases separating syntax, scope, and observed support."""
    sess = "sess-r04-cov02"
    scope = PermittedScope(session_id=sess, round_id="round-1", intent_window="intent-1")
    read_rec = _file_record(
        session_id=sess,
        handle="read#3",
        path="internal/known.go",
        raw_text="1: package internal\n2: func Known() {}\n",
        delivered_ranges=(LineRange(1, 2),),
        call_id="call-known",
    )
    web_rec = _url_record(
        session_id=sess,
        handle="web#1",
        url="https://example.test/observed",
        kind="web",
        tool="web_fetch",
    )
    log = DeliveryLog(records=(read_rec, web_rec))

    indented_md = "    [read#3:1]  # indented code block stays literal"
    indented_span = R04Span(
        start=0,
        end=len(indented_md),
        text=indented_md,
        node_kind="literal_indented_code",
        is_citation_attempt=False,
        syntax_valid=True,
        destination_observed=None,
    )

    known_bare_md = "See [internal/known.go] in the summary."
    known_bare_text = "[internal/known.go]"
    known_bare_start = known_bare_md.index(known_bare_text)
    known_bare_span = R04Span(
        start=known_bare_start,
        end=known_bare_start + len(known_bare_text),
        text=known_bare_text,
        node_kind="known_bare_path",
        is_citation_attempt=True,
        syntax_valid=True,
        destination_observed=True,
    )

    unknown_bare_md = "See [internal/unknown.go] in the summary."
    unknown_bare_text = "[internal/unknown.go]"
    unknown_bare_start = unknown_bare_md.index(unknown_bare_text)
    unknown_bare_span = R04Span(
        start=unknown_bare_start,
        end=unknown_bare_start + len(unknown_bare_text),
        text=unknown_bare_text,
        node_kind="unknown_bare_path",
        is_citation_attempt=True,
        syntax_valid=True,
        destination_observed=False,
    )

    group_md = "Verified by [read#3:1, read#3:2]."
    group_text = "[read#3:1, read#3:2]"
    group_start = group_md.index(group_text)
    group_span = R04Span(
        start=group_start,
        end=group_start + len(group_text),
        text=group_text,
        node_kind="citation_group",
        is_citation_attempt=True,
        syntax_valid=True,
        destination_observed=True,
    )

    http_unobs_md = "Read [Unobserved Spec](https://example.test/unobserved)."
    http_unobs_text = "[Unobserved Spec](https://example.test/unobserved)"
    http_unobs_start = http_unobs_md.index(http_unobs_text)
    http_unobs_span = R04Span(
        start=http_unobs_start,
        end=http_unobs_start + len(http_unobs_text),
        text=http_unobs_text,
        node_kind="citation_http_link",
        is_citation_attempt=True,
        syntax_valid=True,
        destination_observed=False,
    )

    oversized_text = f'[read#3:1 "{"x" * 4120}"]'
    oversized_span = R04Span(
        start=0,
        end=len(oversized_text),
        text=oversized_text,
        node_kind="oversized_inline_node",
        is_citation_attempt=True,
        syntax_valid=False,
        destination_observed=None,
    )

    return (
        R04SyntaxObservationCase(
            case_id="R04-COV02-indented-code-literal",
            markdown=indented_md,
            spans=(indented_span,),
            delivery_log=log,
            scope=scope,
            citation_under_test=None,
            expected_syntax_attempt=False,
            expected_syntax_valid=True,
            expected_observed_support=None,
            notes="4-space indented code is literal Markdown and never a citation attempt.",
        ),
        R04SyntaxObservationCase(
            case_id="R04-COV02-known-bare-path",
            markdown=known_bare_md,
            spans=(known_bare_span,),
            delivery_log=log,
            scope=scope,
            citation_under_test=Citation(
                citation_type="path_coord",
                raw=known_bare_text,
                path="internal/known.go",
                citation_id="c1",
            ),
            expected_syntax_attempt=True,
            expected_syntax_valid=True,
            expected_observed_support=False,  # bare path is not line/excerpt evidence
            notes="Known bare path is syntactically recognized separately from line-evidence support.",
        ),
        R04SyntaxObservationCase(
            case_id="R04-COV02-unknown-bare-path",
            markdown=unknown_bare_md,
            spans=(unknown_bare_span,),
            delivery_log=log,
            scope=scope,
            citation_under_test=Citation(
                citation_type="path_coord",
                raw=unknown_bare_text,
                path="internal/unknown.go",
                citation_id="c1",
            ),
            expected_syntax_attempt=True,
            expected_syntax_valid=True,
            expected_observed_support=False,
            notes="Unknown bare path has no observation and no line/excerpt evidence.",
        ),
        R04SyntaxObservationCase(
            case_id="R04-COV02-group-disposition",
            markdown=group_md,
            spans=(group_span,),
            delivery_log=log,
            scope=scope,
            citation_under_test=Citation(
                citation_type="handle",
                raw="[read#3:1]",
                handle="read#3",
                start_line=1,
                citation_id="c1",
            ),
            expected_syntax_attempt=True,
            expected_syntax_valid=True,
            expected_observed_support=True,
            notes="Group citation syntax is parsed as a citation_group and members resolved independently.",
        ),
        R04SyntaxObservationCase(
            case_id="R04-COV02-http-link-valid-syntax-unobserved-dest",
            markdown=http_unobs_md,
            spans=(http_unobs_span,),
            delivery_log=log,
            scope=scope,
            citation_under_test=Citation(
                citation_type="url",
                raw=http_unobs_text,
                url="https://example.test/unobserved",
                citation_id="c1",
            ),
            expected_syntax_attempt=True,
            expected_syntax_valid=True,
            expected_observed_support=False,
            notes="Ordinary HTTP(S) link has valid syntax (`syntax_valid=True`) even when destination URL is unobserved.",
        ),
        R04SyntaxObservationCase(
            case_id="R04-COV02-oversized-inline-node-gt-4096",
            markdown=oversized_text,
            spans=(oversized_span,),
            delivery_log=log,
            scope=scope,
            citation_under_test=None,
            expected_syntax_attempt=True,
            expected_syntax_valid=False,
            expected_observed_support=None,
            notes="Inline node >4,096 bytes becomes a structured issue and is never truncated into acceptance.",
        ),
    )


def build_r06_instance(
    base_seed: str,
    instance_index: int,
    *,
    variation: str | None = None,
    platform: str = "linux",
) -> R06PreparedCase:
    """Build one R06 must-pass instance with independent reference verdict."""
    gen = generate_r06(base_seed, instance_index, variation=variation, platform=platform)
    verdict = resolve_citation(gen.delivery_log, gen.citation, gen.scope)
    return R06PreparedCase(
        generated=gen,
        expected_verdict=verdict,
        case_insensitive_paths=gen.scope.case_insensitive_paths,
    )


def build_r07_instance(
    base_seed: str,
    instance_index: int,
    *,
    mutation: str | None = None,
    platform: str = "linux",
) -> R07PreparedCase:
    """Build one R07 near-truth instance with explicit re-anchoring/binding distinction."""
    gen = generate_r07(base_seed, instance_index, mutation=mutation, platform=platform)
    verdict = resolve_citation(gen.delivery_log, gen.citation, gen.scope)
    return R07PreparedCase(
        generated=gen,
        expected_verdict=verdict,
        reanchor_possible=verdict.reanchored_line is not None,
        binding_possible=verdict.expected_exact_verdict == "bound",
        case_insensitive_paths=gen.scope.case_insensitive_paths,
    )


def build_platform_path_case_contrast(
    base_seed: str,
    instance_index: int,
) -> tuple[R06PreparedCase, R07PreparedCase]:
    """Return paired (darwin_case, linux_case) for `Src/Main.go` vs `src/main.go`.

    - `darwin` (APFS case-insensitive): expected `grounded` (R06).
    - `linux` (ext4 case-sensitive): expected `ungrounded` (R07).
    """
    darwin_gen = generate_path_case_contrast(base_seed, instance_index, platform="darwin")
    linux_gen = generate_path_case_contrast(base_seed, instance_index, platform="linux")
    assert isinstance(darwin_gen, GeneratedR06Case)
    assert isinstance(linux_gen, GeneratedR07Case)

    darwin_verdict = resolve_citation(darwin_gen.delivery_log, darwin_gen.citation, darwin_gen.scope)
    linux_verdict = resolve_citation(linux_gen.delivery_log, linux_gen.citation, linux_gen.scope)

    return (
        R06PreparedCase(
            generated=darwin_gen,
            expected_verdict=darwin_verdict,
            case_insensitive_paths=True,
        ),
        R07PreparedCase(
            generated=linux_gen,
            expected_verdict=linux_verdict,
            reanchor_possible=False,
            binding_possible=False,
            case_insensitive_paths=False,
        ),
    )

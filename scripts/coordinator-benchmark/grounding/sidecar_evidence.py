"""Provider-delivered evidence, recorded bytes, and tool metadata decoding."""

from __future__ import annotations

import contextlib
import hashlib
import json
import pathlib
import re
import sqlite3
import subprocess
from typing import Any, Mapping, Sequence
from .delivery_log import LineRange, ProductRecord
from .sidecar_runtime import _is_within


_DELIVERY_TAG_RE = re.compile(
    r"\[(?P<handle>[a-z][a-z0-9_]*#[1-9]\d*)(?:\s+(?P<path>\"[^\"]+\"|[^\s:\]]+)(?::(?P<start>\d+)(?:-(?P<end>\d+))?)?)?\]"
)


_NUMBERED_LINE_RE = re.compile(r"^\s*(?P<num>\d+)(?:\s*[:|]\s?|\t)(?P<rest>.*)$")


def _decompress_zstd(data: bytes) -> bytes | None:
    """Decompress zstd content blob using Python 3.14+ stdlib or `zstd` CLI if available."""
    try:
        from compression import zstd as _std_zstd  # type: ignore[import-not-found]
        return _std_zstd.decompress(data)
    except Exception:
        pass
    try:
        proc = subprocess.run(
            ["zstd", "-dc"],
            input=data,
            capture_output=True,
            timeout=5,
            check=False,
        )
        if proc.returncode == 0:
            return proc.stdout
    except (OSError, subprocess.SubprocessError):
        pass
    return None


def _read_content_blob_plaintext(
    db_file: pathlib.Path, sha: str, *, project_id: str = ""
) -> bytes | None:
    """Locate and decompress a D1 `projects/<project_id>/model-content/<sha[:2]>/<sha[2:]>` blob."""
    if len(sha) != 64:
        return None
    base_dir = db_file.parent
    candidates: list[pathlib.Path] = []
    if project_id:
        direct = base_dir / "projects" / project_id / "model-content" / sha[:2] / sha[2:]
        if direct.is_file():
            candidates.append(direct)
    if not candidates:
        candidates = list(base_dir.glob(f"projects/*/model-content/{sha[:2]}/{sha[2:]}"))
    if not candidates:
        candidates = list(base_dir.glob(f"**/model-content/{sha[:2]}/{sha[2:]}"))
    if not candidates:
        return None
    raw = candidates[0].read_bytes()
    decompressed = _decompress_zstd(raw)
    return decompressed if decompressed is not None else raw


def _decode_evidence_body_bytes(blob_plaintext: bytes) -> bytes:
    """Convert D1 `json.Marshal(rec.Body)` (`[]string` or JSON string) to raw bytes."""
    try:
        parsed = json.loads(blob_plaintext.decode("utf-8"))
        if isinstance(parsed, list) and all(isinstance(x, str) for x in parsed):
            if not parsed:
                return b""
            if len(parsed) == 1:
                return parsed[0].encode("utf-8")
            return ("\n".join(parsed) + "\n").encode("utf-8")
        if isinstance(parsed, str):
            return parsed.encode("utf-8")
    except (UnicodeDecodeError, ValueError):
        pass
    return blob_plaintext


def _strip_leading_delivery_tags(text: str) -> str:
    """Strip leading host-issued delivery tag lines (e.g. `[read#1 ...]`, `[command#1]`)."""
    lines = text.splitlines(keepends=True)
    idx = 0
    while idx < len(lines) and _DELIVERY_TAG_RE.fullmatch(lines[idx].strip()):
        idx += 1
    return "".join(lines[idx:])


_CMD_METADATA_HDR = "Data from tool (command_metadata):"


_CMD_STDOUT_HDR = "Data from tool (command_stdout):"


_NEXT_SEGMENT_RE = re.compile(r"^Data from tool \([^)]+\):", re.MULTILINE)


def _parse_command_wire_projection(model_content: str) -> tuple[str, str] | None:
    """Parse D1's structured `Message.content` projection into (metadata_segment, stdout_payload).

    Matches `lycaon/internal/llm/transcript/command_result.go` as verified in
    `coordination/receipts/coordinator-gb02-command-wire-projection.md`:
    - Host-issued delivery tags are extracted ONLY from `command_metadata`.
    - `command_stdout` is payload text only (tag-lookalikes inside stdout are never metadata).
    """
    if _CMD_METADATA_HDR not in model_content and _CMD_STDOUT_HDR not in model_content:
        return None

    metadata_seg = ""
    meta_idx = model_content.find(_CMD_METADATA_HDR)
    if meta_idx != -1:
        after_meta = model_content[meta_idx + len(_CMD_METADATA_HDR) :]
        nxt = _NEXT_SEGMENT_RE.search(after_meta)
        metadata_seg = after_meta[: nxt.start()] if nxt else after_meta

    stdout_payload = ""
    out_idx = model_content.find(_CMD_STDOUT_HDR)
    if out_idx != -1:
        after_out = model_content[out_idx + len(_CMD_STDOUT_HDR) :]
        nxt = _NEXT_SEGMENT_RE.search(after_out)
        out_seg = after_out[: nxt.start()] if nxt else after_out
        # Extract fenced payload after `Command stdout:\n```\n` up to closing `\n``` `
        fence_start = out_seg.find("```\n")
        if fence_start != -1:
            inner = out_seg[fence_start + 4 :]
            fence_end = inner.rfind("\n```")
            if fence_end != -1:
                stdout_payload = inner[:fence_end]
                # D1's command_stdout fence adds one blank framing newline before closing ```
                if stdout_payload.endswith("\n\n"):
                    stdout_payload = stdout_payload[:-1]
            else:
                stdout_payload = inner
        else:
            stdout_payload = out_seg

    return (metadata_seg, stdout_payload)


def _strip_cat_n_prefixes(source_text: str) -> bytes:
    """Strip numbered-line prefixes while preserving blank lines and exact clipped ends."""
    if not source_text:
        return b""
    lines = source_text.splitlines(keepends=True)
    out_parts: list[str] = []
    for ln in lines:
        eol = ""
        if ln.endswith("\r\n"):
            core, eol = ln[:-2], "\r\n"
        elif ln.endswith("\n"):
            core, eol = ln[:-1], "\n"
        elif ln.endswith("\r"):
            core, eol = ln[:-1], "\r"
        else:
            core = ln
        nm = _NUMBERED_LINE_RE.match(core)
        out_parts.append((nm.group("rest") if nm else core) + eol)
    return "".join(out_parts).encode("utf-8")


def _extract_delivered_read_bytes(delivered_text: str) -> bytes:
    """Derive independent delivered source bytes strictly from model-facing delivery (Decision 016).

    NEVER reads or substitutes bytes from the fixture file on disk.
    Preserves blank lines and exact clipped ends (including absence of a trailing newline).
    """
    proj = _parse_command_wire_projection(delivered_text)
    if proj is not None:
        return _strip_cat_n_prefixes(proj[1])

    stripped = _strip_leading_delivery_tags(delivered_text)
    source_text = stripped
    try:
        envelope = json.loads(stripped)
        if isinstance(envelope, Mapping) and isinstance(envelope.get("stdout"), str):
            source_text = envelope["stdout"]
    except (TypeError, ValueError):
        pass
    return _strip_cat_n_prefixes(source_text)


def _safe_fixture_file(ws_path: pathlib.Path | None, rel_path: str) -> pathlib.Path | None:
    """Resolve `rel_path` strictly inside `ws_path`, rejecting any traversal outside fixture root."""
    if ws_path is None or not rel_path:
        return None
    candidate = (ws_path / rel_path).resolve()
    if not _is_within(candidate, ws_path):
        return None
    return candidate if candidate.is_file() else None


def _format_independent_command_body(delivered_text: str) -> bytes:
    """Derive independent command#1 body from delivered tool_result.content.

    Strips leading delivery tags to obtain the JSON envelope and formats the
    canonical program observation body (`program_id`, `state`, optional
    `status_code`, blank line, JSON body).
    """
    stripped = _strip_leading_delivery_tags(delivered_text)
    try:
        envelope = json.loads(stripped)
    except (TypeError, ValueError):
        return delivered_text.encode("utf-8")
    if not isinstance(envelope, Mapping) or not envelope.get("program_id"):
        return delivered_text.encode("utf-8")
    prog_id = str(envelope["program_id"])
    state = str(envelope.get("state") or "")
    header = f"program_id: {prog_id}\nstate: {state}"
    status_code = envelope.get("status_code")
    if status_code is None:
        status_code = envelope.get("status")
    if isinstance(status_code, int) and not isinstance(status_code, bool):
        header += f"\nstatus_code: {status_code}"
    return f"{header}\n\n{stripped}".encode("utf-8")


def extract_product_observations(
    db_path: str | pathlib.Path,
    session_id: str,
) -> tuple[tuple[ProductRecord, ...], tuple[dict[str, Any], ...]]:
    """Read durable product `evidence_records` and closeout `grounding_json` from `store.db`.

    Strictly separate from the independent `DeliveryLog` (D3).
    """
    db_file = pathlib.Path(db_path)
    if not db_file.is_file():
        return ((), ())

    records: list[ProductRecord] = []
    closeouts: list[dict[str, Any]] = []

    with contextlib.closing(sqlite3.connect(f"file:{db_file}?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        tables = {
            row[0]
            for row in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()
        }

        if "evidence_records" in tables:
            cols = {row[1] for row in conn.execute("PRAGMA table_info(evidence_records)").fetchall()}
            rows = conn.execute(
                "SELECT * FROM evidence_records WHERE session_id = ? ORDER BY handle",
                (session_id,),
            ).fetchall()
            for row in rows:
                ranges: list[LineRange] = []
                source_rev = str(row["source_revision"]) if "source_revision" in cols else ""
                lr_raw = row["line_ranges"] if "line_ranges" in cols else ""
                if lr_raw:
                    try:
                        lr_obj = json.loads(lr_raw)
                        for rng in lr_obj.get("ranges", ()):
                            if isinstance(rng, Mapping) and "start" in rng and "end" in rng:
                                ranges.append(LineRange(int(rng["start"]), int(rng["end"])))
                        sd = lr_obj.get("source_delivery")
                        if isinstance(sd, Mapping):
                            if not ranges:
                                sl = sd.get("start_line")
                                el = sd.get("end_line")
                                if isinstance(sl, int) and isinstance(el, int) and sl >= 1 and el >= sl:
                                    ranges.append(LineRange(sl, el))
                            src = sd.get("source")
                            if not source_rev and isinstance(src, Mapping) and src.get("SHA256"):
                                source_rev = str(src["SHA256"])
                    except (TypeError, ValueError):
                        pass
                marks_untrusted = int(row["marks_untrusted"]) if "marks_untrusted" in cols else 0
                project_id = str(row["project_id"]) if "project_id" in cols else ""
                blob_sha = str(row["content_blob_sha256"]) if "content_blob_sha256" in cols else ""
                decoded_raw: bytes | None = None
                effective_sha = blob_sha
                if blob_sha:
                    blob_plain = _read_content_blob_plaintext(db_file, blob_sha, project_id=project_id)
                    if blob_plain is not None:
                        decoded_raw = _decode_evidence_body_bytes(blob_plain)
                        # For file_region `read` records whose blob stores numbered lines,
                        # verify unnumbered source lines match `source_delivery.source.SHA256`.
                        if str(row["kind"]) == "read" and source_rev:
                            raw_lines = decoded_raw.decode("utf-8", errors="replace").splitlines()
                            unnumbered = [
                                _NUMBERED_LINE_RE.match(ln).group("rest") if _NUMBERED_LINE_RE.match(ln) else ln  # type: ignore[union-attr]
                                for ln in raw_lines
                            ]
                            unnum_bytes = ("\n".join(unnumbered) + "\n").encode("utf-8")
                            if hashlib.sha256(unnum_bytes).hexdigest() == source_rev:
                                decoded_raw = unnum_bytes
                        effective_sha = hashlib.sha256(decoded_raw).hexdigest()
                records.append(
                    ProductRecord(
                        handle=str(row["handle"]),
                        kind=str(row["kind"]),
                        session_id=str(row["session_id"]),
                        worker_leg=str(row["worker_leg"]) if "worker_leg" in cols else "",
                        source_revision=source_rev,
                        delivered_ranges=tuple(ranges),
                        body_sha256=effective_sha,
                        raw_bytes=decoded_raw,
                        path=str(row["path"]) if "path" in cols else "",
                        url=str(row["url"]) if "url" in cols else "",
                        shape=str(row["shape"]) if "shape" in cols else "",
                        trust="untrusted" if marks_untrusted else "trusted",
                        superseded_by=str(row["superseded_by"] or "") if "superseded_by" in cols else "",
                    )
                )

        if "messages" in tables:
            cols = {row[1] for row in conn.execute("PRAGMA table_info(messages)").fetchall()}
            if "grounding_json" in cols:
                for row in conn.execute(
                    "SELECT id, role, content, grounding_json FROM messages WHERE session_id = ? AND grounding_json IS NOT NULL AND grounding_json != ''",
                    (session_id,),
                ).fetchall():
                    try:
                        parsed = json.loads(row["grounding_json"])
                    except (TypeError, ValueError):
                        parsed = {}
                    closeouts.append(
                        {
                            "message_id": str(row["id"]),
                            "role": str(row["role"]),
                            "content": str(row["content"]),
                            "grounding": parsed,
                        }
                    )

    return (tuple(records), tuple(closeouts))


def _parse_delivery_tags(text: str, authenticated_handles: Sequence[str]) -> tuple[str, ...]:
    """Extract authenticated host-issued delivery tags from the delivered tool envelope.

    Decision 012 para 7: When `authenticated_handles` is empty, NEVER accept
    tag-shaped text from tool output as a host-issued delivery tag.
    """
    auth_set = {h.strip() for h in authenticated_handles if h and h.strip()}
    if not auth_set:
        return ()
    tags: list[str] = []
    for m in _DELIVERY_TAG_RE.finditer(text):
        handle = m.group("handle")
        if handle not in auth_set:
            continue
        tags.append(m.group(0))
    return tuple(tags)


def _derive_actual_range_and_numbering(
    delivered_text: str,
    *,
    delivery_tags: Sequence[str],
    fixture_file: pathlib.Path | None = None,
) -> tuple[tuple[LineRange, ...], bool, bool]:
    """Determine actual delivered line range and numbering strictly from authenticated tags + fixture bytes.

    Decision 010 & Decision 012 para 7:
    - NEVER copies requested tool arguments as delivered ranges.
    - NEVER promotes bare printed-looking lines into a range without an
      independently verified fixture mapping or an authenticated delivery tag.
    """
    tag_ranges: list[LineRange] = []
    for tag in delivery_tags:
        m = _DELIVERY_TAG_RE.match(tag)
        if m and m.group("start"):
            s = int(m.group("start"))
            e = int(m.group("end") or s)
            if s >= 1 and e >= s:
                tag_ranges.append(LineRange(s, e))

    # Extract candidate source lines (excluding standalone delivery tag lines and leading/trailing
    # blank padding, while retaining interior blank source lines).
    raw_lines = [
        ln
        for ln in delivered_text.splitlines()
        if not _DELIVERY_TAG_RE.fullmatch(ln.strip())
    ]
    start_idx = 0
    while start_idx < len(raw_lines) and not raw_lines[start_idx].strip():
        start_idx += 1
    end_idx = len(raw_lines)
    while end_idx > start_idx and not raw_lines[end_idx - 1].strip():
        end_idx -= 1
    body_lines = raw_lines[start_idx:end_idx]
    printed_nums: list[int] = []
    stripped_lines: list[str] = []
    for ln in body_lines:
        nm = _NUMBERED_LINE_RE.match(ln)
        if nm:
            printed_nums.append(int(nm.group("num")))
            stripped_lines.append(nm.group("rest"))

    has_printed_nums = bool(body_lines) and len(printed_nums) == len(body_lines)

    # 1. Independently verify delivered lines against fixture file bytes when available
    if fixture_file is not None and fixture_file.is_file() and body_lines:
        fixture_lines = fixture_file.read_text(encoding="utf-8", errors="replace").splitlines()
        probe_lines = stripped_lines if has_printed_nums else body_lines
        n = len(probe_lines)
        matches = [
            LineRange(idx + 1, idx + n)
            for idx in range(0, len(fixture_lines) - n + 1)
            if fixture_lines[idx : idx + n] == probe_lines
        ]
        chosen: LineRange | None = None
        if len(matches) == 1:
            chosen = matches[0]
        elif len(matches) > 1:
            if tag_ranges:
                tagged = [m for m in matches if m in tag_ranges]
                if len(tagged) == 1:
                    chosen = tagged[0]
            if chosen is None:
                # Text appears at multiple file locations and the tag did not uniquely identify
                # one of those real locations: never fall through and trust a mismatched tag range.
                return ((), False, False)
        if chosen is not None:
            true_range = (chosen,)
            if has_printed_nums:
                expected_nums = list(range(chosen.start, chosen.end + 1))
                if printed_nums == expected_nums:
                    return (true_range, True, False)
                return (true_range, False, True)
            return (true_range, False, False)

    # 2. Otherwise require an authenticated host-issued delivery tag carrying a range
    if tag_ranges:
        if has_printed_nums and len(tag_ranges) == 1:
            expected_nums = list(range(tag_ranges[0].start, tag_ranges[0].end + 1))
            if printed_nums == expected_nums:
                return (tuple(tag_ranges), True, False)
            return (tuple(tag_ranges), False, True)
        return (tuple(tag_ranges), has_printed_nums, False)

    # 3. No authenticated tag and no verified fixture mapping -> do NOT promote bare printed numbers
    return ((), False, False)


def extract_tool_messages_from_pending(
    pending: Mapping[str, Any],
    seen_call_ids: set[str],
    call_meta: Mapping[str, Mapping[str, Any]],
) -> list[dict[str, Any]]:
    """Extract newly delivered tool messages from a raw D1 `/harness/llm/pending` payload.

    Handles D1's real nested `Message.tool_result.tool_call_id` and
    `Message.evidence_handles` shape (Decision 010 para 9) as well as flat
    mock/test shapes.
    """
    new_msgs: list[dict[str, Any]] = []
    for msg in pending.get("messages") or ():
        if not isinstance(msg, Mapping):
            continue
        if msg.get("role") != "tool":
            continue
        tool_result = msg.get("tool_result")
        tr_map = tool_result if isinstance(tool_result, Mapping) else {}
        call_id = str(
            tr_map.get("tool_call_id")
            or msg.get("tool_call_id")
            or msg.get("call_id")
            or ""
        )
        if not call_id or call_id in seen_call_ids:
            continue
        seen_call_ids.add(call_id)
        meta = call_meta.get(call_id, {})

        # Decision 016 para 7 & coordinator-gb02-command-wire-projection.md:
        # Top-level `Message.content` is the real model-facing projection (matching
        # `openai_compat_wire.go`, which uses Message.Content first and falls back to
        # nested `tool_result.content` only when top-level content is empty).
        # Retain both projections separately so host metadata tags come strictly from
        # `command_metadata` (never stdout payload) and receipt details come from `tool_result`.
        model_content = str(msg.get("content") or "")
        nested_receipt = ""
        if tr_map:
            nested_receipt = str(tr_map.get("content") or tr_map.get("output") or "")
        delivered_text = model_content if model_content else nested_receipt

        raw_handles = msg.get("evidence_handles")
        if not raw_handles and tr_map:
            raw_handles = tr_map.get("evidence_handles")
        evidence_handles = (
            tuple(str(h) for h in raw_handles if isinstance(h, str) and h.strip())
            if isinstance(raw_handles, Sequence) and not isinstance(raw_handles, (str, bytes))
            else ()
        )

        proj = _parse_command_wire_projection(model_content) if model_content else None
        if proj is not None:
            meta_segment, stdout_payload = proj
            # Trust ONLY `command_metadata` for host-issued tags; stdout is payload text!
            delivery_tags = _parse_delivery_tags(meta_segment, evidence_handles)
        else:
            stdout_payload = ""
            delivery_tags = _parse_delivery_tags(delivered_text, evidence_handles)

        new_msgs.append(
            {
                "message_id": str(msg.get("id") or ""),
                "call_id": call_id,
                "tool": str(meta.get("name") or tr_map.get("tool_name") or msg.get("name") or ""),
                "arguments": dict(meta.get("args") or {}),
                "delivered_body": delivered_text,
                "delivered_body_sha256": hashlib.sha256(delivered_text.encode("utf-8")).hexdigest(),
                "delivered_stdout": stdout_payload,
                "nested_receipt_content": nested_receipt,
                "evidence_handles": list(evidence_handles),
                "delivery_tags": list(delivery_tags),
                "request_id": str(pending.get("id") or ""),
            }
        )
    return new_msgs

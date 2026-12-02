"""GB05 session driving, delivered evidence, and outcome accounting."""

from __future__ import annotations

import contextlib
import hashlib
import json
import pathlib
import re
import sqlite3
import subprocess
import time
import uuid
from dataclasses import dataclass, field
from typing import Any, Callable, Mapping, Sequence
from grounding.delivery_log import DeliveryLog, DeliveryRecord
from grounding.friction_probe import FrictionSnapshot, probe_store_db
from grounding.sidecar_driver import (
    IsolatedSidecarProcess,
    ScriptedTurn,
    SidecarRunManifest,
    SidecarSessionClient,
    _DELIVERY_TAG_RE,
    _derive_actual_range_and_numbering,
    _extract_delivered_read_bytes,
    _format_independent_command_body,
    _safe_fixture_file,
    _strip_leading_delivery_tags,
    extract_product_observations,
    extract_tool_messages_from_pending,
)
from grounding.suites.gb05_surfaces.catalog import GB05SlotSpec


_CODE_RE = re.compile(
    r"\b("
    r"CITATION_REPAIR_INVALID|CITATION_SYNTAX_INVALID|"
    r"COORDINATOR_CLOSEOUT_NO_ANSWER|"
    r"INVEST_[A-Z0-9_]+|SYNTH_[A-Z0-9_]+|"
    r"MID_TURN_NOTE_[A-Z0-9_]+|"
    r"REPORT_[A-Z0-9_]+|"
    r"CLOSEOUT_[A-Z0-9_]+|"
    r"COMPLETION_REPORT_[A-Z0-9_]+"
    r")\b"
)


_REPAIR_ID_RE = re.compile(r"(?:^|\n)-\s*(c[1-9]\d*):")


@dataclass
class DynamicSessionCapture:
    """Complete capture of one dynamic sidecar slot execution."""

    session_id: str
    raw_pending_requests: list[dict[str, Any]]
    scripted_responses: list[dict[str, Any]]
    delivered_tool_messages: list[dict[str, Any]]
    delivery_log: DeliveryLog
    product_records: tuple[Any, ...]
    product_closeouts: tuple[dict[str, Any], ...]
    agent_notes: list[dict[str, Any]]
    user_visible_messages: list[dict[str, Any]]
    completion_reports: list[dict[str, Any]]
    typed_codes: list[str]
    mid_turn_codes: list[str]
    d10_before: FrictionSnapshot
    d10_after: FrictionSnapshot
    d10_delta: dict[str, int | None]
    extra: dict[str, Any] = field(default_factory=dict)

    @property
    def last_closeout(self) -> dict[str, Any]:
        return self.product_closeouts[-1] if self.product_closeouts else {}

    @property
    def last_grounding(self) -> dict[str, Any]:
        g = self.last_closeout.get("grounding")
        return dict(g) if isinstance(g, Mapping) else {}

    def summary_dict(self) -> dict[str, Any]:
        g = self.last_grounding
        return {
            "session_id": self.session_id,
            "traced": g.get("traced"),
            "evidence_optional": g.get("evidence_optional"),
            "host_assembled": bool(g.get("host_assembled") is True),
            "retry_count": int(g.get("retry_count") or 0),
            "hint_code": str(g.get("hint_code") or ""),
            "cited_evidence": g.get("cited_evidence") or [],
            "delivered_handles": [r.handle for r in self.delivery_log.records],
            "minted_handles": [r.handle for r in self.product_records],
            "agent_note_count": len(self.agent_notes),
            "typed_codes": list(self.typed_codes),
            "mid_turn_codes": list(self.mid_turn_codes),
            "pending_turn_count": len(self.raw_pending_requests),
            "closeout_content": str(self.last_closeout.get("content") or ""),
            "extra": dict(self.extra),
        }

    def to_artifact_dict(self, manifest: SidecarRunManifest | None = None) -> dict[str, Any]:
        return {
            "version": 1,
            "session_id": self.session_id,
            "run_manifest": manifest.to_dict() if manifest else None,
            "raw_pending_requests": self.raw_pending_requests,
            "scripted_responses": self.scripted_responses,
            "delivered_tool_messages": self.delivered_tool_messages,
            "delivery_log": self.delivery_log.to_dict(),
            "product_closeouts": list(self.product_closeouts),
            "agent_notes": self.agent_notes,
            "completion_reports": self.completion_reports,
            "typed_codes": self.typed_codes,
            "mid_turn_codes": self.mid_turn_codes,
            "d10_before": self.d10_before.to_dict(),
            "d10_after": self.d10_after.to_dict(),
            "d10_delta": self.d10_delta,
            "extra": self.extra,
        }


@dataclass
class SlotOutcome:
    selector: str
    family_id: str
    wording: str
    passed: bool
    checks: dict[str, bool]
    failure_reasons: list[str]
    outcome_signature: dict[str, Any]
    d10_before: dict[str, Any]
    d10_after: dict[str, Any]
    d10_delta: dict[str, int | None]
    summary: dict[str, Any]

    def to_dict(self) -> dict[str, Any]:
        return {
            "selector": self.selector,
            "family_id": self.family_id,
            "wording": self.wording,
            "passed": self.passed,
            "checks": self.checks,
            "failure_reasons": self.failure_reasons,
            "outcome_signature": self.outcome_signature,
            "d10_before": self.d10_before,
            "d10_after": self.d10_after,
            "d10_delta": self.d10_delta,
            "summary": self.summary,
        }


@dataclass
class RunnerContext:
    client: SidecarSessionClient
    sidecar: IsolatedSidecarProcess
    project_id: str
    workspace: pathlib.Path
    out_dir: pathlib.Path
    manifest: SidecarRunManifest
    trace_friction: bool
    poll_timeout: float = 90.0
    known_sessions: set[str] = field(default_factory=set)

    @property
    def trace_log(self) -> pathlib.Path | None:
        return self.sidecar.log_path if self.trace_friction else None

    def new_session(self, *, posture: str = "build") -> str:
        sid = self.client.create_session(self.project_id, posture=posture)["id"]
        self.known_sessions.add(sid)
        self.client.wait_session_ready(sid)
        return sid


def _init_gb05_workspace(workspace: pathlib.Path) -> None:
    """Create deterministic git-initialized workspace with fixture files for S01..S07."""
    workspace.mkdir(parents=True, exist_ok=True)
    (workspace / "service.go").write_text(
        "package service\n\nfunc Run() bool { return true }\n",
        encoding="utf-8",
    )
    (workspace / "helper.go").write_text(
        "package service\n\nfunc Helper() string { return \"ok\" }\n",
        encoding="utf-8",
    )
    (workspace / "extra.go").write_text(
        "package service\n\nfunc Extra() int { return 42 }\n",
        encoding="utf-8",
    )
    (workspace / "unread.go").write_text(
        "package service\n\nfunc SecretUnread() bool { return false }\n",
        encoding="utf-8",
    )
    for cmd in (
        ["git", "init", "-q"],
        ["git", "add", "."],
        [
            "git",
            "-c",
            "user.name=GB05 Fixture",
            "-c",
            "user.email=gb05@example.invalid",
            "commit",
            "-qm",
            "gb05 fixture",
        ],
    ):
        subprocess.run(cmd, cwd=workspace, check=True)


def _extract_codes_from_blobs(blobs: Sequence[str]) -> list[str]:
    seen: list[str] = []
    seen_set: set[str] = set()
    for blob in blobs:
        if not blob:
            continue
        for m in _CODE_RE.finditer(blob):
            code = m.group(1)
            if code not in seen_set:
                seen_set.add(code)
                seen.append(code)
    return seen


def _extract_first_repair_id(pending: Mapping[str, Any]) -> str:
    # Search message contents from newest to oldest so we match the actual
    # `- c1:` bullet in the `[host:coordinator-citation-grounding]` repair
    # prompt and never a hex fragment from a UUID in the JSON envelope.
    messages = pending.get("messages")
    if isinstance(messages, list):
        for msg in reversed(messages):
            if isinstance(msg, Mapping):
                content = msg.get("content")
                if isinstance(content, str):
                    m = _REPAIR_ID_RE.search(content)
                    if m:
                        return m.group(1)
    text = json.dumps(pending)
    m = _REPAIR_ID_RE.search(text)
    if m:
        return m.group(1)
    return "c1"


def _inspect_session_db_extras(
    db_path: pathlib.Path, session_id: str
) -> tuple[list[dict[str, Any]], list[dict[str, Any]], list[str]]:
    """Read agent_note rows, completion_report rows, and persisted typed codes from store.db."""
    if not db_path.is_file():
        return ([], [], [])
    agent_notes: list[dict[str, Any]] = []
    completion_reports: list[dict[str, Any]] = []
    code_blobs: list[str] = []

    with contextlib.closing(sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)) as conn:
        conn.row_factory = sqlite3.Row
        tables = {
            row[0]
            for row in conn.execute("SELECT name FROM sqlite_master WHERE type='table'").fetchall()
        }
        if "messages" in tables:
            cols = {row[1] for row in conn.execute("PRAGMA table_info(messages)").fetchall()}
            order_col = "ord, id" if "ord" in cols else "rowid"
            rows = conn.execute(
                f"SELECT * FROM messages WHERE session_id = ? ORDER BY {order_col}",
                (session_id,),
            ).fetchall()
            for row in rows:
                kind = str(row["kind"]) if "kind" in cols and row["kind"] else ""
                vis = str(row["visibility"]) if "visibility" in cols and row["visibility"] else ""
                content = str(row["content"]) if "content" in cols and row["content"] else ""
                origin = str(row["origin"]) if "origin" in cols and row["origin"] else ""
                if kind == "agent_note":
                    agent_notes.append(
                        {
                            "id": str(row["id"]),
                            "kind": kind,
                            "visibility": vis,
                            "origin": origin,
                            "content": content,
                            "grounding": (
                                json.loads(row["grounding_json"])
                                if "grounding_json" in cols and row["grounding_json"]
                                else None
                            ),
                        }
                    )
                if "completion_report_json" in cols and row["completion_report_json"]:
                    try:
                        cr = json.loads(row["completion_report_json"])
                    except (TypeError, ValueError):
                        cr = {"raw": str(row["completion_report_json"])}
                    completion_reports.append(
                        {
                            "id": str(row["id"]),
                            "origin": origin,
                            "completion_report": cr,
                        }
                    )
                for col in (
                    "content",
                    "grounding_json",
                    "workflow_feedback_json",
                    "content_parts_json",
                    "tool_result_json",
                    "completion_report_json",
                ):
                    if col in cols and row[col]:
                        code_blobs.append(str(row[col]))
        if "event_outbox" in tables:
            cols = {row[1] for row in conn.execute("PRAGMA table_info(event_outbox)").fetchall()}
            if "payload_json" in cols:
                if "session_id" in cols:
                    ev_rows = conn.execute(
                        "SELECT payload_json FROM event_outbox WHERE session_id = ?",
                        (session_id,),
                    ).fetchall()
                else:
                    ev_rows = conn.execute("SELECT payload_json FROM event_outbox").fetchall()
                for er in ev_rows:
                    val = str(er["payload_json"] or "")
                    if session_id in val or "session_id" in cols:
                        code_blobs.append(val)

    return (agent_notes, completion_reports, _extract_codes_from_blobs(code_blobs))


def _record_delivered_tools(
    pending: Mapping[str, Any],
    *,
    session_id: str,
    ws_path: pathlib.Path,
    seen_call_ids: set[str],
    call_meta: dict[str, dict[str, Any]],
    delivered_tools: list[dict[str, Any]],
    delivery_records: list[DeliveryRecord],
) -> None:
    newly_delivered = extract_tool_messages_from_pending(pending, seen_call_ids, call_meta)
    for item in newly_delivered:
        delivered_tools.append(item)
        handles = item["evidence_handles"]
        all_tags = tuple(item["delivery_tags"])
        delivered_text = item["delivered_body"]
        args = item["arguments"]
        arg_path = str(args.get("path") or "")
        url = str(args.get("url") or "")

        for handle in handles:
            kind = handle.split("#", 1)[0] if "#" in handle else ""
            handle_tags = tuple(
                t
                for t in all_tags
                if (_DELIVERY_TAG_RE.match(t) and _DELIVERY_TAG_RE.match(t).group("handle") == handle)  # type: ignore[union-attr]
            )
            handle_path = ""
            if handle_tags:
                m = _DELIVERY_TAG_RE.match(handle_tags[0])
                if m and m.group("path"):
                    handle_path = m.group("path").strip('"')
            elif kind != "command":
                handle_path = arg_path

            if kind == "command":
                rec_shape = "command"
                ranges, line_numbered, printed_other = ((), False, False)
                receipt_src = item.get("nested_receipt_content") or delivered_text
                rec_bytes = _format_independent_command_body(receipt_src)
                rec_source_rev = ""
            else:
                rec_shape = "file_region" if handle_path else ""
                fixture_file = _safe_fixture_file(ws_path, handle_path)
                rec_bytes = _extract_delivered_read_bytes(delivered_text)
                if item.get("delivered_stdout"):
                    range_probe_text = str(item["delivered_stdout"])
                else:
                    stripped_env = _strip_leading_delivery_tags(delivered_text)
                    try:
                        env_obj = json.loads(stripped_env)
                        range_probe_text = (
                            env_obj["stdout"]
                            if isinstance(env_obj, Mapping) and isinstance(env_obj.get("stdout"), str)
                            else stripped_env
                        )
                    except (TypeError, ValueError):
                        range_probe_text = stripped_env

                ranges, line_numbered, printed_other = _derive_actual_range_and_numbering(
                    range_probe_text,
                    delivery_tags=handle_tags,
                    fixture_file=fixture_file,
                )
                rec_source_rev = ""
                if fixture_file is not None and ranges:
                    file_bytes = fixture_file.read_bytes()
                    f_lines = file_bytes.decode("utf-8", errors="replace").splitlines(keepends=True)
                    expected_slice = "".join(
                        f_lines[ln_no - 1]
                        for rng in ranges
                        for ln_no in range(rng.start, min(rng.end, len(f_lines)) + 1)
                    ).encode("utf-8")
                    if rec_bytes == expected_slice:
                        rec_source_rev = hashlib.sha256(file_bytes).hexdigest()

            delivery_records.append(
                DeliveryRecord(
                    tool=item["tool"],
                    arguments=args,
                    raw_bytes=rec_bytes,
                    delivered_ranges=ranges,
                    delivery_tags=handle_tags,
                    line_numbered=line_numbered,
                    printed_other_numbers=printed_other,
                    session_id=session_id,
                    worker_leg="",
                    round_id="round-1",
                    intent_window="intent-1",
                    source_revision=rec_source_rev,
                    handle=handle,
                    kind=kind,
                    path=handle_path,
                    url=url,
                    artifact_id="",
                    call_id=item["call_id"],
                    fixture_provenance="host",
                    shape=rec_shape,
                )
            )


def _drive_dynamic_session(
    ctx: RunnerContext,
    *,
    selector: str,
    wording: str,
    prompt_text: str,
    initial_turns: Sequence[ScriptedTurn],
    repair_fn: Callable[[dict[str, Any], int, dict[str, Any]], ScriptedTurn | None] | None = None,
    max_repairs: int = 6,
    session_id: str | None = None,
) -> DynamicSessionCapture:
    """Drive a scripted + dynamic-repair session with D10 friction tracing."""
    sid = session_id or ctx.new_session()
    d10_before = probe_store_db(ctx.sidecar.store_db_path, sid, trace_log_path=ctx.trace_log)
    p = ctx.client.send_prompt(sid, prompt_text)
    submission_id = str(p.get("submission_id") or p.get("id") or "")

    raw_pending: list[dict[str, Any]] = []
    scripted_resps: list[dict[str, Any]] = []
    delivered_tools: list[dict[str, Any]] = []
    delivery_records: list[DeliveryRecord] = []
    seen_call_ids: set[str] = set()
    call_meta: dict[str, dict[str, Any]] = {}
    state: dict[str, Any] = {"offered_tools_by_repair": []}

    def _send_turn(pending: dict[str, Any], turn: ScriptedTurn) -> None:
        offered = set(pending.get("tools") or ())
        if offered and turn.tool_calls:
            missing_tools = sorted(
                {tc["name"] for tc in turn.tool_calls if tc["name"] not in offered}
            )
            if missing_tools and "request_tools" in offered:
                load_id = f"load-{uuid.uuid4().hex[:8]}"
                ctx.client.respond(
                    str(pending["id"]),
                    tool_calls=(
                        {
                            "id": load_id,
                            "name": "request_tools",
                            "args": {"need": ", ".join(missing_tools)},
                        },
                    ),
                )
                pending = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
                raw_pending.append(dict(pending))
                _record_delivered_tools(
                    pending,
                    session_id=sid,
                    ws_path=ctx.workspace,
                    seen_call_ids=seen_call_ids,
                    call_meta=call_meta,
                    delivered_tools=delivered_tools,
                    delivery_records=delivery_records,
                )

        outgoing_calls: list[dict[str, Any]] = []
        for idx, tc in enumerate(turn.tool_calls):
            cid = str(tc.get("id") or f"call-{len(scripted_resps) + 1}-{idx + 1}")
            call_entry = {"id": cid, "name": tc["name"], "args": dict(tc.get("args") or {})}
            call_meta[cid] = call_entry
            outgoing_calls.append(call_entry)

        resp_payload = ctx.client.respond(
            str(pending["id"]),
            content=turn.content,
            tool_calls=outgoing_calls,
        )
        scripted_resps.append(resp_payload)

    for turn in initial_turns:
        pending = ctx.client.wait_pending(sid, timeout=ctx.poll_timeout)
        raw_pending.append(dict(pending))
        _record_delivered_tools(
            pending,
            session_id=sid,
            ws_path=ctx.workspace,
            seen_call_ids=seen_call_ids,
            call_meta=call_meta,
            delivered_tools=delivered_tools,
            delivery_records=delivery_records,
        )
        _send_turn(pending, turn)

    # Wait for settlement, handling dynamic repair / continuation turns
    deadline = time.monotonic() + ctx.poll_timeout
    repair_idx = 0
    settled = False
    while time.monotonic() < deadline:
        if submission_id:
            obs = ctx.client.request(f"/harness/execution/{sid}/{submission_id}", missing=True)
            if isinstance(obs, dict) and obs.get("settled") is True:
                settled = True
                break
        else:
            st = ctx.client.request(f"/v1/sessions/{sid}", missing=True)
            if isinstance(st, dict) and st.get("status") == "idle":
                settled = True
                break

        if repair_idx < max_repairs:
            rp = ctx.client.get_pending(sid)
            if rp is not None:
                raw_pending.append(dict(rp))
                _record_delivered_tools(
                    rp,
                    session_id=sid,
                    ws_path=ctx.workspace,
                    seen_call_ids=seen_call_ids,
                    call_meta=call_meta,
                    delivered_tools=delivered_tools,
                    delivery_records=delivery_records,
                )
                state["offered_tools_by_repair"].append(list(rp.get("tools") or []))
                next_turn: ScriptedTurn | None = None
                if repair_fn is not None:
                    next_turn = repair_fn(rp, repair_idx, state)
                if next_turn is None:
                    fallback_content = initial_turns[-1].content if initial_turns else ""
                    next_turn = ScriptedTurn(content=fallback_content)
                _send_turn(rp, next_turn)
                repair_idx += 1
                continue
        time.sleep(0.05)

    if not settled:
        raise TimeoutError(
            f"Slot {selector}/{wording} timed out waiting for settlement "
            f"(session={sid}, repair_idx={repair_idx})"
        )

    d10_after = probe_store_db(ctx.sidecar.store_db_path, sid, trace_log_path=ctx.trace_log)
    d10_delta = d10_after.delta_observed(d10_before)
    product_records, product_closeouts = extract_product_observations(ctx.sidecar.store_db_path, sid)
    agent_notes, completion_reports, db_codes = _inspect_session_db_extras(
        ctx.sidecar.store_db_path, sid
    )

    try:
        raw_msgs = ctx.client.get_messages(sid)
        user_visible = (
            list(raw_msgs.get("messages") or [])
            if isinstance(raw_msgs, Mapping)
            else (list(raw_msgs) if isinstance(raw_msgs, list) else [])
        )
    except Exception:
        user_visible = []

    pending_codes = _extract_codes_from_blobs([json.dumps(r) for r in raw_pending])
    all_codes: list[str] = []
    for c in [*pending_codes, *db_codes]:
        if c not in all_codes:
            all_codes.append(c)
    mid_turn_codes = [c for c in all_codes if c.startswith("MID_TURN_NOTE_")]

    capture = DynamicSessionCapture(
        session_id=sid,
        raw_pending_requests=raw_pending,
        scripted_responses=scripted_resps,
        delivered_tool_messages=delivered_tools,
        delivery_log=DeliveryLog(records=tuple(delivery_records)),
        product_records=product_records,
        product_closeouts=product_closeouts,
        agent_notes=agent_notes,
        user_visible_messages=user_visible,
        completion_reports=completion_reports,
        typed_codes=all_codes,
        mid_turn_codes=mid_turn_codes,
        d10_before=d10_before,
        d10_after=d10_after,
        d10_delta=d10_delta,
        extra=state,
    )

    art_dir = ctx.out_dir / "artifacts"
    art_dir.mkdir(parents=True, exist_ok=True)
    (art_dir / f"{selector}__{wording}.json").write_text(
        json.dumps(capture.to_artifact_dict(ctx.manifest), indent=2, sort_keys=True),
        encoding="utf-8",
    )
    return capture


def _friction_eq(cap: DynamicSessionCapture, ctx: RunnerContext, expected: int) -> bool:
    if not ctx.trace_friction:
        return True
    return cap.d10_delta.get("friction_units") == expected


def _friction_ge(cap: DynamicSessionCapture, ctx: RunnerContext, minimum: int) -> bool:
    if not ctx.trace_friction:
        return True
    val = cap.d10_delta.get("friction_units")
    return isinstance(val, int) and val >= minimum


def _build_outcome(
    spec: GB05SlotSpec,
    wording: str,
    cap: DynamicSessionCapture,
    checks: dict[str, bool],
    *,
    extra_sig: dict[str, Any] | None = None,
) -> SlotOutcome:
    passed = all(checks.values())
    failures = [k for k, v in checks.items() if not v]
    g = cap.last_grounding
    sig: dict[str, Any] = {
        "traced": g.get("traced"),
        "evidence_optional": bool(g.get("evidence_optional") is True),
        "host_assembled": bool(g.get("host_assembled") is True),
        "hint_code": str(g.get("hint_code") or ""),
        "retry_count": int(g.get("retry_count") or 0),
        "friction_units": cap.d10_delta.get("friction_units"),
        "agent_note_count": len(cap.agent_notes),
        "mid_turn_codes": sorted(cap.mid_turn_codes),
        "passed": passed,
    }
    if extra_sig:
        sig.update(extra_sig)
    return SlotOutcome(
        selector=spec.selector,
        family_id=spec.family_id,
        wording=wording,
        passed=passed,
        checks=checks,
        failure_reasons=failures,
        outcome_signature=sig,
        d10_before=cap.d10_before.to_dict(),
        d10_after=cap.d10_after.to_dict(),
        d10_delta=cap.d10_delta,
        summary=cap.summary_dict(),
    )


def _cmd_read(path: str) -> ScriptedTurn:
    return ScriptedTurn(tool_calls=({"name": "command", "args": {"command": f"cat -n {path}"}},))


def _cited_handles(cap: DynamicSessionCapture) -> set[str]:
    cited = cap.last_grounding.get("cited_evidence") or []
    return {
        str(c.get("handle") or "")
        for c in cited
        if isinstance(c, Mapping) and c.get("handle")
    }


def _delivered_handles(cap: DynamicSessionCapture) -> set[str]:
    return {r.handle for r in cap.delivery_log.records}

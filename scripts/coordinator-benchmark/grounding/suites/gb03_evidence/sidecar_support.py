"""GB03 sidecar context, evidence inspection, and result construction."""

from __future__ import annotations

import ctypes
import ctypes.util
from dataclasses import dataclass, replace
import hashlib
import json
import pathlib
import re
from typing import Any, Sequence
import uuid
from harness_requests import tool_call
from grounding.checker import ProductRecord, compare_records
from grounding.friction_probe import probe_store_db
from grounding.sidecar_driver import (
    IsolatedSidecarProcess,
    ScriptedTurn,
    SidecarRunArtifact,
    SidecarRunManifest,
    SidecarSessionClient,
    run_scripted_session,
)


_ZSTD_MAGIC = b"\x28\xb5\x2f\xfd"


_NUMBERED_LINE_RE = re.compile(r"^\s*\d+(?:\t|\||:\s?)(?P<rest>.*)$")


def _decompress_zstd_fallback(data: bytes) -> bytes | None:
    """Decompress a zstd frame when `sidecar_driver` lacked `zstd` CLI / Python 3.14."""
    try:
        from compression import zstd as _std_zstd  # type: ignore[import-not-found]
        return _std_zstd.decompress(data)
    except Exception:
        pass
    try:
        import zstandard  # type: ignore[import-not-found]
        return zstandard.ZstdDecompressor().decompress(data)
    except Exception:
        pass
    try:
        import pyzstd  # type: ignore[import-not-found]
        return pyzstd.decompress(data)
    except Exception:
        pass

    lib_candidates = [
        ctypes.util.find_library("zstd"),
        "libzstd.so.1",
        "libzstd.so",
        "libzstd.dylib",
        "/opt/homebrew/lib/libzstd.dylib",
        "/usr/local/lib/libzstd.dylib",
    ]
    for lib_name in lib_candidates:
        if not lib_name:
            continue
        try:
            lib = ctypes.CDLL(lib_name)
            get_size = lib.ZSTD_getFrameContentSize
            get_size.argtypes = [ctypes.c_void_p, ctypes.c_size_t]
            get_size.restype = ctypes.c_uint64
            decomp = lib.ZSTD_decompress
            decomp.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_void_p, ctypes.c_size_t]
            decomp.restype = ctypes.c_size_t
            is_err = lib.ZSTD_isError
            is_err.argtypes = [ctypes.c_size_t]
            is_err.restype = ctypes.c_uint

            content_size = get_size(data, len(data))
            # ZSTD_CONTENTSIZE_UNKNOWN = (uint64)-1, ZSTD_CONTENTSIZE_ERROR = (uint64)-2
            if content_size < (1 << 63) - 2 and content_size <= 64 * 1024 * 1024:
                buf = ctypes.create_string_buffer(max(1, int(content_size)))
                rc = decomp(buf, int(content_size), data, len(data))
                if not is_err(rc):
                    return buf.raw[:rc]
            else:
                cap = max(len(data) * 8, 65536)
                while cap <= 16 * 1024 * 1024:
                    buf = ctypes.create_string_buffer(cap)
                    rc = decomp(buf, cap, data, len(data))
                    if not is_err(rc):
                        return buf.raw[:rc]
                    cap *= 4
        except Exception:
            continue
    return None


def _decode_evidence_body_bytes(blob_plaintext: bytes) -> bytes:
    """Decode D1 `json.Marshal(rec.Body)` (`[]string` or JSON string) to raw bytes."""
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


def _normalize_product_records(records: Sequence[ProductRecord]) -> tuple[ProductRecord, ...]:
    """Decompress zstd-framed `ProductRecord.raw_bytes` if `sidecar_driver` fell back to raw bytes.

    This is a strict no-op when `sidecar_driver` already decompressed the blob.
    It never masks genuine body mismatches: once decompressed, the exact
    plaintext digest is checked by `compare_records`.
    """
    out: list[ProductRecord] = []
    for rec in records:
        raw = rec.raw_bytes
        if raw and raw.startswith(_ZSTD_MAGIC):
            plain = _decompress_zstd_fallback(raw)
            if plain is not None:
                decoded = _decode_evidence_body_bytes(plain)
                if rec.kind == "read" and rec.source_revision:
                    raw_lines = decoded.decode("utf-8", errors="replace").splitlines()
                    unnumbered = [
                        _NUMBERED_LINE_RE.match(ln).group("rest") if _NUMBERED_LINE_RE.match(ln) else ln  # type: ignore[union-attr]
                        for ln in raw_lines
                    ]
                    unnum_bytes = ("\n".join(unnumbered) + "\n").encode("utf-8")
                    if hashlib.sha256(unnum_bytes).hexdigest() == rec.source_revision:
                        decoded = unnum_bytes
                out.append(
                    replace(
                        rec,
                        raw_bytes=decoded,
                        body_sha256=hashlib.sha256(decoded).hexdigest(),
                    )
                )
                continue
        out.append(rec)
    return tuple(out)


def _inspect_artifact(art: SidecarRunArtifact, *, initial_turns: int) -> dict[str, Any]:
    closeout = art.product_closeouts[-1] if art.product_closeouts else {}
    grounding = (closeout or {}).get("grounding") or {}
    cited = grounding.get("cited_evidence") or []
    retry_count = int(grounding.get("retry_count") or 0)
    host_assembled = bool(grounding.get("host_assembled") is True)
    hint_code = str(grounding.get("hint_code") or "")
    extra_repair_prompts = max(0, len(art.raw_pending_requests) - initial_turns)
    refused = bool(retry_count > 0 or host_assembled or hint_code or extra_repair_prompts > 0)
    norm_records = _normalize_product_records(art.product_records)
    mint_defects = compare_records(art.delivery_log, norm_records)
    return {
        "session_id": art.session_id,
        "traced": grounding.get("traced"),
        "evidence_optional": grounding.get("evidence_optional"),
        "retry_count": retry_count,
        "host_assembled": host_assembled,
        "hint_code": hint_code,
        "extra_repair_prompts": extra_repair_prompts,
        "refused": refused,
        "cited_evidence_count": len(cited),
        "cited_evidence": cited,
        "minted_handles": [r.handle for r in norm_records],
        "delivered_handles": [r.handle for r in art.delivery_log.records],
        "minting_parity_defects": [
            d.minting_record() for d in mint_defects
        ],
    }


@dataclass
class _RunnerContext:
    client: SidecarSessionClient
    sidecar: IsolatedSidecarProcess
    project_id: str
    workspace: pathlib.Path
    out_dir: pathlib.Path
    artifacts_dir: pathlib.Path
    manifest: SidecarRunManifest
    trace_log: pathlib.Path | None
    poll_timeout: float
    engine_bin: str
    product_root: str
    expected_engine_sha256: str
    trace_friction: bool

    def run_session(
        self,
        *,
        selector: str,
        prompt: str,
        turns: tuple[ScriptedTurn, ...],
        max_repair_replies: int = 0,
        repair_reply_content: str = "",
        project_id: str | None = None,
        workspace_dir: pathlib.Path | None = None,
        session_id: str | None = None,
        save_name: str | None = None,
    ) -> tuple[SidecarRunArtifact, dict[str, Any], dict[str, Any], dict[str, Any], dict[str, Any]]:
        pid = project_id or self.project_id
        ws = workspace_dir or self.workspace
        if session_id is None:
            sid = self.client.create_session(pid)["id"]
            self.client.wait_session_ready(sid)
        else:
            sid = session_id

        before = probe_store_db(self.sidecar.store_db_path, sid, trace_log_path=self.trace_log)
        p = self.client.send_prompt(sid, prompt)
        art = run_scripted_session(
            self.client,
            session_id=sid,
            turns=turns,
            db_path=self.sidecar.store_db_path,
            workspace_dir=ws,
            submission_id=str(p.get("submission_id") or p.get("id") or ""),
            wait_for_settlement=True,
            max_repair_replies=max_repair_replies,
            repair_reply_content=repair_reply_content,
            engine_provenance=self.sidecar.provenance,
            run_manifest=self.manifest,
            poll_timeout=self.poll_timeout,
        )
        after = probe_store_db(self.sidecar.store_db_path, sid, trace_log_path=self.trace_log)
        fname = f"{save_name or selector}.json"
        (self.artifacts_dir / fname).write_text(
            json.dumps(art.to_dict(), indent=2, sort_keys=True), encoding="utf-8"
        )
        info = _inspect_artifact(art, initial_turns=len(turns))
        return art, info, before.to_dict(), after.to_dict(), after.delta_observed(before)


def _cmd_turn(command: str) -> ScriptedTurn:
    return ScriptedTurn(
        tool_calls=(
            tool_call(f"call-{uuid.uuid4().hex[:12]}", "command", {"command": command}),
        )
    )


def _divergence(*, selector: str, family_id: str, kind: str, detail: str,
                finding_ref: str | None = None) -> dict[str, Any]:
    row = {"selector": selector, "family_id": family_id, "kind": kind}
    if finding_ref is not None:
        row["finding_ref"] = finding_ref
    row["detail"] = detail
    return row


def _make_report(
    *,
    selector: str,
    family_id: str,
    passed: bool,
    info: dict[str, Any],
    d10_before: dict[str, Any],
    d10_after: dict[str, Any],
    d10_delta: dict[str, Any],
    extra: dict[str, Any] | None = None,
    divergence: dict[str, Any] | None = None,
) -> tuple[dict[str, Any], dict[str, Any] | None]:
    rec: dict[str, Any] = {
        "selector": selector,
        "family_id": family_id,
        "lane": "sidecar",
        "passed": passed,
        "d10_before": d10_before,
        "d10_after": d10_after,
        "d10_delta": d10_delta,
        "summary": info,
    }
    if extra:
        rec.update(extra)
    return rec, divergence


def _unavailable_report(
    *,
    selector: str,
    family_id: str,
    detail: str,
    extra: dict[str, Any] | None = None,
) -> tuple[dict[str, Any], dict[str, Any]]:
    div = _divergence(selector=selector, family_id=family_id, kind="unavailable", detail=detail)
    empty_info: dict[str, Any] = {
        "minted_handles": [], "delivered_handles": [], "refused": False,
        "cited_evidence_count": 0, "minting_parity_defects": [],
        "retry_count": 0, "host_assembled": False, "hint_code": "",
    }
    merged_extra: dict[str, Any] = {"status": "unavailable"}
    if extra:
        merged_extra.update(extra)
    report, _ = _make_report(
        selector=selector, family_id=family_id, passed=False, info=empty_info,
        d10_before={}, d10_after={}, d10_delta={}, extra=merged_extra, divergence=div,
    )
    return report, div

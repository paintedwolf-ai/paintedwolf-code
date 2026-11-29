"""Compare the model-facing recall search representation with its stored evidence."""
from __future__ import annotations

from hashlib import sha256
import json
import re


_METADATA = "Data from tool (recall_metadata):\n"
_RECORDED = "\n\nData from tool (recorded):\n"
_TRAILER = re.compile(r"\n\nData from (?:host \(tool_feedback\)|tool \(result_suffix\)):\n")
_FENCE = re.compile(r"(?:`{3,}|~{3,})")


def _canonical_digest(value: dict) -> str:
    encoded = json.dumps(value, ensure_ascii=False, separators=(",", ":"), sort_keys=True)
    return sha256(encoded.encode("utf-8")).hexdigest()


def _search_projection(text: str, handle: str) -> dict:
    prefix = f"{_METADATA}[{handle}]\n"
    if not text.startswith(prefix):
        raise ValueError("Missing authenticated recall metadata section")
    metadata, end = json.JSONDecoder().raw_decode(text[len(prefix):])
    rest = text[len(prefix) + end:]
    parts = []
    while rest.startswith(_RECORDED):
        fence, _, body = rest[len(_RECORDED):].partition("\n")
        if not _FENCE.fullmatch(fence):
            raise ValueError("Invalid recorded recall fence")
        source, closing, rest = body.partition(f"\n{fence}")
        if not closing:
            raise ValueError("Unclosed recorded recall segment")
        parts.append(source)
    if rest and not _TRAILER.match(rest):
        raise ValueError("Unexpected recall projection section")
    if metadata["receipt"]["tool"] != "recall":
        raise ValueError("Projection is not a recall receipt")
    indices = []
    for hit in metadata["hits"]:
        if "hit_id" in hit or "body" in hit:
            raise ValueError("Unexpected inline recall hit fields")
        if "body_part" in hit:
            index = hit.pop("body_part")
            if type(index) is not int or not 1 <= index <= len(parts):
                raise ValueError("Invalid recorded recall reference")
            hit["body"] = parts[index - 1].split("\n")
            indices.append(index)
    if indices != list(range(1, len(parts) + 1)):
        raise ValueError("Recorded recall segments and hit references disagree")
    return metadata


def compare_recall_search(*, delivered: str, stored: bytes, handle: str, path: str) -> dict:
    """Preserve the raw digests and compare the visible structured fields and source bytes."""
    projected = _search_projection(delivered, handle)
    persisted = json.loads(stored)
    # The projection removes internal hit IDs and moves body lines to fenced segments.
    omitted_hit_ids = [hit.pop("hit_id", None) for hit in persisted["hits"]]
    paths = sorted({hit.get("path", "") for hit in projected["hits"]})
    delivered_digest = _canonical_digest(projected)
    stored_digest = _canonical_digest(persisted)
    return {
        "wire_sha256": sha256(delivered.encode("utf-8")).hexdigest(),
        "stored_body_sha256": sha256(stored).hexdigest(),
        "wire_canonical_sha256": delivered_digest,
        "stored_visible_canonical_sha256": stored_digest,
        "stored_hit_ids_omitted_on_wire": omitted_hit_ids,
        "wire_recorded_sha256": [
            sha256("\n".join(hit["body"]).encode("utf-8")).hexdigest()
            for hit in projected["hits"] if "body" in hit
        ],
        "stored_recorded_sha256": [
            sha256("\n".join(hit["body"]).encode("utf-8")).hexdigest()
            for hit in persisted["hits"] if "body" in hit
        ],
        "projected_paths": paths,
        "stored_path": path,
        "hits": projected["hits"],
        "matches": paths == [path] and delivered_digest == stored_digest,
    }

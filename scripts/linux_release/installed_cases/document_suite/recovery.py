"""Exercise actual serialized formats and bounded Python recovery in one installed session."""
from __future__ import annotations

import json
from pathlib import Path
import struct
import uuid
import zlib

from scripts.harness.tool_outcomes import failed_tool_outcome
from .formats import FORMATS, document_script
from .turn import submit


def png(width, height):
    """Encode an all-white 1-bit gray PNG for blank and dimension-boundary fixtures."""
    def chunk(kind, data):
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))

    row = b"\x00" + b"\xff" * ((width + 7) // 8)
    return (bytes.fromhex("89504e470d0a1a0a") + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 1, 0, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(row * height)) + chunk(b"IEND", b""))


def python_case(turn, provider, label, code, tag, *, marker=None, stop=None):
    facts, result = submit(turn, provider, "python", {"code": code})
    stopped = result.get("stop") or {}
    stop_code = stopped.get("code") if isinstance(stopped, dict) else None
    stdout = result.get("stdout")
    success = (marker is not None and isinstance(stdout, str) and stdout.strip() == marker and
               result.get("exit_code") == 0 and result.get("clean_completion") is True and
               result.get("backend") == "native-aot" and result.get("engine_tag") == tag and
               facts["outcome"] == "completed")
    refused = stop is not None and (stop == stop_code or stop in facts["codes"])
    return dict(facts, label=label, passed=facts["idle"] and (success or refused),
                marker_matched=success, stop_code=stop_code, backend=result.get("backend"),
                engine_tag=result.get("engine_tag"), exit_code=result.get("exit_code"))


def expect_png_rejection(turn, provider, name, code):
    facts, _ = submit(turn, provider, "view_image", {"path": name})
    return dict(facts, label=name, passed=facts["idle"] and failed_tool_outcome(facts["outcome"])
                and code in facts["codes"])


def verify(turn, provider, binding, cases):
    manifest = Path(binding["install_root"]) / "engine-root/portable-python/engine/artifact-manifest.json"
    tag = json.loads(manifest.read_text())["engine_tag"]
    if not isinstance(tag, str) or not tag:
        raise ValueError("installed portable Python manifest has no engine tag")
    token = "Document-" + uuid.uuid4().hex[:12]
    for name in FORMATS:
        marker = token + "-" + name
        cases.append(python_case(turn, provider, name, document_script(name, marker), tag, marker=marker))
    memory_marker = token + "-memory-refused"
    memory = """assert len(bytearray(1024)) == 1024
try:
    bytearray(300 * 1024 * 1024)
except MemoryError:
    print(%r)
else:
    raise AssertionError("expected allocation refusal")
""" % memory_marker
    limits = [
        ("output", "print('x' * 1100000)", "PYTHON_OUTPUT_LIMIT_EXCEEDED", None),
        ("fuel", "n=0\nfor i in range(100000000): n+=i", "PYTHON_WORK_LIMIT_EXCEEDED", None),
        ("memory", memory, "PYTHON_MEMORY_LIMIT_EXCEEDED", memory_marker),
    ]
    for name, script, stop, witness in limits:
        cases.append(python_case(turn, provider, name, script, tag, stop=stop, marker=witness))
        marker = token + "-after-" + name
        cases.append(python_case(turn, provider, "after-" + name, document_script("pdf", marker), tag, marker=marker))
    (turn.workspace / "oversized-document.png").write_bytes(png(4097, 1))
    cases.append(expect_png_rejection(turn, provider, "oversized-document.png", "IMAGE_DIMENSIONS_EXCEEDED"))
    marker = token + "-after-oversized"
    cases.append(python_case(turn, provider, "after-oversized", document_script("pdf", marker), tag, marker=marker))
    marker = token + "-saved"
    save = document_script("docx", marker) + '\nfrom pathlib import Path\nPath("fixture.docx").write_bytes(buf.getvalue())'
    cases.append(python_case(turn, provider, "save", save, tag, marker=marker))
    reopen = 'from docx import Document\nprint(Document("fixture.docx").paragraphs[0].text)'
    cases.append(python_case(turn, provider, "reopen", reopen, tag, marker=marker))

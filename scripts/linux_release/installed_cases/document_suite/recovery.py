"""Exercise actual serialized formats and bounded Python recovery in one installed session."""
from __future__ import annotations

import json
from pathlib import Path
import shlex
import struct
import uuid
import zlib

from .formats import FORMATS, document_script
from .turn import submit


def png(width, height):
    """Encode an all-white 1-bit gray PNG for blank and dimension-boundary fixtures."""
    def chunk(kind, data):
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))

    row = b"\x00" + b"\xff" * ((width + 7) // 8)
    return (bytes.fromhex("89504e470d0a1a0a") + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 1, 0, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(row * height)) + chunk(b"IEND", b""))


def retained_output(result, total):
    """A streamed command keeps the long line outside its inline response."""
    outputs = result.get("outputs")
    if not isinstance(outputs, list):
        return False
    windows = [row for row in outputs if isinstance(row, dict) and row.get("stream") == "stdout"]
    if len(windows) != 1:
        return False
    window = windows[0]
    return bool(window.get("complete") is True and window.get("truncated") is True
                and window.get("total_bytes") == total == window.get("omitted_bytes")
                and window.get("output_path") == f'$output/{result.get("program_id")}.stdout'
                and window.get("ref") == result.get("stdout_ref")
                and window.get("ref") and len(result.get("stdout", "").encode()) < total)


def python_case(turn, provider, label, code, tag, *, marker=None, stop=None, output_bytes=None, readback=None):
    delimiter = "DOCUMENT_INPUT"
    while delimiter in code.splitlines():
        delimiter += "_"
    source = f"python3 - <<'{delimiter}'\n{code}\n{delimiter}"
    if readback is not None:
        program = uuid.UUID(readback)
        source = f'python3 -c {shlex.quote(code)} < "$output/{program}.stdout"'
    facts, result = submit(turn, provider, "command", {
        "command": source,
        "python_runtime": "bundled",
        "progress_update": {"replace": [{"label": "Check document processing and recovery"}]},
    })
    stages = result.get("python_runtimes")
    stage = (stages[0] if isinstance(stages, list) and len(stages) == 1 and isinstance(stages[0], dict)
             else {})
    installed = (stage.get("backend") == "native-aot" and stage.get("engine_tag") == tag
                 and stage.get("initiating_tool") == "command" and stage.get("runtime_kind") == "bundled"
                 and stage.get("requested_selection") == "bundled"
                 and all(isinstance(stage.get(key), str) and stage[key].strip()
                         for key in ("program_id", "stage_execution_id", "execution_id"))
                 and stage["program_id"] == result.get("program_id") and stage["execution_id"] == stage.get("receipt_id"))
    stdout = result.get("stdout")
    matched = marker is not None and isinstance(stdout, str) and stdout.strip() == marker
    retained = output_bytes is not None and isinstance(stdout, str) and retained_output(result, output_bytes)
    success = (installed and (matched or retained)
               and facts["outcome"] == "completed" and result.get("state") == "completed" and result.get("status") == 0
               and not result.get("stop_code") and not result.get("refusal") and not stage.get("stop_code")
               and stage.get("clean_completion") is True and stage.get("exit_code") == 0)
    refusal = result.get("refusal")
    refused = (installed and stop is not None and facts["outcome"] == "rejected" and stop in facts["codes"]
               and result.get("state") == "rejected"
               and isinstance(refusal, dict) and refusal.get("code") == stop == result.get("stop_code")
               and stage.get("stop_code") == stop and stage.get("clean_completion") is False)
    return dict(facts, label=label, passed=facts["idle"] and (success or refused),
                marker_matched=success and matched, output_retained=success and retained,
                stop_code=stage.get("stop_code"), backend=stage.get("backend"),
                engine_tag=stage.get("engine_tag"), exit_code=stage.get("exit_code"),
                program_id=stage.get("program_id"), receipt_id=stage.get("receipt_id"))


def expect_png_rejection(turn, provider, name, code):
    facts, _ = submit(turn, provider, "view_image", {"path": name})
    return dict(facts, label=name, passed=facts["idle"] and facts["outcome"] in ("error", "rejected")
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
    output_size = 1_100_000
    limits = [
        ("output", f"print('.' * {output_size})", {"output_bytes": output_size + 1}),
        ("fuel", "n=0\nfor i in range(100000000): n+=i", {"stop": "PYTHON_WORK_LIMIT_EXCEEDED"}),
        ("memory", memory, {"stop": "PYTHON_MEMORY_LIMIT_EXCEEDED", "marker": memory_marker}),
    ]
    for name, script, witness in limits:
        case = python_case(turn, provider, name, script, tag, **witness)
        cases.append(case)
        marker = token + "-after-" + name
        recovery = document_script("pdf", marker)
        readback = None
        if name == "output" and case.get("passed"):
            readback = case["program_id"]
            recovery = (f"import sys\nassert sys.stdin.buffer.read() == b'.' * {output_size} + b'\\n'\n"
                        + recovery)
        cases.append(python_case(turn, provider, "after-" + name, recovery, tag, marker=marker, readback=readback))
    (turn.workspace / "oversized-document.png").write_bytes(png(4097, 1))
    cases.append(expect_png_rejection(turn, provider, "oversized-document.png", "IMAGE_DIMENSIONS_EXCEEDED"))
    marker = token + "-after-oversized"
    cases.append(python_case(turn, provider, "after-oversized", document_script("pdf", marker), tag, marker=marker))
    marker = token + "-saved"
    save = document_script("docx", marker) + '\nfrom pathlib import Path\nPath("fixture.docx").write_bytes(buf.getvalue())'
    cases.append(python_case(turn, provider, "save", save, tag, marker=marker))
    reopen = 'from docx import Document\nprint(Document("fixture.docx").paragraphs[0].text)'
    cases.append(python_case(turn, provider, "reopen", reopen, tag, marker=marker))

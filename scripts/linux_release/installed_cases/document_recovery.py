"""Rehearse native Python document round trips in a single installed desktop session."""
from __future__ import annotations

import json
from pathlib import Path
import tempfile
import time
import struct
import zlib
import uuid

from .app import InstalledApp
from .conversation_gui import _wait_session_idle
from .profile_observer import fixture_call_ids, invocations
from .provider import ProviderFixture
from .ui_adapter import GuiToolTurn


# Build each format, reopen the actual serialized bytes and recover its unique text.
FORMATS = {
    "pdf": """
from fpdf import FPDF
from pypdf import PdfReader
doc = FPDF()
doc.add_page()
doc.set_font("Helvetica", size=12)
doc.cell(text=token)
buf.write(bytes(doc.output()))
buf.seek(0)
observed = PdfReader(buf).pages[0].extract_text().strip()
""",
    "docx": """
from docx import Document
doc = Document()
doc.add_paragraph(token)
doc.save(buf)
buf.seek(0)
observed = Document(buf).paragraphs[0].text
""",
    "xlsx": """
from openpyxl import Workbook, load_workbook
doc = Workbook()
doc.active["A1"] = token
doc.save(buf)
buf.seek(0)
observed = load_workbook(buf).active["A1"].value
""",
    "pptx": """
from pptx import Presentation
doc = Presentation()
slide = doc.slides.add_slide(doc.slide_layouts[5])
slide.shapes.title.text = token
doc.save(buf)
buf.seek(0)
observed = Presentation(buf).slides[0].shapes.title.text
""",
    "html": """
from html.parser import HTMLParser
class Text(HTMLParser):
    def handle_data(self, data):
        self.value = data
buf.write(("<p>" + token + "</p>").encode())
parser = Text()
parser.feed(buf.getvalue().decode())
observed = parser.value
""",
    "markdown": """
buf.write(("# " + token + "\\n").encode())
buf.seek(0)
from markdown_it import MarkdownIt
tokens = MarkdownIt().parse(buf.read().decode())
assert tokens[0].tag == "h1"
observed = tokens[1].content
""",
}


def document_script(name, token):
    return ("from io import BytesIO\nbuf = BytesIO()\ntoken = " + repr(token)
            + "\n" + FORMATS[name] + "\nassert observed == token\nprint(observed)")


def oversize_png():
    # A real 4097-by-1 one-bit row crosses the documented edge cap by one pixel.
    def chunk(kind, data):
        return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))
    return (bytes.fromhex("89504e470d0a1a0a")
            + chunk(b"IHDR", struct.pack(">IIBBBBB", 4097, 1, 1, 0, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(bytes(514))) + chunk(b"IEND", b""))


class SessionProvider(ProviderFixture):
    call_id = ""

    def completion(self, request):
        response = super().completion(request)
        emitted = response["choices"][0]["message"].get("tool_calls", [])
        for row in emitted:
            row["id"] = self.call_id
        return response


def call(code):
    return {"name": "python", "arguments": {"code": code}}


def one_turn(turn, provider, label, code=None, marker=None, stop=None, visual=False):
    name = "view_image" if visual else "python"
    provider.call_id = "doc-" + uuid.uuid4().hex
    provider.calls = [{"name": name, "arguments": {"path": "wide.png"}}] if visual else [call(code)]
    args = provider.calls[0]["arguments"]
    before = fixture_call_ids(turn.app, turn.session_id, name, args)
    turn.submit()
    deadline = time.monotonic() + 100
    while time.monotonic() < deadline:
        host_ids = fixture_call_ids(turn.app, turn.session_id, name, args) - before
        if len(host_ids) > 1:
            raise ValueError("multiple host calls matched one fixture submission")
        found = [r for r in invocations(turn.app, turn.session_id, [name], include_result=True)
                 if r["tool_call_id"] in host_ids]
        if found:
            break
        time.sleep(0.25)
    else:
        return {"label": label, "passed": False, "error": f"No new installed {name} result"}
    row = found[0]
    try:
        body = json.loads(row["content"])
    except (ValueError, KeyError):
        body = {}
    if not isinstance(body, dict):
        body = {}
    limited = body.get("stop") or {}
    observed_stop = limited.get("code") if isinstance(limited, dict) else None
    good = (body.get("stdout", "").strip() == marker and body.get("exit_code") == 0
            and body.get("clean_completion") is True and body.get("backend") == "native-aot"
            and body.get("engine_tag") == "pw-cpython-wasi-engine-v0.6.0" and row["outcome"] == "completed")
    stopped = observed_stop == stop or stop in row["codes"]
    idle, status = _wait_session_idle(turn.app, turn.observations["project_id"], turn.session_id, 40)
    return {"label": label, "passed": bool(idle and ((marker is not None and good) or (stop is not None and stopped))),
            "session_status": status, "tool_outcome": row["outcome"], "codes": row["codes"],
            "message_id": row["message_id"], "host_call_id": row["tool_call_id"], "stop_code": observed_stop, "engine_tag": body.get("engine_tag"),
            "backend": body.get("backend"), "exit_code": body.get("exit_code"),
            "clean_completion": body.get("clean_completion"), "stderr": str(body.get("stderr", ""))[:1000],
            "output_matched": good, "content_fields": sorted(body)[:40],
            "result_preview": row["content"][:512] if not good else ""}


def observe(binding):
    observations = {"cases": []}
    app = InstalledApp(binding)
    token = "Installed-" + uuid.uuid4().hex[:12]
    with tempfile.TemporaryDirectory(prefix="pw-document-project-") as directory:
        with SessionProvider.gui([call("print(1)")]) as provider:
            try:
                with app, GuiToolTurn(app, provider, Path(directory), vision=True) as turn:
                    observations["session_id"] = turn.session_id
                    for name in FORMATS:
                        marker = token + "-" + name
                        observation = one_turn(turn, provider, name, document_script(name, marker), marker=marker)
                        observations["cases"].append(observation)
                        if observation.get("error") or "TOOL_OWNER_FAILED" in observation.get("codes", []):
                            raise ValueError("Installed Python tool did not execute")
                    memory_marker = token + "-memory-allocation-refused"
                    memory_script = """assert len(bytearray(1024)) == 1024
try:
    bytearray(300 * 1024 * 1024)
except MemoryError:
    print(%r)
else:
    raise AssertionError("allocation above the guest memory ceiling succeeded")
""" % memory_marker
                    for name, script, stop in [
                        ("output-ceiling", "print('x' * 1100000)", "PYTHON_OUTPUT_LIMIT_EXCEEDED"),
                        ("fuel-ceiling", "n=0\nfor i in range(100000000): n += i", "PYTHON_WORK_LIMIT_EXCEEDED"),
                        ("memory-ceiling", memory_script, "PYTHON_MEMORY_LIMIT_EXCEEDED"),
                    ]:
                        observations["cases"].append(one_turn(turn, provider, name, script, stop=stop,
                            marker=memory_marker if name == "memory-ceiling" else None))
                        marker = token + "-after-" + name
                        observations["cases"].append(one_turn(turn, provider, marker,
                            document_script("pdf", marker), marker=marker))
                    (turn.workspace / "wide.png").write_bytes(oversize_png())
                    observations["cases"].append(one_turn(turn, provider, "oversized-input",
                        stop="IMAGE_DIMENSIONS_EXCEEDED", visual=True))
                    marker = token + "-after-oversize"
                    observations["cases"].append(one_turn(turn, provider, "after-oversized-input",
                        document_script("pdf", marker), marker=marker))
                    marker = token + "-saved"
                    save = document_script("docx", marker) + """
from pathlib import Path
destination = Path("installed-fixture.docx")
destination.write_bytes(buf.getvalue())
"""
                    observations["cases"].append(one_turn(turn, provider, "save-document", save, marker=marker))
                    reopen = """
from docx import Document
print(Document("installed-fixture.docx").paragraphs[0].text)
"""
                    observations["cases"].append(one_turn(turn, provider, "reopen-document", reopen, marker=marker))
                    observations["final_health"] = app.request("GET", "/health")["status"]
            except Exception as error:
                observations["error"] = str(error)
                observations["error_type"] = type(error).__name__
                observations["failure"] = getattr(error, "observations", {})
            finally:
                app.stop()
                observations["app"] = app.observations
                observations["provider_errors"] = provider.errors
    return observations, app.streams()

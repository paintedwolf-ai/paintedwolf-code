"""Installed Portable Python probes share one isolated sidecar and Ollama protocol."""

import hashlib
import http.server
import json
from pathlib import Path
import shutil
import socket
import threading


def sha256_file(p: Path) -> str:
    return hashlib.sha256(p.read_bytes()).hexdigest()


def free_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def start_provider(req_log_path: Path, tool_result_path: Path, *, script: str,
                   completion: str, eval_count: int, execution_parser=None):
    """Start a local loopback Ollama-compatible /api/chat + /api/show server."""
    state = {"calls": 0}
    if execution_parser:
        state["tool_results"] = []
    lock = threading.Lock()

    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, fmt, *args):
            pass

        def do_GET(self):
            if self.path.endswith("/api/tags"):
                resp = {"models": [{"name": "qual-deterministic", "model": "qual-deterministic"}]}
            elif self.path.endswith("/v1/models") or self.path.endswith("/models"):
                resp = {"object": "list", "data": [{"id": "qual-deterministic", "object": "model"}]}
            else:
                resp = {"status": "ok"}
            payload = json.dumps(resp).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            self.wfile.write(payload)

        def do_POST(self):
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length) if length > 0 else b"{}"
            try:
                body = json.loads(raw.decode("utf-8"))
            except Exception:
                body = {"raw": raw.decode("utf-8", errors="replace")}

            if self.path.endswith("/api/show"):
                resp = {
                    "capabilities": ["completion", "tools"],
                    "model_info": {
                        "general.context_length": 65536,
                        "qwen3.context_length": 65536,
                    },
                }
                payload = json.dumps(resp).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)
                return

            if self.path.endswith("/api/chat"):
                with lock:
                    state["calls"] += 1
                    with req_log_path.open("a", encoding="utf-8") as f:
                        f.write(json.dumps(body, sort_keys=True) + "\n")
                    messages = body.get("messages") or []
                    tool_msgs = [m for m in messages if m.get("role") == "tool"]
                    if not tool_msgs:
                        chunk = {
                            "message": {
                                "role": "assistant",
                                "content": "",
                                "tool_calls": [
                                    {
                                        "function": {
                                            "name": "python",
                                            "arguments": {"script": script},
                                        }
                                    }
                                ],
                            },
                            "done": True,
                            "prompt_eval_count": 120,
                            "eval_count": 16,
                        }
                    else:
                        content = str(tool_msgs[-1].get("content") or "")
                        if execution_parser:
                            state["tool_results"].append(content)
                        if not execution_parser or execution_parser(content) is not None:
                            tool_result_path.write_text(content, encoding="utf-8")
                        chunk = {
                            "message": {
                                "role": "assistant",
                                "content": completion,
                            },
                            "done": True,
                            "prompt_eval_count": 240,
                            "eval_count": eval_count,
                        }

                payload = (json.dumps(chunk) + "\n").encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/x-ndjson")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)
                return

            self.send_response(404)
            self.end_headers()

    srv = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    t = threading.Thread(target=srv.serve_forever, daemon=True)
    t.start()
    return srv, srv.server_port, state


def server_environment(repo_root, scratch, cfg_dir, engine_root, port, token, llm_debug):
    env = {
        "HOME": str(scratch),
        "PATH": "/usr/bin:/bin",
        "LYCAON_ADDR": f"127.0.0.1:{port}",
        "LYCAON_CONFIG_DIR": str(cfg_dir),
        "LYCAON_ENGINE_ROOT": str(engine_root),
        "LYCAON_API_TOKEN": token,
        "LYCAON_DEV": "1",
        "LYCAON_LLM_DEBUG": "1",
        "LYCAON_LLM_DEBUG_FILE": str(llm_debug),
        "NO_PROXY": "127.0.0.1,localhost",
    }
    doc_core_candidates = sorted((repo_root / "lycaon-den" / "src-tauri" / "binaries").glob("pw-document-core*"))
    if doc_core_candidates:
        env["LYCAON_DOCUMENT_CORE_BINARY"] = str(doc_core_candidates[0])
    assert "PW_PORTABLE_PYTHON_IMAGE_DIR" not in env
    assert "PW_PORTABLE_PYTHON_ENGINE_DIR" not in env
    return env


def open_build_session(client, prov_port, ws, project):
    client.req("POST", "/v1/providers", {
        "id": "ollama",
        "kind": "ollama",
        "base_url": f"http://127.0.0.1:{prov_port}/v1",
        "requires_api_key": False,
        "models": [{"id": "qual-deterministic"}],
    })
    _, proj = client.req("POST", "/v1/projects", {
        "name": project,
        "roots": [{"path": str(ws), "is_primary": True}],
    })
    proj_id = proj["id"]
    _, sess = client.req("POST", "/v1/sessions", {
        "project_id": proj_id,
        "posture": "build",
        "provider_id": "ollama",
        "model": "qual-deterministic",
    })
    return proj_id, sess["id"]


RECEIPTS = ("executions.jsonl", "admissions.jsonl", "publications.jsonl")


def archive_run(cfg_dir: Path, out_dir: Path, *, skip_unreadable: bool):
    """Preserve receipts and the large, marked stdout evidence before restart."""
    receipts_dir = out_dir / "receipts"
    receipts_dir.mkdir(parents=True, exist_ok=True)
    for name in RECEIPTS:
        for path in cfg_dir.rglob(name):
            shutil.copy2(path, receipts_dir / name)

    retained = out_dir / "retained-output"
    retained.mkdir(parents=True, exist_ok=True)
    blobs = []
    for path in sorted(cfg_dir.rglob("*")):
        if not path.is_file() or path.stat().st_size <= 65000:
            continue
        try:
            text = path.read_text(encoding="utf-8", errors="ignore")
        except OSError:
            if skip_unreadable:
                continue
            raise
        if "PY09_RETAINED_STDOUT_BEGIN" in text and "PY09_RETAINED_STDOUT_END" in text:
            dest = retained / f"retained-stdout-{path.name}.txt"
            shutil.copy2(path, dest)
            blobs.append({
                "source_rel": str(path.relative_to(cfg_dir)),
                "archived_file": str(dest.relative_to(out_dir)),
                "bytes": path.stat().st_size,
                "sha256": sha256_file(dest),
            })
    if not blobs:
        raise AssertionError(f"no retained stdout blob (>65KB with PY09_RETAINED_STDOUT_BEGIN/END) found in {cfg_dir}")
    return blobs


def archive_reopened_session(client, session_id, out_dir: Path):
    """Return the API artifacts actually written, separate from UI observations."""
    base = f"/v1/sessions/{session_id}"
    artifacts = []
    for suffix, name in (("", "session"), ("/messages", "messages")):
        _, payload = client.req("GET", base + suffix)
        path = out_dir / f"api-reopen-{name}.json"
        path.write_text(json.dumps(payload, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        artifacts.append(path.name)
    export = out_dir / "api-reopen-export.md"
    export.write_text(client.req_text("GET", base + "/export"), encoding="utf-8")
    return [*artifacts, export.name]

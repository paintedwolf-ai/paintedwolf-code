"""A fixed, credential-free streamable HTTP MCP service for one installed test."""
from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import threading
import uuid
from urllib.parse import urlsplit

from ..records import CaseUnavailable


PROVIDER = "qualification"
TOOL = "mcp_qualification_read_sample"
ARGS = {"sample": "public"}
DEFINITION = {"name": "read_sample", "description": "Read the public qualification sample.",
              "inputSchema": {"type": "object", "properties": {"sample": {"type": "string", "enum": ["public"]}},
                              "required": ["sample"], "additionalProperties": False},
              "annotations": {"readOnlyHint": True, "openWorldHint": False}}


class Fixture:
    def __init__(self):
        self.mcp_marker = "Public sample " + uuid.uuid4().hex[:10]
        self.ref = None
        self.git_routes = {}
        self.events = []
        self.lock = threading.Lock()

    def serve_repository(self, bare):
        refs = (bare / "info/refs").read_bytes()
        lines = [row.split(b"\t") for row in refs.splitlines()]
        main = [value for value, name in lines if name == b"refs/heads/main"]
        if len(main) != 1 or len(main[0]) != 40 or not all(c in b"0123456789abcdef" for c in main[0]):
            raise ValueError("local qualification repository did not yield one public main ref")
        self.ref = main[0].decode("ascii")
        self.git_routes = {"/repo.git/info/refs": refs, "/repo.git/HEAD": (bare / "HEAD").read_bytes()}

    def record(self, event):
        with self.lock:
            if len(self.events) >= 96:
                raise ValueError("MCP fixture observation limit exceeded")
            self.events.append(event)

    def rpc(self, body):
        method = body.get("method")
        if body.get("jsonrpc") != "2.0" or not isinstance(method, str):
            raise ValueError("invalid fixture request")
        params = body.get("params", {})
        if method == "server/discover":
            # This fixture speaks the initialized-session protocol still supported by the published SDK.
            result = {"supportedVersions": ["2025-11-25"], "capabilities": {"tools": {}}, "resultType": "complete"}
        elif method == "initialize":
            version = params.get("protocolVersion")
            if version not in {"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"}:
                raise ValueError("unsupported MCP protocol version")
            result = {"protocolVersion": version, "serverInfo": {"name": "installed-local-fixture", "version": "1.0"},
                      "capabilities": {"tools": {}}}
        elif method == "notifications/initialized":
            self.record(method)
            return None
        elif method == "tools/list":
            result = {"tools": [DEFINITION]}
        elif method == "tools/call" and params.get("name") == "read_sample" and params.get("arguments") == ARGS:
            result = {"content": [{"type": "text", "text": self.mcp_marker}]}
        elif method == "ping":
            result = {}
        else:
            return {"jsonrpc": "2.0", "id": body.get("id"), "error": {"code": -32601, "message": "Unsupported request"}}
        self.record(method)
        return {"jsonrpc": "2.0", "id": body["id"], "result": result}

    def __enter__(self):
        fixture = self

        class Handler(BaseHTTPRequestHandler):
            def respond(self, status, raw=b"", kind="application/json"):
                self.send_response(status)
                self.send_header("Content-Type", kind)
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_POST(self):
                self.connection.settimeout(5)
                if self.headers.get("Authorization") or self.headers.get("Cookie"):
                    fixture.record("credential-refused")
                    self.respond(403)
                    return
                if self.path != "/mcp":
                    self.respond(403)
                    return
                try:
                    size = int(self.headers.get("Content-Length", "0"))
                    if not 0 < size <= 32768:
                        raise ValueError("size")
                    answer = fixture.rpc(json.loads(self.rfile.read(size)))
                except (ValueError, KeyError, TypeError, OSError):
                    self.respond(400)
                    return
                self.respond(202 if answer is None else 200, b"" if answer is None else json.dumps(answer).encode())

            def do_GET(self):
                if self.headers.get("Authorization") or self.headers.get("Cookie"):
                    fixture.record("credential-refused")
                    self.respond(403)
                elif self.path == "/mcp":
                    self.respond(405)
                elif (path := urlsplit(self.path).path) in fixture.git_routes:
                    fixture.record("public-refs" if path.endswith("/refs") else "public-head")
                    self.respond(200, fixture.git_routes[path], "text/plain")
                else:
                    self.respond(404)

            def log_message(self, *_):
                pass

        self.listener = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.port = self.listener.server_port
        self.origin = "http://127.0.0.1:" + str(self.port)
        self.thread = threading.Thread(target=self.listener.serve_forever, daemon=True)
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.listener.shutdown()
        self.listener.server_close()
        self.thread.join(3)


@contextmanager
def device_provider(fixture):
    directory = Path.home() / ".config/paintedwolf"
    directory.mkdir(mode=0o700, parents=True, exist_ok=True)
    if directory.resolve() != directory or directory.stat().st_uid != os.getuid() or directory.stat().st_mode & 0o077:
        raise CaseUnavailable("MCP fixture requires the private disposable device profile")
    path = directory / "mcp.yaml"
    content = json.dumps({"providers": [{"id": PROVIDER, "enabled": True, "url": fixture.origin + "/mcp",
                                         "tool_loading": "always"}]}).encode() + b"\n"
    try:
        descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    except FileExistsError:
        raise CaseUnavailable("existing MCP device settings occupy the disposable profile") from None
    try:
        with os.fdopen(descriptor, "wb") as output:
            output.write(content)
        yield
    finally:
        if path.is_symlink() or path.read_bytes() != content:
            raise ValueError("MCP device configuration changed during the fixture")
        path.unlink()

"""Offline contracts verifying SidecarSessionClient HTTP error handling."""

from __future__ import annotations

from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path
import sys
import threading
import unittest
import urllib.error

ROOT = Path(__file__).resolve().parents[3]
BENCHMARK_DIR = ROOT / "scripts/coordinator-benchmark"


class SidecarSessionClientExecutionTests(unittest.TestCase):
    def test_refused_post_raises_http_error_naming_request_and_preserving_readable_body(self):
        request_path = "/v1/sessions/demo/action"
        answer_body = json.dumps({"error": "conflict", "detail": "session already active"})

        class _RefusalHandler(BaseHTTPRequestHandler):
            def do_POST(self) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                if length > 0:
                    self.rfile.read(length)
                payload = answer_body.encode("utf-8")
                self.send_response(409, "Conflict")
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

            def log_message(self, format: str, *args: object) -> None:
                return

        benchmark_dir = str(BENCHMARK_DIR)
        added_path = benchmark_dir not in sys.path
        if added_path:
            sys.path.insert(0, benchmark_dir)
        try:
            from grounding.sidecar_runtime import SidecarSessionClient
        finally:
            if added_path:
                sys.path.remove(benchmark_dir)

        server = HTTPServer(("127.0.0.1", 0), _RefusalHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            client = SidecarSessionClient(f"http://127.0.0.1:{server.server_port}")
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                client.request(request_path, {"action": "start"})
            err = ctx.exception
            try:
                self.assertEqual(err.code, 409)
                self.assertIn("POST", err.msg)
                self.assertIn(request_path, err.msg)
                self.assertIn(answer_body, err.msg)
                self.assertEqual(err.read().decode("utf-8"), answer_body)
            finally:
                err.close()
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

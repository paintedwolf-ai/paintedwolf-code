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
    def _load_client_class(self):
        benchmark_dir = str(BENCHMARK_DIR)
        added_path = benchmark_dir not in sys.path
        prior_modules = set(sys.modules)
        if added_path:
            sys.path.insert(0, benchmark_dir)

        def _restore_import_state() -> None:
            for name in list(sys.modules):
                if name not in prior_modules:
                    sys.modules.pop(name, None)
            if added_path and benchmark_dir in sys.path:
                sys.path.remove(benchmark_dir)

        self.addCleanup(_restore_import_state)
        from grounding.sidecar_runtime import SidecarSessionClient

        return SidecarSessionClient

    def test_refused_requests_raise_http_error_naming_method_path_and_preserving_readable_body(self):
        cases = (
            ("POST", "/v1/sessions/demo/action", {"action": "start"}, 409, "Conflict",
             json.dumps({"error": "conflict", "detail": "session already active"})),
            ("PATCH", "/v1/sessions/demo/config", {"mode": "strict"}, 422, "Unprocessable Entity",
             json.dumps({"error": "invalid", "detail": "unsupported mode"})),
            ("GET", "/v1/sessions/demo/status", None, 403, "Forbidden",
             json.dumps({"error": "forbidden", "detail": "token lacks scope"})),
        )
        observed_requests: list[tuple[str, str]] = []
        responses_by_key = {(method, path): (code, reason, body) for method, path, _, code, reason, body in cases}

        class _RefusalHandler(BaseHTTPRequestHandler):
            def _handle_refusal(self, method: str) -> None:
                length = int(self.headers.get("Content-Length", "0"))
                if length > 0:
                    self.rfile.read(length)
                observed_requests.append((method, self.path))
                code, reason, answer_body = responses_by_key[(method, self.path)]
                payload = answer_body.encode("utf-8")
                self.send_response(code, reason)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

            def do_GET(self) -> None:
                self._handle_refusal("GET")

            def do_POST(self) -> None:
                self._handle_refusal("POST")

            def do_PATCH(self) -> None:
                self._handle_refusal("PATCH")

            def log_message(self, format: str, *args: object) -> None:
                return

        client_cls = self._load_client_class()
        server = HTTPServer(("127.0.0.1", 0), _RefusalHandler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            client = client_cls(f"http://127.0.0.1:{server.server_port}")
            for method, request_path, body, expected_code, _reason, answer_body in cases:
                with self.subTest(method=method, path=request_path):
                    with self.assertRaises(urllib.error.HTTPError) as ctx:
                        client.request(request_path, body, method=method)
                    err = ctx.exception
                    try:
                        self.assertEqual(err.code, expected_code)
                        self.assertIn(method, err.msg)
                        self.assertIn(request_path, err.msg)
                        self.assertIn(answer_body, err.msg)
                        self.assertEqual(err.read().decode("utf-8"), answer_body)
                    finally:
                        err.close()
            self.assertEqual(observed_requests, [(method, path) for method, path, *_ in cases])
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

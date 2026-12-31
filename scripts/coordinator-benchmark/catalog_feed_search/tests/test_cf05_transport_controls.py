"""Verify CF05 mutation, page and event transport contracts on disposable fixtures."""

from contextlib import contextmanager
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import subprocess
import tempfile
import threading
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch
from urllib.parse import parse_qs, urlsplit
from uuid import UUID

from catalog_feed_search.families import cf05_sidecar_harness as cfs
from host_route_stub import host_route


@contextmanager
def _server():
    calls = []
    release = threading.Event()

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *_args):
            pass

        def _handle(self):
            count = int(self.headers.get("Content-Length", "0"))
            payload = json.loads(self.rfile.read(count)) if count else None
            try:
                parsed = urlsplit(host_route(self.command, self.path))
            except AssertionError as refusal:
                return self._send(400, json.dumps({"code": "invalid_query", "message": str(refusal)}).encode())
            query = parse_qs(parsed.query)
            calls.append((self.command, parsed.path, query, payload, self.headers.get("Authorization")))
            if parsed.path == "/v1/events":
                after = (query.get("after") or [""])[0]
                if after == "expired":
                    return self._send(410, b'{"code":"cursor_expired"}')
                if after == "not-json":
                    return self._send(400, b"bad cursor")
                self.send_response(200)
                self.send_header("Content-Type", "text/event-stream")
                self.end_headers()
                self.wfile.write(b": comment\n\ndata: \n\ndata: invalid\n\ndata: []\n\n")
                self.wfile.write(b'data: {"topic":"wake","cursor":"next/+="}\n\n')
                self.wfile.write(b'data: {"topic":"source_changed","cursor":"done"}\n\n')
                self.wfile.flush()
                release.wait()
                self.close_connection = True
                return
            if parsed.path.endswith("/source/walk"):
                cursor = (query.get("cursor") or [""])[0]
                body = {"baseline": "presentation", "commit_available": True}
                if not cursor:
                    body.update(files=[{"path": "first.txt"}], git_changes=[{"id": "same"}, {"id": ""}],
                                next_cursor="p2/+")
                else:
                    body.update(files=[{"path": "last.txt"}, None], git_changes=[{"id": "same"}, {"id": "other"}])
                return self._send(200, json.dumps(body).encode())
            self._send(200, b'{"ok":true}')

        def _send(self, status, body):
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        do_GET = _handle
        do_POST = _handle
        do_PUT = _handle
        do_DELETE = _handle

    srv = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=srv.serve_forever, daemon=True)
    thread.start()
    try:
        yield f"http://127.0.0.1:{srv.server_port}", calls
    finally:
        release.set()
        srv.shutdown()
        srv.server_close()
        thread.join()


class TestCF05SidecarTransport(unittest.TestCase):
    def test_source_mutations_and_walks_preserve_identity_over_real_loopback_http(self) -> None:
        with _server() as (url, calls):
            client = cfs.CF05SidecarClient(url, "synthetic")
            client.create_source_entry("project", "root", "first.txt", operation_id="create")
            client.write_source_file("project", "root", "first.txt", "pending", "before", operation_id="write")
            client.rename_source_entry("project", "root", "first.txt", "renamed.txt", operation_id="rename")
            client.copy_source_entry("project", "root", "renamed.txt", "dir/spaced name.txt")
            client.delete_source_entry("project", "root", "dir/spaced name.txt", recursive=True, operation_id="delete")
            client.open_editor_document("project", "root", "renamed.txt", client_id="owned-editor")
            client.observe_editor_document("project", "doc")
            walk = client.get_source_walk_all("project")

        self.assertEqual(walk, {"baseline": "presentation", "files": [{"path": "first.txt"}, {"path": "last.txt"}],
                                "commit_available": True, "git_changes": [{"id": "same"}, {"id": "other"}]})
        self.assertTrue(all(call[-1] == "Bearer synthetic" for call in calls))
        source = "/v1/projects/project/source"
        self.assertEqual(calls[0][:4], ("POST", source, {}, {"operation_id": "create", "root_id": "root",
                                                           "path": "first.txt", "kind": "file"}))
        self.assertEqual(calls[1][3]["base_sha256"], "before")
        self.assertEqual(calls[1][3]["encoding"], "utf-8")
        self.assertEqual(calls[2][3]["from"], "first.txt")
        self.assertEqual(calls[2][3]["to"], "renamed.txt")
        self.assertEqual(UUID(calls[3][3]["operation_id"]).version, 4)
        self.assertEqual(calls[4][:3], ("DELETE", source, {"root_id": ["root"], "path": ["dir/spaced name.txt"],
                                                          "recursive": ["true"], "operation_id": ["delete"]}))
        self.assertEqual(calls[5][3], {"path": "renamed.txt", "root_id": "root", "client_id": "owned-editor"})
        self.assertTrue(calls[6][1].endswith("/doc/observe"))
        self.assertEqual(calls[-1][2]["cursor"], ["p2/+"])

    def test_cursor_cycles_and_page_cap_cannot_qualify_a_partial_walk(self) -> None:
        client = cfs.CF05SidecarClient("http://127.0.0.1:1", "synthetic")
        with patch.object(client.driver, "list_source_walk", side_effect=[
            {"next_cursor": "one"}, {"next_cursor": "two"}, {"next_cursor": "one"},
        ]):
            with self.assertRaisesRegex(RuntimeError, "repeated a continuation cursor"):
                client.get_source_walk_all("project")
        with patch.object(client.driver, "list_source_walk",
                          side_effect=[{"next_cursor": f"cursor-{i}"} for i in range(50)]) as page:
            with self.assertRaisesRegex(RuntimeError, "did not finish within 50 pages"):
                client.get_source_walk_all("project")
        self.assertEqual(page.call_count, 50)

    def test_sse_resume_and_refusal_preserve_scope_and_close_owned_stream(self) -> None:
        with _server() as (url, calls):
            client = cfs.CF05SidecarClient(url, "synthetic")
            live = cfs.CursorSSESubscriber(url, "synthetic", project_id="selected", client_id="owned", after="prior/+=")
            live.start()
            try:
                self.assertTrue(live.wait_ready(max_wait_s=3))
                frames, matched = live.wait_for_frames(lambda items: len(items) == 2, max_wait_s=3)
                self.assertTrue(matched)
                self.assertEqual(live.frames(), frames)
                self.assertEqual(live.last_cursor(), "done")
                self.assertEqual(live.http_status, 200)
            finally:
                live.close()
            self.assertFalse(live._thread.is_alive())
            self.assertEqual(calls[0][2], {"project_id": ["selected"], "client_id": ["owned"], "after": ["prior/+="]})
            self.assertEqual(client.probe_sse_cursor("selected", after="expired"), (410, {"code": "cursor_expired"}))
            self.assertEqual(client.probe_sse_cursor("selected", after="not-json"), (400, {"raw": "bad cursor"}))
            rejected = cfs.CursorSSESubscriber(url, "synthetic", project_id="selected", after="expired")
            rejected.start()
            try:
                self.assertFalse(rejected.wait_ready(max_wait_s=3))
                self.assertEqual(rejected.http_status, 410)
                self.assertEqual(rejected.error_body, {"code": "cursor_expired"})
                self.assertEqual(rejected.wait_for_frames(lambda items: bool(items), max_wait_s=3), ([], False))
            finally:
                rejected.close()

    def test_launcher_records_binary_and_disposable_profile_and_cleans_startup_timeout(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve(strict=True)
            binary = root / "engine"
            binary.write_bytes(b"isolated engine")
            product = root / "product"
            (product / "schemas").mkdir(parents=True)
            process = Mock(pid=42)
            process.poll.return_value = None
            response = Mock(status=200)
            response.__enter__ = Mock(return_value=response)
            response.__exit__ = Mock(return_value=False)
            with patch.object(cfs.subprocess, "Popen", return_value=process) as popen, \
                    patch.object(cfs.urllib.request, "urlopen", return_value=response) as request, \
                    patch.dict(os.environ, {"LYCAON_HOST_ONLY": "unrelated", "LYCAON_API_TOKEN": "ambient"}):
                sidecar = cfs.start_isolated_sidecar(binary_path=binary, d1_worktree=product, state_dir=root / "state")
                try:
                    self.assertEqual(sidecar.launch_receipt()["binary_sha256"], cfs.file_sha256(binary))
                    self.assertEqual(sidecar.launch_receipt()["pid"], 42)
                    self.assertNotIn("token", sidecar.launch_receipt())
                    env = popen.call_args.kwargs["env"]
                    self.assertEqual(env["LYCAON_CONFIG_ROOT"], str(product))
                    self.assertEqual(env["LYCAON_CONFIG_DIR"], str(root / "state" / "config"))
                    self.assertNotIn("LYCAON_HOST_ONLY", env)
                    self.assertNotEqual(env["LYCAON_API_TOKEN"], "ambient")
                    self.assertEqual(request.call_args.args[0].headers["Authorization"], f"Bearer {sidecar.token}")
                    self.assertTrue(popen.call_args.kwargs["stdout"].closed)
                finally:
                    sidecar.close()
            process.terminate.assert_called_once()
            timeout_proc = Mock(pid=43)
            timeout_proc.poll.return_value = None
            timeout_proc.wait.side_effect = [subprocess.TimeoutExpired("engine", 10), 0]
            with patch.object(cfs.subprocess, "Popen", return_value=timeout_proc), \
                    patch.object(cfs.urllib.request, "urlopen") as request:
                with self.assertRaisesRegex(TimeoutError, "did not become healthy"):
                    cfs.start_isolated_sidecar(binary_path=binary, d1_worktree=product, state_dir=root / "bad",
                                               ready_timeout_s=0)
                request.assert_not_called()
            timeout_proc.terminate.assert_called_once()
            timeout_proc.kill.assert_called_once()

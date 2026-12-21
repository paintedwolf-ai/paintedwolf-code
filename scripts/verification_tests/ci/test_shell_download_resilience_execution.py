"""Deterministic tests for scripts/lib/download.sh resilience and fail-fast contracts."""
from __future__ import annotations

import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import signal
import socket
import stat
import subprocess
import tempfile
import threading
import time
import unittest

REPO_ROOT = Path(__file__).resolve().parents[3]
DOWNLOAD_SCRIPT = REPO_ROOT / "scripts" / "lib" / "download.sh"


class _ScenarioServer:
    """Local HTTP server executing scripted per-attempt response handlers."""

    def __init__(self, handler_fn):
        self.requests: list[str] = []
        self.lock = threading.Lock()
        self.first_request_seen = threading.Event()
        parent = self

        class _Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, format: str, *args) -> None:  # noqa: A002
                return

            def do_GET(self) -> None:  # noqa: N802
                with parent.lock:
                    attempt = len(parent.requests) + 1
                    parent.requests.append(self.path)
                handler_fn(self, attempt)
                parent.first_request_seen.set()

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)

    @property
    def url(self) -> str:
        host, port = self._server.server_address
        return f"http://{host}:{port}/artifact.bin"

    def __enter__(self) -> _ScenarioServer:
        self._thread.start()
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        self._server.shutdown()
        self._server.server_close()
        self._thread.join(timeout=5)


def _run_download(
    args: list[str],
    *,
    env_overrides: dict[str, str] | None = None,
) -> subprocess.CompletedProcess[str]:
    env = os.environ.copy()
    env.setdefault("PW_DOWNLOAD_BASE_DELAY_SECONDS", "0.02")
    env.setdefault("PW_DOWNLOAD_MAX_DELAY_SECONDS", "0.1")
    env.setdefault("PW_DOWNLOAD_NO_JITTER", "1")
    if env_overrides:
        env.update(env_overrides)
    return subprocess.run(
        ["bash", str(DOWNLOAD_SCRIPT), *args],
        cwd=str(REPO_ROOT),
        env=env,
        capture_output=True,
        text=True,
        check=False,
        timeout=30,
    )


def _dir_entries(directory: Path) -> list[str]:
    return sorted(entry.name for entry in directory.iterdir())


class ShellDownloadResilienceTests(unittest.TestCase):
    def test_short_read_after_headers_recovers_atomically_with_sha256(self) -> None:
        payload = b"painted-wolf-download-resilience-payload-" * 2048
        expected_sha = hashlib.sha256(payload).hexdigest()

        def handle(req: BaseHTTPRequestHandler, attempt: int) -> None:
            if attempt == 1:
                # Send valid 200 headers with full Content-Length, then drop mid-body.
                req.send_response(200)
                req.send_header("Content-Length", str(len(payload)))
                req.send_header("Connection", "close")
                req.end_headers()
                req.wfile.write(payload[: len(payload) // 3])
                req.wfile.flush()
                req.close_connection = True
                try:
                    req.connection.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass
                return
            req.send_response(200)
            req.send_header("Content-Length", str(len(payload)))
            req.send_header("Connection", "close")
            req.end_headers()
            req.wfile.write(payload)

        with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest_dir = Path(tmp) / "out"
            dest = dest_dir / "payload.bin"
            res = _run_download(["--sha256", expected_sha, "--url", server.url, "--output", str(dest)])
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(len(server.requests), 2)
            self.assertEqual(dest.read_bytes(), payload)
            self.assertEqual(_dir_entries(dest_dir), ["payload.bin"])

    def test_transient_503_and_429_recover_on_retry(self) -> None:
        payload = b"transient-recovery-bytes"
        expected_sha = hashlib.sha256(payload).hexdigest()

        for status, extra_headers in [
            (503, {}),
            (429, {"Retry-After": "0"}),
        ]:
            with self.subTest(status=status):
                def handle(req: BaseHTTPRequestHandler, attempt: int, code=status, hdrs=extra_headers) -> None:
                    if attempt == 1:
                        req.send_response(code)
                        req.send_header("Content-Length", "5")
                        req.send_header("Connection", "close")
                        for k, v in hdrs.items():
                            req.send_header(k, v)
                        req.end_headers()
                        req.wfile.write(b"retry")
                        return
                    req.send_response(200)
                    req.send_header("Content-Length", str(len(payload)))
                    req.send_header("Connection", "close")
                    req.end_headers()
                    req.wfile.write(payload)

                with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
                    dest_dir = Path(tmp) / "out"
                    dest = dest_dir / "file.bin"
                    res = _run_download(["--sha256", expected_sha, "--url", server.url, "--output", str(dest)])
                    self.assertEqual(res.returncode, 0, msg=res.stderr)
                    self.assertEqual(len(server.requests), 2)
                    self.assertEqual(dest.read_bytes(), payload)
                    self.assertEqual(_dir_entries(dest_dir), ["file.bin"])

    def test_retry_after_exceeding_remaining_budget_stops_immediately(self) -> None:
        def handle(req: BaseHTTPRequestHandler, _attempt: int) -> None:
            req.send_response(429)
            req.send_header("Retry-After", "60")
            req.send_header("Content-Length", "0")
            req.send_header("Connection", "close")
            req.end_headers()

        with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest_dir = Path(tmp) / "out"
            dest = dest_dir / "file.bin"
            started = time.monotonic()
            res = _run_download(["--max-time", "3", "--url", server.url, "--output", str(dest)])
            elapsed = time.monotonic() - started
            self.assertNotEqual(res.returncode, 0)
            self.assertLess(elapsed, 2.5, f"must stop immediately when Retry-After exceeds budget; took {elapsed:.2f}s")
            self.assertEqual(len(server.requests), 1)
            self.assertIn("Retry-After", res.stderr)
            self.assertFalse(dest.exists())
            self.assertEqual(_dir_entries(dest_dir), [])

    def test_four_attempt_ceiling_stops_after_four_transient_failures(self) -> None:
        def handle(req: BaseHTTPRequestHandler, _attempt: int) -> None:
            req.send_response(503)
            req.send_header("Content-Length", "0")
            req.send_header("Connection", "close")
            req.end_headers()

        with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest_dir = Path(tmp) / "out"
            dest = dest_dir / "file.bin"
            res = _run_download(["--url", server.url, "--output", str(dest)])
            self.assertEqual(res.returncode, 22)
            self.assertEqual(len(server.requests), 4)
            self.assertFalse(dest.exists())
            self.assertEqual(_dir_entries(dest_dir), [])

    def test_terminal_404_fails_fast_on_first_attempt(self) -> None:
        def handle(req: BaseHTTPRequestHandler, _attempt: int) -> None:
            req.send_response(404)
            req.send_header("Content-Length", "9")
            req.send_header("Connection", "close")
            req.end_headers()
            req.wfile.write(b"not found")

        with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest_dir = Path(tmp) / "out"
            dest = dest_dir / "missing.bin"
            res = _run_download(["--url", server.url, "--output", str(dest)])
            self.assertEqual(res.returncode, 22)
            self.assertEqual(len(server.requests), 1)
            self.assertFalse(dest.exists())
            self.assertEqual(_dir_entries(dest_dir), [])

    def test_size_cap_exceeded_fails_fast_without_retry(self) -> None:
        payload = b"x" * 4096

        def handle(req: BaseHTTPRequestHandler, _attempt: int) -> None:
            req.send_response(200)
            req.send_header("Content-Length", str(len(payload)))
            req.send_header("Connection", "close")
            req.end_headers()
            req.wfile.write(payload)

        with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest_dir = Path(tmp) / "out"
            dest = dest_dir / "oversize.bin"
            res = _run_download(["--max-filesize", "1024", "--url", server.url, "--output", str(dest)])
            self.assertEqual(res.returncode, 63)
            self.assertEqual(len(server.requests), 1)
            self.assertFalse(dest.exists())
            self.assertEqual(_dir_entries(dest_dir), [])

    def test_sha256_mismatch_fails_fast_without_publishing(self) -> None:
        payload = b"corrupted-payload-bytes"

        def handle(req: BaseHTTPRequestHandler, _attempt: int) -> None:
            req.send_response(200)
            req.send_header("Content-Length", str(len(payload)))
            req.send_header("Connection", "close")
            req.end_headers()
            req.wfile.write(payload)

        with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest_dir = Path(tmp) / "out"
            dest = dest_dir / "bad.bin"
            res = _run_download(["--sha256", "0" * 64, "--url", server.url, "--output", str(dest)])
            self.assertNotEqual(res.returncode, 0)
            self.assertEqual(len(server.requests), 1)
            self.assertIn("sha256 mismatch", res.stderr)
            self.assertFalse(dest.exists())
            self.assertEqual(_dir_entries(dest_dir), [])

    def test_tls_and_certificate_errors_never_retry(self) -> None:
        for curl_exit in (35, 51, 60, 77, 83):
            with self.subTest(curl_exit=curl_exit), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                stub_bin = root / "bin"
                stub_bin.mkdir()
                calls_log = root / "calls.log"
                stub_curl = stub_bin / "curl"
                stub_curl.write_text(
                    "#!/usr/bin/env bash\n"
                    f'printf "call\\n" >> "{calls_log}"\n'
                    f"exit {curl_exit}\n",
                    encoding="utf-8",
                )
                stub_curl.chmod(stub_curl.stat().st_mode | stat.S_IXUSR)
                dest_dir = root / "out"
                dest = dest_dir / "cert.bin"
                res = _run_download(
                    ["--url", "https://example.invalid/file", "--output", str(dest)],
                    env_overrides={"PATH": f"{stub_bin}:{os.environ.get('PATH', '')}"},
                )
                self.assertEqual(res.returncode, curl_exit)
                self.assertEqual(len(calls_log.read_text(encoding="utf-8").splitlines()), 1)
                self.assertFalse(dest.exists())
                self.assertEqual(_dir_entries(dest_dir), [])

    def test_sigterm_during_backoff_cancels_promptly_and_cleans_temp_files(self) -> None:
        def handle(req: BaseHTTPRequestHandler, _attempt: int) -> None:
            req.send_response(503)
            req.send_header("Retry-After", "30")
            req.send_header("Content-Length", "0")
            req.send_header("Connection", "close")
            req.end_headers()

        with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest_dir = Path(tmp) / "out"
            dest = dest_dir / "cancel.bin"
            proc = subprocess.Popen(
                ["bash", str(DOWNLOAD_SCRIPT), "--max-time", "60", "--url", server.url, "--output", str(dest)],
                cwd=str(REPO_ROOT),
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            )
            try:
                self.assertTrue(server.first_request_seen.wait(timeout=5), "server never saw first request")
                # Give the script a brief moment to enter backoff sleep.
                time.sleep(0.2)
                started = time.monotonic()
                proc.send_signal(signal.SIGTERM)
                proc.wait(timeout=5)
                elapsed = time.monotonic() - started
            finally:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait(timeout=5)
                if proc.stdout:
                    proc.stdout.close()
                if proc.stderr:
                    proc.stderr.close()

            self.assertLess(elapsed, 3.0, f"SIGTERM during backoff must exit promptly; took {elapsed:.2f}s")
            self.assertIn(proc.returncode, (143, -signal.SIGTERM))
            self.assertFalse(dest.exists())
            self.assertEqual(_dir_entries(dest_dir), [])


if __name__ == "__main__":
    unittest.main()

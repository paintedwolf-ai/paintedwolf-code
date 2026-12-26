"""Deterministic tests for scripts/lib/download.sh resilience and fail-fast contracts."""
from __future__ import annotations

import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import os
from pathlib import Path
import re
import signal
import socket
import stat
import subprocess
import tempfile
import threading
import unittest

REPO_ROOT = Path(__file__).resolve().parents[3]
DOWNLOAD_SCRIPT = REPO_ROOT / "scripts" / "lib" / "download.sh"


class _ScenarioServer:
    """Local HTTP server executing scripted per-attempt response handlers."""

    def __init__(self, handler_fn):
        self.requests: list[str] = []
        self.lock = threading.Lock()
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

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), _Handler)
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)

    @property
    def url(self) -> str:
        host, port = self._server.server_address
        return f"http://{host}:{port}/artifact.bin"

    def url_with(self, *, userinfo: str = "", path: str = "/artifact.bin", query: str = "") -> str:
        host, port = self._server.server_address
        auth = f"{userinfo}@" if userinfo else ""
        suffix = f"?{query}" if query else ""
        return f"http://{auth}{host}:{port}{path}{suffix}"

    def __enter__(self) -> _ScenarioServer:
        self._thread.start()
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        self._server.shutdown()
        self._server.server_close()
        self._thread.join()


def _run_download(
    args: list[str],
    *,
    env_overrides: dict[str, str] | None = None,
) -> subprocess.CompletedProcess[str]:
    env = os.environ.copy()
    if env_overrides:
        env.update(env_overrides)
    return subprocess.run(
        ["bash", str(DOWNLOAD_SCRIPT), *args],
        cwd=str(REPO_ROOT),
        env=env,
        capture_output=True,
        text=True,
        check=False,
    )


def _dir_entries(directory: Path) -> list[str]:
    return sorted(entry.name for entry in directory.iterdir())


class ShellDownloadResilienceTests(unittest.TestCase):
    def test_short_read_after_headers_recovers_atomically_with_sha256(self) -> None:
        payload = b"painted-wolf-download-resilience-payload-" * 2048
        expected_sha = hashlib.sha256(payload).hexdigest()

        def handle(req: BaseHTTPRequestHandler, attempt: int) -> None:
            if attempt == 1:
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
            res = _run_download(
                ["--retry-delay", "0", "--sha256", expected_sha, "--url", server.url, "--output", str(dest)]
            )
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
                    res = _run_download(
                        ["--retry-delay", "0", "--sha256", expected_sha, "--url", server.url, "--output", str(dest)]
                    )
                    self.assertEqual(res.returncode, 0, msg=res.stderr)
                    self.assertEqual(len(server.requests), 2)
                    self.assertEqual(dest.read_bytes(), payload)
                    self.assertEqual(_dir_entries(dest_dir), ["file.bin"])

    def test_retry_after_exceeding_remaining_budget_stops_immediately(self) -> None:
        for retry_after in ("60", "999999999999999999999999999999"):
            with self.subTest(retry_after=retry_after):
                def handle(req: BaseHTTPRequestHandler, _attempt: int, hdr=retry_after) -> None:
                    req.send_response(429)
                    req.send_header("Retry-After", hdr)
                    req.send_header("Content-Length", "0")
                    req.send_header("Connection", "close")
                    req.end_headers()

                with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
                    dest_dir = Path(tmp) / "out"
                    dest = dest_dir / "file.bin"
                    res = _run_download(["--max-time", "3", "--url", server.url, "--output", str(dest)])
                    self.assertNotEqual(res.returncode, 0)
                    self.assertEqual(len(server.requests), 1)
                    self.assertIn("Retry-After", res.stderr)
                    self.assertIn("exceeds remaining budget", res.stderr)
                    self.assertFalse(dest.exists())
                    self.assertEqual(_dir_entries(dest_dir), [])

    def test_retry_after_is_floor_for_growing_backoff_within_budget(self) -> None:
        pause_re = re.compile(r"retrying in ([0-9]+(?:\.[0-9]+)?)s")

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            stub_bin = root / "bin"
            stub_bin.mkdir()
            stub_sleep = stub_bin / "sleep"
            stub_sleep.write_text("#!/usr/bin/env bash\nexit 0\n", encoding="utf-8")
            stub_sleep.chmod(stub_sleep.stat().st_mode | stat.S_IXUSR)
            env = {"PATH": f"{stub_bin}:{os.environ.get('PATH', '')}"}

            for label, retry_after, min_first in [
                ("zero", "0", 0.75),
                ("one", "1", 1.0),
                ("two", "2", 2.0),
                ("absent", None, 0.75),
            ]:
                with self.subTest(case=label):
                    def handle(req: BaseHTTPRequestHandler, _attempt: int, hdr=retry_after) -> None:
                        req.send_response(503)
                        if hdr is not None:
                            req.send_header("Retry-After", hdr)
                        req.send_header("Content-Length", "0")
                        req.send_header("Connection", "close")
                        req.end_headers()

                    with _ScenarioServer(handle) as server:
                        dest_dir = root / f"out-{label}"
                        dest = dest_dir / "file.bin"
                        res = _run_download(
                            ["--retry-delay", "1", "--max-time", "60", "--url", server.url, "--output", str(dest)],
                            env_overrides=env,
                        )
                        self.assertEqual(res.returncode, 22, msg=res.stderr)
                        self.assertEqual(len(server.requests), 4)
                        pauses = [float(match) for match in pause_re.findall(res.stderr)]
                        self.assertEqual(len(pauses), 3, msg=res.stderr)
                        self.assertGreaterEqual(pauses[0], min_first, msg=res.stderr)
                        if retry_after == "2":
                            self.assertEqual(pauses[0], 2.0, msg=res.stderr)
                            self.assertGreaterEqual(pauses[1], 2.0, msg=res.stderr)
                            self.assertGreater(pauses[2], pauses[1], msg=res.stderr)
                        else:
                            self.assertGreater(pauses[1], pauses[0], msg=res.stderr)
                            self.assertGreater(pauses[2], pauses[1], msg=res.stderr)
                        self.assertFalse(dest.exists())
                        self.assertEqual(_dir_entries(dest_dir), [])

            for label, retry_after, expected_source, max_requests in [
                ("long-retry-after", "60", "Retry-After", 1),
                ("backoff-exceeds-budget", "0", "backoff", 3),
            ]:
                with self.subTest(case=label):
                    def handle(req: BaseHTTPRequestHandler, _attempt: int, hdr=retry_after) -> None:
                        req.send_response(503)
                        req.send_header("Retry-After", hdr)
                        req.send_header("Content-Length", "0")
                        req.send_header("Connection", "close")
                        req.end_headers()

                    with _ScenarioServer(handle) as server:
                        dest_dir = root / f"out-{label}"
                        dest = dest_dir / "file.bin"
                        res = _run_download(
                            ["--retry-delay", "1", "--max-time", "3", "--url", server.url, "--output", str(dest)],
                            env_overrides=env,
                        )
                        self.assertEqual(res.returncode, 22, msg=res.stderr)
                        self.assertLessEqual(len(server.requests), max_requests, msg=res.stderr)
                        self.assertIn(expected_source, res.stderr)
                        self.assertIn("exceeds remaining budget", res.stderr)
                        pauses = [float(match) for match in pause_re.findall(res.stderr)]
                        self.assertTrue(all(pause < 3.0 for pause in pauses), msg=res.stderr)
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
            res = _run_download(["--retry-delay", "0", "--url", server.url, "--output", str(dest)])
            self.assertEqual(res.returncode, 22)
            self.assertEqual(len(server.requests), 4)
            self.assertFalse(dest.exists())
            self.assertEqual(_dir_entries(dest_dir), [])

    def test_terminal_404_fails_fast_and_redacts_url_credentials_and_query(self) -> None:
        def handle(req: BaseHTTPRequestHandler, _attempt: int) -> None:
            req.send_response(404)
            req.send_header("Content-Length", "9")
            req.send_header("Connection", "close")
            req.end_headers()
            req.wfile.write(b"not found")

        with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest_dir = Path(tmp) / "out"
            dest = dest_dir / "missing.bin"
            sensitive_url = server.url_with(
                userinfo="user:top-secret-pass",
                path="/signed/artifact.bin",
                query="sig=super-secret-token",
            )
            res = _run_download(["--retry-delay", "0", "--url", sensitive_url, "--output", str(dest)])
            self.assertEqual(res.returncode, 22)
            self.assertEqual(len(server.requests), 1)
            combined = res.stdout + res.stderr
            self.assertNotIn("top-secret-pass", combined)
            self.assertNotIn("super-secret-token", combined)
            self.assertIn("/signed/artifact.bin", res.stderr)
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
            res = _run_download(
                ["--retry-delay", "0", "--max-filesize", "1024", "--url", server.url, "--output", str(dest)]
            )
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
            res = _run_download(
                ["--retry-delay", "0", "--sha256", "0" * 64, "--url", server.url, "--output", str(dest)]
            )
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
                    ["--retry-delay", "0", "--url", "https://example.invalid/file", "--output", str(dest)],
                    env_overrides={"PATH": f"{stub_bin}:{os.environ.get('PATH', '')}"},
                )
                self.assertEqual(res.returncode, curl_exit)
                self.assertEqual(len(calls_log.read_text(encoding="utf-8").splitlines()), 1)
                self.assertFalse(dest.exists())
                self.assertEqual(_dir_entries(dest_dir), [])

    def test_sigterm_during_backoff_cancels_and_cleans_temp_files(self) -> None:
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
                assert proc.stderr is not None
                entered_backoff = False
                for line in proc.stderr:
                    if "retrying in 30s" in line:
                        entered_backoff = True
                        break
                self.assertTrue(entered_backoff, "download helper did not log backoff entry")
                proc.send_signal(signal.SIGTERM)
                proc.wait()
            finally:
                if proc.poll() is None:
                    proc.kill()
                    proc.wait()
                if proc.stdout:
                    proc.stdout.close()
                if proc.stderr:
                    proc.stderr.close()

            self.assertEqual(len(server.requests), 1)
            self.assertIn(proc.returncode, (143, -signal.SIGTERM))
            self.assertFalse(dest.exists())
            self.assertEqual(_dir_entries(dest_dir), [])

    def test_no_location_rejects_3xx_redirect_without_publishing(self) -> None:
        def handle(req: BaseHTTPRequestHandler, _attempt: int) -> None:
            body = b"redirect body must not be published"
            req.send_response(302)
            req.send_header("Location", "/elsewhere.bin")
            req.send_header("Content-Length", str(len(body)))
            req.send_header("Connection", "close")
            req.end_headers()
            req.wfile.write(body)

        with _ScenarioServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest_dir = Path(tmp) / "out"
            dest = dest_dir / "redirect.bin"
            res = _run_download(
                ["--no-location", "--retry-delay", "0", "--url", server.url, "--output", str(dest)]
            )
            self.assertEqual(res.returncode, 22)
            self.assertEqual(len(server.requests), 1)
            self.assertIn("HTTP 302", res.stderr)
            self.assertFalse(dest.exists())
            self.assertEqual(_dir_entries(dest_dir), [])

    def test_https_enforces_https_only_redirect_proto(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            stub_bin = root / "bin"
            stub_bin.mkdir()
            args_log = root / "curl-args.log"
            stub_curl = stub_bin / "curl"
            stub_curl.write_text(
                "#!/usr/bin/env bash\n"
                f'printf "%s\\n" "$@" > "{args_log}"\n'
                'out=""\n'
                'while [[ $# -gt 0 ]]; do\n'
                '  case "$1" in\n'
                '    -o|--output) out="$2"; shift 2 ;;\n'
                '    *) shift ;;\n'
                '  esac\n'
                'done\n'
                'printf "ok-bytes" > "${out}"\n'
                'printf "200"\n'
                "exit 0\n",
                encoding="utf-8",
            )
            stub_curl.chmod(stub_curl.stat().st_mode | stat.S_IXUSR)
            dest_dir = root / "out"
            dest = dest_dir / "secure.bin"
            res = _run_download(
                ["--retry-delay", "0", "--url", "https://example.invalid/file.bin", "--output", str(dest)],
                env_overrides={"PATH": f"{stub_bin}:{os.environ.get('PATH', '')}"},
            )
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual(dest.read_bytes(), b"ok-bytes")
            argv = args_log.read_text(encoding="utf-8").splitlines()
            self.assertIn("--proto-redir", argv)
            proto_idx = argv.index("--proto-redir")
            self.assertEqual(argv[proto_idx + 1], "=https")


if __name__ == "__main__":
    unittest.main()

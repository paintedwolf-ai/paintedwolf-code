"""Deterministic HTTP download resilience and adopter contract tests."""

from __future__ import annotations

import datetime as dt
import email.utils
import errno
import hashlib
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import io
import os
from pathlib import Path
import socket
import ssl
import tempfile
import threading
import unittest
from unittest.mock import patch
import urllib.error

from ci_policy import decide_sidecar_transport as sidecar_transport
from ci_policy import download as dl
from ci_policy import search_reference
from linux_release import arch_substrate, nix_runner, r2_objects, repository_withdrawal
from nix_cache import r2 as nix_r2
import release_distribution
from release_distribution_contract import remote_document
from release_upgrade import feeds as upgrade_feeds
from release_upgrade import prepare as upgrade_prepare
import release_withdrawal

SCRIPTS_ROOT = Path(__file__).resolve().parents[2]


class _FixtureServer:
    """Thread-backed local HTTP/1.1 server with scripted per-request behaviors."""

    def __init__(self, handler_fn):
        self._handler_fn = handler_fn
        self.requests: list[tuple[str, dict[str, str]]] = []
        outer = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def do_GET(self):
                outer.requests.append((self.path, {k.lower(): v for k, v in self.headers.items()}))
                outer._handler_fn(self, len(outer.requests))

            def log_message(self, format, *args):
                return

        self._server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self._server.server_port}"
        self._thread = threading.Thread(target=self._server.serve_forever, daemon=True)

    def __enter__(self):
        self._thread.start()
        return self

    def __exit__(self, *_exc):
        self._server.shutdown()
        self._server.server_close()
        self._thread.join()


class _Clock:
    def __init__(self, start: float = 100.0):
        self.value = start

    def now(self) -> float:
        return self.value

    def advance(self, seconds: float) -> None:
        self.value += seconds


class DownloadResilienceTests(unittest.TestCase):
    def test_truncated_body_after_headers_retries_and_publishes_atomically(self):
        payload = b"hello world " * 4096
        expected = hashlib.sha256(payload).hexdigest()

        def handle(req, attempt):
            req.send_response(200)
            req.send_header("Content-Length", str(len(payload)))
            req.end_headers()
            if attempt == 1:
                req.wfile.write(payload[:1024])
                req.wfile.flush()
                req.close_connection = True
                return
            req.wfile.write(payload)

        clock = _Clock()
        sleeps: list[float] = []
        with _FixtureServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest = Path(tmp) / "artifact.bin"
            result = dl.download_file(
                server.url + "/truncated",
                dest,
                max_bytes=len(payload),
                sha256=expected,
                chunk_size=512,
                sleep=lambda s: (sleeps.append(s), clock.advance(s)),
                monotonic=clock.now,
                jitter=lambda d: d,
            )
            self.assertEqual(result, dest)
            self.assertEqual(dest.read_bytes(), payload)
            self.assertEqual(len(server.requests), 2)
            self.assertEqual(sleeps, [1.0])
            self.assertEqual([p.name for p in Path(tmp).iterdir()], ["artifact.bin"])

    def test_http_503_and_429_retry_after_recover_with_bounded_backoff(self):
        payload = b"recovered-payload"
        fixed_now = dt.datetime(2026, 12, 21, 5, 0, 0, tzinfo=dt.timezone.utc)
        http_date = email.utils.format_datetime(fixed_now + dt.timedelta(seconds=2), usegmt=True)

        def handle(req, attempt):
            if attempt == 1:
                req.send_response(503)
                req.send_header("Content-Length", "0")
                req.end_headers()
            elif attempt == 2:
                req.send_response(429)
                req.send_header("Retry-After", "3")
                req.send_header("Content-Length", "0")
                req.end_headers()
            elif attempt == 3:
                req.send_response(429)
                req.send_header("Retry-After", http_date)
                req.send_header("Content-Length", "0")
                req.end_headers()
            else:
                req.send_response(200)
                req.send_header("Content-Length", str(len(payload)))
                req.end_headers()
                req.wfile.write(payload)

        clock = _Clock()
        sleeps: list[float] = []
        with _FixtureServer(handle) as server:
            body = dl.fetch_bytes(
                server.url + "/retry",
                sha256=hashlib.sha256(payload).hexdigest(),
                total_timeout=60.0,
                sleep=lambda s: (sleeps.append(s), clock.advance(s)),
                monotonic=clock.now,
                now=lambda: fixed_now,
                jitter=lambda d: d,
            )
            self.assertEqual(body, payload)
            self.assertEqual(len(server.requests), 4)
            self.assertEqual(sleeps, [1.0, 3.0, 4.0])

    def test_retry_after_is_floor_for_growing_backoff_within_budget(self):
        for label, retry_after, expected_sleeps in (
            ("zero", "0", [1.0, 2.0, 4.0]),
            ("one", "1", [1.0, 2.0, 4.0]),
            ("two", "2", [2.0, 2.0, 4.0]),
            ("absent", None, [1.0, 2.0, 4.0]),
        ):
            def handle(req, _attempt, hdr=retry_after):
                req.send_response(503)
                if hdr is not None:
                    req.send_header("Retry-After", hdr)
                req.send_header("Content-Length", "0")
                req.end_headers()

            clock = _Clock()
            sleeps: list[float] = []
            with self.subTest(case=label), _FixtureServer(handle) as server:
                with self.assertRaises(urllib.error.HTTPError) as ctx:
                    dl.fetch_bytes(
                        server.url + "/floor",
                        total_timeout=60.0,
                        sleep=lambda s: (sleeps.append(s), clock.advance(s)),
                        monotonic=clock.now,
                        jitter=lambda d: d,
                    )
                self.assertEqual(ctx.exception.code, 503)
                self.assertEqual(len(server.requests), 4)
                self.assertEqual(sleeps, expected_sleeps)

        def handle_zero(req, _attempt):
            req.send_response(503)
            req.send_header("Retry-After", "0")
            req.send_header("Content-Length", "0")
            req.end_headers()

        clock = _Clock()
        sleeps = []
        with self.subTest(case="backoff-exceeds-budget"), _FixtureServer(handle_zero) as server:
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                dl.fetch_bytes(
                    server.url + "/budget",
                    total_timeout=3.0,
                    sleep=lambda s: (sleeps.append(s), clock.advance(s)),
                    monotonic=clock.now,
                    jitter=lambda d: d,
                )
            self.assertEqual(ctx.exception.code, 503)
            self.assertEqual(len(server.requests), 2)
            self.assertEqual(sleeps, [1.0])

    def test_retry_after_exceeding_remaining_budget_stops_immediately(self):
        for header_value in ("120", "9999999999999", "9" * 400):
            def handle(req, _attempt, value=header_value):
                req.send_response(429)
                req.send_header("Retry-After", value)
                req.send_header("Content-Length", "0")
                req.end_headers()

            clock = _Clock()
            sleeps: list[float] = []
            with self.subTest(retry_after=header_value), _FixtureServer(handle) as server:
                with self.assertRaises(urllib.error.HTTPError) as ctx:
                    dl.fetch_bytes(
                        server.url + "/rate-limited",
                        total_timeout=30.0,
                        sleep=sleeps.append,
                        monotonic=clock.now,
                        jitter=lambda d: d,
                    )
                self.assertEqual(ctx.exception.code, 429)
                self.assertEqual(len(server.requests), 1)
                self.assertEqual(sleeps, [])

        self.assertIsNone(dl._retry_after_seconds({"Retry-After": "-5"}))
        self.assertIsNone(dl._retry_after_seconds({"Retry-After": "nan"}))
        self.assertEqual(dl._retry_after_seconds({"Retry-After": "inf"}), float("inf"))

    def test_backoff_exceeding_remaining_budget_and_exhausted_attempts(self):
        def handle(req, _attempt):
            req.send_response(503)
            req.send_header("Content-Length", "0")
            req.end_headers()

        clock = _Clock()
        sleeps: list[float] = []
        with _FixtureServer(handle) as server:
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                dl.fetch_bytes(
                    server.url + "/tight-budget",
                    total_timeout=0.5,
                    base_delay=5.0,
                    sleep=sleeps.append,
                    monotonic=clock.now,
                    jitter=lambda d: d,
                )
            self.assertEqual(ctx.exception.code, 503)
            self.assertEqual(len(server.requests), 1)
            self.assertEqual(sleeps, [])

        clock = _Clock()
        sleeps.clear()
        with _FixtureServer(handle) as server:
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                dl.fetch_bytes(
                    server.url + "/always-503",
                    total_timeout=60.0,
                    sleep=lambda s: (sleeps.append(s), clock.advance(s)),
                    monotonic=clock.now,
                    jitter=lambda d: d,
                )
            self.assertEqual(ctx.exception.code, 503)
            self.assertEqual(len(server.requests), 4)
            self.assertEqual(sleeps, [1.0, 2.0, 4.0])

    def test_total_deadline_enforced_across_trickling_and_stalled_bodies(self):
        clock = _Clock()
        timeouts_set: list[float] = []

        class FakeSock:
            def settimeout(self, value: float) -> None:
                timeouts_set.append(value)

        class TricklingResponse:
            def __init__(self, chunks):
                self._chunks = list(chunks)
                self.fp = type("FP", (), {"raw": type("Raw", (), {"_sock": FakeSock()})()})()

            def read(self, _size=-1):
                clock.advance(4.0)
                return self._chunks.pop(0) if self._chunks else b""

            def __enter__(self):
                return self

            def __exit__(self, *_exc):
                return False

        with tempfile.TemporaryDirectory() as tmp:
            dest = Path(tmp) / "trickle.bin"
            with patch("urllib.request.urlopen", return_value=TricklingResponse([b"a", b"b", b"c"])):
                with self.assertRaises(TimeoutError):
                    dl.download_file(
                        "https://example.invalid/trickle",
                        dest,
                        socket_timeout=10.0,
                        total_timeout=6.0,
                        max_attempts=1,
                        monotonic=clock.now,
                    )
            self.assertFalse(dest.exists())
            self.assertEqual(list(Path(tmp).iterdir()), [])
            self.assertEqual(timeouts_set, [6.0, 2.0])

        # Stalled body after headers: socket timeout fires and respects remaining budget.
        stalled_clock = _Clock()
        stalled_timeouts: list[float] = []

        class StalledSock:
            def settimeout(self, value: float) -> None:
                stalled_timeouts.append(value)

        class StalledResponse:
            def __init__(self):
                self.fp = type("FP", (), {"raw": type("Raw", (), {"_sock": StalledSock()})()})()

            def read(self, _size=-1):
                stalled_clock.advance(5.0)
                raise TimeoutError("timed out")

            def __enter__(self):
                return self

            def __exit__(self, *_exc):
                return False

        with patch("urllib.request.urlopen", return_value=StalledResponse()):
            with self.assertRaises(TimeoutError):
                dl.fetch_bytes(
                    "https://example.invalid/stalled",
                    socket_timeout=10.0,
                    total_timeout=5.0,
                    max_attempts=4,
                    monotonic=stalled_clock.now,
                )
        self.assertEqual(stalled_timeouts, [5.0])

        # Real HTTP/1.1 trickling response: 1 byte per server tick with 1 MiB chunk_size
        # must return control via read1 between transport reads and enforce total_timeout.
        send_second = threading.Event()
        release_server = threading.Event()
        observed_chunks: list[bytes] = []
        trickle_clock = _Clock(0.0)

        def trickle_handle(req, _attempt):
            req.send_response(200)
            req.send_header("Content-Length", "100")
            req.end_headers()
            try:
                req.wfile.write(b"a")
                req.wfile.flush()
                send_second.wait()
                req.wfile.write(b"b")
                req.wfile.flush()
                release_server.wait()
            except OSError:
                pass

        class ObservedStream:
            def __init__(self, real):
                self._real = real
                self.fp = getattr(real, "fp", None)
                self.length = getattr(real, "length", None)

            def read1(self, size=-1):
                chunk = self._real.read1(size)
                self.length = getattr(self._real, "length", None)
                if chunk:
                    observed_chunks.append(chunk)
                    trickle_clock.advance(3.0)
                    if len(observed_chunks) == 1:
                        send_second.set()
                return chunk

            def read(self, _size=-1):
                raise AssertionError("expected incremental read1, not blocking read")

            def __enter__(self):
                self._real.__enter__()
                return self

            def __exit__(self, *exc):
                return self._real.__exit__(*exc)

        with _FixtureServer(trickle_handle) as server, tempfile.TemporaryDirectory() as tmp:
            dest = Path(tmp) / "trickle-http.bin"
            try:
                with self.assertRaises(TimeoutError):
                    dl.download_file(
                        server.url + "/trickle",
                        dest,
                        chunk_size=1 << 20,
                        socket_timeout=60.0,
                        total_timeout=5.0,
                        max_attempts=1,
                        open_response=lambda timeout: ObservedStream(
                            dl._open_response(
                                server.url + "/trickle",
                                headers=None,
                                no_redirect=False,
                                https_only=False,
                                timeout=timeout,
                                opener=None,
                            )
                        ),
                        monotonic=trickle_clock.now,
                    )
            finally:
                send_second.set()
                release_server.set()
            self.assertEqual(observed_chunks, [b"a", b"b"])
            self.assertFalse(dest.exists())
            self.assertEqual(list(Path(tmp).iterdir()), [])

    def test_cross_origin_redirect_strips_credentials_while_same_origin_preserves(self):
        def target_handle(req, _attempt):
            req.send_response(200)
            req.send_header("Content-Length", "2")
            req.end_headers()
            req.wfile.write(b"ok")

        with _FixtureServer(target_handle) as target_server:
            def origin_handle(req, _attempt):
                if req.path == "/cross":
                    req.send_response(302)
                    req.send_header("Location", target_server.url + "/final")
                    req.send_header("Content-Length", "0")
                    req.end_headers()
                elif req.path == "/same":
                    req.send_response(302)
                    req.send_header("Location", "/local")
                    req.send_header("Content-Length", "0")
                    req.end_headers()
                else:
                    req.send_response(200)
                    req.send_header("Content-Length", "4")
                    req.end_headers()
                    req.wfile.write(b"same")

            with _FixtureServer(origin_handle) as origin_server:
                headers = {"Authorization": "Bearer secret", "Cookie": "session=abc", "X-Trace": "1"}
                self.assertEqual(dl.fetch_bytes(origin_server.url + "/cross", headers=headers), b"ok")
                self.assertNotIn("authorization", target_server.requests[0][1])
                self.assertNotIn("cookie", target_server.requests[0][1])
                self.assertEqual(target_server.requests[0][1].get("x-trace"), "1")

                self.assertEqual(dl.fetch_bytes(origin_server.url + "/same", headers=headers), b"same")
                self.assertEqual(origin_server.requests[-1][1].get("authorization"), "Bearer secret")
                self.assertEqual(origin_server.requests[-1][1].get("cookie"), "session=abc")

    def test_default_user_agent_and_403_fail_fast(self):
        def handle(req, _attempt):
            if req.path == "/forbidden":
                req.send_response(403)
                req.send_header("Content-Length", "0")
                req.end_headers()
                return
            req.send_response(200)
            req.send_header("Content-Length", "2")
            req.end_headers()
            req.wfile.write(b"ok")

        with _FixtureServer(handle) as server:
            self.assertEqual(dl.fetch_bytes(server.url + "/default"), b"ok")
            self.assertEqual(server.requests[0][1].get("user-agent"), dl.DEFAULT_USER_AGENT)

            self.assertEqual(
                dl.fetch_bytes(server.url + "/custom", headers={"User-Agent": "custom-client/2"}),
                b"ok",
            )
            self.assertEqual(server.requests[1][1].get("user-agent"), "custom-client/2")

            with self.assertRaises(urllib.error.HTTPError) as ctx:
                dl.fetch_bytes(server.url + "/forbidden")
            self.assertEqual(ctx.exception.code, 403)
            self.assertEqual(len(server.requests), 3)

    def test_terminal_404_size_cap_sha256_redirect_and_https_fail_fast(self):
        def handle(req, _attempt):
            if req.path == "/missing":
                req.send_response(404)
                req.send_header("Content-Length", "0")
                req.end_headers()
            elif req.path == "/redirect":
                req.send_response(302)
                req.send_header("Location", "/final")
                req.send_header("Content-Length", "0")
                req.end_headers()
            elif req.path == "/big":
                data = b"x" * 100
                req.send_response(200)
                req.send_header("Content-Length", str(len(data)))
                req.end_headers()
                req.wfile.write(data)
            else:
                data = b"actual-bytes"
                req.send_response(200)
                req.send_header("Content-Length", str(len(data)))
                req.end_headers()
                req.wfile.write(data)

        with _FixtureServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                dl.fetch_bytes(server.url + "/missing")
            self.assertEqual(ctx.exception.code, 404)
            self.assertEqual(len(server.requests), 1)

            dest = Path(tmp) / "out.bin"
            with self.assertRaisesRegex(ValueError, "size bound"):
                dl.download_file(server.url + "/big", dest, max_bytes=16)
            self.assertFalse(dest.exists())
            self.assertEqual(list(Path(tmp).iterdir()), [])
            self.assertEqual(len(server.requests), 2)

            with self.assertRaisesRegex(ValueError, "digest mismatch"):
                dl.download_file(server.url + "/ok", dest, sha256="0" * 64)
            self.assertFalse(dest.exists())
            self.assertEqual(list(Path(tmp).iterdir()), [])
            self.assertEqual(len(server.requests), 3)

            with self.assertRaisesRegex(ValueError, "digest mismatch"):
                dl.fetch_bytes(server.url + "/ok", sha256="0" * 64)
            self.assertEqual(len(server.requests), 4)

            with self.assertRaisesRegex(ValueError, "must not follow redirects"):
                dl.fetch_bytes(server.url + "/redirect", no_redirect=True)
            self.assertEqual(len(server.requests), 5)

            with self.assertRaisesRegex(ValueError, "requires an HTTPS URL"):
                dl.fetch_bytes(server.url + "/ok", https_only=True)
            self.assertEqual(len(server.requests), 5)

            handler = dl._PolicyRedirectHandler(https_only=True)
            with self.assertRaisesRegex(ValueError, "redirect requires HTTPS"):
                handler.redirect_request(None, None, 302, "Found", {}, "http://example.invalid/x")

    def test_certificate_permanent_dns_and_deadline_errors_never_retry(self):
        for terminal in (
            urllib.error.URLError(ssl.SSLCertVerificationError(1, "cert failed")),
            urllib.error.URLError(socket.gaierror(socket.EAI_NONAME, "Name or service not known")),
            urllib.error.URLError(OSError(errno.EINVAL, "invalid argument")),
        ):
            calls = 0

            def fail_once(*_args, err=terminal, **_kwargs):
                nonlocal calls
                calls += 1
                raise err

            with self.subTest(terminal=terminal), patch("urllib.request.urlopen", side_effect=fail_once):
                with self.assertRaises(urllib.error.URLError):
                    dl.fetch_bytes("https://example.invalid/terminal")
            self.assertEqual(calls, 1)

        with self.assertRaises(TimeoutError):
            dl.fetch_bytes("https://example.invalid/expired", total_timeout=0.0, monotonic=_Clock().now)

        with self.assertRaisesRegex(ValueError, "max_attempts"):
            dl.fetch_bytes("https://example.invalid/bad", max_attempts=0)

        self.assertFalse(dl._is_retryable(ssl.SSLError("tls failure")))
        self.assertFalse(dl._is_retryable(socket.gaierror(socket.EAI_NONAME, "no name")))
        self.assertTrue(dl._is_retryable(socket.gaierror(socket.EAI_AGAIN, "try again")))
        self.assertTrue(dl._is_retryable(urllib.error.URLError(ConnectionRefusedError("refused"))))
        self.assertTrue(dl._is_retryable(OSError(errno.ENETUNREACH, "network unreachable")))
        self.assertFalse(dl._is_retryable(OSError(errno.ENOENT, "no such file")))
        self.assertTrue(dl._is_retryable(http.client.RemoteDisconnected("closed")))
        self.assertIsNone(dl._retry_after_seconds({"Retry-After": "not-a-date"}))

    def test_stream_digest_recovers_from_truncated_body(self):
        payload = b"streamed-nar-content"
        expected = hashlib.sha256(payload).hexdigest()

        def handle(req, attempt):
            req.send_response(200)
            req.send_header("Content-Length", str(len(payload)))
            req.send_header("Cache-Control", "public, max-age=31536000, immutable")
            req.end_headers()
            if attempt == 1:
                req.wfile.write(payload[:5])
                req.wfile.flush()
                req.close_connection = True
                return
            req.wfile.write(payload)

        seen_headers: list[str] = []
        with _FixtureServer(handle) as server:
            size, digest = dl.stream_digest(
                server.url + "/nar",
                max_bytes=len(payload),
                on_response=lambda resp: seen_headers.append(resp.headers.get("Cache-Control", "")),
                sleep=lambda _: None,
                jitter=lambda d: d,
            )
            self.assertEqual((size, digest), (len(payload), expected))
            self.assertEqual(len(server.requests), 2)
            self.assertEqual(len(seen_headers), 2)


class AdopterContractTests(unittest.TestCase):
    def test_adopters_delegate_through_shared_download_helper(self):
        payload = b"verified-bytes"
        digest = hashlib.sha256(payload).hexdigest()

        def handle(req, _attempt):
            if req.path == "/404":
                req.send_response(404)
                req.send_header("Content-Length", "0")
                req.end_headers()
                return
            if req.path == "/redir":
                req.send_response(302)
                req.send_header("Location", "/ok")
                req.send_header("Content-Length", "0")
                req.end_headers()
                return
            req.send_response(200)
            req.send_header("Content-Length", str(len(payload)))
            req.end_headers()
            req.wfile.write(payload)

        with _FixtureServer(handle) as server, tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.assertEqual(upgrade_feeds.read_bytes(server.url + "/ok", 1024), payload)
            self.assertIsNone(upgrade_feeds.read_bytes(server.url + "/404", 1024))
            with self.assertRaisesRegex(ValueError, "redirects"):
                upgrade_feeds.read_bytes(server.url + "/redir", 1024)

            self.assertEqual(remote_document.read_public(server.url + "/ok", 1024), payload)
            with self.assertRaisesRegex(ValueError, "redirects"):
                remote_document.read_public(server.url + "/redir", 1024)

            r2_objects.warm_absence(server.url + "/404")
            with self.assertRaisesRegex(ValueError, "unexpectedly exists"):
                r2_objects.warm_absence(server.url + "/ok")

            row = {
                "storage_prefix": "linux",
                "replacement": "a" * 64,
                "receipt": {"objects": [{"path": "ok", "size": len(payload), "sha256": digest}]},
            }
            with patch.object(repository_withdrawal, "download_file", side_effect=lambda _u, dst, **_k: Path(dst).write_bytes(payload)):
                repository_withdrawal.download(server.url, row, root / "repo")
            self.assertEqual((root / "repo/ok").read_bytes(), payload)
            self.assertEqual(repository_withdrawal.public_object(server.url, row, "g", "ok"), payload)

            with patch.dict(os.environ, {"DOWNLOAD_BASE_URL": server.url}):
                self.assertEqual(release_withdrawal.download("ok"), payload)

            with patch.object(search_reference, "download_file") as mock_dl:
                search_reference.download("https://example.invalid/rg.tar.gz", root / "rg.tar.gz")
                mock_dl.assert_called_once()
            with patch.object(arch_substrate, "download_file") as mock_dl:
                arch_substrate.download("https://example.invalid/arch.tar.gz", root / "arch.tar.gz", 1024)
                mock_dl.assert_called_once()
            with patch.object(nix_runner, "download_file") as mock_dl:
                nix_runner._download_installer("https://example.invalid/nix.tar.xz", root / "nix.tar.xz")
                mock_dl.assert_called_once()
            manifest = {"platforms": {upgrade_prepare.PLATFORM: {"url": "https://downloads.paintedwolf.dev/a.tar.gz"}}}
            with patch.object(upgrade_prepare, "download_file") as mock_dl:
                upgrade_prepare.fetch_archive(manifest, root / "upgrade.tar.gz")
                mock_dl.assert_called_once()
            with patch.object(dl, "fetch_bytes", return_value=payload) as mock_fb:
                self.assertEqual(release_distribution.storage_bytes("https://api.cloudflare.com/x", "tok"), payload)
                self.assertTrue(mock_fb.call_args.kwargs["no_redirect"])
                self.assertTrue(mock_fb.call_args.kwargs["https_only"])

    def test_stage_decide_heads_and_nix_cache_r2_adopters(self):
        spec = importlib.util.spec_from_file_location("stage_decide_heads", SCRIPTS_ROOT / "stage-decide-heads.py")
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        manifest = {
            "source": {"heads": {"repo": "owner/heads", "revision": "a" * 40}},
            "heads": {"turn-load": {"sha256": "b" * 64}},
        }
        with tempfile.TemporaryDirectory() as tmp:
            cache = Path(tmp) / "heads"
            with patch.object(module, "download_file", side_effect=lambda _u, dst, **_k: Path(dst).write_bytes(b"head")), \
                    patch.object(module, "verify"):
                module.download_heads(manifest, cache)
            self.assertEqual((cache / "turn-load.safetensors").read_bytes(), b"head")

        transport = object.__new__(nix_r2.R2Transport)
        transport.public = "https://downloads.paintedwolf.dev/nix-cache"
        nar_record = {"phase": "nar", "bytes": 4, "sha256": "a" * 64}
        meta_record = {"phase": "narinfo", "bytes": 4, "sha256": "a" * 64}

        class FakeResp:
            status = 200

            def __init__(self, headers):
                self.headers = headers

        def fake_stream(_url, *, on_response=None, **_kwargs):
            on_response(FakeResp({"Cache-Control": "public, max-age=31536000, immutable"}))
            return 4, "a" * 64

        with patch.object(nix_r2, "stream_digest", side_effect=fake_stream):
            transport.verify_public("nar/a.nar.xz", nar_record)

        def fake_meta(_url, *, on_response=None, **_kwargs):
            on_response(FakeResp({"Cache-Control": "no-store", "Age": "0", "CF-Cache-Status": "BYPASS"}))
            return 4, "a" * 64

        with patch.object(nix_r2, "stream_digest", side_effect=fake_meta):
            transport.verify_public("a.narinfo", meta_record)

        err = urllib.error.HTTPError("https://downloads.paintedwolf.dev/nix-cache/a.narinfo", 404, "missing", {}, None)
        with patch.object(nix_r2, "stream_digest", side_effect=err):
            with self.assertRaisesRegex(ValueError, "unavailable"):
                transport.verify_public("a.narinfo", meta_record)

    def test_decide_sidecar_transport_retries_signed_url_within_budget_without_token(self):
        api = sidecar_transport.ActionsAPI("secret-token")
        archive_url = "https://asset.example.test/signed.zip"
        clock = _Clock()
        sleeps: list[float] = []
        with tempfile.TemporaryDirectory() as tmp, patch.object(api, "opener") as opener:
            path = Path(tmp) / "archive.zip"
            opener.open.side_effect = [
                urllib.error.HTTPError("https://api.github.com", 302, "redirect", {"Location": archive_url}, None),
                http.client.IncompleteRead(b"part", 10),
                io.BytesIO(b"complete-archive"),
            ]
            api.download(
                99,
                path,
                sleep=lambda s: (sleeps.append(s), clock.advance(s)),
                monotonic=clock.now,
                jitter=lambda d: d,
            )
            self.assertEqual(path.read_bytes(), b"complete-archive")
            self.assertEqual(opener.open.call_count, 3)
            self.assertEqual(sleeps, [1.0])
            self.assertEqual(opener.open.call_args_list[0].args[0].get_header("Authorization"), "Bearer secret-token")
            self.assertEqual(opener.open.call_args_list[1].args, (archive_url,))
            self.assertEqual(opener.open.call_args_list[2].args, (archive_url,))

    def test_decide_sidecar_transport_initial_get_direct_body_and_shared_attempt_ceiling(self):
        archive_url = "https://asset.example.test/signed.zip"

        # 1. Transient failure on initial artifact GET -> retry -> 302 -> signed asset succeeds.
        api = sidecar_transport.ActionsAPI("secret-token")
        clock = _Clock()
        sleeps: list[float] = []
        with tempfile.TemporaryDirectory() as tmp, patch.object(api, "opener") as opener:
            path = Path(tmp) / "from-retry.zip"
            opener.open.side_effect = [
                urllib.error.HTTPError("https://api.github.com", 503, "unavailable", {}, None),
                urllib.error.HTTPError("https://api.github.com", 302, "redirect", {"Location": archive_url}, None),
                io.BytesIO(b"signed-bytes"),
            ]
            api.download(
                7,
                path,
                sleep=lambda s: (sleeps.append(s), clock.advance(s)),
                monotonic=clock.now,
                jitter=lambda d: d,
            )
            self.assertEqual(path.read_bytes(), b"signed-bytes")
            self.assertEqual(opener.open.call_count, 3)
            self.assertEqual(sleeps, [1.0])
            self.assertEqual(opener.open.call_args_list[0].args[0].get_header("Authorization"), "Bearer secret-token")
            self.assertEqual(opener.open.call_args_list[1].args[0].get_header("Authorization"), "Bearer secret-token")
            self.assertEqual(opener.open.call_args_list[2].args, (archive_url,))

        # 2. Direct 200 response with mid-stream truncation retries under the shared helper.
        api = sidecar_transport.ActionsAPI("secret-token")
        clock = _Clock()
        sleeps = []

        class TruncatedDirect:
            def __init__(self):
                self._sent = False
                self.length = 10

            def read1(self, _size=-1):
                if not self._sent:
                    self._sent = True
                    return b"part"
                return b""

            def __enter__(self):
                return self

            def __exit__(self, *_exc):
                return False

        with tempfile.TemporaryDirectory() as tmp, patch.object(api, "opener") as opener:
            path = Path(tmp) / "direct.zip"
            opener.open.side_effect = [TruncatedDirect(), io.BytesIO(b"full-direct")]
            api.download(
                8,
                path,
                sleep=lambda s: (sleeps.append(s), clock.advance(s)),
                monotonic=clock.now,
                jitter=lambda d: d,
            )
            self.assertEqual(path.read_bytes(), b"full-direct")
            self.assertEqual(opener.open.call_count, 2)
            self.assertEqual(sleeps, [1.0])
            self.assertEqual([p.name for p in Path(tmp).iterdir()], ["direct.zip"])

        # 3. Shared 4-attempt ceiling across initial GET (2x 503) + redirected signed URL (2x 503).
        api = sidecar_transport.ActionsAPI("secret-token")
        clock = _Clock()
        sleeps = []
        with tempfile.TemporaryDirectory() as tmp, patch.object(api, "opener") as opener:
            path = Path(tmp) / "exhausted.zip"
            opener.open.side_effect = [
                urllib.error.HTTPError("https://api.github.com", 503, "down", {}, None),
                urllib.error.HTTPError("https://api.github.com", 503, "down", {}, None),
                urllib.error.HTTPError("https://api.github.com", 302, "redirect", {"Location": archive_url}, None),
                urllib.error.HTTPError(archive_url, 503, "asset-down", {}, None),
                urllib.error.HTTPError(archive_url, 503, "asset-down", {}, None),
            ]
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                api.download(
                    9,
                    path,
                    sleep=lambda s: (sleeps.append(s), clock.advance(s)),
                    monotonic=clock.now,
                    jitter=lambda d: d,
                )
            self.assertEqual(ctx.exception.code, 503)
            self.assertEqual(opener.open.call_count, 5)
            self.assertEqual(sleeps, [1.0, 2.0, 4.0])
            self.assertFalse(path.exists())
            self.assertEqual(list(Path(tmp).iterdir()), [])
            self.assertEqual(opener.open.call_args_list[3].args, (archive_url,))
            self.assertEqual(opener.open.call_args_list[4].args, (archive_url,))

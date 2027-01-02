"""Unit tests for CF06 search-leg runners, types, and CLI."""

from __future__ import annotations

from contextlib import redirect_stderr, redirect_stdout
import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
import io
import json
from pathlib import Path
import tempfile
from threading import Thread
import unittest
import urllib.error

from catalog_feed_search.checker_types import Verdict
from catalog_feed_search.driver_sidecar import SidecarDriver
from catalog_feed_search.families.cf06_cli import (
    LEDGER_SIDECAR_COUNTS,
    build_parser,
    main,
    run_cf06_sidecar_suite,
)
from catalog_feed_search.families.cf06_types import (
    FamilySummary,
    RateLimitedTransport,
    build_code_dsl,
    wait_for_catalog_ready,
)
from host_route_stub import host_route


class _FakeTransport:
    """In-memory fake SidecarTransport for unit testing CF06 runners and CLI."""

    def __init__(self) -> None:
        self.projects: dict[str, list[Path]] = {}
        self.sessions: dict[str, str] = {}
        self.messages: list[tuple[str, str, str]] = []  # (pid, sid, text)
        self.next_pid = 0
        self.next_sid = 0

    def request(self, path: str, payload: dict[str, object] | None = None, *, method: str = "POST") -> dict[str, object]:
        path = host_route(method, path)
        if path == "/v1/projects" and method == "POST":
            self.next_pid += 1
            pid = f"proj-{self.next_pid}"
            roots_in = (payload or {}).get("roots") or []
            root_paths = [Path(str(r["path"])) for r in roots_in if isinstance(r, dict)]
            self.projects[pid] = root_paths
            return {
                "id": pid,
                "roots": [{"id": f"root-{i}", "path": str(p)} for i, p in enumerate(root_paths)],
            }
        if path == "/v1/sessions" and method == "POST":
            self.next_sid += 1
            sid = f"sess-{self.next_sid}"
            self.sessions[sid] = str((payload or {}).get("project_id") or "")
            return {"id": sid}
        if path.startswith("/v1/sessions/") and path.endswith("/prompts") and method == "POST":
            sid = path.split("/")[3]
            pid = self.sessions.get(sid, "")
            self.messages.append((pid, sid, str((payload or {}).get("text") or "")))
            return {"accepted": True}
        if path.startswith("/v1/sessions/") and method == "DELETE":
            sid = path.split("/")[3]
            self.sessions.pop(sid, None)
            self.messages = [m for m in self.messages if m[1] != sid]
            return {"deleted": True}
        if path.endswith("/source/index"):
            return {"revision": 1, "coverage": [{"root_id": "root-0", "state": "ready", "discovery_complete": True, "refreshing": False}]}
        if "/source/search?" in path:
            return {"revision": 1, "matches": [], "coverage": [{"root_id": "root-0", "state": "ready"}]}
        if path == "/v1/search":
            q = str((payload or {}).get("query") or "")
            origin = str((payload or {}).get("origin_project_id") or "")
            if "kind:bogus" in q or "kind:invalid" in q or "kind:code kind:symbol" in q or "NOT kind:code" in q:
                raise urllib.error.HTTPError(
                    path, 400, "bad query", hdrs={}, fp=io.BytesIO(b'{"code":"search_query_invalid"}'),
                )  # type: ignore[arg-type]
            if (payload or {}).get("cursor") == "invalid-cursor-token":
                raise urllib.error.HTTPError(path, 400, "bad cursor", hdrs={}, fp=io.BytesIO(b"{}"))  # type: ignore[arg-type]
            if origin == "00000000-0000-0000-0000-000000000000":
                raise urllib.error.HTTPError(path, 404, "not found", hdrs={}, fp=io.BytesIO(b"{}"))  # type: ignore[arg-type]
            if "kind:message" in q:
                tok = q.split()[-1]
                hits = [
                    {"hit_id": f"m-{i}", "hit_kind": "message", "project_id": pid, "snippet": txt}
                    for i, (pid, _, txt) in enumerate(self.messages)
                    if pid == origin and tok in txt
                ]
                return {"status": "complete", "hits": hits, "issues": []}
            return {"status": "complete", "hits": [], "issues": []}
        if path.endswith("/editor-documents") and method == "POST":
            return {"id": "doc-1", "revision": 1}
        if "/editor-documents/" in path and method == "PUT":
            return {"id": "doc-1", "revision": 2}
        return {}

    def request_raw(self, path: str, payload: dict[str, object] | None = None, *, method: str = "POST") -> tuple[bytes, dict[str, str]]:
        return b"", {"x-export-truncated": "false"}


class _CrossProjectTransport(_FakeTransport):
    def request(self, path: str, payload: dict[str, object] | None = None, *, method: str = "POST") -> dict[str, object]:
        result = super().request(path, payload, method=method)
        query = str((payload or {}).get("query") or "")
        if path == "/v1/search" and "s08postok_" in query and not result.get("hits"):
            result["hits"] = [{"project_id": "other-project", "hit_kind": "message", "snippet": query.split()[-1]}]
        return result


def _loopback_handler(transport: _FakeTransport, token: str):
    class Handler(BaseHTTPRequestHandler):
        def _request(self) -> None:
            if self.headers.get("Authorization") != f"Bearer {token}":
                self.send_error(401)
                return
            length = int(self.headers.get("Content-Length", "0"))
            payload = json.loads(self.rfile.read(length)) if length else None
            try:
                result = transport.request(self.path, payload, method=self.command)
            except urllib.error.HTTPError as exc:
                try:
                    self.send_error(exc.code)
                finally:
                    exc.close()
                return
            body = json.dumps(result).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        do_GET = do_POST = do_DELETE = _request

        def log_message(self, *_):
            pass

    return Handler


class TestCF06TypesAndCLI(unittest.TestCase):
    def test_family_summary_accounting_and_gap_rate(self) -> None:
        s = FamilySummary(family_id="S01", lane="sidecar", planned=4, edges_planned=2)
        s.record_verdict(Verdict.PASS)
        s.record_verdict(Verdict.PASS_DECLARED_GAP, ("catalog_refreshing",))
        s.record_verdict(Verdict.DEFECT)
        s.record_verdict(Verdict.UNKNOWN)
        s.record_edge(True)
        s.record_edge(False, {"edge": "e2"})
        d = s.to_dict()
        self.assertEqual(d["executed"], 4)
        self.assertEqual(d["passed"], 2)
        self.assertEqual(d["failed"], 1)
        self.assertEqual(d["inconclusive"], 1)
        self.assertEqual(d["declared_gap_counts"], {"catalog_refreshing": 1})
        self.assertAlmostEqual(float(d["declared_gap_rate"]), 0.25)
        self.assertEqual(d["edges_passed"], 1)
        self.assertEqual(d["edges_failed"], 1)

    def test_build_code_dsl_formats_literal_regex_and_path(self) -> None:
        self.assertEqual(build_code_dsl("alpha"), "alpha")
        self.assertEqual(build_code_dsl("(a|b)", regex=True), '"(a|b)"')
        self.assertEqual(build_code_dsl("alpha", path_filters=("src/",)), "alpha path:src/")

    def test_wait_for_catalog_ready_returns_on_ready(self) -> None:
        driver = SidecarDriver(_FakeTransport())
        res = wait_for_catalog_ready(driver, "proj-1", timeout_s=1.0, poll_s=0.01)
        self.assertEqual(res["revision"], 1)

    def test_ledger_sidecar_counts_match_campaign_ledger(self) -> None:
        self.assertEqual(
            LEDGER_SIDECAR_COUNTS,
            {"S01": 300, "S02": 200, "S03": 100, "S04": 200, "S05": 100, "S06": 200, "S07": 60, "S08": 60},
        )
        self.assertEqual(sum(LEDGER_SIDECAR_COUNTS.values()), 1220)

    def test_cli_parser_defaults(self) -> None:
        parser = build_parser()
        args = parser.parse_args(["--url", "http://127.0.0.1:9999", "--token", "tok", "--out-dir", "/tmp/out"])
        self.assertEqual(args.seed, "20261127")
        self.assertEqual(args.scale, 1.0)
        self.assertIn("S01", args.families)

    def test_cli_rejects_invalid_selection_and_scale_before_writing_evidence(self) -> None:
        for options in (["--families", ""], ["--families", "S99"], ["--families", "S08,S08"],
                        ["--scale", "nan"], ["--scale", "0"]):
            with self.subTest(options=options), tempfile.TemporaryDirectory() as tmp, redirect_stderr(io.StringIO()):
                output = Path(tmp) / "evidence"
                with self.assertRaises(SystemExit) as result:
                    main(["--url", "http://127.0.0.1", "--token", "fixture", "--out-dir", str(output), *options])
                self.assertEqual(result.exception.code, 2)
                self.assertFalse(output.exists())

    def test_cli_records_search_isolation_over_http_and_replays_retained_artifacts(self) -> None:
        token = "fixture-cf06-token"
        for transport, expected_status in ((_FakeTransport(), 0), (_CrossProjectTransport(), 1)):
            with self.subTest(expected_status=expected_status), tempfile.TemporaryDirectory() as tmp, redirect_stdout(io.StringIO()):
                root = Path(tmp)
                out = root / "evidence"
                supplied_receipt = root / "launcher.json"
                supplied_receipt.write_text(json.dumps({"binary_sha256": "a" * 64, "pid": 17}), encoding="utf-8")
                with HTTPServer(("127.0.0.1", 0), _loopback_handler(transport, token)) as server:
                    worker = Thread(target=server.serve_forever)
                    worker.start()
                    try:
                        status = main(["--url", f"http://127.0.0.1:{server.server_port}", "--token", token,
                                       "--out-dir", str(out), "--repo-root", str(root), "--families", "s08",
                                       "--d1-commit", "product-commit", "--d1-tree", "product-tree",
                                       "--launch-receipt", str(supplied_receipt), "--scale", "0.02"])
                    finally:
                        server.shutdown()
                        worker.join()
                self.assertEqual(status, expected_status)
                report = json.loads((out / "cf06_sidecar_summary.json").read_text(encoding="utf-8"))
                self.assertEqual(report["all_passed"], expected_status == 0)
                self.assertEqual(report["totals"]["planned"], 1)
                self.assertEqual(report["totals"]["executed"], 1)
                self.assertEqual(report["totals"]["failed"], expected_status)
                self.assertEqual(report["totals"]["edges_passed"], 4)
                manifest_text = (out / "manifest.json").read_text(encoding="utf-8")
                self.assertNotIn(token, manifest_text)
                manifest = json.loads(manifest_text)
                self.assertEqual(manifest["launch_receipt"], json.loads(supplied_receipt.read_text(encoding="utf-8")))
                self.assertEqual(manifest["summary"]["all_passed"], expected_status == 0)
                replay = dict(zip(manifest["replay_command"][3::2], manifest["replay_command"][4::2], strict=True))
                self.assertEqual(replay["--scale"], "0.02")
                self.assertEqual(replay["--d1-tree"], "product-tree")
                self.assertEqual(replay["--launch-receipt"], "launch_receipt.json")
                for artifact in manifest["artifacts"].values():
                    retained = out / artifact["path"]
                    self.assertTrue(retained.is_relative_to(out))
                    self.assertEqual(hashlib.sha256(retained.read_bytes()).hexdigest(), artifact["sha256"])

    def test_run_s06_and_s08_against_fake_transport(self) -> None:
        driver = SidecarDriver(_FakeTransport())
        with tempfile.TemporaryDirectory() as tmp:
            summaries = run_cf06_sidecar_suite(
                driver,
                Path(tmp),
                families=("S06", "S08"),
                counts={"S06": 8, "S08": 4},
            )
        self.assertEqual(len(summaries), 2)
        s06, s08 = summaries
        self.assertEqual(s06.passed, 8)
        self.assertEqual(s06.edges_passed, 10)
        self.assertEqual(s08.passed, 4)
        self.assertEqual(s08.edges_passed, 4)

    def test_unsupported_family_raises(self) -> None:
        driver = SidecarDriver(_FakeTransport())
        with tempfile.TemporaryDirectory() as tmp:
            with self.assertRaises(ValueError):
                run_cf06_sidecar_suite(driver, Path(tmp), families=("S99",), counts={"S99": 1})

    def test_rate_limited_transport_retries_429(self) -> None:
        class _Flaky429:
            def __init__(self) -> None:
                self.calls = 0

            def request(self, path: str, payload: dict[str, object] | None = None, *, method: str = "POST") -> dict[str, object]:
                self.calls += 1
                if self.calls < 2:
                    raise urllib.error.HTTPError(path, 429, "rate limited", hdrs={}, fp=io.BytesIO(b"{}"))  # type: ignore[arg-type]
                return {"ok": True}

            def request_raw(self, path: str, payload: dict[str, object] | None = None, *, method: str = "POST") -> tuple[bytes, dict[str, str]]:
                self.calls += 1
                if self.calls < 4:
                    raise urllib.error.HTTPError(path, 429, "rate limited", hdrs={}, fp=io.BytesIO(b"{}"))  # type: ignore[arg-type]
                return b"ok", {}

        wrapped = RateLimitedTransport(_Flaky429(), max_retries=3, base_sleep=0.001)
        self.assertEqual(wrapped.request("/v1/search"), {"ok": True})
        self.assertEqual(wrapped.request_raw("/v1/search/export"), (b"ok", {}))


if __name__ == "__main__":  # pragma: no cover
    unittest.main()

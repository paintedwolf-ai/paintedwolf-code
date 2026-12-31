"""Behavioral controls for catalog_feed_search CLI, replace, feed, search, and diagnostic harnesses."""

from __future__ import annotations

from contextlib import ExitStack, redirect_stderr, redirect_stdout
import io
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from catalog_feed_search.change_runner import WriteLog, WriteLogEntry
from catalog_feed_search.checker import ProductSearchAnswer, ScopedSearchHit
from catalog_feed_search.checker_feed import FeedEvent, ProductFeedAnswer, check_change_feed
from catalog_feed_search.checker_types import DeclaredGap, Verdict
from catalog_feed_search.driver_inprocess import parse_go_json_logs
from catalog_feed_search.families import (
    cf04_k06,
    cf05_change_feed,
    cf06_code_legs,
    cf06_lookup_symbol_query,
    cf07_g01,
    cf07_g03,
    cf07_g04,
    cf08_replace,
    cf09_diagnostic_harness,
    cf09_presentation,
)
from catalog_feed_search.families.cf04_common import HTTPResponse, sha256_bytes
from catalog_feed_search.families.cf05_generators import F06Case
from catalog_feed_search.families.cf07_harness import CapturedToolCall
from catalog_feed_search.families.cf08_corpus import DriftAction
from catalog_feed_search.generators import TreeEntrySpec, TreeSpec
from catalog_feed_search.live_controls_feed import DRAIN_SENTINEL_REL_PATH, execute_change_feed_control
from catalog_feed_search.queries import ReplaceSpec
from catalog_feed_search.references import SearchHit
from catalog_feed_search.seeds import BASE_SEED_PRIMARY, ReplaySelector
from host_route_stub import host_route


def _captured_call(
    *,
    outcome: str = "completed",
    rejection_code: str | None = None,
    stdout: str = "",
    declared_gaps: tuple[str, ...] = (),
    model_msg: str = "",
) -> CapturedToolCall:
    return CapturedToolCall(
        tool_name="command",
        args={},
        call_id="call-1",
        outcome=outcome,
        rejection_code=rejection_code,
        stdout=stdout,
        stderr="",
        status_code=0 if outcome == "completed" else 2,
        stop_code=rejection_code,
        generation_id=None,
        fresh=None,
        declared_gaps=declared_gaps,
        tool_result_json={"outcome": outcome},
        model_facing_message=model_msg,
    )


class TestCLISelectionAndReplayControls(unittest.TestCase):
    def test_cf08_main_refuses_invalid_selection_and_counts_before_output(self) -> None:
        bad_args = [
            ["--families", ""],
            ["--families", "R99"],
            ["--families", "R01,R01"],
            ["--families", "R01", "--r01-count", "0"],
            ["--families", "R02", "--r02-count", "-1"],
        ]
        for extra in bad_args:
            with self.subTest(extra=extra), tempfile.TemporaryDirectory() as tmp, redirect_stderr(io.StringIO()):
                out = Path(tmp) / "out"
                with self.assertRaises(SystemExit) as err:
                    cf08_replace.main([
                        "--base-url", "http://127.0.0.1:9999",
                        "--binary", "/bin/true",
                        "--harness-repo", tmp,
                        "--out-dir", str(out),
                        *extra,
                    ])
                self.assertEqual(err.exception.code, 2)
                self.assertFalse(out.exists())

    def test_cf08_main_replay_command_names_required_options_without_token(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
            root = Path(tmp)
            out = root / "evidence"
            binary = root / "lycaon-dev"
            binary.write_bytes(b"bin")
            summary = cf08_replace.FamilySummary(
                "R01", "sidecar", BASE_SEED_PRIMARY, planned=1, edges_planned=4,
                executed=1, passed=1, edges_executed=4, edges_passed=4,
            )
            stack.enter_context(patch.object(cf08_replace.CF08SidecarRunner, "run_r01", return_value=summary))
            stack.enter_context(
                patch.object(
                    cf08_replace,
                    "collect_run_provenance",
                    return_value=SimpleNamespace(to_dict=lambda: {"fixture": True}),
                )
            )
            stack.enter_context(redirect_stdout(io.StringIO()))
            rc = cf08_replace.main([
                "--base-url", "http://127.0.0.1:9999",
                "--token", "super-secret-token",
                "--binary", str(binary),
                "--harness-repo", str(root),
                "--families", "R01",
                "--r01-count", "1",
                "--out-dir", str(out),
            ])
            self.assertEqual(rc, 0)
            manifest = json.loads((out / "manifest.json").read_text(encoding="utf-8"))
            replay = manifest["replay_command"]
            for required_flag in ("--base-url", "--binary", "--harness-repo", "--out-dir"):
                self.assertIn(required_flag, replay)
            self.assertNotIn("super-secret-token", " ".join(replay))
            self.assertNotIn("--token", replay)

    def test_cf05_main_refuses_invalid_selection_and_counts_before_output(self) -> None:
        bad_args = [
            ["--families", ""],
            ["--families", "F99"],
            ["--families", "F01,F01"],
            ["--families", "F01", "--max-instances", "0"],
            ["--families", "F01", "--max-instances", "-2"],
        ]
        for extra in bad_args:
            with self.subTest(extra=extra), tempfile.TemporaryDirectory() as tmp, redirect_stderr(io.StringIO()):
                out = Path(tmp) / "out"
                with self.assertRaises(SystemExit) as err:
                    cf05_change_feed.main([
                        "--binary", "/bin/true",
                        "--d1-worktree", tmp,
                        "--out-dir", str(out),
                        *extra,
                    ])
                self.assertEqual(err.exception.code, 2)
                self.assertFalse(out.exists())


class TestCF08ReplaceControls(unittest.TestCase):
    def test_r02_requires_exact_preview_and_apply_root_path_sets(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sel = ReplaySelector(BASE_SEED_PRIMARY, "R02-CTRL", 0)
            tree = TreeSpec(
                sel,
                (
                    TreeEntrySpec("a.txt", "file", b"alpha one\n"),
                    TreeEntrySpec("b.txt", "file", b"alpha two\n"),
                ),
            )
            spec = ReplaceSpec("alpha", "beta", case_sensitive=True)

            class _OmitApplyTransport:
                def __init__(self, omit_in: str) -> None:
                    self.omit_in = omit_in
                    self.root_dir: Path | None = None

                def request(self, path: str, body=None, method: str = "POST"):
                    path = host_route(method, path)
                    if path == "/v1/projects" and method == "POST":
                        self.root_dir = Path(body["roots"][0]["path"])
                        return {"id": "p1", "roots": [{"id": "r1", "path": str(self.root_dir)}]}
                    if path.endswith("/source/index"):
                        return {
                            "revision": 1,
                            "state": "ready",
                            "refreshing": False,
                            "coverage": [{"root_id": "r1", "state": "ready", "discovery_complete": True, "refreshing": False}],
                        }
                    if path.endswith("/removal-assessment"):
                        return {"assessment_token": "tok"}
                    if path.endswith("/removals"):
                        return {"project_state": "deleted"}
                    if path == "/v1/search/replace/preview":
                        assert self.root_dir is not None
                        files = [
                            {"root_id": "r1", "path": "a.txt", "sha256": sha256_bytes((self.root_dir / "a.txt").read_bytes()), "hunks": [{}]},
                            {"root_id": "r1", "path": "b.txt", "sha256": sha256_bytes((self.root_dir / "b.txt").read_bytes()), "hunks": [{}]},
                        ]
                        if self.omit_in == "preview":
                            files = files[:1]
                        return {"state": "ready", "files": files, "issues": []}
                    if path == "/v1/search/replace/apply":
                        assert self.root_dir is not None
                        (self.root_dir / "a.txt").write_bytes(b"beta one\n")
                        (self.root_dir / "b.txt").write_bytes(b"beta two\n")
                        files = [
                            {"root_id": "r1", "path": "a.txt", "applied": True, "skipped": False},
                            {"root_id": "r1", "path": "b.txt", "applied": True, "skipped": False},
                        ]
                        if self.omit_in == "apply":
                            files = files[:1]
                        return {"batch_id": "b1", "files": files}
                    raise AssertionError(f"unexpected {method} {path}")

            for omit_in in ("preview", "apply"):
                with self.subTest(omit_in=omit_in):
                    runner = cf08_replace.CF08SidecarRunner(_OmitApplyTransport(omit_in), Path(tmp))
                    ok, _reason = runner._run_r02_single(tree, spec, ())
                    self.assertFalse(ok)

    def test_r04_checks_reopened_base_sha_and_document_identity(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            sel = ReplaySelector(BASE_SEED_PRIMARY, "R04-CTRL", 0)
            tree = TreeSpec(sel, (TreeEntrySpec("a.txt", "file", b"alpha line\n"),))
            spec = ReplaceSpec("alpha", "beta", case_sensitive=True)

            class _R04FaultTransport:
                def __init__(self, fault: str) -> None:
                    self.fault = fault
                    self.root_dir: Path | None = None
                    self.open_count = 0
                    self.orig_bytes = b""

                def request(self, path: str, body=None, method: str = "POST"):
                    path = host_route(method, path)
                    if path == "/v1/projects" and method == "POST":
                        self.root_dir = Path(body["roots"][0]["path"])
                        self.orig_bytes = (self.root_dir / "a.txt").read_bytes()
                        return {"id": "p1", "roots": [{"id": "r1", "path": str(self.root_dir)}]}
                    if path.endswith("/source/index"):
                        return {
                            "revision": 1,
                            "state": "ready",
                            "refreshing": False,
                            "coverage": [{"root_id": "r1", "state": "ready", "discovery_complete": True, "refreshing": False}],
                        }
                    if path.endswith("/removal-assessment"):
                        return {"assessment_token": "tok"}
                    if path.endswith("/removals"):
                        return {"project_state": "deleted"}
                    if path.endswith("/editor-documents") and method == "POST":
                        self.open_count += 1
                        assert self.root_dir is not None
                        cur_sha = sha256_bytes((self.root_dir / "a.txt").read_bytes())
                        if self.open_count == 1:
                            return {"id": "doc-1", "file_id": "file-1", "revision": 1, "dirty": False, "base_sha256": cur_sha}
                        if self.fault == "stale_base":
                            return {"id": "doc-1", "file_id": "file-1", "revision": 2, "dirty": True, "base_sha256": sha256_bytes(self.orig_bytes)}
                        if self.fault == "wrong_file":
                            return {"id": "doc-1", "file_id": "file-other", "revision": 2, "dirty": True, "base_sha256": cur_sha}
                        return {"id": "doc-1", "file_id": "file-1", "revision": 2, "dirty": True, "base_sha256": cur_sha}
                    if "/editor-documents/" in path and method == "PUT":
                        return {"id": "doc-1", "file_id": "file-1", "revision": 2, "dirty": True}
                    if path == "/v1/search/replace/preview":
                        assert self.root_dir is not None
                        return {
                            "state": "ready",
                            "files": [{"root_id": "r1", "path": "a.txt", "sha256": sha256_bytes(self.orig_bytes), "hunks": [{}]}],
                            "issues": [],
                        }
                    if path == "/v1/search/replace/apply":
                        assert self.root_dir is not None
                        (self.root_dir / "a.txt").write_bytes(b"beta line\n")
                        return {"batch_id": "b1", "files": [{"root_id": "r1", "path": "a.txt", "applied": True, "skipped": False, "matches": 1}]}
                    if "/source?" in path:
                        return {"file_id": "file-1", "sha256": sha256_bytes(b"beta line\n"), "encoding": "utf-8"}
                    if "/source/versions?" in path:
                        return {
                            "versions": [
                                {"id": "v2", "content_sha256": sha256_bytes(b"beta line\n"), "origin": "user"},
                                {"id": "v1", "content_sha256": sha256_bytes(self.orig_bytes)},
                            ]
                        }
                    if path.endswith("/restore"):
                        assert self.root_dir is not None
                        (self.root_dir / "a.txt").write_bytes(self.orig_bytes)
                        return {"sha256": sha256_bytes(self.orig_bytes)}
                    raise AssertionError(f"unexpected {method} {path}")

            for fault in ("stale_base", "wrong_file"):
                with self.subTest(fault=fault):
                    runner = cf08_replace.CF08SidecarRunner(_R04FaultTransport(fault), Path(tmp))
                    ok, _reason = runner._run_r04_single(tree, spec, {"a.txt": "draft\n"})
                    self.assertFalse(ok)

    def test_remove_project_and_attach_settled_do_not_swallow_failures(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            class _FailTransport:
                def request(self, path: str, body=None, method: str = "POST"):
                    if path.endswith("/removal-assessment"):
                        raise RuntimeError("removal backend down")
                    if path == "/v1/projects" and method == "POST":
                        return {"id": "p1", "roots": [{"id": "r1", "path": tmp}]}
                    return {}

            runner = cf08_replace.CF08SidecarRunner(_FailTransport(), Path(tmp))
            with self.assertRaises(RuntimeError):
                runner._remove_project("p1")
            with patch.object(cf08_replace, "wait_catalog_settled", return_value=(False, 3, {"state": "warming"})):
                with self.assertRaises(TimeoutError):
                    runner._attach_settled(Path(tmp), settle=True)

    def test_r01_removal_failure_preserves_primary_reason_and_continues_loop(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            class _FailPreviewAndRemoveTransport:
                def __init__(self) -> None:
                    self.attached = 0

                def request(self, path: str, body=None, method: str = "POST"):
                    if path == "/v1/projects" and method == "POST":
                        self.attached += 1
                        return {"id": f"p{self.attached}", "roots": [{"id": "r1", "path": body["roots"][0]["path"]}]}
                    if path.endswith("/source/index"):
                        return {
                            "revision": 1,
                            "state": "ready",
                            "refreshing": False,
                            "coverage": [{"root_id": "r1", "state": "ready", "discovery_complete": True, "refreshing": False}],
                        }
                    if path == "/v1/search/replace/preview":
                        return {"state": "ready", "files": [], "issues": [{"reason": "unexpected_issue"}]}
                    if path.endswith("/removal-assessment"):
                        raise RuntimeError("removal backend down")
                    raise AssertionError(f"unexpected {method} {path}")

            transport = _FailPreviewAndRemoveTransport()
            runner = cf08_replace.CF08SidecarRunner(transport, Path(tmp))
            with patch.object(runner, "_run_r01_edges"):
                summary = runner.run_r01(count=2)
            self.assertEqual(summary.executed, 2)
            self.assertEqual(summary.failed, 2)
            self.assertEqual(transport.attached, 2)
            # First failure must preserve BOTH the primary preview failure AND the removal error.
            first = summary.failures[0]
            self.assertEqual(first.get("mode"), "ready")
            self.assertIn("resp", first)
            self.assertIn("removal backend down", str(first.get("removal_error", "")))


class TestCF04K06AndCF05FeedControls(unittest.TestCase):
    def test_k06_requires_id_per_requested_path_and_persisted_label_and_primary(self) -> None:
        def reply(payload=None, status: int = 200) -> HTTPResponse:
            return HTTPResponse(status, json.dumps(payload), payload, {})

        class _K06PartialFixture:
            def __init__(self, fault: str) -> None:
                self.fault = fault
                self.roots: list[dict[str, object]] = []
                self.driver = object()

            def create_project(self, roots):
                self.roots = [{"id": "r0", **roots[0]}]
                return {"id": "p1", "roots": list(self.roots)}

            def attach_root(self, project_id, path, *, label):
                if self.fault == "missing_id":
                    return reply({"roots": list(self.roots)}, 201)
                self.roots.append({"id": "r1", "path": str(path), "label": label, "is_primary": False})
                return reply({"roots": list(self.roots)}, 201)

            def update_root(self, project_id, root_id, **update):
                roots = [dict(r) for r in self.roots]
                for row in roots:
                    if row["id"] == root_id:
                        row.update(update)
                    elif update.get("is_primary"):
                        row["is_primary"] = False
                # Intentionally fail to persist on fresh workspace read when fault is stale_update.
                if self.fault != "stale_update":
                    self.roots = roots
                return reply({"roots": roots})

            def get_project(self, project_id):
                return {"id": project_id, "roots": [dict(r) for r in self.roots]}

            def get_source_workspace(self, project_id):
                return reply({"roots": [{"id": r["id"], "path": r["path"]} for r in self.roots]})

            def raw_call(self, method, path, payload):
                ids = [str(r["id"]) for r in self.roots]
                if path == "/v1/search":
                    return reply({"hits": [{"root_id": rid} for rid in ids]})
                return HTTPResponse(200, "\n".join(json.dumps({"root_id": rid}) for rid in ids), None, {})

            def get_source_file(self, project_id, root_id, relpath):
                row = next(r for r in self.roots if r["id"] == root_id)
                data = (Path(str(row["path"])) / relpath).read_bytes()
                return reply({"root_id": root_id, "sha256": sha256_bytes(data), "content": data.decode("utf-8")})

            def delete_project_async(self, project_id, *, operation_id):
                return reply(status=202)

        for fault in ("missing_id", "stale_update"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp)
                r0, r1 = root / "a", root / "b"
                r0.mkdir()
                r1.mkdir()
                (r0 / "target.txt").write_bytes(b"tok a\n")
                (r1 / "target.txt").write_bytes(b"tok b\n")
                with patch.object(cf04_k06, "wait_catalog_settled"):
                    res = cf04_k06._verify_k06_scenario(
                        _K06PartialFixture(fault),
                        root,
                        name="ctrl",
                        selector={"instance": 0},
                        root_dirs=[("a", r0, b"tok a\n"), ("b", r1, b"tok b\n")],
                        rename_root_idx=1,
                        swap_primary_idx=1,
                        search_token="tok",
                    )
                self.assertEqual(res["verdict"], "DEFECT", res)

    def test_f06_writes_all_burst_files_and_checks_surviving_clients(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            case = F06Case(
                case_id="F06-EDGE-02",
                selector=ReplaySelector(BASE_SEED_PRIMARY, "F06_EDGE", 2),
                client_count=3,
                drop_count=2,
                burst_writes=4,
                is_edge=True,
            )

            class _FakeClient:
                base_url = "http://127.0.0.1:9"
                token = "tok"

                def __init__(self) -> None:
                    self.driver = SimpleNamespace(attach_project=lambda roots: ("p1", ["r1"]))

                def delete_project(self, pid: str) -> None:
                    pass

            class _SilentSub:
                def __init__(self, *args, **kwargs) -> None:
                    self.http_status = 200
                    self._frames = [
                        {"topic": "source_changed", "data": {"project_id": "p1", "resync": False, "changes": [{"root_id": "r1", "path": "final_wake.txt"}]}}
                    ]

                def start(self) -> None:
                    pass

                def wait_ready(self, max_wait_s: float = 10.0) -> bool:
                    return True

                def last_cursor(self) -> str:
                    return "c1"

                def close(self) -> None:
                    pass

                def frames(self):
                    return list(self._frames)

                def wait_for_frames(self, pred, max_wait_s: float = 10.0):
                    return list(self._frames), pred(self._frames)

            with (
                patch.object(cf05_change_feed, "wait_catalog_settled", return_value=(True, 1, {})),
                patch.object(cf05_change_feed, "CursorSSESubscriber", _SilentSub),
            ):
                outcome = cf05_change_feed.run_f06_instance(_FakeClient(), case, work, None)

            # All 4 burst files must have been written to disk, and missing burst notifications on survivors must be DEFECT.
            written = sorted(p.name for p in (work / case.case_id).glob("burst_*.txt"))
            self.assertEqual(written, ["burst_00.txt", "burst_01.txt", "burst_02.txt", "burst_03.txt"])
            self.assertEqual(outcome.verdict, "DEFECT", outcome)

    def test_checker_feed_refuses_two_creates_from_one_create_and_one_edit(self) -> None:
        log = WriteLog(
            clock_domain="monotonic_ns",
            entries=(
                WriteLogEntry(1, "monotonic_ns", 10, "create", "a.txt", None, None, "h1", root_id="r1"),
                WriteLogEntry(2, "monotonic_ns", 20, "edit", "a.txt", None, "h1", "h2", root_id="r1"),
            ),
        )
        ans = ProductFeedAnswer(
            events=(
                FeedEvent(path="a.txt", batch_id="b1", op="create", root_id="r1"),
                FeedEvent(path="a.txt", batch_id="b2", op="create", root_id="r1"),
            )
        )
        res = check_change_feed(log, ans)
        self.assertEqual(res.verdict, Verdict.DEFECT, res)

    def test_checker_feed_requires_distinct_compatible_logged_occurrences(self) -> None:
        log = WriteLog(
            clock_domain="monotonic_ns",
            entries=(
                WriteLogEntry(1, "monotonic_ns", 10, "edit", "a.txt", None, "h1", "h2", root_id="r1"),
                WriteLogEntry(2, "monotonic_ns", 20, "chmod", "a.txt", None, "h2", "h2", root_id="r1"),
            ),
        )
        # Both "modify" and "write" alias "edit" only; neither matches "chmod".
        ans_conflict = ProductFeedAnswer(
            events=(
                FeedEvent(path="a.txt", batch_id="b1", op="modify", root_id="r1"),
                FeedEvent(path="a.txt", batch_id="b2", op="write", root_id="r1"),
            )
        )
        res_conflict = check_change_feed(log, ans_conflict)
        self.assertEqual(res_conflict.verdict, Verdict.DEFECT, res_conflict)

        # One edit alias + one broad change (compatible with chmod) matches injectively.
        ans_ok = ProductFeedAnswer(
            events=(
                FeedEvent(path="a.txt", batch_id="b1", op="modify", root_id="r1"),
                FeedEvent(path="a.txt", batch_id="b2", op="change", root_id="r1"),
            )
        )
        res_ok = check_change_feed(log, ans_ok)
        self.assertEqual(res_ok.verdict, Verdict.PASS, res_ok)

    def test_live_controls_feed_does_not_treat_resync_alone_as_sentinel_seen(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "src").mkdir()
            (root / "src" / "control_write.txt").write_bytes(b"init\n")
            (root / DRAIN_SENTINEL_REL_PATH).write_bytes(b"init\n")

            class _ResyncOnlySub:
                def __init__(self) -> None:
                    self._calls = 0

                def start(self) -> None:
                    pass

                def close(self) -> None:
                    pass

                def wait_ready(self, max_wait_s: float = 10.0) -> bool:
                    return True

                def wait_for_frames(self, pred, max_wait_s: float = 10.0):
                    self._calls += 1
                    if self._calls == 1:
                        fs = [{"topic": "source_changed", "data": {"project_id": "p1", "resync": False, "changes": []}}]
                        return fs, pred(fs)
                    if self._calls == 2:
                        fs = [
                            {"topic": "source_changed", "data": {"project_id": "p1", "resync": False, "changes": []}},
                            {"topic": "source_changed", "data": {"project_id": "p1", "resync": False, "changes": [{"root_id": "r1", "path": "src/control_write.txt", "op": "write"}]}},
                        ]
                        return fs, pred(fs)
                    # Sentinel wait sees ONLY resync:true, never the sentinel marker itself.
                    fs = [
                        {"topic": "source_changed", "data": {"project_id": "p1", "resync": False, "changes": []}},
                        {"topic": "source_changed", "data": {"project_id": "p1", "resync": False, "changes": [{"root_id": "r1", "path": "src/control_write.txt", "op": "write"}]}},
                        {"topic": "source_changed", "data": {"project_id": "p1", "resync": True, "changes": []}},
                    ]
                    return fs, pred(fs)

            ok, res, meta = execute_change_feed_control(
                root, "p1", "r1", _ResyncOnlySub(), ready_wait_s=1.0, init_wait_s=1.0, observe_wait_s=1.0, drain_wait_s=1.0,
            )
            self.assertFalse(ok)
            self.assertEqual(res.verdict, Verdict.UNKNOWN)
            self.assertEqual(meta["drain_boundary"], "sentinel_deadline_expired")


class TestCF06AndCF07Controls(unittest.TestCase):
    def test_s02_requires_declared_gap_to_cover_missing_file(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            driver = SimpleNamespace(
                attach_project=lambda roots: ("p1", ["r1"]),
                search=lambda *args, **kwargs: ProductSearchAnswer(
                    hits=(),
                    declared_gaps=(DeclaredGap(reason="files_skipped", root_id="other-root", leg="code"),),
                ),
            )
            fake_ref = SimpleNamespace(matched_files=lambda: {"missing.txt"})
            with (
                patch.object(cf06_code_legs, "wait_for_catalog_ready"),
                patch.object(cf06_code_legs, "reference_search", return_value=fake_ref),
                patch.object(cf06_code_legs, "_make_s01_corpus", return_value=TreeSpec(ReplaySelector(BASE_SEED_PRIMARY, "S02", 0), (TreeEntrySpec("missing.txt", "file", b"alpha\n"),))),
            ):
                summary = cf06_code_legs.run_s02_sidecar(driver, Path(tmp), instances=1)
            self.assertEqual(summary.failed, 1, summary.to_dict())

    def test_s03_reports_writer_oserror_and_requires_changes_during_searches(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)

            def _search(dsl, *, default_root_id, **kwargs):
                return ProductSearchAnswer(
                    hits=tuple(
                        ScopedSearchHit(
                            hit=SearchHit(
                                path=f"doc_{i:02d}.txt",
                                line_number=1,
                                column=1,
                                byte_offset=0,
                                byte_end=10,
                                match_text="base_alpha",
                                line_text="base_alpha",
                            ),
                            root_id=default_root_id,
                            leg="code",
                        )
                        for i in range(12)
                    )
                )

            driver = SimpleNamespace(attach_project=lambda roots: ("p1", ["r1"]), search=_search)
            fake_ref = SimpleNamespace(matched_files=lambda: {f"doc_{i:02d}.txt" for i in range(12)})

            orig_replace = Path.replace

            def _failing_replace(self_p: Path, target: Path):
                if target.name.startswith("doc_"):
                    raise OSError("simulated disk write failure")
                return orig_replace(self_p, target)

            with (
                patch.object(cf06_code_legs, "wait_for_catalog_ready"),
                patch.object(cf06_code_legs, "reference_search", return_value=fake_ref),
                patch.object(Path, "replace", _failing_replace),
            ):
                summary = cf06_code_legs.run_s03_sidecar(driver, work, instances=1, searches_per_instance=2)
            self.assertGreater(summary.edges_failed, 0, summary.to_dict())
            self.assertEqual(summary.passed, 1, summary.to_dict())
            writer = [f for f in summary.failures if f.get("edge") == "s03_writer_active"]
            self.assertEqual(len(writer), 1, summary.to_dict())
            # Without the writer's own error the failure would only say that no change was seen.
            self.assertIn("simulated disk write failure", " ".join(map(str, writer[0]["writer_errors"])))

    def test_s05_prefix_query_with_zero_hits_fails(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            driver = SimpleNamespace(
                attach_project=lambda roots: ("p1", ["r1"]),
                search_raw=lambda *args, **kwargs: {"hits": []},
            )
            with patch.object(cf06_lookup_symbol_query, "wait_for_catalog_ready"):
                summary = cf06_lookup_symbol_query.run_s05_sidecar(driver, Path(tmp), instances=2)
            # Both idx=0 (exact) and idx=1 (prefix) must fail when zero hits are returned.
            self.assertEqual(summary.failed, 2, summary.to_dict())

    def test_g01_grep_omitting_stable_matching_file_is_defect(self) -> None:
        call = _captured_call(stdout="a.txt:1:alpha\n")
        ev = cf07_g01.evaluate_g01_observation(
            "grep",
            call,
            cold_no_complete_gen=False,
            tree_mutated_during_call=False,
            ref_files_before={"a.txt", "b.txt"},
            ref_files_after={"a.txt", "b.txt"},
        )
        self.assertEqual(ev["verdict"], "DEFECT", ev)

    def test_g03_model_marker_must_match_expected_code(self) -> None:
        call = _captured_call(
            outcome="rejected",
            rejection_code="GREP_REGEX_UNSUPPORTED",
            model_msg="GREP_MATCH_BUDGET unrelated marker",
        )
        ev = cf07_g03.evaluate_g03_refusal(
            call,
            expected_code="GREP_REGEX_UNSUPPORTED",
            require_model_partial_marker=True,
        )
        self.assertEqual(ev["verdict"], "DEFECT", ev)

    def test_g01_pre_call_written_files_gate_stale_snapshot_defect(self) -> None:
        # A file written AFTER call start (not in pre_call_written_files) must NOT trigger stale-snapshot defect.
        call_ok = _captured_call(stdout="a.txt\n")
        ev_ok = cf07_g01.evaluate_g01_observation(
            "find",
            call_ok,
            cold_no_complete_gen=False,
            tree_mutated_during_call=True,
            ref_files_before={"a.txt"},
            ref_files_after={"a.txt", "late_after_start.txt"},
            pre_call_written_files={"a.txt"},
        )
        self.assertEqual(ev_ok["verdict"], "PASS", ev_ok)

        # A file written BEFORE call start (in pre_call_written_files) missing without a gap IS a defect.
        ev_stale = cf07_g01.evaluate_g01_observation(
            "find",
            call_ok,
            cold_no_complete_gen=False,
            tree_mutated_during_call=True,
            ref_files_before={"a.txt", "written_before_call.txt"},
            ref_files_after={"a.txt", "written_before_call.txt"},
            pre_call_written_files={"a.txt", "written_before_call.txt"},
        )
        self.assertEqual(ev_stale["verdict"], "DEFECT", ev_stale)

    def test_g04_stage_hidden_file_rule_enforces_both_directions(self) -> None:
        agent_ok = _captured_call(stdout="corp_000/visible.txt:1:tok\n")
        agent_ref = {("corp_000/visible.txt", 1)}
        stage_ref_with_hidden = {("corp_000/visible.txt", 1), ("corp_000/.hidden_note.txt", 5)}

        # 1. Search stage returning the hidden file matching the include filter passes while agent excludes it.
        ev_pass = cf07_g04.evaluate_g04_agreement(
            agent_ok,
            {
                "hits": [
                    {"path": "corp_000/visible.txt", "line": 1, "hit_kind": "code"},
                    {"path": "corp_000/.hidden_note.txt", "line": 5, "hit_kind": "code"},
                ]
            },
            agent_ref,
            stage_ref_pairs=stage_ref_with_hidden,
        )
        self.assertEqual(ev_pass["verdict"], "PASS", ev_pass)

        # 2. Direction A: Missing a hidden file admitted by the include filter is a DEFECT.
        ev_missing_hidden = cf07_g04.evaluate_g04_agreement(
            agent_ok,
            {"hits": [{"path": "corp_000/visible.txt", "line": 1, "hit_kind": "code"}]},
            agent_ref,
            stage_ref_pairs=stage_ref_with_hidden,
        )
        self.assertEqual(ev_missing_hidden["verdict"], "DEFECT", ev_missing_hidden)

        # 3. Direction B: Returning a hidden file OUTSIDE the include filter is a DEFECT.
        ev_outside_hidden = cf07_g04.evaluate_g04_agreement(
            agent_ok,
            {
                "hits": [
                    {"path": "corp_000/visible.txt", "line": 1, "hit_kind": "code"},
                    {"path": "corp_000/.hidden_note.txt", "line": 5, "hit_kind": "code"},
                    {"path": "other/.outside_hidden.txt", "line": 2, "hit_kind": "code"},
                ]
            },
            agent_ref,
            stage_ref_pairs=stage_ref_with_hidden,
        )
        self.assertEqual(ev_outside_hidden["verdict"], "DEFECT", ev_outside_hidden)

    def test_g04_wait_batch_folders_indexed_polls_until_expected_folders_appear(self) -> None:
        calls = []

        def walk(_pid, _rid):
            calls.append(len(calls))
            if len(calls) == 1:
                return SimpleNamespace(items=(SimpleNamespace(path="corp_000/a.txt"),))
            return SimpleNamespace(items=(SimpleNamespace(path="corp_000/a.txt"), SimpleNamespace(path="corp_001/b.txt")))

        driver = SimpleNamespace(walk_catalog_index=walk)
        with patch.object(cf07_g04, "wait_catalog_settled") as settled:
            missing = cf07_g04._wait_batch_folders_indexed(driver, "p1", "r1", {"corp_000", "corp_001"}, max_wait_s=2.0)
        self.assertEqual(missing, set())
        self.assertEqual(len(calls), 2)
        settled.assert_called_once()

    def test_g04_different_source_index_revisions_with_matching_hits_pass(self) -> None:
        agent_ok = _captured_call(stdout="corp_000/visible.txt:1:tok\n")
        ref = {("corp_000/visible.txt", 1)}
        ev = cf07_g04.evaluate_g04_agreement(
            agent_ok,
            {"hits": [{"path": "corp_000/visible.txt", "line": 1, "hit_kind": "code"}]},
            ref,
            generation_before=774810790964818,
            generation_after=457069221488025,
        )
        self.assertEqual(ev["verdict"], "PASS", ev)
        self.assertEqual(ev["generation_before"], 774810790964818)
        self.assertEqual(ev["generation_after"], 457069221488025)

    def test_g04_wait_batch_folders_indexed_timeout_ends_case_as_unknown_with_missing_folders(self) -> None:
        driver = SimpleNamespace(
            attach_project=lambda roots: ("p1", ["r1"]),
            walk_catalog_index=lambda _pid, _rid: SimpleNamespace(items=()),
            get_source_index=lambda _pid: {"revision": 1},
            search_raw=lambda *a, **kw: {"hits": [], "issues": []},
        )
        sidecar = SimpleNamespace(driver=driver)
        with (
            patch.object(cf07_g04, "wait_catalog_settled"),
            patch.object(cf07_g04, "_wait_batch_folders_indexed", return_value={"corp_000"}),
            patch.object(cf07_g04, "_pick_positive_literal", return_value=("alpha", {("src/a.txt", 1)})),
            patch.object(cf07_g04, "reference_search", return_value=SimpleNamespace(hits=[SimpleNamespace(path="src/a.txt", line_number=1)])),
            patch.object(cf07_g04, "AgentToolSession") as session_cls,
        ):
            session_cls.return_value = SimpleNamespace(
                invoke_tool=lambda *a, **kw: _captured_call(stdout="src/a.txt:1:alpha\n"),
                close=lambda: None,
            )
            rep = cf07_g04.run_g04_sidecar(sidecar, base_seed=BASE_SEED_PRIMARY, instances=1)
        self.assertEqual(rep["verdict_counts"].get("UNKNOWN"), 1, rep)
        self.assertEqual(rep["verdict_counts"].get("DEFECT", 0), 0, rep)
        self.assertEqual(rep["unknowns"][0]["missing_folders"], ["corp_000"], rep)

    def test_g04_flags_leaked_hidden_or_paintedwolf_hits_and_failed_agent_outcome(self) -> None:
        leaked_agent = _captured_call(stdout="src/visible.txt:1:tok\n.hidden.txt:1:tok\n")
        ev_leak = cf07_g04.evaluate_g04_agreement(
            leaked_agent,
            {"hits": [{"path": "src/visible.txt", "line": 1, "hit_kind": "code"}]},
            {("src/visible.txt", 1)},
        )
        self.assertEqual(ev_leak["verdict"], "DEFECT", ev_leak)

        failed_agent = _captured_call(outcome="rejected", stdout="", declared_gaps=("catalog_warming",))
        ev_fail = cf07_g04.evaluate_g04_agreement(
            failed_agent,
            {"hits": [{"path": "src/visible.txt", "line": 1, "hit_kind": "code"}]},
            {("src/visible.txt", 1)},
        )
        self.assertEqual(ev_fail["verdict"], "DEFECT", ev_fail)


class TestCF09AndInProcessControls(unittest.TestCase):
    def test_cf09_diagnostic_requires_identities_cross_record_dedup_and_gap_cases(self) -> None:
        work = cf09_diagnostic_harness.WorkCounterComparison(
            disabled_product_work={"reads": 1},
            enabled_product_work={"reads": 1},
            diagnostic_reads={"reads": 1},
            answers_equal=True,
        )
        base_disagreements = [
            {"path": "a.txt", "kind": "missing_in_catalog"},
            {"path": "b.txt", "kind": "extra_in_catalog"},
            {"path": "c.txt", "kind": "kind_mismatch"},
        ]
        # 1. Empty declared_gap_records must fail.
        res_no_gaps = cf09_diagnostic_harness.verify_diagnostic_qualification(
            injected_records=[{
                "project_id": "p1", "root_id": "r1", "generation_instance": 1, "generation_revision": 1,
                "disagreements": base_disagreements,
            }],
            declared_gap_records=[],
            work_comparison=work,
        )
        self.assertEqual(res_no_gaps.verdict, "DEFECT", res_no_gaps)

        # 2. Duplicate disagreement across two records must fail.
        res_dup = cf09_diagnostic_harness.verify_diagnostic_qualification(
            injected_records=[
                {"project_id": "p1", "root_id": "r1", "generation_instance": 1, "generation_revision": 1, "disagreements": base_disagreements},
                {"project_id": "p1", "root_id": "r1", "generation_instance": 1, "generation_revision": 1, "disagreements": [base_disagreements[0]]},
            ],
            declared_gap_records=[{"project_id": "p1", "root_id": "r1", "disagreements": []}],
            work_comparison=work,
        )
        self.assertEqual(res_dup.verdict, "DEFECT", res_dup)
        self.assertFalse(res_dup.deduped_ok)

        # 3. Missing identities on injected record must fail.
        res_missing_id = cf09_diagnostic_harness.verify_diagnostic_qualification(
            injected_records=[{"disagreements": base_disagreements}],
            declared_gap_records=[{"project_id": "p1", "root_id": "r1", "disagreements": []}],
            work_comparison=work,
        )
        self.assertEqual(res_missing_id.verdict, "DEFECT", res_missing_id)

    def test_parse_go_json_logs_requires_same_package_run_then_pass_and_no_skip(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            # 1. Cross-package run + pass must not qualify.
            p_cross = Path(tmp) / "cross.json"
            p_cross.write_text(
                "\n".join([
                    json.dumps({"Action": "run", "Package": "pkg/a", "Test": "TestPilot"}),
                    json.dumps({"Action": "pass", "Package": "pkg/b", "Test": "TestPilot"}),
                ]) + "\n",
                encoding="utf-8",
            )
            r_cross = parse_go_json_logs(
                ("task",), 0, [p_cross], pilot_test="TestPilot",
                receipt_mode="last_run_go_json", receipt_path="", source_digest="abc",
            )
            self.assertFalse(r_cross.qualified, r_cross)

            # 2. Pass before run must not qualify.
            p_order = Path(tmp) / "order.json"
            p_order.write_text(
                "\n".join([
                    json.dumps({"Action": "pass", "Package": "pkg/a", "Test": "TestPilot"}),
                    json.dumps({"Action": "run", "Package": "pkg/a", "Test": "TestPilot"}),
                ]) + "\n",
                encoding="utf-8",
            )
            r_order = parse_go_json_logs(
                ("task",), 0, [p_order], pilot_test="TestPilot",
                receipt_mode="last_run_go_json", receipt_path="", source_digest="abc",
            )
            self.assertFalse(r_order.qualified, r_order)

            # 3. Skipped pilot must not qualify even if subtest passed.
            p_skip = Path(tmp) / "skip.json"
            p_skip.write_text(
                "\n".join([
                    json.dumps({"Action": "run", "Package": "pkg/a", "Test": "TestPilot"}),
                    json.dumps({"Action": "run", "Package": "pkg/a", "Test": "TestPilot/sub"}),
                    json.dumps({"Action": "pass", "Package": "pkg/a", "Test": "TestPilot/sub"}),
                    json.dumps({"Action": "skip", "Package": "pkg/a", "Test": "TestPilot"}),
                ]) + "\n",
                encoding="utf-8",
            )
            r_skip = parse_go_json_logs(
                ("task",), 0, [p_skip], pilot_test="TestPilot",
                receipt_mode="last_run_go_json", receipt_path="", source_digest="abc",
            )
            self.assertFalse(r_skip.qualified, r_skip)

    def test_cf09_native_presentation_passed_checks_platform_match(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            report_path = Path(tmp) / "cf09_presentation_linux.json"
            report_path.write_text(
                json.dumps({
                    "platform": "linux",
                    "verdicts": [
                        {"surface": "search_stage", "state": "warming", "platform": "macos", "verdict": "PASS"},
                    ],
                }),
                encoding="utf-8",
            )
            self.assertFalse(cf09_presentation.native_presentation_passed(report_path, ["search_stage:warming"]))


if __name__ == "__main__":
    unittest.main()

"""Unit tests and negative/positive controls for CF07 · Agent discovery (Decision 045)."""

from __future__ import annotations

from contextlib import ExitStack, closing, redirect_stderr, redirect_stdout
import hashlib
import io
import json
import shlex
import sqlite3
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from catalog_feed_search.families import cf07_g01, cf07_g02, cf07_g03, cf07_g04, cf07_harness, cf07_runner
from catalog_feed_search.families.cf07_g01 import evaluate_g01_observation
from catalog_feed_search.families.cf07_g02 import evaluate_g02_pair, parse_survey_json
from catalog_feed_search.families.cf07_g03 import evaluate_g03_refusal, inspect_model_facing_completeness
from catalog_feed_search.families.cf07_g04 import (
    evaluate_g04_agreement,
    extract_search_stage_path_lines,
    is_async_detached_handle,
    parse_rg_path_lines,
)
from catalog_feed_search.driver_adapters import map_agent_tool_result
from catalog_feed_search.families.cf07_harness import AgentToolSession, CapturedToolCall, parse_captured_tool_call
from catalog_feed_search.families.cf07_runner import compute_gap_rate, write_sha256sums
from catalog_feed_search.references import WalkEntry


def _make_call(
    *,
    tool_name: str = "command",
    outcome: str = "completed",
    rejection_code: str | None = None,
    stdout: str = "",
    stderr: str = "",
    status_code: int | None = 0,
    stop_code: str | None = None,
    declared_gaps: tuple[str, ...] = (),
    fresh: bool | None = None,
    model_msg: str = "",
) -> CapturedToolCall:
    return CapturedToolCall(
        tool_name=tool_name,
        args={},
        call_id="call-1",
        outcome=outcome,
        rejection_code=rejection_code,
        stdout=stdout,
        stderr=stderr,
        status_code=status_code,
        stop_code=stop_code,
        generation_id=None,
        fresh=fresh,
        declared_gaps=declared_gaps,
        tool_result_json={"outcome": outcome},
        model_facing_message=model_msg,
    )


def _walk_entry(path: str, kind: str = "file", boundary: bool = False) -> WalkEntry:
    return WalkEntry(path=path, kind=kind, size=10 if kind == "file" else 0, sha256=None, hidden=False, boundary=boundary)


class TestCF07RunnerReceipts(unittest.TestCase):
    def test_cli_rejects_empty_unknown_duplicate_and_unexecuted_selection(self) -> None:
        for options in (["--families", ""], ["--families", "G99"], ["--families", "G01,G01"],
                        ["--families", "G01", "--g01-count", "0"]):
            with self.subTest(options=options), tempfile.TemporaryDirectory() as tmp, redirect_stderr(io.StringIO()):
                out = Path(tmp) / "evidence"
                with self.assertRaises(SystemExit) as error:
                    cf07_runner.main(["--binary", "fixture-sidecar", "--out-dir", str(out), *options])
                self.assertEqual(error.exception.code, 2)
                self.assertFalse(out.exists())

    def test_cli_preserves_every_launch_identity_and_failed_edge(self) -> None:
        for failed_edge in (False, True):
            with self.subTest(failed_edge=failed_edge), tempfile.TemporaryDirectory() as tmp, ExitStack() as scope:
                root = Path(tmp)
                out = root / "evidence"
                family_counts = {"G01": 1, "G02": 2, "G03": 3, "G04": 4}
                provenance = SimpleNamespace(to_dict=lambda: {"product": "fixture-build"})
                sidecars = [SimpleNamespace(provenance=provenance, launch_receipt={"pid": number})
                            for number in range(101, 105)]
                process = scope.enter_context(patch.object(cf07_runner, "D1SidecarProcess"))
                process.return_value.__enter__.side_effect = sidecars
                scope.enter_context(redirect_stdout(io.StringIO()))
                scope.enter_context(redirect_stderr(io.StringIO()))
                runners = {}
                for family, count in family_counts.items():
                    edge_verdict = "DEFECT" if failed_edge and family == "G02" else "PASS"
                    runners[family] = scope.enter_context(patch.object(
                        cf07_runner, f"run_{family.lower()}_sidecar", return_value={
                            "planned_instances": count, "executed_instances": count,
                            "verdict_counts": {"PASS": count - 1, "PASS_DECLARED_GAP": 1},
                            "declared_gap_counts": {"bounded": 1},
                            "edges": [{"edge": "witness", "evaluation": {"verdict": edge_verdict}}],
                        },
                    ))
                status = cf07_runner.main([
                    "--binary", str(root / "fixture-sidecar"), "--repo-root", str(root), "--out-dir", str(out),
                    "--d1-commit", "candidate-commit", "--d1-tree", "candidate-tree",
                    "--g01-count", "1", "--g02-count", "2", "--g03-count", "3", "--g04-count", "4",
                ])
                self.assertEqual(status, int(failed_edge))
                summary = json.loads((out / "summary.json").read_text(encoding="utf-8"))
                self.assertEqual(summary["all_passed"], not failed_edge)
                self.assertEqual(summary["families"]["G02"]["declared_gap_rate"], 0.5)
                for family, runner in runners.items():
                    runner.assert_called_once()
                    self.assertEqual(runner.call_args.kwargs["instances"], family_counts[family])
                manifest = json.loads((out / "manifest.json").read_text(encoding="utf-8"))
                self.assertEqual(manifest["launch_receipt"]["per_family_receipts"],
                                 {name: sidecar.launch_receipt for name, sidecar in zip(family_counts, sidecars, strict=True)})
                replay = dict(zip(manifest["replay_command"][3::2], manifest["replay_command"][4::2], strict=True))
                self.assertEqual(replay["--d1-tree"], "candidate-tree")
                self.assertEqual(replay["--g04-count"], "4")
                for artifact in manifest["artifacts"].values():
                    self.assertEqual(hashlib.sha256((out / artifact["path"]).read_bytes()).hexdigest(), artifact["sha256"])


class TestCF07HarnessParsing(unittest.TestCase):
    def test_sidecar_launch_isolated_configuration_and_records_the_exact_process(self) -> None:
        provenance = SimpleNamespace(
            product=SimpleNamespace(binary_sha256="binary-sha", go_buildid="binary-build-id"),
            harness_commit="harness-head", host="test-host", filesystem="test-fs", case_sensitive=True,
            rg_version="test-rg",
        )
        with tempfile.TemporaryDirectory() as tmp, ExitStack() as stack:
            root = Path(tmp).resolve(strict=True)
            metadata = stack.enter_context(patch.object(cf07_harness, "collect_run_provenance", return_value=provenance))
            popen = stack.enter_context(patch.object(cf07_harness.subprocess, "Popen"))
            transport = stack.enter_context(patch.object(cf07_harness, "HTTPTransport"))
            popen.return_value.pid = 101
            popen.return_value.poll.return_value = None
            binary = root / "binary"
            sidecar = cf07_harness.D1SidecarProcess(binary, root, root / "run", d1_commit="product-head")
            with sidecar:
                command, = popen.call_args.args
                self.assertEqual(command, [str(binary), "serve", "--db", str(root / "run" / "store.db")])
                kwargs = popen.call_args.kwargs
                self.assertEqual(kwargs["cwd"], str(root))
                self.assertEqual(kwargs["env"]["LYCAON_CONFIG_DIR"], str(root / "run" / "config"))
                self.assertEqual(kwargs["env"]["LYCAON_CONFIG_ROOT"], str(root / "lycaon"))
                self.assertEqual(kwargs["env"]["LYCAON_DISABLE_KEYCHAIN"], "1")
                self.assertEqual(kwargs["env"]["LYCAON_API_TOKEN"], sidecar.token)
                self.assertEqual(metadata.call_args.kwargs["d1_commit"], "product-head")
                self.assertEqual(sidecar.launch_receipt["binary_sha256"], "binary-sha")
                self.assertEqual(sidecar.launch_receipt["harness_commit"], "harness-head")
                self.assertEqual(sidecar.launch_receipt["pid"], 101)
                self.assertTrue((root / "run" / "config").is_dir())
                self.assertFalse(kwargs["stdout"].closed)
            self.assertTrue(kwargs["stdout"].closed)
            popen.return_value.terminate.assert_called_once_with()
            popen.return_value.wait.assert_called_once_with(timeout=10)
            self.assertEqual([args.args[0] for args in transport.return_value.request.call_args_list],
                             ["/health", "/harness/llm/auto"])
            self.assertEqual(transport.return_value.request.call_args.args[1], {"enabled": False})

    def test_manual_session_binds_tool_result_and_model_message_to_the_same_call(self) -> None:
        requests = []
        pending = [
            {"pending": False},
            {"pending": True, "session_id": "owned", "id": "initial", "tools": ["request_tools"]},
            {"pending": True, "session_id": "owned", "id": "loaded", "tools": ["command"]},
        ]
        with tempfile.TemporaryDirectory() as tmp:
            db_path = Path(tmp) / "messages.db"
            with closing(sqlite3.connect(db_path)) as db:
                db.execute("CREATE TABLE messages (session_id TEXT, tool_result_call_id TEXT, tool_result_json TEXT)")

            def request(path, body=None, *, method):
                requests.append((path, body, method))
                if path == "/v1/sessions":
                    self.assertEqual(body, {"project_id": "project", "posture": "build"})
                    return {"id": "owned"}
                if path == "/v1/sessions/owned":
                    reads = sum(item[0] == path for item in requests)
                    return {"status": "preparing" if reads == 1 else "idle"}
                if path.startswith("/harness/llm/pending?"):
                    self.assertIn("session_id=owned", path)
                    return pending.pop(0)
                if path == "/harness/llm/respond":
                    call, = body["tool_calls"]
                    with closing(sqlite3.connect(db_path)) as db, db:
                        db.executemany(
                            "INSERT INTO messages VALUES (?, ?, ?)",
                            [
                                ("foreign", call["id"], '{"outcome":"rejected"}'),
                                ("owned", call["id"], '{"outcome":"completed","stdout":"actual candidate"}'),
                            ],
                        )
                    if call["name"] == "command":
                        pending.append({
                            "pending": True, "session_id": "owned", "id": "returned",
                            "messages": [
                                {"role": "tool", "tool_result": {"tool_call_id": call["id"]}, "content": "actual feedback"},
                                {"role": "tool", "tool_result": {"tool_call_id": "other-call"}, "content": "GREP_MATCH_BUDGET"},
                            ],
                        })
                return {}

            sidecar = SimpleNamespace(db_path=db_path, transport=SimpleNamespace(request=request))
            session = AgentToolSession(sidecar, "project")
            try:
                captured = session.invoke_tool("command", {"command": "repo-map"})
            finally:
                session.close()

        frames = [body for path, body, _ in requests if path == "/harness/llm/respond"]
        self.assertEqual([frame["id"] for frame in frames], ["initial", "loaded"])
        self.assertEqual(frames[0]["tool_calls"][0]["args"], {"need": "command"})
        self.assertEqual(captured.call_id, frames[1]["tool_calls"][0]["id"])
        self.assertEqual(captured.stdout, "actual candidate")
        self.assertEqual(captured.model_facing_message, "actual feedback")
        self.assertIsNone(captured.rejection_code)
        self.assertEqual(requests[-1], ("/v1/sessions/owned/abort", {}, "POST"))

    def test_parse_captured_tool_call_extracts_rejection_and_coverage_gaps(self) -> None:
        raw = {
            "outcome": "completed",
            "stdout": json.dumps(
                {
                    "coverage": {
                        "catalog_state": "warming",
                        "catalog_refreshing": True,
                        "catalog_revision": 42,
                        "truncated": True,
                    }
                }
            ),
            "status_code": 0,
        }
        parsed = parse_captured_tool_call("command", {"command": "summarize --path ."}, "c1", raw, raw["stdout"])
        self.assertEqual(parsed.generation_id, "42")
        self.assertIs(parsed.fresh, False)
        self.assertIn("catalog_warming", parsed.declared_gaps)
        self.assertIn("catalog_refreshing", parsed.declared_gaps)
        self.assertIn("catalog_bounded", parsed.declared_gaps)

    def test_grep_ceiling_requires_host_evidence_even_when_the_output_quotes_a_refusal(self) -> None:
        for expected in ("GREP_MATCH_BUDGET", "GREP_REGEX_UNSUPPORTED"):
            quoted = json.dumps({"code": expected, "stop_code": expected, "rejection": {"code": expected}})
            for fields in ({"stdout": quoted}, {"content": quoted}, {"codes": expected}, {},
                           {"feedback": [{"code": [expected]}]}, {"codes": ["OTHER", expected]}):
                with self.subTest(expected=expected, fields=fields):
                    raw = {"outcome": "completed", **fields}
                    parsed = parse_captured_tool_call("command", {}, "c2", raw, quoted)
                    self.assertNotIn(expected, parsed.declared_gaps)
                    self.assertIsNone(parsed.stop_code)
                    result = evaluate_g03_refusal(parsed, expected_code=expected, allow_partial_stdout=True)
                    self.assertEqual(result["verdict"], "DEFECT")
            for key in ("rejection_code", "code", "error_code"):
                for value in (expected, " " + expected, [expected], {"code": expected}):
                    with self.subTest(key=key, value=value):
                        raw = {"outcome": "rejected", key: value, "rejection": {"code": expected}}
                        parsed = parse_captured_tool_call("command", {}, "c2", raw, quoted)
                        observed = map_agent_tool_result("command", raw)
                        wanted = expected if value == expected else None
                        self.assertEqual(parsed.rejection_code, wanted)
                        self.assertEqual(observed.rejection_code, wanted)
            for fields in ({"codes": [expected]}, {"rejection": {"code": expected}},
                           {"feedback": [{"code": expected}]}, {"invocation": {"failure": {"code": expected}}},
                           {"command_program": {"stop_code": expected}}):
                with self.subTest(expected=expected, fields=fields):
                    raw = {"outcome": "rejected", "stderr": "limit reached", **fields}
                    parsed = parse_captured_tool_call("command", {}, "c2", raw, "request stopped")
                    self.assertIn(expected, parsed.declared_gaps)
                    self.assertEqual(evaluate_g03_refusal(parsed, expected_code=expected)["verdict"], "PASS")

    def test_parse_captured_tool_call_unwraps_d1_command_envelope(self) -> None:
        inner = json.dumps(
            {
                "state": "completed",
                "status": 2,
                "stdout": "01_first.txt:alpha first\n",
                "stderr": "rg: unreadable.txt: Permission denied\n",
            }
        )
        raw = {"outcome": "completed", "content": f"[read#2 01_first.txt:2]\n[command#6]\n{inner}"}
        parsed = parse_captured_tool_call("command", {"command": "rg alpha 01_first.txt unreadable.txt"}, "c4", raw, "")
        self.assertEqual(parsed.status_code, 2)
        self.assertIn("alpha first", parsed.stdout)
        self.assertIn("Permission denied", parsed.stderr)
        self.assertIsNone(parsed.stop_code)

    def test_parse_captured_tool_call_extracts_inventory_fresh_false(self) -> None:
        msg = json.dumps({"inventory": {"fresh": False, "revision": 7}})
        parsed = parse_captured_tool_call("command", {}, "c3", {"outcome": "completed", "stdout": msg}, msg)
        self.assertIs(parsed.fresh, False)
        self.assertEqual(parsed.generation_id, "7")
        self.assertIn("stale_inventory", parsed.declared_gaps)


class TestCF07G01Controls(unittest.TestCase):
    def test_g01_runner_distinguishes_live_cold_boundary_from_settled_routes(self) -> None:
        roots = {}
        closed = []
        indexed = []
        writes = []

        def attach(paths):
            project_id = paths[0].name
            roots[project_id] = paths[0]
            return project_id, [f"root-{project_id}"]

        def index(project_id):
            indexed.append(project_id)
            return {"coverage": [{"state": "warming" if len(indexed) <= 3 else "ready"}]}

        def open_session(_sidecar, project_id):
            root = roots[project_id]
            def invoke(tool, args):
                self.assertEqual(tool, "command")
                command = args["command"]
                if project_id == "moving_repo" and command.startswith("find "):
                    files = cf07_g01._walk_visible_files(root, None)
                    update = root / "moving" / "during_probe.txt"
                    update.write_text("alpha during probe\n")
                    writes.append({"path": "moving/during_probe.txt"})
                    return _make_call(stdout="\n".join(sorted(files)), fresh=False, declared_gaps=("stale_inventory",))
                if command == "rg --files":
                    return _make_call(stdout="\n".join(sorted(cf07_g01._walk_rg_files(root, None))))
                if command.startswith("find "):
                    return _make_call(stdout="\n".join(sorted(cf07_g01._walk_visible_files(root, None))))
                if command.startswith("rg "):
                    return _make_call(
                        stdout=""
                        if project_id == "moving_repo"
                        else "\n".join(f"{p}:1:alpha" for p in sorted(cf07_g01._walk_matching_files(root, None)))
                    )
                if command.startswith("wc "):
                    path = command.removeprefix("wc -l ")
                    return _make_call(stdout=f"{len((root / path).read_text().splitlines())} {path}\n")
                self.assertTrue(command.startswith("summarize "))
                return _make_call(stdout='{"coverage":{},"gather":{}}')

            return SimpleNamespace(invoke_tool=invoke, close=lambda: closed.append(project_id))

        writer = SimpleNamespace(writes=writes, start=lambda: writes.clear(), stop=lambda: writes.append("stopped"))
        sidecar = SimpleNamespace(driver=SimpleNamespace(attach_project=attach, get_source_index=index))
        with patch.object(cf07_g01, "_MovingTreeWriter", return_value=writer), \
                patch.object(cf07_g01, "AgentToolSession", side_effect=open_session), \
                patch.object(cf07_g01, "wait_catalog_settled") as settle:
            report = cf07_g01.run_g01_sidecar(sidecar, base_seed="qualification", instances=5)

        settle.assert_called_once_with(sidecar.driver, "moving_repo", "root-moving_repo", max_wait_s=15.0)
        self.assertEqual(closed, ["moving_repo", "moving_repo", "cold_2000_repo"])
        self.assertEqual(writes[-1], "stopped")
        self.assertEqual(report["mutated_instances"], 1)
        self.assertEqual(report["verdict_counts"], {"PASS_DECLARED_GAP": 1, "DEFECT": 1, "PASS": 3})
        self.assertEqual(report["defects"][0]["instance"], 2)
        self.assertEqual(report["route_stats"]["rg_files"], {"PASS": 1})
        self.assertEqual(report["declared_gap_samples"][0]["route"], "find")
        incident = report["incident_replay"]
        self.assertEqual(incident["cold_tree_files"], 2000)
        self.assertEqual(incident["sidecar_disposition"], "confirmed_cold_boundary")
        self.assertTrue(incident["routes"]["find"]["observed_warming_state"])
        self.assertTrue(incident["routes"]["rg_files"]["observed_warming_state"])
        self.assertFalse(incident["routes"]["grep"]["observed_warming_state"])
        expected_edges = [f"G01-edge-cold-{route}" for route in cf07_g01.G01_COMMANDS]
        self.assertEqual([edge["edge"] for edge in report["edges"]], expected_edges)
        self.assertEqual([edge["evaluation"]["verdict"] for edge in report["edges"]], ["PASS"] * len(expected_edges))

    def test_g01_cold_and_settled_live_tree_regression_matrix(self) -> None:
        # Both cold (no complete generation -> live tree walk) and settled calls must answer
        # accurately against the reference projection, reject unexpected refusals, extra files,
        # missing stable files, and unmarked stale snapshots under active mutation.
        for cold in (True, False):
            with self.subTest(cold_no_complete_gen=cold):
                ref = {"pkg/a.txt", "pkg/b.txt"}
                ok_find = _make_call(outcome="completed", stdout="pkg/a.txt\npkg/b.txt\n")
                ev_ok = evaluate_g01_observation(
                    "find", ok_find, cold_no_complete_gen=cold, tree_mutated_during_call=False,
                    ref_files_before=ref, ref_files_after=ref,
                )
                self.assertEqual(ev_ok["verdict"], "PASS")
                self.assertEqual(ev_ok["cold_no_complete_gen"], cold)

                # Unexpected refusal fails closed on both cold and settled routes.
                refused = _make_call(outcome="rejected", rejection_code="SURVEY_GLOB_INVALID")
                ev_refused = evaluate_g01_observation(
                    "find", refused, cold_no_complete_gen=cold, tree_mutated_during_call=False,
                    ref_files_before=ref, ref_files_after=ref,
                )
                self.assertEqual(ev_refused["verdict"], "DEFECT")

                # Extra hallucinated file fails closed.
                extra = _make_call(outcome="completed", stdout="pkg/a.txt\npkg/b.txt\npkg/ghost.txt\n")
                ev_extra = evaluate_g01_observation(
                    "find", extra, cold_no_complete_gen=cold, tree_mutated_during_call=False,
                    ref_files_before=ref, ref_files_after=ref,
                )
                self.assertEqual(ev_extra["verdict"], "DEFECT")

                # Missing stable file present in both before & after fails closed.
                missing = _make_call(outcome="completed", stdout="pkg/a.txt\n")
                ev_missing = evaluate_g01_observation(
                    "find", missing, cold_no_complete_gen=cold, tree_mutated_during_call=False,
                    ref_files_before=ref, ref_files_after=ref,
                )
                self.assertEqual(ev_missing["verdict"], "DEFECT")

                # Active mutation serving pre-mutation set without gap -> DEFECT; with gap -> PASS_DECLARED_GAP.
                ref_after = {"pkg/a.txt", "pkg/b.txt", "pkg/c.txt"}
                ev_stale = evaluate_g01_observation(
                    "find", ok_find, cold_no_complete_gen=cold, tree_mutated_during_call=True,
                    ref_files_before=ref, ref_files_after=ref_after,
                )
                self.assertEqual(ev_stale["verdict"], "DEFECT")
                marked_find = _make_call(
                    outcome="completed", stdout="pkg/a.txt\npkg/b.txt\n",
                    fresh=False, declared_gaps=("stale_inventory",),
                )
                ev_marked = evaluate_g01_observation(
                    "find", marked_find, cold_no_complete_gen=cold, tree_mutated_during_call=True,
                    ref_files_before=ref, ref_files_after=ref_after,
                )
                self.assertEqual(ev_marked["verdict"], "PASS_DECLARED_GAP")

                # Cold/settled grep and wc routes also enforce reference correctness.
                ev_grep_ok = evaluate_g01_observation(
                    "grep", _make_call(stdout="pkg/a.txt:1:alpha\n"),
                    cold_no_complete_gen=cold, tree_mutated_during_call=False,
                    ref_files_before={"pkg/a.txt"}, ref_files_after={"pkg/a.txt"},
                )
                self.assertEqual(ev_grep_ok["verdict"], "PASS")
                ev_grep_empty = evaluate_g01_observation(
                    "grep", _make_call(stdout=""),
                    cold_no_complete_gen=cold, tree_mutated_during_call=False,
                    ref_files_before={"pkg/a.txt"}, ref_files_after={"pkg/a.txt"},
                )
                self.assertEqual(ev_grep_empty["verdict"], "DEFECT")
                ev_wc_ok = evaluate_g01_observation(
                    "wc", _make_call(stdout="3 pkg/a.txt\n"),
                    cold_no_complete_gen=cold, tree_mutated_during_call=False,
                    expected_wc_lines={3},
                )
                self.assertEqual(ev_wc_ok["verdict"], "PASS")
                ev_wc_bad = evaluate_g01_observation(
                    "wc", _make_call(stdout="99 pkg/a.txt\n"),
                    cold_no_complete_gen=cold, tree_mutated_during_call=False,
                    expected_wc_lines={3},
                )
                self.assertEqual(ev_wc_bad["verdict"], "DEFECT")

    def test_g01_flags_wrong_answer_and_wrong_freshness(self) -> None:
        # Wrong answer: hallucinated extra file not in reference window -> DEFECT
        hallucinated = _make_call(outcome="completed", stdout="a.txt\nghost.txt\n")
        ev_extra = evaluate_g01_observation(
            "find",
            hallucinated,
            cold_no_complete_gen=False,
            tree_mutated_during_call=False,
            ref_files_before={"a.txt"},
            ref_files_after={"a.txt"},
        )
        self.assertEqual(ev_extra["verdict"], "DEFECT")

        # Wrong freshness: tree mutated (new file added), answer served stale pre-mutation set without gap -> DEFECT
        stale_unmarked = _make_call(outcome="completed", stdout="a.txt\n")
        ev_stale = evaluate_g01_observation(
            "find",
            stale_unmarked,
            cold_no_complete_gen=False,
            tree_mutated_during_call=True,
            ref_files_before={"a.txt"},
            ref_files_after={"a.txt", "b.txt"},
        )
        self.assertEqual(ev_stale["verdict"], "DEFECT")

        # Same stale answer WITH declared freshness gap -> PASS_DECLARED_GAP
        stale_marked = _make_call(outcome="completed", stdout="a.txt\n", fresh=False, declared_gaps=("stale_inventory",))
        ev_ok = evaluate_g01_observation(
            "find",
            stale_marked,
            cold_no_complete_gen=False,
            tree_mutated_during_call=True,
            ref_files_before={"a.txt"},
            ref_files_after={"a.txt", "b.txt"},
        )
        self.assertEqual(ev_ok["verdict"], "PASS_DECLARED_GAP")

        # Completed path output with no reference window cannot be judged -> DEFECT
        for route in ("find", "rg_files"):
            unjudged = evaluate_g01_observation(
                route,
                _make_call(outcome="completed", stdout="a.txt\n"),
                cold_no_complete_gen=False,
                tree_mutated_during_call=False,
            )
            self.assertEqual(unjudged["verdict"], "DEFECT", route)

        # Wrong wc line count -> DEFECT
        bad_wc = _make_call(outcome="completed", stdout="99 a.txt\n")
        ev_wc = evaluate_g01_observation(
            "wc",
            bad_wc,
            cold_no_complete_gen=False,
            tree_mutated_during_call=False,
            expected_wc_lines={2},
        )
        self.assertEqual(ev_wc["verdict"], "DEFECT")


class TestCF07G02Controls(unittest.TestCase):
    def test_g02_rejects_a_report_from_a_failed_route(self) -> None:
        payload = json.dumps({"bundle": "layout_overview", "path": ".", "digest": "overview", "total": 1,
                              "probes_run": 1, "inventory_entries": 1, "entries_examined": 1})
        completed = _make_call(stdout=payload)
        for survey, repo_map, route in (
            (_make_call(outcome="rejected", stdout=payload), completed, "survey_repo"),
            (completed, _make_call(stdout=payload, status_code=2), "repo-map"),
            (completed, _make_call(stdout=payload, stop_code="COMMAND_STOPPED"), "repo-map"),
        ):
            with self.subTest(route=route, repo_map=repo_map):
                result = evaluate_g02_pair(survey, repo_map, ref_entries=[_walk_entry("entry.txt")])
                self.assertEqual(result["verdict"], "DEFECT")
                self.assertEqual(len(result["issues"]), 1)
                self.assertIn(f"{route} returned a report from an unsuccessful call", result["issues"][0])

    def test_g02_rejects_empty_scope_when_the_workspace_inventory_is_populated(self) -> None:
        payload = json.dumps({"bundle": "layout_overview", "path": "tree", "digest": "0 candidates",
                              "total": 0, "probes_run": 1, "inventory_entries": 100})
        report = _make_call(stdout=payload)
        result = evaluate_g02_pair(report, report, ref_entries=[_walk_entry("entry.txt")], scope_prefix="tree")
        self.assertEqual(result["verdict"], "DEFECT")
        self.assertTrue(result["empty_claim_violation"])
        self.assertEqual(len(result["issues"]), 2)

    def test_g02_runner_retains_matching_gap_and_rejected_batches(self) -> None:
        calls = []
        launched = []
        for project_index in range(6):
            launched.append(SimpleNamespace(close=lambda n=project_index: calls.append(("close", n))))

        def attach(roots):
            project = len([call for call in calls if call[0] == "attach"])
            calls.append(("attach", roots[0].name))
            if roots[0].name == "batch_000":
                tree = roots[0] / "tree_000"
                self.assertFalse((tree / ".git").exists())
                self.assertTrue((tree / "subrepo" / ".git").is_dir())
            return project, [f"root-{project}"]

        def open_session(_sidecar, project):
            def invoke(tool, args):
                calls.append((project, tool, args))
                command = args.get("command")
                path = args.get("path") or (command.split()[-1] if "--path" in command else ".")
                report = {"bundle": "layout_overview", "path": path, "digest": "overview", "total": 1,
                          "probes_run": 1, "inventory_entries": 100, "entries_examined": 100}
                if command == "repo-map --path tree_020":
                    report["snapshot"] = [{"path": "tree_020/.paintedwolf/unexpected"}]
                elif project == 4:
                    report["snapshot"] = [{"path": ".github/workflows/ci.yml"}, {"path": "src/visible.go"}]
                gaps = ("catalog_bounded",) if path == "tree_001" else ()
                return _make_call(tool_name=tool, stdout=json.dumps(report), declared_gaps=gaps)

            launched[project].invoke_tool = invoke
            return launched[project]

        sidecar = SimpleNamespace(driver=SimpleNamespace(attach_project=attach))
        with patch.object(cf07_g02, "AgentToolSession", side_effect=open_session), \
                patch.object(cf07_g02, "wait_catalog_settled") as settle:
            report = cf07_g02.run_g02_sidecar(sidecar, base_seed="qualification", instances=21)

        self.assertEqual(settle.call_count, 6)
        self.assertEqual([item[1] for item in calls if item[0] == "attach"][:2], ["batch_000", "batch_020"])
        self.assertEqual([item[1] for item in calls if item[0] == "close"], list(range(6)))
        self.assertEqual(report["verdict_counts"], {"PASS": 19, "PASS_DECLARED_GAP": 1, "DEFECT": 1})
        self.assertEqual(report["declared_gap_samples"][0]["instance"], 1)
        self.assertEqual(report["defects"][0]["selector"]["instance_index"], 20)
        self.assertEqual(len(report["edges"]), 4)
        self.assertEqual(report["edges"][2]["evaluation"]["verdict"], "PASS")
        self.assertEqual(report["edges"][-1]["repomap_cmd"], "repo-map --depth 1")

    def test_g02_rejects_equal_but_wrong_inventories_and_boundary_or_exclusion_leaks(self) -> None:
        ref = [
            _walk_entry("src", "dir"),
            _walk_entry("src/app.go", "file"),
            _walk_entry("src/util.go", "file"),
            _walk_entry("node_modules", "dir", boundary=True),
            _walk_entry("subrepo", "dir", boundary=True),
        ]
        # Healthy matching pair -> PASS
        good_payload = json.dumps(
            {
                "bundle": "layout_overview",
                "path": ".",
                "digest": "ok",
                "total": 2,
                "probes_run": 1,
                "inventory_entries": 4,
                "entries_examined": 4,
                "snapshot": [{"handle": "h1", "kind": "dir", "path": "src"}],
            }
        )
        s_call = _make_call(tool_name="survey_repo", stdout=good_payload)
        r_call = _make_call(tool_name="command", stdout=good_payload)
        self.assertIsNotNone(parse_survey_json(s_call))
        self.assertEqual(evaluate_g02_pair(s_call, r_call, ref_entries=ref)["verdict"], "PASS")

        # Equal-but-wrong: both claim non-existent path -> DEFECT
        wrong_payload = json.dumps(
            {
                "bundle": "layout_overview",
                "path": ".",
                "digest": "same",
                "total": 1,
                "probes_run": 1,
                "inventory_entries": 4,
                "entries_examined": 4,
                "snapshot": [{"handle": "h1", "kind": "file", "path": "phantom/missing.go"}],
            }
        )
        w_call = _make_call(stdout=wrong_payload)
        self.assertEqual(evaluate_g02_pair(w_call, w_call, ref_entries=ref)["verdict"], "DEFECT")

        # Boundary descent leak (node_modules/pkg/x.js) -> DEFECT
        bleak_payload = json.dumps(
            {
                "bundle": "layout_overview",
                "path": ".",
                "digest": "b",
                "total": 1,
                "probes_run": 1,
                "inventory_entries": 4,
                "entries_examined": 4,
                "snapshot": [{"handle": "h1", "kind": "file", "path": "node_modules/pkg/x.js"}],
            }
        )
        b_call = _make_call(stdout=bleak_payload)
        self.assertEqual(evaluate_g02_pair(b_call, b_call, ref_entries=ref)["verdict"], "DEFECT")

        # .paintedwolf path-component exclusion leak -> DEFECT
        pw_payload = json.dumps(
            {
                "bundle": "layout_overview",
                "path": ".",
                "digest": "p",
                "total": 1,
                "probes_run": 1,
                "inventory_entries": 4,
                "entries_examined": 4,
                "snapshot": [{"handle": "h1", "kind": "file", "path": "sub/.paintedwolf/policy.yaml"}],
            }
        )
        p_call = _make_call(stdout=pw_payload)
        self.assertEqual(evaluate_g02_pair(p_call, p_call, ref_entries=ref)["verdict"], "DEFECT")


class TestCF07G03AndG04Controls(unittest.TestCase):
    def test_g03_runner_records_both_incidents_and_first_generated_defect(self) -> None:
        roots = []
        commands = []
        closed = []

        def attach(paths):
            roots.extend(paths)
            return "project", ["root"]

        def invoke(tool, args):
            self.assertEqual(tool, "command")
            command = args["command"]
            commands.append(command)
            if "unreadable_secret.txt" in command or "missing_target.txt" in command:
                self.assertEqual((roots[0] / "unreadable_secret.txt").stat().st_mode & 0o777, 0)
                stdout = "01_first.txt:alpha first\n"
                return _make_call(stdout=stdout, status_code=2, stderr="unreadable or missing",
                                  model_msg='{"status":2,"source_verdict":"failed"}\nCommand stderr:\n' + stdout)
            first = len(commands) == 1
            partial = "03_unvisited.txt" in command
            code = "GREP_REGEX_UNSUPPORTED" if " -P " in command and not partial else "GREP_MATCH_BUDGET"
            return _make_call(outcome="rejected", rejection_code=code, model_msg="" if first else code,
                              stdout="01_first.txt:aaab\n" if partial else "",
                              declared_gaps=("catalog_bounded",) if first else ())

        def close():
            closed.append(roots[0].name)

        sidecar = SimpleNamespace(driver=SimpleNamespace(attach_project=attach))
        with patch.object(cf07_g03, "AgentToolSession", return_value=SimpleNamespace(invoke_tool=invoke, close=close)), \
                patch.object(cf07_g03, "wait_catalog_settled") as settle:
            report = cf07_g03.run_g03_sidecar(sidecar, base_seed="qualification", instances=9)

        settle.assert_called_once_with(sidecar.driver, "project", "root", max_wait_s=15.0)
        self.assertEqual(len(closed), 4)
        self.assertEqual(len(commands), 14)
        self.assertEqual(report["verdict_counts"], {"DEFECT": 1, "PASS": 8})
        self.assertEqual(report["defects"][0]["instance"], 0)
        self.assertEqual(report["declared_gap_samples"][0]["instance"], 0)
        self.assertTrue(all(edge["evaluation"]["verdict"] == "PASS" for edge in report["edges"]))
        inc01 = report["incident_replays"]["G03-INC-01"]
        self.assertTrue(inc01["reproduced"] and inc01["visited_scope_emitted"] and inc01["unvisited_scope_stopped"])
        inc02 = report["incident_replays"]["G03-INC-02"]
        self.assertTrue(inc02["reproduced"])
        for probe in ("rg_probe", "grep_probe"):
            self.assertTrue(inc02[probe]["model_visibility"]["model_sees_source_verdict_failed"])
        self.assertFalse(roots[0].exists())

    def test_g04_runner_compares_warm_replay_and_scoped_editor_results(self) -> None:
        roots = {}
        calls = []
        closed = []
        reference_flags = []

        def attach(paths):
            project_id = str(len(roots))
            roots[project_id] = paths[0]
            return project_id, [f"root-{project_id}"]

        def hit_lines(root, scope, literal, *, include_hidden=False, exclude_paintedwolf=True):
            hits = []
            for path in sorted((root / scope).rglob("*.txt")):
                rel = path.relative_to(root)
                parts = rel.parts
                if exclude_paintedwolf and ".paintedwolf" in parts:
                    continue
                if not include_hidden and any(part.startswith(".") for part in parts):
                    continue
                for line_no, line in enumerate(path.read_text().splitlines(), 1):
                    if literal in line:
                        hits.append((str(rel), line_no, line))
            return hits

        def search(literal, *, origin_project_id, include=("**",), **_kwargs):
            scoped = include != ("**",)
            scope = include[0].removesuffix("/**") if scoped else "."
            hits = [
                {"path": path, "line": no, "project_id": origin_project_id}
                for path, no, _line in hit_lines(
                    roots[origin_project_id], scope, literal,
                    include_hidden=scoped, exclude_paintedwolf=True,
                )
            ]
            if origin_project_id == "0" and scope == "corp_001":
                return {"hits": [], "issues": [{"executor": "code", "reason": "time_budget"}]}
            if origin_project_id == "0" and scope == "corp_002":
                hits.append({"path": "corp_002/phantom.txt", "line": 1, "project_id": origin_project_id})
            return {"hits": hits}

        def open_session(_sidecar, project_id):
            def invoke(tool, args):
                self.assertEqual(tool, "command")
                _rg, _heading, _line, _file, _literal, _separator, literal, scope = shlex.split(args["command"])
                calls.append((project_id, scope, literal))
                if len(calls) == 1:
                    return _make_call(model_msg='{"state":"running","handle":"cold"}')
                stdout = "\n".join(
                    f"{p}:{n}:{line}"
                    for p, n, line in hit_lines(roots[project_id], scope, literal, include_hidden=False)
                )
                return _make_call(stdout=stdout)

            return SimpleNamespace(invoke_tool=invoke, close=lambda: closed.append(project_id))

        def reference(root, query, *, include_hidden, rg_bin):
            reference_flags.append((root.name, include_hidden))
            self.assertEqual(rg_bin, "fixture-rg")
            matches = hit_lines(
                root, ".", query.pattern,
                include_hidden=include_hidden, exclude_paintedwolf=False,
            )
            return SimpleNamespace(
                hits=[SimpleNamespace(path=path, line_number=line_no) for path, line_no, _ in matches]
            )

        sidecar = SimpleNamespace(driver=SimpleNamespace(
            attach_project=attach, get_source_index=lambda _pid: {"revision": 9}, search_raw=search,
        ))
        scoped_fixture = cf07_g04.TreeSpec(
            cf07_g04.ReplaySelector("fixture", "G04", 0),
            (
                cf07_g04.TreeEntrySpec("src/visible.txt", "file", b"alpha visible\n"),
                cf07_g04.TreeEntrySpec(".hidden/secret.txt", "file", b"alpha hidden\n"),
                cf07_g04.TreeEntrySpec(".paintedwolf/internal.txt", "file", b"alpha pw\n"),
            ),
        )
        with patch.object(cf07_g04, "AgentToolSession", side_effect=open_session), \
                patch.object(cf07_g04, "wait_catalog_settled") as settle, \
                patch.object(cf07_g04, "reference_search", side_effect=reference), \
                patch.object(cf07_g04, "generate_tree_spec", return_value=scoped_fixture), \
                patch.object(cf07_g04, "DEFAULT_TEXT_TOKENS", ("alpha",)):
            report = cf07_g04.run_g04_sidecar(sidecar, base_seed="qualification", instances=3, rg_bin="fixture-rg")

        self.assertEqual(settle.call_count, 3)
        self.assertEqual(closed, ["0", "1", "2"])
        self.assertEqual(calls[0], calls[1])
        self.assertIn(("corp_000", True), reference_flags)
        self.assertIn(("corp_000", False), reference_flags)
        self.assertEqual(len(report["detached_cold_replays"]), 1)
        self.assertEqual(report["detached_cold_replays"][0]["instance"], 0)
        self.assertEqual(report["verdict_counts"], {"PASS": 1, "PASS_DECLARED_GAP": 1, "DEFECT": 1})
        self.assertEqual(report["declared_gap_samples"][0]["instance"], 1)
        self.assertEqual(report["defects"][0]["selector"]["instance_index"], 2)
        self.assertTrue(all(edge["evaluation"]["verdict"] == "PASS" for edge in report["edges"]))

        # Verify omitting ordinary hidden matches from the scoped search stage triggers a DEFECT.
        roots.clear()
        calls.clear()
        closed.clear()

        def search_missing_hidden(literal, *, origin_project_id, include=("**",), **_kwargs):
            scope = include[0].removesuffix("/**") if include != ("**",) else "."
            hits = [
                {"path": path, "line": no, "project_id": origin_project_id}
                for path, no, _line in hit_lines(
                    roots[origin_project_id], scope, literal,
                    include_hidden=False, exclude_paintedwolf=True,
                )
            ]
            return {"hits": hits}

        sidecar_missing_hidden = SimpleNamespace(driver=SimpleNamespace(
            attach_project=attach, get_source_index=lambda _pid: {"revision": 9}, search_raw=search_missing_hidden,
        ))
        with patch.object(cf07_g04, "AgentToolSession", side_effect=open_session), \
                patch.object(cf07_g04, "wait_catalog_settled"), \
                patch.object(cf07_g04, "reference_search", side_effect=reference), \
                patch.object(cf07_g04, "generate_tree_spec", return_value=scoped_fixture), \
                patch.object(cf07_g04, "DEFAULT_TEXT_TOKENS", ("alpha",)):
            missing_report = cf07_g04.run_g04_sidecar(
                sidecar_missing_hidden, base_seed="qualification", instances=1, rg_bin="fixture-rg",
            )
        self.assertEqual(missing_report["verdict_counts"], {"DEFECT": 1})
        self.assertIn("corp_000/.hidden/secret.txt", str(missing_report["defects"][0]["evaluation"]["issues"]))

    def test_g03_early_stop_visited_unvisited_and_inc02_visibility(self) -> None:
        ok_call = _make_call(
            outcome="rejected",
            rejection_code="GREP_MATCH_BUDGET",
            stdout="01_first.txt:aaab\n",
            model_msg="GREP_MATCH_BUDGET regex_work_steps exceeded",
        )
        ev = evaluate_g03_refusal(
            ok_call,
            expected_code="GREP_MATCH_BUDGET",
            allow_partial_stdout=True,
            visited_expected=("aaab",),
            unvisited_forbidden=("aaab_unvisited",),
            require_model_partial_marker=True,
        )
        self.assertEqual(ev["verdict"], "PASS")

        leaked = _make_call(
            outcome="rejected",
            rejection_code="GREP_MATCH_BUDGET",
            stdout="01_first.txt:aaab\n03_unvisited.txt:aaab_unvisited\n",
            model_msg="GREP_MATCH_BUDGET",
        )
        ev_leak = evaluate_g03_refusal(
            leaked,
            expected_code="GREP_MATCH_BUDGET",
            allow_partial_stdout=True,
            unvisited_forbidden=("aaab_unvisited",),
            require_model_partial_marker=True,
        )
        self.assertEqual(ev_leak["verdict"], "DEFECT")

        inc02 = _make_call(
            outcome="completed",
            status_code=2,
            stdout="01_first.txt:alpha first\n",
            stderr="rg: unreadable: Permission denied\n",
            model_msg='{"status":2} Command stderr:\nrg: unreadable\n01_first.txt:alpha first\n{"source_verdict":"failed"}',
        )
        vis = inspect_model_facing_completeness(inc02)
        self.assertTrue(vis["model_sees_status_2"])
        self.assertTrue(vis["model_sees_source_verdict_failed"])
        self.assertEqual(vis["disposition"], "model_notified_failed_verdict_despite_completed_transport")

    def test_g04_independent_route_controls_and_strict_gap_scoping(self) -> None:
        ref = {("src/a.txt", 2)}
        # Two empty responses against positive reference -> DEFECT
        empty_agent = _make_call(stdout="")
        empty_stage = {"hits": [], "issues": []}
        self.assertEqual(evaluate_g04_agreement(empty_agent, empty_stage, ref)["verdict"], "DEFECT")

        # Gap on stage (time_budget) does NOT excuse missing hit on agent -> DEFECT
        stage_with_gap = {"hits": [], "issues": [{"executor": "code", "reason": "time_budget"}]}
        self.assertEqual(evaluate_g04_agreement(empty_agent, stage_with_gap, ref)["verdict"], "DEFECT")

        # symbol_pending on stage does NOT excuse code-leg omission -> DEFECT
        good_agent = _make_call(stdout="src/a.txt:2:alpha\n")
        sym_gap_stage = {"hits": [], "issues": [{"executor": "symbol", "reason": "symbol_pending"}]}
        self.assertEqual(evaluate_g04_agreement(good_agent, sym_gap_stage, ref)["verdict"], "DEFECT")

        # Both match reference on common generation -> PASS
        good_stage = {"hits": [{"hit_kind": "code", "path": "src/a.txt", "line": 2}], "issues": []}
        self.assertEqual(parse_rg_path_lines(good_agent.stdout), ref)
        self.assertEqual(extract_search_stage_path_lines(good_stage), ref)
        ev_ok = evaluate_g04_agreement(good_agent, good_stage, ref, generation_before=5, generation_after=5)
        self.assertEqual(ev_ok["verdict"], "PASS")

        # Different /source/index revision hashes with matching answers still PASS (recorded as info).
        ev_rev = evaluate_g04_agreement(good_agent, good_stage, ref, generation_before=5, generation_after=6)
        self.assertEqual(ev_rev["verdict"], "PASS")
        self.assertEqual((ev_rev["generation_before"], ev_rev["generation_after"]), (5, 6))

        # Async detached handle detector
        detached = _make_call(model_msg='{"program_id":"p1","state":"running","handle":"h1"}')
        self.assertTrue(is_async_detached_handle(detached))

    def test_runner_gap_rate_and_sha256sums(self) -> None:
        self.assertEqual(compute_gap_rate({"executed_instances": 10, "verdict_counts": {"PASS_DECLARED_GAP": 3}}), 0.3)
        self.assertEqual(compute_gap_rate({"executed_instances": 0}), 0.0)
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "a.json").write_text("{}\n", encoding="utf-8")
            sums = write_sha256sums(root)
            self.assertTrue(sums.is_file())
            self.assertIn("a.json", sums.read_text(encoding="utf-8"))


if __name__ == "__main__":
    unittest.main()

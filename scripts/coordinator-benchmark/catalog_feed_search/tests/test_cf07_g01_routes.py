"""Controls for the CF07 G01 route references and verdicts."""

from __future__ import annotations

import itertools
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest

from ..generators import BoundaryConfig
from ..families.cf07_g01 import (
    G01_COMMANDS,
    _await_command_completion,
    _command_for_route,
    _fetch_complete_stdout,
    _walk_rg_files,
    _walk_visible_files,
    evaluate_g01_observation,
)
from ..families.cf07_harness import CapturedToolCall


class TestCF07G01Routes(unittest.TestCase):
    def _make_call(self, stdout: str, *, tool_result_json: dict[str, object] | None = None, command: str = "rg --files") -> CapturedToolCall:
        return CapturedToolCall(
            tool_name="command",
            args={"command": command},
            call_id="c1",
            outcome="completed",
            rejection_code="",
            stdout=stdout,
            stderr="",
            status_code=0,
            stop_code="",
            generation_id=1,
            fresh=True,
            declared_gaps=(),
            tool_result_json=tool_result_json if tool_result_json is not None else {},
            model_facing_message="",
        )

    def test_cf07_g01_rg_files_positive_and_negative_controls(self) -> None:
        self.assertIn("rg_files", G01_COMMANDS)
        self.assertEqual(_command_for_route("rg_files", "a.go"), "rg --files")
        ref = {"a.go", "sub/b.go"}

        # Positive: exact match passes.
        ok_call = self._make_call("a.go\nsub/b.go\n")
        res_ok = evaluate_g01_observation("rg_files", ok_call, cold_no_complete_gen=False, tree_mutated_during_call=False, ref_files_before=ref, ref_files_after=ref)
        self.assertEqual(res_ok["verdict"], "PASS", res_ok)

        # Negative control 1: empty output on non-empty tree MUST fail.
        empty_call = self._make_call("")
        res_empty = evaluate_g01_observation("rg_files", empty_call, cold_no_complete_gen=False, tree_mutated_during_call=False, ref_files_before=ref, ref_files_after=ref)
        self.assertNotEqual(res_empty["verdict"], "PASS", res_empty)
        self.assertTrue(res_empty["issues"])

        # Negative control 2: invented path absent from reference MUST fail.
        invented_call = self._make_call("a.go\nsub/b.go\ninvented.go\n")
        res_inv = evaluate_g01_observation("rg_files", invented_call, cold_no_complete_gen=False, tree_mutated_during_call=False, ref_files_before=ref, ref_files_after=ref)
        self.assertNotEqual(res_inv["verdict"], "PASS", res_inv)
        self.assertTrue(res_inv["issues"])

        # Negative control 3: omitted stable file under moving tree MUST fail.
        omitted_call = self._make_call("a.go\n")
        res_omit = evaluate_g01_observation("rg_files", omitted_call, cold_no_complete_gen=False, tree_mutated_during_call=True, ref_files_before=ref, ref_files_after=ref | {"moving/c.go"})
        self.assertNotEqual(res_omit["verdict"], "PASS", res_omit)
        self.assertTrue(res_omit["issues"])

    def test_cf07_g01_independent_rg_files_oracle_ignore_hidden_boundary_and_reinclusion(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            root = Path(td)
            (root / ".gitignore").write_text("*.ignored\nignored_dir/\n!keep.ignored\n", encoding="utf-8")
            (root / "visible.go").write_text("package main\n", encoding="utf-8")
            (root / "scratch.ignored").write_text("ignored\n", encoding="utf-8")
            (root / "keep.ignored").write_text("reincluded\n", encoding="utf-8")
            (root / "ignored_dir").mkdir()
            (root / "ignored_dir" / "cache.txt").write_text("ignored dir file\n", encoding="utf-8")
            (root / "sub").mkdir()
            (root / "sub" / ".gitignore").write_text("local_skip.txt\n", encoding="utf-8")
            (root / "sub" / "local_skip.txt").write_text("nested ignored\n", encoding="utf-8")
            (root / "sub" / "ok.txt").write_text("ok\n", encoding="utf-8")
            (root / ".hidden_note.txt").write_text("hidden\n", encoding="utf-8")
            (root / ".paintedwolf").mkdir()
            (root / ".paintedwolf" / "notes.md").write_text("internal\n", encoding="utf-8")
            (root / "node_modules").mkdir()
            (root / "node_modules" / "dep.js").write_text("boundary\n", encoding="utf-8")

            boundary = BoundaryConfig(boundary_patterns=("node_modules",))
            rg_ref_nonrepo = _walk_rg_files(root, boundary)
            find_ref = _walk_visible_files(root, boundary)

            self.assertEqual(rg_ref_nonrepo, {"visible.go", "keep.ignored", "sub/ok.txt"})
            # Repo mode (.git present) must match the same ignore and re-inclusion semantics.
            (root / ".git").mkdir()
            rg_ref = _walk_rg_files(root, boundary)
            self.assertEqual(rg_ref, rg_ref_nonrepo)
            # find_ref intentionally still includes .gitignore matches (unlike rg --files).
            self.assertIn("scratch.ignored", find_ref)
            self.assertIn("ignored_dir/cache.txt", find_ref)

            # Positive control: exact rg_ref passes.
            ok = evaluate_g01_observation(
                "rg_files",
                self._make_call("\n".join(sorted(rg_ref)) + "\n"),
                cold_no_complete_gen=False,
                tree_mutated_during_call=False,
                ref_files_before=rg_ref,
                ref_files_after=rg_ref,
            )
            self.assertEqual(ok["verdict"], "PASS", ok)

            # Negative control: ignored leak MUST fail.
            leak = evaluate_g01_observation(
                "rg_files",
                self._make_call("\n".join(sorted(rg_ref | {"scratch.ignored"})) + "\n"),
                cold_no_complete_gen=False,
                tree_mutated_during_call=False,
                ref_files_before=rg_ref,
                ref_files_after=rg_ref,
            )
            self.assertEqual(leak["verdict"], "DEFECT", leak)
            self.assertTrue(any("scratch.ignored" in str(i) for i in leak["issues"]))

            # Negative control: unignored omission (omitting re-included keep.ignored) MUST fail.
            omit = evaluate_g01_observation(
                "rg_files",
                self._make_call("visible.go\nsub/ok.txt\n"),
                cold_no_complete_gen=False,
                tree_mutated_during_call=False,
                ref_files_before=rg_ref,
                ref_files_after=rg_ref,
            )
            self.assertEqual(omit["verdict"], "DEFECT", omit)
            self.assertTrue(any("keep.ignored" in str(i) for i in omit["issues"]))

            # Negative control: invented file MUST fail.
            inv = evaluate_g01_observation(
                "rg_files",
                self._make_call("\n".join(sorted(rg_ref | {"ghost.go"})) + "\n"),
                cold_no_complete_gen=False,
                tree_mutated_during_call=False,
                ref_files_before=rg_ref,
                ref_files_after=rg_ref,
            )
            self.assertEqual(inv["verdict"], "DEFECT", inv)
            self.assertTrue(any("ghost.go" in str(i) for i in inv["issues"]))

    def test_cf07_g01_truncated_grep_requires_complete_output_channel(self) -> None:
        ref = {"pkg_00/file_000.txt", "pkg_00/file_001.txt", "pkg_00/file_002.txt"}
        truncated_stdout = (
            "./pkg_00/file_000.txt:1:alpha cold_0_0\n"
            '... 1 lines (40 bytes) omitted from 3 lines (120 bytes); full output: $output/abc.stdout (sed -n \'2,2p\' "$output/abc.stdout") ...\n'
            "./pkg_00/file_002.txt:1:alpha cold_0_2\n"
        )
        tr_json: dict[str, object] = {
            "command_program": {
                "outputs": [
                    {
                        "stream": "stdout",
                        "ref": "output:program:abc:stdout",
                        "output_path": "$output/abc.stdout",
                        "total_lines": 3,
                        "complete": True,
                        "truncated": True,
                        "omitted_lines": 1,
                    }
                ]
            }
        }
        trunc_call = self._make_call(truncated_stdout, tool_result_json=tr_json, command="rg --no-heading -n -H alpha .")

        # Without complete output, evaluation MUST fail explicitly rather than parsing the banner.
        ev_missing = evaluate_g01_observation(
            "grep",
            trunc_call,
            cold_no_complete_gen=False,
            tree_mutated_during_call=False,
            ref_files_before=ref,
            ref_files_after=ref,
        )
        self.assertEqual(ev_missing["verdict"], "DEFECT", ev_missing)
        self.assertTrue(any("complete output is unavailable" in str(i) for i in ev_missing["issues"]))

        # Fetching complete output via supported $output channel succeeds cleanly.
        full_lines = [
            "./pkg_00/file_000.txt:1:alpha cold_0_0\n",
            "./pkg_00/file_001.txt:1:alpha cold_0_1\n",
            "./pkg_00/file_002.txt:1:alpha cold_0_2\n",
        ]
        tr_json["command_program"]["outputs"][0]["total_bytes"] = len("".join(full_lines).encode("utf-8"))

        def fake_invoke(tool: str, args: dict[str, object]) -> CapturedToolCall:
            self.assertEqual(tool, "command")
            cmd = str(args["command"])
            self.assertIn("$output/abc.stdout", cmd)
            # Parse sed -n "start,endp"
            span = cmd.split('"')[1].rstrip("p")
            s_i, e_i = (int(x) for x in span.split(","))
            return self._make_call("".join(full_lines[s_i - 1 : e_i]), command=cmd)

        fake_session = SimpleNamespace(invoke_tool=fake_invoke)
        complete_out = _fetch_complete_stdout(fake_session, trunc_call, page_lines=2)
        self.assertEqual(complete_out, "".join(full_lines))

        ev_complete = evaluate_g01_observation(
            "grep",
            trunc_call,
            cold_no_complete_gen=False,
            tree_mutated_during_call=False,
            ref_files_before=ref,
            ref_files_after=ref,
            complete_stdout=complete_out,
        )
        self.assertEqual(ev_complete["verdict"], "PASS", ev_complete)

        # Unsafe output_path handle MUST be rejected before constructing any sed command.
        bad_handle_tr = {
            "command_program": {
                "outputs": [{
                    "stream": "stdout",
                    "output_path": "$output/bad;id",
                    "total_lines": 3,
                    "total_bytes": len("".join(full_lines).encode("utf-8")),
                    "complete": True,
                    "truncated": True,
                }]
            }
        }
        bad_call = self._make_call(truncated_stdout, tool_result_json=bad_handle_tr, command="rg --no-heading -n -H alpha .")
        self.assertIsNone(_fetch_complete_stdout(fake_session, bad_call, page_lines=2))

        # Byte-count mismatch MUST be rejected.
        bad_bytes_tr = {
            "command_program": {
                "outputs": [{
                    "stream": "stdout",
                    "output_path": "$output/abc.stdout",
                    "total_lines": 3,
                    "total_bytes": 999999,
                    "complete": True,
                    "truncated": True,
                }]
            }
        }
        bad_bytes_call = self._make_call(truncated_stdout, tool_result_json=bad_bytes_tr, command="rg --no-heading -n -H alpha .")
        self.assertIsNone(_fetch_complete_stdout(fake_session, bad_bytes_call, page_lines=2))

    def test_cf07_g01_follows_a_summary_that_runs_on(self) -> None:
        def verdict(call: CapturedToolCall) -> object:
            return evaluate_g01_observation("summarize", call, cold_no_complete_gen=False, tree_mutated_during_call=False)["verdict"]

        def follow(running: str, output: str) -> CapturedToolCall:
            replies = itertools.cycle(({"content": "{}"}, {"content": json.dumps({"stdout": output})}))
            session = SimpleNamespace(invoke_tool=lambda _tool, _args: self._make_call("", tool_result_json=next(replies)))
            return _await_command_completion(session, self._make_call('{"coverage":{},', tool_result_json={"content": running}))

        running = '[command#1]\n{"state":"running","handle":"bg-sum-1"}'
        ended = '[{"ended_at":"now","exit_code":0}]\n'
        settled = follow(running, ended + json.dumps([{"text": '{"coverage":{},'}, {"text": '"gather":{}}'}]))
        self.assertEqual((settled.stdout, settled.status_code), ('{"coverage":{},"gather":{}}', 0))
        self.assertEqual(verdict(settled), "PASS")
        for gap, call in (
            ("running_command_without_handle", follow('{"state":"running"}', ended)),
            ("command_output_missing", follow(running, "")),
            ("command_wait_timeout", follow(running, '[{"ended_at":null,"exit_code":null}]')),
            ("missing_program_status_code", follow(running, '[{"ended_at":"now","exit_code":null}]')),
        ):
            with self.subTest(gap=gap):
                self.assertEqual((call.outcome, call.rejection_code, verdict(call)), ("incomplete", gap, "DEFECT"))

    def test_cf07_g01_cold_rg_files_live_fallback_positive_and_negative_controls(self) -> None:
        ref = {"pkg_00/file_000.txt", "pkg_00/file_001.txt", "pkg_01/file_000.txt"}
        exact_stdout = "pkg_00/file_000.txt\npkg_00/file_001.txt\npkg_01/file_000.txt\n"

        def mk_call(stdout: str, *, outcome: str = "completed", code: str | None = None, truncated: bool = False) -> CapturedToolCall:
            return CapturedToolCall(
                call_id="c1",
                tool_name="command",
                args={"command": "rg --files"},
                outcome=outcome,
                status_code=0 if outcome == "completed" else 1,
                stdout=stdout,
                stderr="",
                rejection_code=code,
                stop_code="",
                generation_id="",
                fresh=None,
                declared_gaps=(),
                model_facing_message="",
                tool_result_json={
                    "command_program": {
                        "outputs": [
                            {
                                "stream": "stdout",
                                "truncated": truncated,
                                "omitted_lines": 2 if truncated else 0,
                            }
                        ]
                    }
                },
            )

        # Positive control: exact live fallback output passes.
        ok = evaluate_g01_observation(
            "rg_files",
            mk_call(exact_stdout),
            cold_no_complete_gen=True,
            tree_mutated_during_call=False,
            ref_files_before=ref,
            ref_files_after=ref,
        )
        self.assertEqual(ok["verdict"], "PASS", ok)

        # Positive control: truncated inline stdout with complete_stdout passes.
        ok_complete = evaluate_g01_observation(
            "rg_files",
            mk_call("pkg_00/file_000.txt\n", truncated=True),
            cold_no_complete_gen=True,
            tree_mutated_during_call=False,
            ref_files_before=ref,
            ref_files_after=ref,
            complete_stdout=exact_stdout,
        )
        self.assertEqual(ok_complete["verdict"], "PASS", ok_complete)

        # Negative control 1: partial/missing stable path is DEFECT.
        missing = evaluate_g01_observation(
            "rg_files",
            mk_call("pkg_00/file_000.txt\npkg_00/file_001.txt\n"),
            cold_no_complete_gen=True,
            tree_mutated_during_call=False,
            ref_files_before=ref,
            ref_files_after=ref,
        )
        self.assertEqual(missing["verdict"], "DEFECT", missing)

        # Negative control 2: invented/extra path is DEFECT.
        invented = evaluate_g01_observation(
            "rg_files",
            mk_call(exact_stdout + "invented/phantom.txt\n"),
            cold_no_complete_gen=True,
            tree_mutated_during_call=False,
            ref_files_before=ref,
            ref_files_after=ref,
        )
        self.assertEqual(invented["verdict"], "DEFECT", invented)

        # Negative control 2b: dot-prefixed leak (.gitignore, .paintedwolf/leak, ../outside)
        # alongside valid output must be caught as DEFECT on both cold and settled rg_files.
        for leaked in (".gitignore", ".paintedwolf/leak", "../outside"):
            for cold_flag in (True, False):
                dot_leak = evaluate_g01_observation(
                    "rg_files",
                    mk_call(exact_stdout + f"{leaked}\n"),
                    cold_no_complete_gen=cold_flag,
                    tree_mutated_during_call=False,
                    ref_files_before=ref,
                    ref_files_after=ref,
                )
                self.assertEqual(dot_leak["verdict"], "DEFECT", (leaked, cold_flag, dot_leak))

        # Negative control 3: truncated inline stdout without complete_stdout is DEFECT.
        trunc_no_complete = evaluate_g01_observation(
            "rg_files",
            mk_call("pkg_00/file_000.txt\n", truncated=True),
            cold_no_complete_gen=True,
            tree_mutated_during_call=False,
            ref_files_before=ref,
            ref_files_after=ref,
        )
        self.assertEqual(trunc_no_complete["verdict"], "DEFECT", trunc_no_complete)

        # Negative control 4: arbitrary completed output without reference window is DEFECT.
        no_ref = evaluate_g01_observation(
            "rg_files",
            mk_call("anything.txt\n"),
            cold_no_complete_gen=True,
            tree_mutated_during_call=False,
        )
        self.assertEqual(no_ref["verdict"], "DEFECT", no_ref)

        # Negative control 5: every cold route walks the live tree, so none may fail.
        for route in ("find", "rg_files", "grep", "wc", "summarize"):
            failed_call = evaluate_g01_observation(
                route,
                mk_call("", outcome="failed", code="EXEC_ERROR"),
                cold_no_complete_gen=True,
                tree_mutated_during_call=False,
                ref_files_before=ref,
                ref_files_after=ref,
            )
            self.assertEqual(failed_call["verdict"], "DEFECT", (route, failed_call))


if __name__ == "__main__":
    unittest.main()

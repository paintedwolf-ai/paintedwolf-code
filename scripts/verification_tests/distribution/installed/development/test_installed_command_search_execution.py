"""Unit tests (positive + negative controls) for installed Linux command-search cases."""
from __future__ import annotations

from contextlib import nullcontext
import json
import sys
import os
from pathlib import Path
import stat
import tempfile
import unittest
from unittest.mock import patch

from scripts.linux_release.campaign.execution import case_family, driver_family, registry
from scripts.linux_release.installed_cases import command_search
from scripts.linux_release.installed_cases.command_search import authority
from scripts.linux_release.installed_cases.command_search import cases as cs_cases
from scripts.linux_release.installed_cases.command_search import fixture as cs_fixture
from scripts.linux_release.support_matrix import CATALOG


def _binding() -> dict:
    return {
        "source_commit": "5" * 40,
        "artifact": {
            "id": "painted-wolf-code.deb",
            "installation": "deb",
            "architecture": "amd64",
            "identity": {"sha256": "a" * 64, "bytes": 1234},
        },
        "install_root": "/opt/painted-wolf-code",
    }


def _completed_result(tool: str, call_id: str, content: str, *, status_code: int = 0) -> dict:
    row = {
        "tool": tool,
        "tool_call_id": call_id,
        "outcome": "completed",
        "content": content,
        "codes": [],
        "invocation": {"tool": tool, "tool_call_id": call_id, "invoked": True, "status": "completed"},
    }
    if tool == "command":
        row["command_program"] = {
            "id": f"prog-{call_id}",
            "state": "completed",
            "status_code": status_code,
            "stop_code": "",
            "activities": [{"kind": "native"}],
        }
    return row


def _refused_result(
    call_id: str,
    *,
    code: str,
    stop_code: str = "",
    status_code: int = 2,
    outcome: str = "rejected",
    program_state: str = "failed",
) -> dict:
    return {
        "tool": "command",
        "tool_call_id": call_id,
        "outcome": outcome,
        "content": f"refused: {code}",
        "codes": [code] if code else [],
        "invocation": {"tool": "command", "tool_call_id": call_id, "invoked": True, "status": "failed"},
        "command_program": {
            "id": f"prog-{call_id}",
            "state": program_state,
            "status_code": status_code,
            "stop_code": stop_code or code,
            "activities": [],
        },
    }


def _make_executable(path: Path) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
    path.chmod(path.stat().st_mode | stat.S_IXUSR)


class _FakeApp:
    def __init__(self, binding: dict, *, private_api_available: bool = True, capture_complete: bool = True):
        self.binding = binding
        self.observations = {
            "private_api_available": private_api_available,
            "capture_complete": capture_complete,
            "output_limit": False,
        }
        self.discard_calls: list[tuple[str, str]] = []

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def require_running(self):
        return None

    def stop(self):
        return None

    def streams(self) -> dict[str, bytes]:
        return {"app-stdout": b"", "app-stderr": b""}

    def request(self, method: str, path: str, payload=None) -> dict:
        if path.endswith("/discard"):
            self.discard_calls.append((method, path))
        return {"status": 200, "body": {}}


class _FakeTurn:
    def __init__(self, app, provider, project: Path, script_fn, *, via_gui: bool = False):
        self.app = app
        self.provider = provider
        self.project = project
        self.workspace = project
        self.via_gui = via_gui
        self.session_id = "00000000-0000-4000-8000-000000000001"
        self.observations = {
            "project_id": "00000000-0000-4000-8000-000000000002",
            "session_id": self.session_id,
            "workspace": str(project),
        }
        self._script_fn = script_fn
        self._results: list[dict] = []

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def submit(self):
        call = self.provider.calls[0]
        self._results.append(self._script_fn(call, self.workspace, len(self._results)))

    def results(self) -> list[dict]:
        return list(self._results)


class CommandSearchRegistrationTests(unittest.TestCase):
    def test_command_search_family_registered_for_diagnostic_catalog(self):
        self.assertEqual(driver_family(command_search.CAPABILITY, "deb"), "command_search")
        for case_id in command_search.CASE_IDS:
            self.assertEqual(case_family(command_search.CAPABILITY, case_id, "deb"), "command_search")
        self.assertIn("a13-native-fzf-filter-and-refusal", command_search.CASE_IDS)
        catalog = json.loads(CATALOG.read_text(encoding="utf-8"))
        entries = registry(catalog, "deb")["cases"]
        registered = [row["case"] for row in entries if row["capability"] == command_search.CAPABILITY]
        self.assertEqual(registered, list(command_search.CASE_IDS))

    def test_unknown_case_fails_closed_as_unverified(self):
        with tempfile.TemporaryDirectory() as tmp:
            result = command_search.execute(_binding(), command_search.CAPABILITY, "unknown-case", Path(tmp))
            self.assertEqual(result["status"], "unverified")
            doc = json.loads((Path(tmp) / command_search.CAPABILITY / "unknown-case" / "execution.json").read_text())
            self.assertEqual(doc["observations"]["reason"], "unknown-command-search-case")


class CommandSearchNegativeControlHelperTests(unittest.TestCase):
    def test_path_verification_rejects_missing_empty_nonexistent_and_cwd_or_relative_binaries(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            cwd = root / "work"
            clean = root / "clean"
            cwd.mkdir()
            clean.mkdir()

            self.assertIsNone(command_search.extract_observed_path("no marker here\n"))
            self.assertIsNone(command_search.extract_observed_path("OBSERVED_PATH=\n"))
            self.assertFalse(command_search.verify_path_absent(None, cwd=cwd)["absent"])
            self.assertFalse(command_search.verify_path_absent("", cwd=cwd)["absent"])
            self.assertFalse(command_search.verify_path_absent(str(root / "does-not-exist"), cwd=cwd)["absent"])

            # Empty POSIX PATH segment resolves to cwd: a binary in cwd must be caught.
            cwd_fzf = cwd / "fzf"
            _make_executable(cwd_fzf)
            empty_seg = command_search.verify_path_absent(f"{os.pathsep}{clean}", cwd=cwd)
            self.assertFalse(empty_seg["absent"])
            self.assertEqual(empty_seg["found"]["fzf"], [str(cwd_fzf)])
            cwd_fzf.unlink()

            # Relative PATH segment resolves against cwd: a binary in ./relbin must be caught.
            rel_readtags = cwd / "relbin" / "readtags"
            _make_executable(rel_readtags)
            rel_seg = command_search.verify_path_absent(f"./relbin{os.pathsep}{clean}", cwd=cwd)
            self.assertFalse(rel_seg["absent"])
            self.assertEqual(rel_seg["found"]["readtags"], [str(rel_readtags)])

            # Positive control: existing clean directory with none of the forbidden binaries passes.
            ok = command_search.verify_path_absent(str(clean), cwd=cwd)
            self.assertTrue(ok["absent"])
            self.assertEqual(ok["existing_dir_count"], 1)

    def test_inspect_receipt_fails_on_missing_receipts_wrong_codes_and_unfinished_state(self):
        # Missing invocation and command_program receipts must fail when require_receipts=True.
        bare = {"tool": "command", "tool_call_id": "c0", "outcome": "completed", "content": "ok", "codes": []}
        self.assertFalse(
            command_search.inspect_receipt(bare, expected_tool="command", expect="completed")["receipt_ok"]
        )

        # Missing command_program on command tool must fail even if invocation is present.
        no_prog = {**bare, "invocation": {"tool": "command", "tool_call_id": "c0", "invoked": True, "status": "completed"}}
        self.assertFalse(
            command_search.inspect_receipt(no_prog, expected_tool="command", expect="completed")["receipt_ok"]
        )

        # require_activity=True must fail when activities is empty.
        no_act = _completed_result("command", "c1", "ok")
        no_act["command_program"]["activities"] = []
        self.assertFalse(
            command_search.inspect_receipt(
                no_act, expected_tool="command", expect="completed", require_activity=True
            )["receipt_ok"]
        )

        # nonzero_exit requires exact expected_status_code (status 2 != 1).
        wrong_exit = _completed_result("command", "c2", "", status_code=2)
        self.assertFalse(
            command_search.inspect_receipt(
                wrong_exit, expected_tool="command", expect="nonzero_exit", expected_status_code=1
            )["receipt_ok"]
        )

        # Refusal with unrelated error code must fail.
        unrelated = _refused_result("c3", code="INTERNAL_ERROR")
        self.assertFalse(
            command_search.inspect_receipt(
                unrelated,
                expected_tool="command",
                expect="refused",
                expected_codes=command_search.A13_INTERACTIVE_REFUSAL_CODES,
            )["receipt_ok"]
        )

        # Refusal with unfinished state (running) and completed outcome must fail.
        unfinished = _refused_result(
            "c4", code="FZF_TERMINAL_REQUIRED", outcome="completed", program_state="running"
        )
        self.assertFalse(
            command_search.inspect_receipt(
                unfinished,
                expected_tool="command",
                expect="refused",
                expected_codes=command_search.A13_EFFECT_REFUSAL_CODES,
            )["receipt_ok"]
        )

        # Refusal without explicit expected_codes raises ValueError.
        with self.assertRaises(ValueError):
            command_search.inspect_receipt(unrelated, expected_tool="command", expect="refused")


class CommandSearchCasesExecutionTests(unittest.TestCase):
    def _run_case(self, case_id: str, script_fn, *, private_api_available: bool = True):
        binding = _binding()
        fake_app = _FakeApp(binding, private_api_available=private_api_available)
        turns: list[_FakeTurn] = []

        def _fake_open_turn(app, provider, project):
            via_gui = app.observations.get("private_api_available") is False
            if via_gui:
                provider.gui_purpose = True
            turn = _FakeTurn(app, provider, project, script_fn, via_gui=via_gui)
            turns.append(turn)
            return turn, via_gui

        def _fake_observe_invocations(app, session_id, tool_names, *, include_result=False):
            return [
                {
                    "message_id": f"msg-{i}",
                    "tool_call_id": row["tool_call_id"],
                    "tool": row["tool"],
                    "outcome": row["outcome"],
                    "content": row.get("content", ""),
                    "codes": row.get("codes", []),
                }
                for i, row in enumerate(turns[-1]._results)
                if row.get("tool") in tool_names
            ]

        def _fake_accepted(app, method, path, payload, statuses):
            if path.startswith("/v1/projects/") and method == "GET":
                return {"id": "00000000-0000-4000-8000-000000000002", "roots": [{"id": "root-1"}]}
            if path.endswith("/editor-documents?session_id=00000000-0000-4000-8000-000000000001") and method == "POST":
                return {"id": "doc-1", "revision": 1}
            if "/editor-documents/doc-1" in path and method == "PUT":
                return {"id": "doc-1", "revision": 2, "dirty": True}
            return {"status": "idle"}

        with tempfile.TemporaryDirectory() as evidence_tmp:
            with (
                patch.object(cs_cases, "InstalledApp", return_value=fake_app),
                patch.object(cs_cases, "interactive_window", return_value={"visible": True}),
                patch.object(cs_cases, "open_turn", side_effect=_fake_open_turn),
                patch.object(cs_fixture, "next_result", side_effect=lambda turn, call, before: turn._results[-1]),
                patch.object(cs_fixture, "observe_invocations", side_effect=_fake_observe_invocations),
                patch.object(cs_fixture, "accepted", side_effect=_fake_accepted),
                patch.object(cs_fixture, "wait_settled", return_value=None),
            ):
                result = command_search.execute(binding, command_search.CAPABILITY, case_id, Path(evidence_tmp))
                doc = json.loads(
                    (Path(evidence_tmp) / command_search.CAPABILITY / case_id / "execution.json").read_text()
                )
                return result, doc, fake_app

    def test_a10_passes_when_unsaved_draft_shadows_stale_disk_symbol(self):
        with tempfile.TemporaryDirectory() as empty_bin:
            def script(call, workspace, idx):
                cmd = call["arguments"].get("command", "")
                if "OBSERVED_PATH=" in cmd:
                    return _completed_result("command", f"c{idx}", f"OBSERVED_PATH={empty_bin}\n")
                if "rg --files -0 | fzf" in cmd:
                    return _completed_result("command", f"c{idx}", f"{command_search.LINKED_TARGET_REL}\n")
                if "readtags --project-tags" in cmd:
                    if idx < 4:
                        return _completed_result(
                            "command", f"c{idx}", f"{command_search.LINKED_TARGET_SYMBOL}\t{command_search.LINKED_TARGET_REL}\n"
                        )
                    return _completed_result(
                        "command", f"c{idx}", f"{command_search.UNSAVED_DRAFT_SYMBOL}\t{command_search.LINKED_TARGET_REL}\n"
                    )
                if call["name"] == "read":
                    return _completed_result(
                        "read",
                        f"c{idx}",
                        f"// {command_search.LINKED_TARGET_MARKER}\nfunc {command_search.LINKED_TARGET_SYMBOL}() int {{ return 202 }}\n",
                    )
                raise AssertionError(f"unexpected call: {call}")

            result, doc, fake_app = self._run_case(command_search.CASE_A10, script)
            self.assertEqual(result["status"], "passed")
            self.assertEqual(doc["observations"]["actor_scope"]["role"], "coordinator")
            self.assertFalse(doc["observations"]["actor_scope"]["delegated_worker_exercised"])
            self.assertTrue(all(doc["observations"]["sub_assertions"].values()))
            self.assertEqual(len(fake_app.discard_calls), 1)

    def test_a10_fails_when_stale_disk_symbol_survives_unsaved_draft_shadowing(self):
        with tempfile.TemporaryDirectory() as empty_bin:
            def script(call, workspace, idx):
                cmd = call["arguments"].get("command", "")
                if "OBSERVED_PATH=" in cmd:
                    return _completed_result("command", f"c{idx}", f"OBSERVED_PATH={empty_bin}\n")
                if "rg --files -0 | fzf" in cmd:
                    return _completed_result("command", f"c{idx}", f"{command_search.LINKED_TARGET_REL}\n")
                if "readtags --project-tags" in cmd:
                    if idx < 4:
                        return _completed_result(
                            "command", f"c{idx}", f"{command_search.LINKED_TARGET_SYMBOL}\t{command_search.LINKED_TARGET_REL}\n"
                        )
                    # Negative control: stale disk symbol still leaked alongside new draft symbol!
                    return _completed_result(
                        "command",
                        f"c{idx}",
                        f"{command_search.LINKED_TARGET_SYMBOL}\t{command_search.LINKED_TARGET_REL}\n"
                        f"{command_search.UNSAVED_DRAFT_SYMBOL}\t{command_search.LINKED_TARGET_REL}\n",
                    )
                return _completed_result(
                    "read",
                    f"c{idx}",
                    f"// {command_search.LINKED_TARGET_MARKER}\nfunc {command_search.LINKED_TARGET_SYMBOL}() int {{ return 202 }}\n",
                )

            result, doc, _ = self._run_case(command_search.CASE_A10, script)
            self.assertEqual(result["status"], "failed")
            self.assertFalse(doc["observations"]["sub_assertions"]["unsaved_draft_shadows_stale_disk_symbol"])

    def test_a10_protected_gui_route_runs_observations_and_marks_unverified_not_passed(self):
        with tempfile.TemporaryDirectory() as empty_bin:
            def script(call, workspace, idx):
                cmd = call["arguments"].get("command", "")
                if "OBSERVED_PATH=" in cmd:
                    return _completed_result("command", f"c{idx}", f"OBSERVED_PATH={empty_bin}\n")
                if "rg --files -0 | fzf" in cmd:
                    return _completed_result("command", f"c{idx}", f"{command_search.LINKED_TARGET_REL}\n")
                if "readtags --project-tags" in cmd:
                    return _completed_result(
                        "command", f"c{idx}", f"{command_search.LINKED_TARGET_SYMBOL}\t{command_search.LINKED_TARGET_REL}\n"
                    )
                self.assertEqual(cmd, f"nl -ba {command_search.LINKED_TARGET_REL}")
                stdout = f"3\t// {command_search.LINKED_TARGET_MARKER}\n4\tfunc {command_search.LINKED_TARGET_SYMBOL}() int {{ return 202 }}\n"
                row = _completed_result("command", f"c{idx}", "")
                row["content"] = json.dumps({"program_id": row["command_program"]["id"], "state": "completed",
                    "status": 0, "stdout": stdout, "outputs": [{"stream": "stdout", "complete": True,
                    "truncated": False, "total_bytes": len(stdout.encode())}]})
                return row

            result, doc, _ = self._run_case(command_search.CASE_A10, script, private_api_available=False)
            self.assertEqual(result["status"], "unverified")
            self.assertEqual(doc["observations"]["actor_scope"]["turn_transport"], "gui_atspi")
            self.assertTrue(doc["observations"]["protected_gui_gaps"])

    def test_a13_partial_case_passes_with_explicit_partial_scope_and_strict_codes(self):
        with tempfile.TemporaryDirectory() as empty_bin:
            def script(call, workspace, idx):
                cmd = call["arguments"].get("command", "")
                if "OBSERVED_PATH=" in cmd:
                    return _completed_result("command", f"c{idx}", f"OBSERVED_PATH={empty_bin}\n")
                if f"> {command_search.A13_NOMATCH_FILE}" in cmd:
                    (workspace / command_search.A13_NOMATCH_FILE).write_bytes(b"")
                    return _completed_result("command", f"c{idx}", "", status_code=1)
                if "--history=" in cmd:
                    return _refused_result(f"c{idx}", code="FZF_TERMINAL_REQUIRED")
                if cmd.endswith("| fzf"):
                    return _refused_result(f"c{idx}", code="COMMAND_NATIVE_FORM_UNSUPPORTED")
                return _completed_result("command", f"c{idx}", f"{command_search.LINKED_TARGET_REL}\n")

            result, doc, _ = self._run_case(command_search.CASE_A13_PARTIAL, script)
            self.assertEqual(result["status"], "passed")
            self.assertTrue(doc["observations"]["coverage_scope"]["partial"])
            self.assertTrue(all(doc["observations"]["sub_assertions"].values()))

    def test_a13_fails_on_unrelated_refusal_code(self):
        with tempfile.TemporaryDirectory() as empty_bin:
            def script(call, workspace, idx):
                cmd = call["arguments"].get("command", "")
                if "OBSERVED_PATH=" in cmd:
                    return _completed_result("command", f"c{idx}", f"OBSERVED_PATH={empty_bin}\n")
                if f"> {command_search.A13_NOMATCH_FILE}" in cmd:
                    (workspace / command_search.A13_NOMATCH_FILE).write_bytes(b"")
                    return _completed_result("command", f"c{idx}", "", status_code=1)
                if "--history=" in cmd:
                    return _refused_result(f"c{idx}", code="FZF_TERMINAL_REQUIRED")
                if cmd.endswith("| fzf"):
                    return _refused_result(f"c{idx}", code="UNRELATED_ERROR")
                return _completed_result("command", f"c{idx}", f"{command_search.LINKED_TARGET_REL}\n")

            result, doc, _ = self._run_case(command_search.CASE_A13_PARTIAL, script)
            self.assertEqual(result["status"], "failed")
            self.assertFalse(doc["observations"]["sub_assertions"]["interactive_without_terminal_refused"])

    def test_gui_redirect_requires_progress_before_admission(self):
        with tempfile.TemporaryDirectory() as empty_bin:
            calls = []
            def script(call, workspace, idx):
                cmd = call["arguments"]["command"]
                calls.append(cmd)
                if "OBSERVED_PATH=" in cmd:
                    return _completed_result("command", f"c{idx}", f"OBSERVED_PATH={empty_bin}\n")
                if cmd.endswith(" > fzf-denied.txt"):
                    row = _refused_result(f"c{idx}", code="PROGRESS_MISSING", status_code=1, program_state="rejected")
                    row["invocation"]["status"] = "rejected"
                    return row
                if cmd.endswith(" > fzf-nomatch.txt"):
                    (workspace / command_search.A13_NOMATCH_FILE).write_bytes(b"")
                    return _completed_result("command", f"c{idx}", "", status_code=1)
                if "--history=" in cmd or cmd.endswith("| fzf"):
                    return _refused_result(f"c{idx}", code="FZF_TERMINAL_REQUIRED")
                return _completed_result("command", f"c{idx}", f"{command_search.LINKED_TARGET_REL}\n")

            def progress(turn, provider, name, args, used, idle):
                self.assertEqual(name, "update_progress")
                calls.append(next(iter(args)))
                return {"outcome": "completed", "idle": True}

            items = [{"id": "run", "progress": {"state": state, "version": i, "id": "item", "run_id": "run"}}
                     for i, state in enumerate(("pending", "done"))]
            with patch.object(authority, "submit_step", side_effect=progress), patch.object(authority, "snapshot", side_effect=items):
                result, doc, _ = self._run_case(command_search.CASE_A13_PARTIAL, script, private_api_available=False)
            self.assertEqual(result["status"], "passed")
            self.assertTrue(doc["observations"]["receipts"]["progress_gate"]["denied_path_absent"])
            self.assertTrue(calls[2].endswith(" > fzf-denied.txt"))
            self.assertEqual(calls[3], "replace")
            self.assertTrue(calls[4].endswith(" > fzf-nomatch.txt"))
            self.assertEqual(calls[5], "update")

    def test_ambiguous_and_wrong_rejections_fail_closed(self):
        for code, status in [("SURVEY_PATH_ESCAPE", 2), ("PROGRESS_MISSING", 1)]:
            row = _refused_result("a", code=code, status_code=status, program_state="rejected")
            row["invocation"]["status"] = "rejected"
            self.assertTrue(authority.rejection(row, code, status)["receipt_ok"])
            self.assertFalse(authority.rejection(row, code, status+1)["receipt_ok"])
            for change in ({"codes": [code, "OTHER"]}, {"outcome": "error"}, {"tool_call_id": "b"}):
                self.assertFalse(authority.rejection(dict(row, **change), code, status)["receipt_ok"])

    @unittest.skipUnless(sys.platform == "linux", "Linux inotify access witness")
    def test_decoy_monitor_requires_real_access_events(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "decoy.opts"
            path.write_bytes(b"--scheme=path\n")
            with authority.no_decoy_access(path):
                pass
            with self.assertRaises(authority.CaseFailed), authority.no_decoy_access(path):
                path.read_bytes()
            with self.assertRaises(authority.CaseFailed), authority.no_decoy_access(path):
                path.write_bytes(b"changed")

    def test_a14_passes_and_fails_on_missing_path_marker(self):
        if sys.platform != "linux":
            self.enterContext(patch.object(cs_cases, "no_decoy_access", return_value=nullcontext()))
        with tempfile.TemporaryDirectory() as empty_bin:
            def good_script(call, workspace, idx):
                cmd = call["arguments"].get("command", "")
                if "OBSERVED_PATH=" in cmd:
                    return _completed_result("command", f"c{idx}", f"OBSERVED_PATH={empty_bin}\n")
                if "FZF_DEFAULT_OPTS_FILE=../primary/decoy.opts" in cmd:
                    row = _refused_result(f"c{idx}", code="SURVEY_PATH_ESCAPE", program_state="rejected")
                    row["invocation"]["status"] = "rejected"
                    row["command_program"]["stdout_absent"] = True
                    return row
                if "readtags --project-tags" in cmd:
                    return _completed_result(
                        "command", f"c{idx}", f"{command_search.LINKED_TARGET_SYMBOL}\t{command_search.LINKED_TARGET_REL}\t3;\"\tf\n"
                    )
                return _completed_result("command", f"c{idx}", f"{command_search.LINKED_TARGET_REL}\n")

            result, doc, _ = self._run_case(command_search.CASE_A14, good_script)
            self.assertEqual(result["status"], "passed")
            self.assertTrue(all(doc["observations"]["sub_assertions"].values()))

            # Negative control: missing OBSERVED_PATH= marker must fail A14.
            def missing_path_script(call, workspace, idx):
                cmd = call["arguments"].get("command", "")
                if "OBSERVED_PATH=" in cmd:
                    return _completed_result("command", f"c{idx}", "no marker emitted\n")
                return good_script(call, workspace, idx)

            bad_result, bad_doc, _ = self._run_case(command_search.CASE_A14, missing_path_script)
            self.assertEqual(bad_result["status"], "failed")
            self.assertFalse(bad_doc["observations"]["sub_assertions"]["path_absent_of_host_search_binaries"])


if __name__ == "__main__":
    unittest.main()

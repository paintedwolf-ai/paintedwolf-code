"""Negative controls for the isolated installed command-search observer."""
import contextlib
import json
from pathlib import Path
import sqlite3
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import uuid

from scripts.linux_release.installed_cases import profile_observer as profile
from scripts.linux_release.installed_cases.command_search import additional as extra, observation as obs, worker
from scripts.linux_release.installed_cases.command_search.fixture import SequentialProviderFixture
from scripts.linux_release.installed_cases.provider import MODEL
from scripts.linux_release.installed_cases.records import CaseFailed, CaseUnavailable


def uid():
    return str(uuid.uuid4())


def receipt(command, stdout, status=0):
    ident, call, program = uid(), uid(), uid()
    stream = {"stream": "stdout", "complete": True, "truncated": False, "total_bytes": len(stdout.encode())}
    envelope = {"program_id": program, "state": "completed", "status": status, "stdout": stdout, "outputs": [stream]}
    return {"tool": "command", "tool_call_id": call, "outcome": "completed",
            "tool_args": {"command": command}, "content": "[command#1]\n" + json.dumps(envelope),
            "invocation": {"id": ident, "invoked": True, "tool": "command", "tool_call_id": call, "status": "completed"},
            "command_program": {"id": program, "parent_receipt_id": ident, "state": "completed",
                                "status_code": status, "activities": [{"kind": "native"}]}}


class InstalledCommandEvidence(unittest.TestCase):
    def setUp(self):
        self.db = sqlite3.connect(":memory:")
        self.addCleanup(self.db.close)
        self.db.executescript("""
            CREATE TABLE workers(id,project_id,session_id,agent_type,child_session_id,scope_mode);
            CREATE TABLE sessions(id,project_id,status,provider_id,model,parent_session_id);
            CREATE TABLE messages(id,session_id,role,tool_result_json,tool_calls_json);
        """)
        for module in [profile, obs]:
            self.enterContext(patch.object(module, "_database", side_effect=lambda app: contextlib.nullcontext(self.db)))
        self.project, self.parent, self.child = uid(), uid(), uid()
        self.turn = SimpleNamespace(session_id=self.parent, app=object(), workspace=Path.cwd(),
                                    observations={"project_id": self.project}, submit=lambda: None)
        for sid in [self.parent, self.child]:
            self.db.execute("insert into sessions values (?,?, 'idle',NULL,NULL,?)", (sid, self.project, self.parent))

    def store(self, sid, data):
        msg = uid()
        self.db.execute("insert into messages values (?,?,'tool',?,NULL)", (msg, sid, json.dumps(data)))
        return msg

    def test_receipts_are_bound_to_arguments_session_and_invocation(self):
        data = receipt("printf x", "x")
        call = {"name": "command", "arguments": data["tool_args"]}
        key = self.store(self.parent, data)
        self.assertIsNone(obs.next_result(self.turn, call, {key}))
        value = obs.next_result(self.turn, call, set())
        self.assertEqual(obs.command_stdout(value), "x")
        self.assertEqual(value["command_program"]["activity_count"], 1)
        with self.assertRaises(ValueError):
            obs.next_result(self.turn, dict(call, arguments={"command": "printf y"}), set())
        with self.assertRaises(ValueError):
            obs._receipt(None, self.child, value, call["arguments"])
        self.store(self.parent, data)
        with self.assertRaises(ValueError):
            obs.next_result(self.turn, call, set())

    def test_enveloped_path_and_redaction(self):
        from scripts.linux_release.installed_cases.command_search.fixture import extract_observed_path, path_evidence, verify_path_absent
        with tempfile.TemporaryDirectory() as path:
            data = receipt("probe", f"OBSERVED_PATH={path}\n")
            check = verify_path_absent(extract_observed_path(data["content"]), cwd=Path(path))
            self.assertTrue(check["absent"])
            self.assertNotIn(path, json.dumps(path_evidence(check)))

    def test_unrelated_or_missing_metadata_never_proves_completion(self):
        for field in ["invocation", "program"]:
            with self.subTest(field=field):
                data = receipt("echo", "\n")
                if field == "invocation":
                    data["invocation"]["tool_call_id"] = uid()
                else:
                    data["command_program"]["parent_receipt_id"] = uid()
                self.db.execute("delete from messages")
                self.store(self.parent, data)
                with self.assertRaises(ValueError):
                    obs.next_result(self.turn, {"name": "command", "arguments": data["tool_args"]}, set())
        for invalid in [None, "bad", "{malformed", "[]"]:
            self.assertEqual(obs.payload(invalid), {})
        data = receipt("echo", "wolf 🐺")
        for err in ({"truncated": True}, {"complete": False}, {"total_bytes": 6}):
            content = obs.payload(data["content"])
            content["outputs"][0].update(err)
            with self.assertRaises(ValueError):
                obs.command_stdout(dict(data, content=json.dumps(content)))
        with self.assertRaises(ValueError):
            obs.command_stdout(dict(data, content="plain text"))

    def test_worker_is_real_child_with_independent_tool_results(self):
        self.assertIsNone(obs.worker_binding(None, self.project, self.parent))
        self.db.execute("insert into workers values (?,?,?,'repo-researcher',?,'read')",
                        (uid(), self.project, self.parent, self.child))
        with tempfile.TemporaryDirectory() as directory:
            values = ["OBSERVED_PATH=" + directory, worker.LINKED_TARGET_REL + "\n",
                      "// LinkedTargetMarker\nfunc SearchSourceLinkedTarget() int { return 202 }\n",
                      'SearchSourceLinkedTarget\tpkg/crossbar_target.go\t4;"\tkind:function\tline:4\n',
                      "func SearchSourceLinkedTarget() int { return 202 }\n"]
            for cmd, text in zip(worker.COMMANDS, values):
                self.store(self.child, receipt(cmd, text))
            evidence = {}
            worker.drive_worker(self.turn, worker.Delegation(), evidence)
            self.assertEqual(evidence["delegation"]["session"], self.child)
            self.assertEqual(len(evidence["worker_receipts"]), 5)
            self.store(self.child, receipt("extra", ""))
            with self.assertRaises(CaseFailed):
                worker.drive_worker(self.turn, worker.Delegation(), {})
            self.db.execute("update workers set scope_mode='write'")
            with self.assertRaises(ValueError):
                obs.worker_binding(None, self.project, self.parent)
            self.db.execute("update workers set scope_mode='read',child_session_id=?", (self.parent,))
            with self.assertRaises(ValueError):
                obs.worker_binding(None, self.project, self.parent)


def request(*tools, text="diagnostic"):
    return dict(model=MODEL, tools=[{"type": "function", "function": {"name": name}} for name in tools],
                messages=[{"role": "user", "content": text}])


class DelegationControls(unittest.TestCase):
    def test_offered_tools_and_ordered_delegation(self):
        fixture = worker.Delegation()
        plain = request("command")
        first = fixture.completion(plain)["choices"][0]["message"]
        self.assertNotEqual(first, fixture.completion(plain)["choices"][0]["message"])
        deferred = fixture.completion(request("request_tools"))
        self.assertEqual(deferred["choices"][0]["message"]["tool_calls"][0]["function"]["name"], "request_tools")
        fixture.delegating = True
        notice = {"role": "user", "content": "A host notice arrived."}
        for sequence, tools, text in [
                (worker.PARENT, ("command", "task", "update_progress"), worker.PROMPT_PREFIX + "task."),
                (worker.WORKER_PLAN, ("command", worker.WORKER_REPORT_TOOL), worker.GOAL)]:
            req = request(*tools, text=text)
            for index, (name, args) in enumerate(sequence):
                emitted = fixture.completion(req)["choices"][0]["message"]
                fn = emitted["tool_calls"][0]["function"]
                self.assertEqual((fn["name"], json.loads(fn["arguments"])), (name, args))
                req["messages"].append(emitted)
                if index == 0:
                    req["messages"].append(notice)
            self.assertEqual(fixture.completion(req)["choices"][0]["finish_reason"], "stop")
            req["messages"].append(notice)
            if sequence is worker.PARENT:
                closing = fixture.completion(req)["choices"][0]["message"]
                fn = closing["tool_calls"][0]["function"]
                self.assertEqual((fn["name"], json.loads(fn["arguments"])), worker.PARENT_CLOSE)
                self.assertEqual(json.loads(fn["arguments"])["replace"][0]["state"], "done")
                req["messages"].extend([closing, notice])
            self.assertEqual(fixture.completion(req)["choices"][0]["finish_reason"], "stop")
            req["messages"][1]["tool_calls"][0]["function"]["name"] = "foreign"
            with self.assertRaises(ValueError):
                fixture.completion(req)
        with self.assertRaises(ValueError):
            fixture.completion(request("command", "task", text="A host notice arrived."))
        with self.assertRaises(CaseUnavailable):
            fixture.completion(request("read", text=worker.PROMPT_PREFIX + "task."))
        with self.assertRaises(ValueError):
            fixture.completion(dict(request("task"), model="wrong"))
        prompted = request("request_tools", text=worker.PROMPT_PREFIX + "task.")
        self.assertEqual(fixture.completion(prompted)["choices"][0]["finish_reason"], "tool_calls")


class InteractiveControls(unittest.TestCase):
    def fake(self, wrong_output=False, truncated=False, exit_mismatch=False):
        def call(name, args, status=0):
            if name == "terminal_open":
                return {"id": "pty", "running": True, "delta": {"text": "\x1b[2J\x1b[H> "}}
            if name == "command":
                return "alpha\n"
            self.assertEqual(args["id"], "pty")
            if name == "terminal_send":
                if args["input"] == "crsbr":
                    return {"id": "pty", "running": True, "delta": {"running": True, "text": ""}}
                self.cancel = args["input"] == "\x1b"
                selected = "" if self.cancel else "\x1b[2J\x1b[Hpkg/crossbar_target.go\n"
                return {"id": "pty", "delta": {"running": False, "exit_code": 130 if self.cancel else 0,
                                                "text": "other" if wrong_output else selected}}
            if name == "terminal_read":
                return {"id": "pty", "running": True, "text": "\x1b[2J\x1b[H> crsbr\r\n  1/4\r\n>  pkg/crossbar_target.go\x1b[1;8H", "truncated": truncated}
            self.assertEqual(name, "terminal_close")
            self.closed = True
            return {"id": "pty", "closed": True, "exit_code": 1 if exit_mismatch else 130 if self.cancel else 0}
        return call

    def test_selection_cancel_and_cleanup_are_independent(self):
        evidence = {}
        for cancel in [False, True]:
            extra._terminal(self.fake(), evidence, cancel=cancel)
            self.assertTrue(evidence["terminals"][-1]["closed"])
        self.assertTrue(evidence["terminals"][0]["concurrent_filter"])
        self.assertTrue(evidence["terminals"][1]["selection_matches"])
        for control in [{"wrong_output": True}, {"exit_mismatch": True}, {"truncated": True}]:
            self.closed, self.cancel = False, False
            with self.assertRaises(CaseFailed):
                extra._terminal(self.fake(**control), {}, cancel=False)
            self.assertTrue(self.closed)

    def test_composition_preserves_filenames_fields_and_failure_evidence(self):
        with tempfile.TemporaryDirectory() as path:
            fixture = extra.prepare_linked_checkout_fixture(Path(path))
            extra._prepare_examples(fixture)
            self.assertTrue((fixture.linked / "cross\nbar.c").exists())
        lines = ['SearchSource\tdemo.c\t1;"\tkind:' + kind + '\tline:1\n' for kind in ("f", "function")]
        responses = [lines[0], "demo.c\n", "demo.c:1\n", lines[1], "demo.c\n", "demo.c:1\n",
                     "<cross\nbar.c>\n<cross'bar space.c>\n", "", lines[1], "A\nA\n"]
        def source(name, args, status):
            result = responses.pop(0)
            self.assertEqual(status, 1 if not result else 0)
            return result
        evidence = {}
        extra._documented(source, evidence)
        self.assertEqual(len(evidence["examples"]), 10)
        with self.assertRaises(CaseFailed):
            extra._documented(lambda *args: "wrong", {})


class InstalledLifecycle(unittest.TestCase):
    def test_observations_reject_provider_errors_and_unknown_path(self):
        with tempfile.TemporaryDirectory() as folder:
            app = SimpleNamespace(observations={"capture_complete": True}, stop=lambda: None, streams=lambda: {})
            turn = SimpleNamespace(session_id=uid(), observations={"project_id": uid()}, workspace=Path(folder))
            provider = SequentialProviderFixture()
            import contextlib
            class Fixture:
                errors = []
                refusals = []
                def __enter__(self):
                    return provider
                def __exit__(self, *args):
                    return False
            class App:
                observations = app.observations
                stop = staticmethod(app.stop)
                streams = staticmethod(app.streams)
                def __enter__(self):
                    return self
                def __exit__(self, *args):
                    return False
            live = Fixture()
            with (patch.object(extra, "InstalledApp", return_value=App()),
                  patch.object(extra, "interactive_window", return_value=True),
                  patch.object(extra, "SequentialProviderFixture", return_value=live),
                  patch.object(extra, "open_turn", return_value=(contextlib.nullcontext(), True)),
                  patch.object(extra, "run_turn_step", return_value=(receipt("probe", ""), 1))):
                self.assertEqual(extra._call(turn, None, True, [], "command", {}), "")
            class Turn:
                observations = turn.observations
                workspace = turn.workspace
                session_id = turn.session_id
                def __enter__(self):
                    return self
                def __exit__(self, *args):
                    return False
            with (patch.object(extra, "InstalledApp", return_value=App()),
                  patch.object(extra, "interactive_window", return_value=True),
                  patch.object(extra, "SequentialProviderFixture", return_value=live),
                  patch.object(extra, "open_turn", return_value=(Turn(), True)),
                  patch.object(extra, "run_turn_step", return_value=(receipt(extra.PATH_COMMAND, f"OBSERVED_PATH={folder}\n"), 1)) as step,
                  patch.object(extra, "_terminal") as terminal):
                self.assertEqual(extra.observe({}, extra.CASE_PTY)[0], "passed")
                self.assertEqual(terminal.call_count, 2)
                live.errors.append("bad")
                status, evidence, _ = extra.observe({}, extra.CASE_PTY)
                self.assertEqual((status, evidence["provider_errors"]), ("failed", ["bad"]))
                self.assertNotIn("delegation_refusals", evidence)
                live.errors.clear()
                step.return_value = (receipt(extra.PATH_COMMAND, ""), 1)
                status, evidence, _ = extra.observe({}, extra.CASE_PTY)
                self.assertEqual(status, "failed")
                self.assertEqual((evidence["error_type"], evidence["error"]),
                                 ("CaseFailed", "external command search dependency present or PATH unknown"))
                step.return_value = ({}, 1)
                self.assertEqual(extra.observe({}, extra.CASE_PTY)[0], "failed")

"""Bind each credential decision to the right command, recipient and destination observations."""
import base64
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from linux_release.installed_cases.git_credentials import fixture, review
from linux_release.installed_cases.records import CaseFailed


class CredentialReviewTests(unittest.TestCase):
    def test_challenge_invalid_and_valid_credentials_counted_without_values(self):
        with tempfile.TemporaryDirectory() as directory:
            bare = Path(directory)
            (bare / "info").mkdir()
            (bare / "info/refs").write_text("refs")
            (bare / "HEAD").write_text("head")
            with fixture.CredentialRemote(bare, protected=True) as remote:
                url = remote.url + "/info/refs"
                for headers in [{}, {"Authorization": "Basic invalid"}]:
                    with self.assertRaises(HTTPError) as response:
                        urlopen(Request(url, headers=headers), timeout=5)
                    self.assertEqual(response.exception.code, 401)
                    response.exception.close()
                value = base64.b64encode(("fixture:" + remote.token).encode()).decode()
                with urlopen(Request(url, headers={"Authorization": "Basic " + value}), timeout=5) as response:
                    self.assertEqual(response.read(), b"refs")
                self.assertEqual(remote.counts(), {"requests": 3, "challenges": 2, "authorization_received": 2, "authorized": 1})
                with self.assertRaises(HTTPError) as response:
                    urlopen(remote.origin + "/unrelated", timeout=5)
                self.assertEqual(response.exception.code, 404)
                response.exception.close()

    def test_remote_scope_and_control_are_distinct(self):
        remote = SimpleNamespace(origin="http://127.0.0.1:43211", port=43211)
        cmd = "git ls-remote " + remote.origin + "/repo.git refs/heads/main"
        secret = ("check", "call", "secret", remote.origin, '["Saved Git credential"]', None, None)
        loop = ("check", "call", "loopback_connect", None, None, cmd, "[43211]")
        with mock.patch.object(review, "DesktopUI") as ui:
            for row, action, button in ((secret, "decline", "No"), (secret, "allow", "Send for this chat"),
                                        (loop, "decline", "Allow for this chat")):
                self.assertEqual(review.choose_review(None, row, remote, cmd, action)["action"], button)
                ui.return_value.__enter__.return_value.click.assert_called_with(button)
            for row in [(*secret[:3], "http://wrong", *secret[4:]), (*secret[:4], "[]", None, None),
                        (*loop[:-1], "[1234]"), (*loop[:-2], "other command", loop[-1])]:
                with self.assertRaises(CaseFailed):
                    review.choose_review(None, row, remote, cmd, "decline")

    def test_durable_command_witness_binds_only_settled_child_and_output(self):
        from contextlib import nullcontext
        import sqlite3
        ref = "b" * 40
        with sqlite3.connect(":memory:") as cn:
            cn.executescript("""
                CREATE TABLE invocation_receipts(id,session_id,tool_call_id,tool_name,failure_code);
                CREATE TABLE invocation_programs(id,parent_receipt_id,state,status_code,stop_code,settled_at);
                CREATE TABLE invocation_program_executions(program_id,stop_code,host_stop_code);
                CREATE TABLE invocation_program_outputs(program_id,stream,preview);
                INSERT INTO invocation_receipts VALUES("r","session","call_A","command","");
                INSERT INTO invocation_programs VALUES("p","r","rejected",2,"","settled");
                INSERT INTO invocation_program_executions VALUES("p","","OUTBOUND_SECRET_DENIED");
            """)
            cn.execute("INSERT INTO invocation_program_outputs VALUES('p','stdout',?)", (ref + "\trefs/heads/main\n",))
            turn = SimpleNamespace(app=None, session_id="session")
            with mock.patch.object(review, "_database", return_value=nullcontext(cn)):
                self.assertEqual(review.program_receipt(turn, "call_A", ref), dict(
                    state="rejected", status=2, stop_code="", failure_code="", child_denied=True, ref_in_stdout=True))
                self.assertFalse(review.program_receipt(turn, "call_A", "wrong")["ref_in_stdout"])
                with self.assertRaises(CaseFailed):
                    review.program_receipt(turn, "call_unrelated", ref)
                cn.execute("UPDATE invocation_programs SET settled_at=NULL")
                with self.assertRaises(CaseFailed):
                    review.program_receipt(turn, "call_A", ref)

    def test_failure_receipt_retains_only_typed_counts_and_known_diagnostics(self):
        result = {"message_id": "m", "outcome": "completed", "codes": [],
                  "content": json.dumps({"status": 1, "stderr": "permission denied; synthetic-private-value"})}
        facts = review.command_facts(result)
        self.assertEqual(facts["status"], 1)
        self.assertEqual(facts["diagnostics"], ["permission denied"])
        self.assertNotIn("synthetic-private-value", json.dumps(facts))
        result["content"] = "another-private-value"
        self.assertNotIn("another-private-value", json.dumps(review.command_facts(result)))

    def test_operation_must_match_the_exact_ref_and_refusal(self):
        ref = "a" * 40
        denied = {"codes": [], "outcome": "rejected",
                  "content": json.dumps({"status": 2, "refusal": {"code": "OUTBOUND_SECRET_DENIED"}})}
        clean = {"codes": [], "outcome": "completed",
                 "content": json.dumps({"status": 0, "stdout": ref + "\trefs/heads/main\n"})}
        denied["program"] = dict(state="rejected", status=2, stop_code="OUTBOUND_SECRET_DENIED",
                                 failure_code="", child_denied=False, ref_in_stdout=False)
        clean["program"] = dict(state="completed", status=0, stop_code="", failure_code="", child_denied=False,
                                ref_in_stdout=False)
        clean["content"] = "[file#1]\n" + clean["content"] + "\nHost guidance"
        counts = dict(requests=1, challenges=1, authorization_received=0, authorized=0)
        review.verify_result(denied, ref, "decline", counts)
        review.verify_result(clean, ref, "clean", counts)
        allowed = dict(requests=2, challenges=1, authorization_received=1, authorized=1)
        review.verify_result(clean, ref, "allow", allowed)
        for row, sha, decision, observed in [
                (clean, ref, "decline", counts), (denied, ref, "decline", allowed),
                (clean, "b" * 40, "clean", counts), (clean, ref, "allow", counts),
                (clean, ref, "clean", {**counts, "requests": 0}), (clean, ref, "clean", allowed)]:
            with self.assertRaises(CaseFailed):
                review.verify_result(row, sha, decision, observed)

    def test_three_submissions_complete_after_host_reassigns_each_wire_identity(self):
        provider = review.CommandProvider([{"name": "command", "arguments": {}}])
        messages = []
        seen = set()
        for index, decision in enumerate(("decline", "clean", "allow")):
            remote = SimpleNamespace(url=f"http://127.0.0.1:{55000+index}/repo.git", port=55000+index)
            provider.select(remote)
            messages.append({"role": "user", "content": decision})
            request = {"model": "installed-qualification", "messages": messages, "tools": [
                {"type": "function", "function": {"name": "command"}}]}
            emitted = provider.completion(request)["choices"][0]["message"]
            self.assertEqual(len(emitted["tool_calls"]), 1)
            outbound = emitted["tool_calls"][0]["id"]
            self.assertNotIn(outbound, seen)
            seen.add(outbound)
            self.assertEqual(json.loads(emitted["tool_calls"][0]["function"]["arguments"]),
                             provider.calls[0]["arguments"])
            host_id = f"call_{index:08x}"
            emitted["tool_calls"][0]["id"] = host_id
            messages.extend([emitted, {"role": "tool", "tool_call_id": host_id, "content": decision}])
            settled = provider.completion(request)["choices"][0]
            self.assertEqual(settled["finish_reason"], "stop")
            self.assertNotIn("tool_calls", settled["message"])
            messages.append(settled["message"])

    def test_host_call_lookup_checks_exact_args_and_session(self):
        import sqlite3
        from contextlib import nullcontext
        from linux_release.installed_cases import profile_observer
        session = "fedcba98-7654-4321-8765-432109abcdef"
        args = {"command": "git ls-remote http://127.0.0.1:12345/repo.git refs/heads/main"}
        cn = sqlite3.connect(":memory:")
        self.addCleanup(cn.close)
        cn.execute("CREATE TABLE messages (session_id TEXT, role TEXT, tool_calls_json TEXT, tool_result_json TEXT)")
        for identity, overrides in [
                ("call_right", {}), ("call_wrong", {"args": {"command": "other"}}),
                ("call_truncated", {"args_truncated": True}), ("call_bad", {"args_malformed": True})]:
            call = {"id": identity, "wire_id": "qualification-0", "name": "command", "args": args, **overrides}
            cn.execute("INSERT INTO messages VALUES (?, 'assistant', ?, NULL)", (session, json.dumps([call])))
        settled = {"tool_call_id": "call_settled", "tool": "command", "tool_args": args}
        cn.execute("INSERT INTO messages VALUES (?, 'tool', NULL, ?)", (session, json.dumps(settled)))
        with mock.patch.object(profile_observer, "_database", return_value=nullcontext(cn)):
            self.assertEqual(profile_observer.fixture_call_ids(None, session, "command", args), {"call_right", "call_settled"})

    def test_scoped_git_helper_keeps_the_token_off_disk_and_cleans_up_after_failure(self):
        remote = SimpleNamespace(origin="http://127.0.0.1:54321", port=54321, token="only-for-this-test")
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory)
            with mock.patch.object(fixture.subprocess, "run", return_value=SimpleNamespace(returncode=0)) as invoked:
                with self.assertRaisesRegex(RuntimeError, "interrupted"):
                    with fixture.saved_credential(home, remote):
                        config = home / ".gitconfig"
                        self.assertEqual(config.stat().st_mode & 0o777, 0o600)
                        self.assertIn(remote.origin, config.read_text())
                        self.assertNotIn(remote.token, config.read_text())
                        self.assertIn("credential-cache", config.read_text())
                        raise RuntimeError("interrupted")
                saving, cleanup = invoked.call_args_list
                self.assertEqual(saving.args[0][-1], "store")
                self.assertIn(b"password=only-for-this-test", saving.kwargs["input"])
                self.assertEqual(cleanup.args[0][-1], "exit")
                self.assertEqual(list(home.iterdir()), [])
                config.write_text("preserve")
                with self.assertRaises(CaseFailed):
                    with fixture.saved_credential(home, remote):
                        self.fail("existing config was replaced")
                self.assertEqual(config.read_text(), "preserve")

    def test_loopback_authority_uses_the_typed_subject_ports_and_command(self):
        from contextlib import nullcontext
        import sqlite3
        with sqlite3.connect(":memory:") as cn:
            cn.execute("CREATE TABLE checkpoints(id,session_id,status,kind,tool_name,payload_json,args_json)")
            details = {"connect": True, "listen": False, "port": 54321}
            target = {"kind": "local_port", "details": details}
            plan = {"subject": {"kind": "local_port", "targets": [target]},
                    "presentation": {"tool": "command", "command": "fixture command"}}
            payload = {"tool_call_id": "call_A", "approval_plan": plan}
            cn.execute("INSERT INTO checkpoints VALUES('cp','session','pending','tool_approval','loopback_connect',?,?)",
                       (json.dumps(payload), json.dumps({"connect_ports": [54321]})))
            with mock.patch.object(review, "_database", return_value=nullcontext(cn)):
                turn = SimpleNamespace(app=None, session_id="session")
                row = review.pending_review(turn, "call_A")
                self.assertEqual(row, ("cp", "call_A", "loopback_connect", None, None, "fixture command", "[54321]"))
                with self.assertRaises(CaseFailed):
                    review.pending_review(turn, "call_B")
                for targets in ([], [target, target], [dict(target, kind="action")],
                                [dict(target, details=dict(details, listen=True))],
                                [dict(target, details=dict(details, connect=False))],
                                [dict(target, details=dict(details, any_port=True))],
                                [dict(target, details=dict(details, port="54321"))]):
                    with self.subTest(targets=targets):
                        plan["subject"]["targets"] = targets
                        cn.execute("UPDATE checkpoints SET payload_json=?", (json.dumps(payload),))
                        with self.assertRaises(CaseFailed):
                            review.pending_review(turn, "call_A")

    def test_review_is_scoped_to_the_matching_pending_command(self):
        from contextlib import nullcontext
        cn = mock.Mock()
        cursor = cn.execute.return_value
        turn = SimpleNamespace(app=None, session_id="session")
        with mock.patch.object(review, "_database", return_value=nullcontext(cn)):
            cursor.fetchall.return_value = []
            self.assertIsNone(review.pending_review(turn, "call_expected"))
            correct = ("checkpoint", "call_expected", "secret", "origin", "names", "command", "ports")
            cursor.fetchall.return_value = [correct]
            self.assertEqual(review.pending_review(turn, "call_expected"), correct)
            with self.assertRaises(CaseFailed):
                review.pending_review(turn, "call_other")
            cursor.fetchall.return_value = [correct, correct]
            with self.assertRaises(CaseFailed):
                review.pending_review(turn, "call_expected")

    def test_credential_review_and_terminal_result_share_one_host_identity(self):
        from contextlib import ExitStack, nullcontext
        ref = "b" * 40
        remote = SimpleNamespace(url="http://127.0.0.1:1234/repo.git", origin="http://127.0.0.1:1234",
                                 port=1234, counts=lambda: dict(authorization_received=0, authorized=0, challenges=1))
        turn = mock.Mock(session_id="session", observations={"project_id": "project"})
        turn.app.request.return_value = {"status": 200}
        provider = review.CommandProvider([{"name": "command", "arguments": {}}])
        host_id = "call_host"
        result = dict(tool_call_id=host_id, message_id="msg", codes=["OUTBOUND_SECRET_DENIED"], outcome="rejected",
                      content=json.dumps({"status": 2, "refusal": {"code": "OUTBOUND_SECRET_DENIED"}}))
        cn = mock.Mock()
        cn.execute.return_value.fetchone.side_effect = [("approved", "human"), ("rejected", "human")]
        loop = ("network-card", host_id, "loopback_connect", None, None,
                "git ls-remote " + remote.url + " refs/heads/main", "[1234]")
        secret = ("secret-card", host_id, "secret", remote.origin, '["Saved Git credential"]', None, None)
        with ExitStack() as stack:
            calls = stack.enter_context(mock.patch.object(review, "fixture_call_ids",
                side_effect=[set(), set(), {host_id}, {host_id}]))
            stack.enter_context(mock.patch.object(review, "invocations", side_effect=[[], [result]]))
            stack.enter_context(mock.patch.object(review, "pending_review", side_effect=[loop, secret]))
            ui = stack.enter_context(mock.patch.object(review, "DesktopUI"))
            stack.enter_context(mock.patch.object(review, "_database", return_value=nullcontext(cn)))
            program = dict(state="rejected", status=2, stop_code="OUTBOUND_SECRET_DENIED", failure_code="",
                           child_denied=False, ref_in_stdout=False)
            stack.enter_context(mock.patch.object(review, "program_receipt", return_value=program))
            stack.enter_context(mock.patch.object(review, "_wait_session_idle", return_value=(True, "idle")))
            stack.enter_context(mock.patch.object(review.time, "sleep"))
            output = review.operation(turn, provider, remote, "decline", ref)
        self.assertEqual(output["tool_call_id"], host_id)
        self.assertEqual(output["message_id"], "msg")
        self.assertEqual(ui.return_value.__enter__.return_value.click.call_args_list,
                         [mock.call("Allow for this chat"), mock.call("No")])
        self.assertEqual(calls.call_args.args[-1]["capability_request"], {"loopback_connect": {"ports": [1234]}})

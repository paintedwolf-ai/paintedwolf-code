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

from linux_release.installed_cases import git_credential_fixture as fixture, git_credential_review as review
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
                self.assertEqual(remote.counts(), {"challenges": 2, "authorization_received": 2, "authorized": 1})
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

    def test_operation_must_match_the_exact_ref_and_refusal(self):
        ref = "a" * 40
        denied = {"codes": [], "outcome": "rejected",
                  "content": json.dumps({"status": 2, "refusal": {"code": "OUTBOUND_SECRET_DENIED"}})}
        clean = {"codes": [], "outcome": "completed",
                 "content": json.dumps({"status": 0, "stdout": ref + "\trefs/heads/main\n"})}
        counts = dict(challenges=1, authorization_received=0, authorized=0)
        review.verify_result(denied, ref, "decline", counts)
        review.verify_result(clean, ref, "clean", counts)
        allowed = dict(challenges=1, authorization_received=1, authorized=1)
        review.verify_result(clean, ref, "allow", allowed)
        for row, sha, decision, observed in [
                (clean, ref, "decline", counts), (denied, ref, "decline", allowed),
                (clean, "b" * 40, "clean", counts), (clean, ref, "allow", counts),
                (clean, ref, "clean", allowed)]:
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
        cn.execute("CREATE TABLE messages (session_id TEXT, role TEXT, tool_calls_json TEXT)")
        for identity, overrides in [
                ("call_right", {}), ("call_wrong", {"args": {"command": "other"}}),
                ("call_truncated", {"args_truncated": True}), ("call_bad", {"args_malformed": True})]:
            call = {"id": identity, "wire_id": "qualification-0", "name": "command", "args": args, **overrides}
            cn.execute("INSERT INTO messages VALUES (?, 'assistant', ?)", (session, json.dumps([call])))
        with mock.patch.object(profile_observer, "_database", return_value=nullcontext(cn)):
            self.assertEqual(profile_observer.fixture_call_ids(None, session, "command", args), {"call_right"})

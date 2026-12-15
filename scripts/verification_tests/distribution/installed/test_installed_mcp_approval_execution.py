"""Exercise real local MCP negotiation and independently witnessed protected approval."""
from contextlib import nullcontext
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from linux_release.installed_cases import mcp_fixture as case
from linux_release.installed_cases.mcp_fixture import server
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class ServerTests(unittest.TestCase):
    def setUp(self):
        self.fixture = self.enterContext(server.Fixture())

    def rpc(self, method, params=None):
        packet = {"jsonrpc":"2.0","id":1,"method":method,"params":params or {}}
        with urlopen(Request(self.fixture.origin + "/mcp", json.dumps(packet).encode()), timeout=2) as res:
            data = res.read()
            return json.loads(data) if data else None

    def test_discovery_initialize_list_call_and_public_read(self):
        self.assertEqual(self.rpc("server/discover")["result"]["supportedVersions"], ["2025-11-25"])
        self.assertEqual(self.rpc("initialize", {"protocolVersion":"2025-11-25"})["result"]["capabilities"],{"tools":{}})
        self.assertIsNone(self.rpc("notifications/initialized"))
        self.assertEqual(self.rpc("tools/list")["result"]["tools"], [server.DEFINITION])
        self.assertEqual(self.rpc("tools/call", {"name":"read_sample","arguments":server.ARGS})
                         ["result"]["content"][0]["text"], self.fixture.mcp_marker)
        self.assertEqual(self.rpc("ping")["result"], {})
        self.assertEqual(self.rpc("tools/call", {"name":"read_sample","arguments":{}})["error"]["code"], -32601)
        with tempfile.TemporaryDirectory() as directory:
            bare = Path(directory)
            (bare/"info").mkdir()
            refs = b"a" * 40 + b"\trefs/heads/main\n"
            (bare/"info/refs").write_bytes(refs)
            (bare/"HEAD").write_bytes(b"ref: refs/heads/main\n")
            self.fixture.serve_repository(bare)
            with urlopen(self.fixture.origin + "/repo.git/info/refs?service=git-upload-pack",timeout=2) as response:
                self.assertEqual(response.read(), refs)
            self.assertIn("public-refs", self.fixture.events)
            (bare/"info/refs").write_bytes(b"short\trefs/heads/main\n")
            with self.assertRaises(ValueError):
                self.fixture.serve_repository(bare)

    def test_invalid_requests_and_credentials_are_refused(self):
        for path, data, headers, code in [("/mcp",b"not json",{},400),("/other",b"{}",{},403),
                ("/mcp",b"{}",{"Authorization":"test"},403),("/public",None,{"Cookie":"test"},403),
                ("/mcp",None,{},405),("/missing",None,{},404)]:
            with self.subTest(path=path, code=code), self.assertRaises(HTTPError) as raised:
                urlopen(Request(self.fixture.origin+path, data, headers), timeout=2)
            self.assertEqual(raised.exception.code,code)
        self.assertEqual(self.fixture.events,["credential-refused","credential-refused"])
        with self.assertRaises(ValueError):
            self.fixture.rpc({"method":"bad"})
        with self.assertRaises(ValueError):
            self.fixture.rpc({"jsonrpc":"2.0","method":"initialize","params":{"protocolVersion":"invalid"}})
        self.fixture.events = ["ping"] * 96
        with self.assertRaises(ValueError):
            self.fixture.record("ping")

    def test_device_config_is_owned_and_preserves_existing_settings(self):
        with tempfile.TemporaryDirectory() as directory:
            home = Path(directory).resolve()
            config = home/".config/paintedwolf/mcp.yaml"
            with patch.object(Path,"home",return_value=home):
                with server.device_provider(self.fixture):
                    declaration = json.loads(config.read_text())["providers"]
                    self.assertEqual(declaration, [{"id":"qualification","enabled":True,
                                                    "url":self.fixture.origin+"/mcp","tool_loading":"always"}])
                    self.assertEqual(config.stat().st_mode & 0o777,0o600)
                self.assertFalse(config.exists())
                config.write_text("existing")
                with self.assertRaises(CaseUnavailable), server.device_provider(self.fixture):
                    self.fail("occupied device configuration was admitted")
                self.assertEqual(config.read_text(),"existing")


class OperationTests(unittest.TestCase):
    def exercise(self, name, outcome="completed", credential=False, pending_id="fixture-call"):
        turn = MagicMock()
        fixture = SimpleNamespace(ref="a"*40,mcp_marker="mcp marker",events=[])
        provider = SimpleNamespace(calls=[])
        args = {"command":"curl public"} if name=="command" else server.ARGS
        marker = fixture.mcp_marker
        row = {"message_id":"result","tool_call_id":"fixture-call","outcome":outcome,"content":marker}
        ident = {"fixture-call"}
        db = MagicMock()
        db.execute.return_value.fetchone.return_value = ("approved", "system" if credential else "human")
        pending = ("checkpoint",pending_id,"loopback_connect")
        reads = [[],[row]] if name == "command" else [[row]]
        with patch.object(case,"fixture_call_ids",side_effect=[set()] + [ident]*len(reads)), \
                patch.object(case,"invocations",side_effect=reads), patch.object(case,"_database",return_value=nullcontext(db)), \
                patch.object(case,"program_receipt",return_value={"state":"completed","status":0,"ref_in_stdout":True}), \
                patch.object(case,"pending_review",return_value=pending), patch.object(case.time,"sleep"), \
                patch.object(case,"choose_review",return_value={"id":"checkpoint"}), \
                patch.object(case,"_wait_session_idle",return_value=(True,"idle")):
            return case.settled_operation(turn,provider,fixture,name,args,{})

    def test_installed_exact_matching_result_and_human_resolution(self):
        self.assertTrue(self.exercise(server.TOOL))
        self.assertTrue(self.exercise("command"))
        self.assertFalse(self.exercise(server.TOOL,outcome="rejected"))
        self.assertFalse(self.exercise("command",credential=True))
        with self.assertRaises(CaseFailed):
            self.exercise("command",pending_id="another-id")

    def test_incomplete_case_records_both_independent_dispositions(self):
        app = MagicMock()
        app.observations = {"capture_complete":True}
        app.request.return_value = {"status":200}
        fixture = MagicMock()
        fixture.events = ["initialize","tools/list","tools/call","public-refs"]
        fixture.port, fixture.origin = 12345, "http://127.0.0.1:12345"
        provider = SimpleNamespace(errors=[])
        for statuses, expect in [([True,True],"passed"),([CaseUnavailable("pending"),True],"unverified"),
                                  ([CaseFailed("incorrect result"),True],"failed")]:
            with self.subTest(expect=expect), patch.object(case,"require_owned_guest"), \
                    patch.object(case,"InstalledApp",return_value=app), patch.object(case,"Fixture",return_value=nullcontext(fixture)), \
                    patch.object(case,"_installed_git_binary",return_value=("git","root")), \
                    patch.object(case,"_seed_bare_repo",return_value=("bare","canary")), \
                    patch.object(case,"device_provider",return_value=nullcontext()), \
                    patch.object(case.ProviderFixture,"gui",return_value=nullcontext(provider)), \
                    patch.object(case,"interactive_window",return_value={"visible":True}), patch.object(case,"GuiToolTurn"), \
                    patch.object(case,"settled_operation",side_effect=statuses):
                result, facts, _ = case.qualify({})
                self.assertEqual(result,expect)
                self.assertTrue(facts["sub_assertions"]["tool_approval_prompt_observed"])

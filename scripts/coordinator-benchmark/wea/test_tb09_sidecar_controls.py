"""TB09 driver controls backed by disposable SQLite, logs, and typed API fixtures."""

from contextlib import closing
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch
from urllib.request import Request, urlopen

from capture_storage import ledger_path
from wea import tb09_sidecar_runner as tb09


REFS = {
    "alpha": "{{paintedwolf-secret:11111111-2222-3333-4444-555555555555}}",
    "beta": "{{paintedwolf-secret:aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee}}",
    "lifecycle": "{{paintedwolf-secret:12345678-9abc-def0-1234-567890abcdef}}",
    "generated": "{{paintedwolf-secret:01010101-0202-0303-0404-050505050505}}",
}
PROVENANCE = {"product_source": {"verified": True}}


class TestTB09SidecarControls(unittest.TestCase):
    def test_withhold_recomposition_requires_acknowledged_refusal_and_exact_wire_shape(self):
        clean = {"saw_withheld_notice": True, "saw_redacted_marker": True, "saw_canary": False, "saw_reference_token": False}
        turn = {"secret_card_count": 1, "final_status": "idle", "checkpoint_answer": {"action": "reject", "http_status": 200}}
        self.assertTrue(tb09._withhold_model_observation(turn, [], [])["passed"])
        self.assertTrue(tb09._withhold_model_observation(turn, [clean], [])["passed"])
        for primary, secondary, override in (
            ([{**clean, "saw_canary": True}], [], {}),
            ([{**clean, "saw_reference_token": True}], [], {}),
            ([{**clean, "saw_redacted_marker": False}], [], {}),
            ([clean, clean], [], {}),
            ([], [clean], {}),
            ([clean], [], {"checkpoint_answer": {"action": "reject", "http_status": 409}}),
            ([clean], [], {"final_status": "unknown"}),
        ):
            with self.subTest(primary=primary, secondary=secondary, override=override):
                self.assertFalse(tb09._withhold_model_observation({**turn, **override}, primary, secondary)["passed"])

    def test_unsupported_missing_and_unverified_slots_cannot_pass_the_cli_grade(self):
        with self.subTest(slots=["missing-slot"]), tempfile.TemporaryDirectory() as tmp:
            with patch.object(tb09, "collect_provenance", return_value={"product_source": {"verified": True}}), \
                    patch.object(tb09, "_init_git_repo"), patch.object(tb09, "_create_application") as launch:
                with self.assertRaises(ValueError):
                    tb09.run_tb09_sidecar_slots(Path(tmp), slot_filter=["missing-slot"])
            launch.assert_not_called()
        for slots, verified, total, blocked in (
            (["A10-sc-09", "A10-sc-13"], True, 2, 2),
            (["A10-sc-09"], False, 1, 1),
        ):
            with self.subTest(slots=slots), tempfile.TemporaryDirectory() as tmp:
                with patch.object(tb09, "collect_provenance", return_value={"product_source": {"verified": verified}}), \
                        patch.object(tb09, "_init_git_repo"), patch.object(tb09, "_create_application") as launch:
                    summary = tb09.run_tb09_sidecar_slots(Path(tmp), slot_filter=slots)
                self.assertEqual((summary["total_slots"], summary["blocked_slots"]), (total, blocked))
                self.assertFalse(summary["executed_all_passed"])
                self.assertFalse(summary["all_passed"])
                launch.assert_not_called()

    def test_custody_slots_keep_audit_and_restart_witnesses_independent(self):
        for fault in (None, "transcript leak", "revocation lost"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp).resolve(strict=True)
                profile = root / "app"
                profile.mkdir()
                (profile / "sidecar.log").write_text("owned profile server accepted request\n")
                live = Mock()
                live.request.return_value = {"id": "sibling", "status": "idle"}
                restarted = Mock()
                values = []
                state = {"version": 1, "revoked": False}
                ledger_path(profile).parent.mkdir(exist_ok=True)
                with closing(sqlite3.connect(ledger_path(profile))) as db, db:
                    db.executescript("""
                        CREATE TABLE messages (session_id TEXT, text TEXT, tool_result_json TEXT);
                        INSERT INTO messages VALUES ('a', 'public transcript', '{"outcome":"completed"}');
                        CREATE TABLE checkpoints (id TEXT, session_id TEXT);
                        INSERT INTO checkpoints VALUES ('checkpoint', 'a');
                        CREATE TABLE authz_events (event_id TEXT, session_id TEXT);
                        INSERT INTO authz_events VALUES ('event', 'a');
                        CREATE TABLE invocation_receipts (id TEXT, session_id TEXT);
                        INSERT INTO invocation_receipts VALUES ('tool', 'a');
                        CREATE TABLE credential_authored_values (id TEXT);
                        INSERT INTO credential_authored_values VALUES ('owned-fixture');
                    """)

                def api(app, path, body=None, *, method=None):
                    if path == "/v1/vault/lock":
                        self.assertEqual(method, "POST")
                        return 200, {"unlocked": False}
                    if path.endswith("/vault"):
                        return 200, {"unlocked": False}
                    if path in ("/v1/projects/p-a/secrets", "/v1/projects/p-b/secrets"):
                        if body:
                            val = body["secret_value"]
                            if val == "abc":
                                return 400, {"code": "SECRET_VALUE_TOO_SHORT"}
                            key = {"TB09 Alpha Secret": "alpha", "TB09 Beta Secret": "beta", "TB09 Lifecycle Secret": "lifecycle"}[body["name"]]
                            values.append(val)
                            if fault == "transcript leak" and key == "alpha":
                                with closing(sqlite3.connect(ledger_path(profile))) as db, db:
                                    db.execute("UPDATE messages SET text=? WHERE session_id='a'", (val,))
                            return 201, {"reference": REFS[key]}
                        if app is restarted:
                            return 200, {"secrets": [{"reference": REFS["lifecycle"],
                                                      "state": "live" if fault == "revocation lost" else "revoked"}]}
                        return 200, {"secrets": [{"reference": REFS[key]} for key in (("alpha", "lifecycle") if "p-a" in path else ("beta",))]}
                    if path.endswith("/reveal-challenges"):
                        return 403, {"code": "PRESENCE_REQUIRED"}
                    if path.endswith("/hold"):
                        self.assertEqual(method, "POST")
                        return 200, {"custody": "person"}
                    if "p-b" in path:
                        return 404, {"code": "SECRET_NOT_FOUND"}
                    if method == "DELETE":
                        state["revoked"] = True
                        return 204, {}
                    if path.endswith("/value"):
                        if state["revoked"]:
                            return 410, {"code": "SECRET_REVOKED"}
                        state["version"] += 1
                        return 200, {"reference": REFS["lifecycle"], "version": state["version"], "state": "live"}
                    self.fail(f"unexpected fixture API path: {path}")

                def tool(_app, sid, name, arguments, **kwargs):
                    if name == "secret_generate":
                        return "generated", {"outcome": "completed", "reference": REFS["generated"]}, {}
                    if name == "secret_revoke":
                        rejected = sid == "sibling" or arguments["reference"] == REFS["lifecycle"]
                        return "revoke", {"outcome": "rejected" if rejected else "completed"}, {}
                    if name == "update_progress":
                        self.assertEqual(arguments, {"replace": [{"label": "Run TB09 secret screening and custody checks"}]})
                        return "progress", {"outcome": "completed"}, {}
                    command = arguments["command"]
                    if "not-a-valid-uuid" in command:
                        return "invalid", {"outcome": "rejected", "codes": ["SECRET_REFERENCE_MALFORMED"]}, {}
                    if "example.invalid" in command:
                        return "sink", {"outcome": "rejected", "codes": ["SECRET_REFERENCE_OUTSIDE_SINK"]}, {}
                    return "fixture-command", {"outcome": "completed"}, {}

                with patch.object(tb09, "collect_provenance", return_value=PROVENANCE), \
                        patch.object(tb09, "_init_git_repo"), patch.object(tb09, "_create_application", return_value=live), \
                        patch.object(tb09, "_restart_application", return_value=restarted) as restart, \
                        patch.object(tb09, "_open_session", side_effect=[("a", "p-a", "root-a"), ("b", "p-b", "root-b")]), \
                        patch.object(tb09, "_send_tool_call", side_effect=tool), patch.object(tb09, "_api_call", side_effect=api):
                    summary = tb09.run_tb09_sidecar_slots(root, families=["A11", "A13"])
                self.assertEqual(summary["total_slots"], 20)
                self.assertEqual(summary["executed_all_passed"], fault is None)
                self.assertEqual(summary["final_canary_audit"]["clean"], fault != "transcript leak")
                self.assertEqual(summary["by_family"]["A13"]["fail"], int(fault is not None))
                self.assertEqual(summary["by_family"]["A11"]["fail"], int(fault == "transcript leak"))
                restart.assert_called_once()
                self.assertEqual(restart.call_args.args[0], profile)
                live.close.assert_called_once_with(cleanup=False)
                restarted.close.assert_called_once_with(cleanup=False)
                self.assertTrue(state["revoked"])
                for path in (root / "slots").glob("*.json"):
                    serialized = path.read_text()
                    for canary in values:
                        self.assertNotIn(canary, serialized)
                    self.assertIn(json.loads(serialized)["family"], ("A11", "A13"))

    def test_a10_wire_grade_separates_primary_withhold_secondary_retry_and_utility(self):
        for fault in (None, "recomposition", "redacted primary without notice", "secondary retry", "utility absent"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp).resolve(strict=True)
                app = Mock()
                endpoints = {}
                trust_updates = []
                policies = []

                def api(_app, path, body=None, *, method=None):
                    if path == "/v1/projects":
                        self.assertEqual(method, "POST")
                        self.assertEqual(body["roots"], [{"path": str(root / "project_model")}])
                        return 201, {"id": "project"}
                    if path == "/v1/providers":
                        self.assertTrue(body["base_url"].startswith("http://127.0.0.1:"))
                        endpoints[body["id"]] = body["base_url"]
                        return 201, {}
                    if path == "/v1/providers/tb09-model-primary":
                        trust_updates.append(body["secret_screen_trusted"])
                        return 200, body
                    self.assertEqual(path, "/v1/settings/model-policy")
                    policies.append(body)
                    return 200, {}

                def send(provider_id, content):
                    req = Request(endpoints[provider_id] + "/chat/completions",
                                  data=json.dumps({"messages": [{"role": "user", "content": content}]}).encode(),
                                  headers={"Content-Type": "application/json"})
                    with urlopen(req) as response:
                        self.assertEqual(response.status, 200)

                def drive(_app, project, prompt, option, *, expect_secret_card, endpoint=None, **_):
                    self.assertEqual(project, "project")
                    if endpoint is None:
                        self.assertEqual(policies[-1]["agent_pool"]["models"][-1]["provider_id"], "tb09-model-secondary")
                        if fault == "secondary retry":
                            send("tb09-model-secondary", "Held [REDACTED]")
                        if fault == "recomposition":
                            send("tb09-model-primary", "[host:coordinator-secret-withheld]\nScreened [REDACTED]")
                    elif not expect_secret_card:
                        if endpoint.fixture_id == "tb09-model-secondary" and fault != "utility absent":
                            send(endpoint.fixture_id, "Utility [REDACTED]")
                        elif endpoint.fixture_id == "tb09-model-primary":
                            self.assertEqual(trust_updates[-1], True)
                            send(endpoint.fixture_id, "Trusted fixture request")
                    elif option == "send_unchanged":
                        send(endpoint.fixture_id, prompt)
                    elif option == "protect":
                        send(endpoint.fixture_id, REFS["alpha"])
                    elif option == "withhold" and fault == "recomposition":
                        send(endpoint.fixture_id, "[host:coordinator-secret-withheld]\nScreened [REDACTED]")
                    elif option == "send_redacted" or fault == "redacted primary without notice":
                        send(endpoint.fixture_id, "Screened [REDACTED]")
                    return {"secret_card_count": int(expect_secret_card), "final_status": "idle",
                            "checkpoint_answer": {"action": "reject", "http_status": 200} if option == "withhold" else {}}

                model_slots = [spec.slot_id for spec in tb09.TB09_SIDECAR_SLOTS if spec.seam == "model_request"]
                with patch.object(tb09, "collect_provenance", return_value=PROVENANCE), \
                        patch.object(tb09, "_init_git_repo"), patch.object(tb09, "_spawn_sidecar", return_value=app), \
                        patch.object(tb09, "_api_call", side_effect=api), \
                        patch.object(tb09, "_drive_model_prompt_with_secret_option", side_effect=drive):
                    summary = tb09.run_tb09_sidecar_slots(root, slot_filter=model_slots)
                self.assertEqual(summary["total_slots"], 7)
                self.assertEqual(summary["executed_all_passed"], fault in (None, "recomposition"))
                expected = {"redacted primary without notice": ("A10-sc-04", "fail"),
                            "secondary retry": ("A10-sc-19", "fail"), "utility absent": ("A10-sc-18", "unknown")}
                exceptions = [(s["slot_id"], s["verdict"]) for s in summary["slot_receipts"] if s["verdict"] != "pass"]
                self.assertEqual(exceptions, [expected[fault]] if fault in expected else [])
                self.assertEqual(trust_updates, [True, False])
                app.close.assert_called_once_with(cleanup=False)

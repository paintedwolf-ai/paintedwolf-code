"""Test WW08 reconnect and rendered-request verdicts with attributed fixtures."""

from contextlib import ExitStack, closing, contextmanager
import io
import json
from pathlib import Path
import sqlite3
import tempfile
import unittest
from unittest.mock import Mock, patch

from capture_storage import ledger_path
from wait_watch import suite_ww08


@contextmanager
def sidecar_fixture():
    with tempfile.TemporaryDirectory() as temporary, ExitStack() as patches:
        root = Path(temporary)
        app = Mock(process=None, url="http://127.0.0.1:1", token="fixture")
        app.request.return_value = {"id": "project-b"}
        driver = Mock()
        driver._dump_state.return_value = {"fixture": "sidecar"}

        def make_application(directory):
            directory.mkdir()
            return app

        patches.enter_context(patch.object(
            suite_ww08, "_make_wait_watch_app_factory", return_value=make_application,
        ))
        patches.enter_context(patch.object(
            suite_ww08, "create_isolated_session", return_value=("session", "project-a", "root", ""),
        ))
        patches.enter_context(patch.object(suite_ww08, "WaitWatchDriver", return_value=driver))
        yield root, app, driver


def envelope(cursor, watch, **extra):
    return {"cursor": cursor, "topic": "watch.updated", "data": {"watch_id": watch, **extra}}


class WW08ReceiptTests(unittest.TestCase):
    def test_sse_client_preserves_resume_query_and_filters_invalid_frames(self):
        frames = [
            b": heartbeat\n", b"data:\n", b"data: invalid\n", b"data: []\n",
            b'data: {"topic":"message"}\n',
            b'data: {"topic":"watch.updated","cursor":"new","data":{"watch_id":"agent"}}\n',
        ]
        client = suite_ww08.ProjectSSEClient("http://127.0.0.1:1", "test-token", "project", after="old+value")
        with patch.object(suite_ww08, "open_request", return_value=io.BytesIO(b"".join(frames))) as opened:
            client.start(timeout_s=1)
            received = client.next_watch_event(timeout_s=1)
            client.close()
        request = opened.call_args.args[0]
        self.assertTrue(request.full_url.endswith("/v1/events?project_id=project&after=old%2Bvalue"))
        self.assertEqual(request.get_header("Authorization"), "Bearer test-token")
        self.assertEqual(received, envelope("new", "agent"))
        self.assertFalse(client._thread.is_alive())

    def test_sse_start_propagates_the_connection_error(self):
        client = suite_ww08.ProjectSSEClient("http://127.0.0.1:1", "token", "project")
        with patch.object(suite_ww08, "open_request", side_effect=OSError("connection refused")):
            with self.assertRaisesRegex(RuntimeError, "connection refused"):
                client.start(timeout_s=1)
            client.close()

    def test_replayed_cursors_must_have_the_same_payload_and_canceled_watch(self):
        for defect in ("", "same-cursor-wrong-payload", "foreign-durable-cancel"):
            with self.subTest(defect=defect), sidecar_fixture() as fixture:
                root, _, driver = fixture
                driver.call_watch.return_value = "call", {}, {"watch_id": "agent", "handle": "watch-1"}
                create = envelope("create", "standing")
                agent = envelope("agent", "agent")
                mutations = [
                    envelope("rev", "standing", revision=2),
                    envelope("delivery", "agent", revision=2),
                    envelope("cancel", "agent", revision=3),
                ]
                replay = list(mutations)
                if defect == "same-cursor-wrong-payload":
                    replay[-1] = envelope("cancel", "other", revision=3)
                first, second, resumed = Mock(), Mock(), Mock()
                first.next_watch_event.side_effect = (create, agent)
                second.next_watch_event.side_effect = (create, agent, *mutations)
                resumed.next_watch_event.side_effect = replay
                result_replies = [
                    (401, {"code": "unauthorized"}),
                    (201, {"watch_id": "standing", "revision": 1}),
                    (409, {"code": "watch_revision_conflict"}),
                    (404, {"code": "watch_not_found"}),
                    (200, {"revision": 2}),
                    (200, {"delivery": "wake"}),
                    (200, {"watch": {"state": "terminal"}, "receipt": {"handle": "watch-1"}}),
                    (200, {"watches": [{"watch_id": "agent"}]}),
                    (200, {"watches": [{"watch_id": "standing"}, {"watch_id": "agent"}]}),
                    (200, {"state": "terminal", "final_receipt": {"handle": "watch-1"}}),
                ]

                def response(_url, _token, _method, _path, _body=None):
                    code, value = result_replies.pop(0)
                    if "final_receipt" in value:
                        ledger_path(root / "C28-api-sse-reconnect" / "app").parent.mkdir(exist_ok=True)
                        store = ledger_path(root / "C28-api-sse-reconnect" / "app")
                        with closing(sqlite3.connect(store)) as db:
                            db.execute("CREATE TABLE watch_registrations (watch_id TEXT, handle TEXT, state TEXT, terminal_outcome TEXT)")
                            db.executemany("INSERT INTO watch_registrations VALUES (?, ?, ?, ?)", [
                                ("standing", "standing", "enabled", ""),
                                ("other" if defect == "foreign-durable-cancel" else "agent", "watch-1", "terminal", "canceled"),
                            ])
                            db.commit()
                    return code, value

                with patch.object(suite_ww08, "ProjectSSEClient", side_effect=(first, second, resumed)) as client, \
                        patch.object(suite_ww08, "_http_json", side_effect=response):
                    result = suite_ww08.run_slot_c28(root, engine_bin=None, timeout_s=1)

                self.assertEqual(client.call_args.kwargs["after"], "agent")
                self.assertEqual(result["checks"]["sse_reconnect_cursor_parity"], defect != "same-cursor-wrong-payload")
                self.assertEqual(result["checks"]["storage_terminal_parity"], defect != "foreign-durable-cancel")
                self.assertEqual(result["status"], "failed" if defect else "passed")
                self.assertEqual(result["details"]["sse_replay"]["replayed_cursors"], ["rev", "delivery", "cancel"])
                first.close.assert_called_once()
                resumed.close.assert_called_once()
                second.close.assert_called_once()

    def test_prompt_budget_rejects_an_incomplete_burst_and_archived_read_witness(self):
        for defect in ("", "missing-registration", "read-refused", "missing-observation"):
            with self.subTest(defect=defect), sidecar_fixture() as fixture:
                root, app, driver = fixture
                registered = []

                def request(path, body=None):
                    if path == "/harness/llm/respond":
                        registered.extend(body["tool_calls"])
                    return {}

                def pending(phase):
                    tools = ["watch"]
                    if registered:
                        tools.append("watch_control")
                    registrations = registered[:-1] if defect == "missing-registration" and len(registered) == 8 else registered
                    messages = [
                        {"role": "tool", "tool_result": {
                            "outcome": "completed", "tool_call_id": call["id"],
                            "content": {"watch_id": f"watch-id-{i}", "handle": f"watch-{i}"},
                        }}
                        for i, call in enumerate(registrations, 1)
                    ]
                    if phase == "c31:eight_watches_burst_pending":
                        messages.append({"role": "system", "content":
                            "Watch observations (receipt aa):\n- watch-7 [timer/satisfied]\n"
                            + ("" if defect == "missing-observation" else "- watch-8 [timer/satisfied]")})
                    return {
                        "id": phase, "tools": tools, "messages": messages,
                        "tool_schemas": [{"name": name, "schema": {}} for name in tools],
                    }

                app.request.side_effect = request
                driver.await_pending.side_effect = pending
                driver.call_command.return_value = "read-call", {
                    "outcome": "rejected" if defect == "read-refused" else "completed",
                    "content": {"stdout": "# WW08 C31 ceilings fixture\n"},
                }, ""
                with patch.object(suite_ww08, "StorageObserver") as storage:
                    storage.return_value.snapshot.return_value = {"tables": {
                        "watch_matches": [{"watch_id": "watch-id-7"}, {"watch_id": "watch-id-8"}],
                    }}
                    result = suite_ww08.run_slot_c31_ceilings(root, engine_bin=None, timeout_s=1)
                self.assertTrue(result["checks"]["one_watch_registered"])
                self.assertEqual(result["checks"]["eight_distinct_watches_registered"], defect != "missing-registration")
                if defect != "missing-registration":
                    driver.call_command.assert_called_once_with("cat README.md", progress_label="Read the C31 fixture")
                    self.assertEqual(result["checks"]["fixture_read_completed"], defect != "read-refused")
                    self.assertEqual(result["checks"]["both_timer_observations_rendered"], defect != "missing-observation")
                    delays = {call["args"]["conditions"][0]["delay_ms"] for call in registered}
                    self.assertEqual(len(delays), 8)
                self.assertEqual(result["status"], "failed" if defect else "passed")

    def test_guidance_parity_preserves_the_actual_watch_floor_and_reports_missing_conditions(self):
        with sidecar_fixture() as fixture:
            root, _, driver = fixture
            for condition_kinds in (
                ["process_done", "timer", "file_change", "git_ref", "http_ready", "port_ready"],
                ["process_done", "timer"],
            ):
                with self.subTest(kinds=condition_kinds):
                    watch = {"name": "watch", "schema": {"properties": {
                        "standing": {}, "delivery": {"enum": ["collect", "wake"]},
                        "conditions": {"items": {"properties": {"kind": {"enum": condition_kinds}}}},
                    }}}
                    control = {"name": "watch_control", "schema": {"properties": {
                        "handle": {}, "operation": {"enum": ["inspect", "set_delivery", "cancel"]},
                    }}}
                    driver.await_pending.side_effect = (
                        {"id": "idle", "tools": ["watch"], "tool_schemas": [watch]},
                        {"tools": ["watch", "watch_control", "wait"], "tool_schemas": [watch, control],
                         "messages": [{"role": "tool", "content": json.dumps({
                             "state": "pending", "wait_condition": {"kind": "watch_match", "handles": ["watch-1"]},
                         })}]},
                    )
                    destination = root / str(len(condition_kinds))
                    result = suite_ww08.run_slot_c31_guidance_parity(destination, engine_bin=None, timeout_s=1)
                    self.assertTrue(result["checks"]["guidance_permitted_next_calls_parity"])
                    self.assertEqual(result["checks"]["live_watch_conditions_parity"], len(condition_kinds) == 6)
                    self.assertEqual(result["status"], "passed" if len(condition_kinds) == 6 else "failed")

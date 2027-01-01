"""Test WW08 reconnect and rendered-request verdicts with attributed fixtures."""

from contextlib import ExitStack, closing, contextmanager
import io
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
        patches.enter_context(patch.object(suite_ww08, "choose_watch_model"))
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

    def test_replayed_cursors_must_have_the_same_payload_and_dismissed_watch(self):
        for defect in ("", "same-cursor-wrong-payload", "foreign-durable-cancel"):
            with self.subTest(defect=defect), sidecar_fixture() as fixture:
                root, _, driver = fixture
                driver.propose_standing_watch.return_value = {"watch_id": "agent", "handle": "watch-1"}
                create = envelope("create", "standing")
                agent = envelope("agent", "agent")
                mutations = [
                    envelope("rev", "standing", revision=2),
                    envelope("delivery", "standing", revision=3),
                    envelope("cancel", "agent", revision=2),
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
                    (200, {"revision": 3}),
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
                                ("other" if defect == "foreign-durable-cancel" else "agent", "watch-1", "terminal", "dismissed"),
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

    def test_request_size_needs_eight_subscriptions_and_both_fires_told(self):
        for defect in ("", "missing-registration", "read-refused", "missing-notice"):
            with self.subTest(defect=defect), sidecar_fixture() as fixture:
                root, _, driver = fixture
                handles = [f"watch-{number}" for number in range(1, 9)]
                printed = handles[:-1] + ([""] if defect == "missing-registration" else handles[-1:])
                driver.call_subscribe.side_effect = [("call", {"outcome": "completed"}, handle) for handle in printed]
                told = handles[6:7] if defect == "missing-notice" else handles[6:]
                driver.await_pending.side_effect = lambda phase: {"id": phase, "tools": ["command"], "messages": [
                    {"role": "user", "content": f"Subscription {handle} has 1 new result."}
                    for handle in told if phase == "c31:eight_watches_burst_pending"
                ], "tool_schemas": [{"name": "command", "schema": {}}]}
                driver.call_command.return_value = "read-call", {
                    "outcome": "rejected" if defect == "read-refused" else "completed",
                    "content": {"stdout": "# WW08 C31 ceilings fixture\n"},
                }, ""
                with patch.object(suite_ww08, "StorageObserver") as storage:
                    storage.return_value.snapshot.return_value = {"tables": {
                        "watch_query_deliveries": [{"handle": handle, "offered_at": "now"} for handle in handles[6:]],
                    }}
                    result = suite_ww08.run_slot_c31_ceilings(root, engine_bin=None, timeout_s=1)
                self.assertTrue(result["checks"]["one_watch_registered"])
                self.assertEqual(result["checks"]["eight_distinct_watches_registered"], defect != "missing-registration")
                if defect != "missing-registration":
                    self.assertEqual(result["checks"]["fixture_read_completed"], defect != "read-refused")
                    self.assertEqual(result["checks"]["both_fires_told"], defect != "missing-notice")
                self.assertEqual(result["status"], "failed" if defect else "passed", result)

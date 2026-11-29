"""Exercise the transport with a fake upstream and live localhost sockets."""
from io import BytesIO
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest
import urllib.error
import urllib.request

from grounding.suites.gb09_exploration.compaction import capture_projection
from grounding.suites.gb09_exploration.fireworks_transport import admitting_transport
from grounding.suites.gb09_exploration.spend import MODEL, SpendLedger


class FireworksTransportTests(unittest.TestCase):
    def setUp(self):
        root = TemporaryDirectory()
        self.addCleanup(root.cleanup)
        self.ledger = SpendLedger(Path(root.name) / "ledger.db")
        self.sent = []
        self.stream_body = (
            b'data: {"choices": [], "usage": {"prompt_tokens": 96, '
            b'"prompt_tokens_details": {"cached_tokens": 20}, "completion_tokens": 12}}\n\n'
            b'data: [DONE]\n\n'
        )

    def upstream(self, credential, path, body):
        self.assertEqual(credential, "offline-fixture")
        self.sent.append((path, json.loads(body)))
        reply = BytesIO(self.stream_body)
        reply.headers = {"Content-Type": "text/event-stream"}
        reply.status = 200
        return reply

    def send(self, base, caller, **fields):
        body = {
            "model": MODEL, "messages": [{"role": "system", "content": caller}],
            "stream": True, "max_completion_tokens": 450, **fields,
        }
        request = urllib.request.Request(
            base + "/chat/completions", data=json.dumps(body).encode(),
            headers={"Authorization": "Bearer offline-fixture", "Content-Type": "application/json"},
        )
        return urllib.request.urlopen(request, timeout=5)

    def test_unreserved_utility_request_never_reaches_upstream(self):
        with admitting_transport(
            self.ledger, key="offline-fixture", chat="utility-without-a-chat",
            output_limit=400, upstream=self.upstream,
        ) as base:
            with self.assertRaises(urllib.error.HTTPError) as failure:
                self.send(base, "Summarize a worker briefing.")
            self.assertEqual(failure.exception.code, 403)
        self.assertEqual(self.sent, [])
        self.assertEqual(self.ledger.summary()["reserved_nano_usd"], 0)

    def test_utility_and_retry_both_reserve_using_the_wire_message(self):
        self.ledger.admit_chat("linux", "review-with-worker", "chat")
        with admitting_transport(
            self.ledger, key="offline-fixture", chat="chat", output_limit=400,
            upstream=self.upstream,
        ) as base:
            first = self.send(base, "Summarize worker results.")
            with first:
                self.assertEqual(first.read(), self.stream_body)
                first_id = first.headers["X-GB09-Reservation"]
            with self.send(base, "Retry " + ("with more encoded data " * 50)) as second:
                self.assertEqual(second.read(), self.stream_body)
                self.assertNotEqual(first_id, second.headers["X-GB09-Reservation"])
        self.assertEqual(len(self.sent), 2)
        first_wire, second_wire = [body for _, body in self.sent]
        self.assertLess(first_wire["prompt_truncate_len"], second_wire["prompt_truncate_len"])
        for body in (first_wire, second_wire):
            self.assertEqual(body["max_tokens"], 400)
            self.assertNotIn("max_completion_tokens", body)
            self.assertEqual(body["service_tier"], "default")
            self.assertTrue(body["stream_options"]["include_usage"])
        self.assertEqual(self.ledger.summary()["charged_nano_usd"], 36_000)
        self.assertEqual(self.ledger.summary()["reserved_nano_usd"], 0)

    def test_projection_shares_only_captured_tool_result_ids_with_the_admitted_client(self):
        self.ledger.admit_chat("linux", "answer-after-compaction", "chat")
        capture = self.ledger.path.parent / "wire"
        with admitting_transport(
            self.ledger, key="offline-fixture", chat="chat", output_limit=400,
            upstream=self.upstream, capture_dir=capture, projection=lambda: capture_projection(capture),
        ) as base:
            path = base + "/gb09-projection"
            with self.assertRaises(urllib.error.HTTPError) as failure:
                urllib.request.urlopen(path, timeout=5)
            self.assertEqual(failure.exception.code, 401)
            with self.send(base, "Keep the projection private.", messages=[
                {"role": "tool", "tool_call_id": "observed-call", "content": "Fixture source bytes."},
            ]) as response:
                request_id = response.headers["X-GB09-Reservation"]
                response.read()
            auth = urllib.request.Request(path, headers={"Authorization": "Bearer offline-fixture"})
            with urllib.request.urlopen(auth, timeout=5) as response:
                self.assertEqual(json.load(response), {request_id: ["observed-call"]})
        self.assertEqual(len(self.sent), 1)

    def test_missing_usage_keeps_the_conservative_reservation(self):
        self.ledger.admit_chat("darwin", "research-web", "chat")
        self.stream_body = b'data: [DONE]\n\n'
        with admitting_transport(
            self.ledger, key="offline-fixture", chat="chat", output_limit=400,
            upstream=self.upstream,
        ) as base:
            with self.send(base, "Synthesize the read sources.") as response:
                self.assertEqual(response.read(), self.stream_body)
        self.assertEqual(self.ledger.summary()["unknown_calls"], 1)
        self.assertGreater(self.ledger.summary()["reserved_nano_usd"], 0)

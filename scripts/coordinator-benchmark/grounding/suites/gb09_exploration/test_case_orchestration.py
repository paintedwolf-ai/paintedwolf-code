from contextlib import closing
from dataclasses import dataclass
import json
from pathlib import Path
import sqlite3
from tempfile import TemporaryDirectory
import unittest
from unittest.mock import patch

from . import orchestration
from .fixtures import AFTER_COMPACTION, SCENARIOS
from .spend import MODEL, PROVIDER_ID
from .synthetic import FIXTURE_KEY


BASE = "http://127.0.0.1:41231/inference/v1"


@dataclass
class Manifest:
    engine_digest: str = "fixture-engine"


class FixtureEngine:
    provider_boundary_verified = True
    trace_friction = False

    def __init__(self, store):
        self.store_db_path = store
        self.routes = []
        self.prompts = []
        self.providers = []
        self.policy = {}
        self.generation = 0
        self.unmatched_submission = False
        self.active = False

    def __enter__(self):
        self.active = True
        return self

    def __exit__(self, *_error):
        self.active = False

    def build_run_manifest(self):
        return Manifest()

    def create_project(self, workspace):
        self.workspace = workspace
        return {"id": "project"}

    def request(self, route, body=None, *, method=None):
        self.routes.append((route, body, method))
        if route == "/v1/providers" and body:
            self.providers.append(body)
        elif route == "/v1/providers":
            return {"providers": self.providers}
        elif route == "/v1/settings/model-policy":
            self.policy = body
        elif route == "/v1/settings/model-policy?effective=true":
            return self.policy
        elif route == "/v1/sessions":
            return {"id": "root"}
        elif route == "/v1/sessions/root/context":
            return {"compaction_generation": self.generation}
        elif route == "/v1/sessions/root/compact":
            self.generation += 1
            projection = {"format": 1, "messages": [{"id": "checkpoint", "compaction_checkpoint": True}]}
            with closing(sqlite3.connect(self.store_db_path)) as db, db:
                db.execute("INSERT INTO compaction_views VALUES (?, ?, ?)", ("root", self.generation, json.dumps(projection)))
            return {"accepted": True, "generation": self.generation}
        elif route not in {
            f"/v1/providers/{PROVIDER_ID}/credential", f"/v1/providers/{PROVIDER_ID}/refresh", "/harness/model-limit",
        }:
            raise AssertionError(f"Unexpected fixture route {route}")
        return {}

    def wait_session_ready(self, session, *, timeout):
        self.ready = (session, timeout)

    def send_prompt(self, session, text):
        self.prompts.append((session, text))
        return {"operation_id": f"submission-{len(self.prompts)}"}

    def wait_settled(self, session, operation, *, timeout):
        return {
            "submission_id": "other-submission" if self.unmatched_submission else operation,
            "settled": True, "submission_status": "complete",
            "sessions": [{"session_id": "worker"}, {"id": "worker"}, {}],
        }

    def capture(self):
        return {
            f"request-{index}": (["original-tool-call"] if index == 1 else [])
            for index in range(1, len(self.prompts) + 1)
        }


def make_store(path, provider=PROVIDER_ID):
    with closing(sqlite3.connect(path)) as db, db:
        db.executescript("""
            CREATE TABLE messages (
                id TEXT, session_id TEXT, role TEXT, ord INTEGER, tool_result_json TEXT,
                grounding_json TEXT, evidence_handles_json TEXT, trust_tier TEXT, content TEXT DEFAULT '',
                tool_calls_json TEXT DEFAULT '', content_parts_json TEXT DEFAULT '',
                workflow_feedback_json TEXT DEFAULT '', host_signal_id TEXT DEFAULT '', kind TEXT DEFAULT ''
            );
            CREATE TABLE worker_jobs (
                id TEXT, parent_session_id TEXT, child_session_id TEXT, leg_id TEXT,
                source_tool_call_id TEXT, created_at INTEGER
            );
            CREATE TABLE llm_calls (
                id TEXT, session_id TEXT, parent_session_id TEXT, provider_id TEXT, model TEXT, caller TEXT,
                status TEXT, prompt_tokens INTEGER, completion_tokens INTEGER, usage_source TEXT, started_at INTEGER
            );
            CREATE TABLE record_commits (tool_call_id TEXT, position INTEGER, commit_requests TEXT, commit_outcome TEXT, end_requests TEXT, end_outcome TEXT);
            CREATE TABLE compaction_views (session_id TEXT, generation INTEGER, view_json TEXT);
        """)
        rejected = json.dumps({"outcome": "rejected", "tool": "inspect_source", "tool_call_id": "original-tool-call",
                               "codes": ["missing_ref"], "tool_args": {"path": "shipping.go"}, "dispatch": "host"})
        closeout = json.dumps({"retry_count": 2, "checks": [{"status": "failed"}]})
        db.executemany("""INSERT INTO messages
            (id, session_id, role, ord, tool_result_json, grounding_json, evidence_handles_json, trust_tier)
            VALUES (?, ?, ?, ?, ?, ?, ?, ?)""", [
            ("root-tool", "root", "tool", 1, rejected, "", '["read#1"]', "repo"),
            ("closeout", "root", "assistant", 2, "", closeout, "", ""),
            ("worker-tool", "worker", "tool", 1, '{"outcome":"ok","tool":"read"}', "", "", "repo"),
            ("foreign-tool", "foreign", "tool", 1, rejected, "", "", "repo"),
        ])
        db.executemany("INSERT INTO worker_jobs VALUES (?, ?, ?, ?, ?, ?)", [
            ("owned", "root", "worker", "leg-1", "original-tool-call", 1),
            ("unowned", "root", "foreign", "leg-2", "foreign-call", 2),
        ])
        db.execute("INSERT INTO llm_calls VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", (
            "model-1", "root", "", provider, MODEL, "coordinator", "reported", 131, 12, "provider", 1,
        ))


class EngineCaseTests(unittest.TestCase):
    def setUp(self):
        temporary = TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.root = Path(temporary.name)
        self.store = self.root / "store.db"

    def run_case(self, engine, *, selector="explain-four-files", capture=None):
        scenario = next(row for row in SCENARIOS if row.selector == selector)
        result = {}
        orchestration._run_engine_case(
            scenario=scenario, sidecar=engine, workspace=self.root, base=BASE, key=FIXTURE_KEY,
            result=result, capture=capture, fixture_context_length=32000, timeout=11, retain_delivery_witness=True,
        )
        return result

    def test_typed_session_receipts_and_delivery_use_only_settled_members(self):
        make_store(self.store)
        engine = FixtureEngine(self.store)
        result = self.run_case(engine)
        self.assertFalse(engine.active)
        self.assertEqual(engine.ready, ("root", 11))
        self.assertEqual(result["provenance"], {"engine_digest": "fixture-engine"})
        self.assertEqual(result["effective_pools"]["coordinator"], {"provider_id": PROVIDER_ID, "model": MODEL})
        self.assertEqual(engine.providers[0]["models"], [{"id": MODEL, "context_length": 32000}])
        self.assertEqual(set(result["sessions"]), {"root", "worker"})
        root = result["sessions"]["root"]
        self.assertNotIn("worker_report", root)
        self.assertIn("worker_report", result["sessions"]["worker"])
        self.assertEqual(root["refusals"][0]["message_id"], "closeout")
        self.assertEqual(root["tool_refusals"][0]["codes"], ["missing_ref"])
        witness = result["delivery_witness"]
        self.assertEqual(set(witness["tools_by_session"]), {"root", "worker"})
        tool = witness["tools_by_session"]["root"][0]
        self.assertEqual((tool["call_id"], tool["handles"], tool["trust"]), ("original-tool-call", ["read#1"], "repo"))
        self.assertEqual([job["leg_id"] for job in witness["worker_jobs"]], ["leg-1"])
        self.assertEqual(result["host_model_calls"][0]["usage_source"], "provider")

    def test_model_route_and_submission_mismatch_fail_closed(self):
        make_store(self.store, provider="unexpected-provider")
        engine = FixtureEngine(self.store)
        with self.assertRaises(RuntimeError):
            self.run_case(engine)
        self.assertFalse(engine.active)

        with closing(sqlite3.connect(self.store)) as db, db:
            db.execute("UPDATE llm_calls SET provider_id = ?", (PROVIDER_ID,))
        engine = FixtureEngine(self.store)
        engine.unmatched_submission = True
        with patch.object(orchestration, "_typed_session_receipts") as take_receipts:
            with self.assertRaises(RuntimeError):
                self.run_case(engine)
            take_receipts.assert_not_called()
        self.assertFalse(engine.active)

    def test_followup_requires_a_typed_checkpoint_and_clean_projection(self):
        make_store(self.store)
        engine = FixtureEngine(self.store)
        selector = "answer-after-compaction"
        with self.assertRaises(RuntimeError):
            self.run_case(engine, selector=selector)
        self.assertEqual(engine.prompts, [])

        engine = FixtureEngine(self.store)
        result = self.run_case(engine, selector=selector, capture=engine.capture)
        self.assertEqual(engine.prompts[-1], ("root", AFTER_COMPACTION))
        self.assertEqual(len(result["turns"]), 2)
        compaction = result["compaction"]
        self.assertTrue(compaction["passed"])
        self.assertEqual(compaction["checkpoint_ids"], ["checkpoint"])
        self.assertEqual(compaction["persisted_projection"]["generation"], 1)
        self.assertEqual(compaction["explicit_route_receipts"], [{"accepted": True, "generation": 1}])
        self.assertEqual(compaction["original_tool_result_ids"], ["original-tool-call"])
        self.assertEqual(compaction["next_request_tool_result_ids"], {f"request-{len(engine.prompts)}": []})

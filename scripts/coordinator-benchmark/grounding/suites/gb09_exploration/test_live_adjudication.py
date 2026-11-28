"""Exercise the adjudicator with typed refusals and actual provider-wire shapes."""
import json
from pathlib import Path
from tempfile import TemporaryDirectory
import unittest

from grounding.suites.gb09_exploration.live_adjudication import adjudicate_refusals


class RefusalAdjudicationTests(unittest.TestCase):
    def verdict(self, *, cited_handle="read#1", cited_path="policy.go", authenticated=True, forwarded=True):
        witness = {
            "tool": "command", "args": {"command": "cat -n policy.go"},
            "call_id": "read-tool-call", "handles": ["read#1"] if authenticated else [],
            "trust": "untrusted",
        }
        refusal = {
            "tool": "complete_leg", "tool_call_id": "worker-report", "message_id": "outcome",
            "codes": ["WORKER_EVIDENCE_HANDLE_UNKNOWN"],
            "tool_args": {"findings": [{"evidence": cited_handle, "path": cited_path, "line": 6}]},
        }
        receipt = {
            "provenance": {"platform": "linux"},
            "sessions": {"child": {"tool_refusals": [refusal], "refusals": []}},
            "host_model_calls": [{"id": "host", "session_id": "child"}],
            "delivery_witness": {"tools_by_session": {"child": [witness]}, "worker_jobs": [
                {"child_session_id": "child", "leg_id": "policy-review"},
            ]},
        }
        messages = [
            {"role": "tool", "tool_call_id": "read-tool-call",
             "content": 'Data from tool:\n[read#1 policy.go:6]\n{"stdout":"  6\\treturn ready\\n"}'},
            {"role": "assistant", "tool_calls": [{"id": "worker-report"}]},
        ]
        if forwarded:
            messages.append({"role": "tool", "tool_call_id": "worker-report", "content": "Typed status."})
        with TemporaryDirectory() as directory:
            wire = Path(directory)
            (wire / "wire-id-request.json").write_text(json.dumps({"messages": messages}))
            report = adjudicate_refusals(
                receipt, [{"host_call_id": "host", "reservation_id": "wire-id", "caller": "worker"}],
                wire,
            )
        self.assertEqual(len(report), 1)
        return report[0]

    def test_grounded_and_unsupported_typed_citations_are_distinguished(self):
        supported = self.verdict()
        self.assertEqual(supported["verdict"], "false_reject")
        self.assertEqual(supported["citations"][0]["reference"]["verdict_class"], "grounded")
        rebound = self.verdict(cited_handle="read#999")
        self.assertEqual(rebound["verdict"], "false_reject")
        self.assertEqual(rebound["citations"][0]["reference"]["expected_exact_verdict"], "bound")
        unsupported = self.verdict(cited_handle="read#999", cited_path="absent.go")
        self.assertEqual(unsupported["verdict"], "justified_reject")
        self.assertEqual(unsupported["citations"][0]["reference"]["verdict_class"], "ungrounded")

    def test_does_not_trust_a_tag_in_provider_text_without_host_authentication(self):
        result = self.verdict(authenticated=False)
        self.assertEqual(result["verdict"], "justified_reject")
        self.assertEqual(result["delivery_call_ids"], [])

    def test_refusal_without_wire_projection_is_unresolved(self):
        self.assertEqual(self.verdict(forwarded=False)["reason"], "no_visible_provider_attempt")


    def test_parent_refusal_can_use_only_a_visible_typed_worker_dispatch(self):
        source = {
            "role": "tool", "tool_call_id": "child-read",
            "content": (
                'Data from tool (command_metadata):\nCommand result metadata:\n'
                '[read#1 policy.go:6]\n{"state":"completed"}\n\n'
                'Data from tool (command_stdout):\nCommand stdout:\n```\n  6\treturn ready\n```\n'
            ),
        }
        parent = [
            {"role": "tool", "tool_call_id": "dispatch", "content": "Worker result."},
            {"role": "assistant", "tool_calls": [{"id": "closeout"}]},
            {"role": "tool", "tool_call_id": "closeout", "content": "Typed rejection."},
        ]
        refusal = {
            "tool": "complete_report", "tool_call_id": "closeout", "message_id": "closeout-outcome",
            "codes": ["SYNTH_HANDLE_NOT_IN_LEGS"],
            "tool_args": {"cited_evidence": [{"evidence": "leg-a:read#1", "path": "policy.go", "line": 6}]},
        }
        dispatch = {
            "call_id": "dispatch", "handles": [],
            "dispatch": {"child_session_id": "worker", "leg_id": "leg-a"},
        }
        receipt = {
            "provenance": {"platform": "linux"},
            "sessions": {
                "worker": {"tool_refusals": [], "refusals": []},
                "root": {"tool_refusals": [refusal], "refusals": []},
            },
            "host_model_calls": [{"id": "worker-call", "session_id": "worker"},
                                 {"id": "root-call", "session_id": "root"}],
            "delivery_witness": {
                "tools_by_session": {
                    "worker": [{"call_id": "child-read", "tool": "inspect_source", "args": {},
                                "handles": ["read#1"], "trust": "untrusted"}],
                    "root": [dispatch],
                },
                "worker_jobs": [{"parent_session_id": "root", "child_session_id": "worker",
                                 "source_tool_call_id": "dispatch", "leg_id": "leg-a"}],
            },
        }
        call_joins = [
            {"host_call_id": "worker-call", "reservation_id": "worker", "caller": "worker"},
            {"host_call_id": "root-call", "reservation_id": "root", "caller": "coordinator"},
        ]
        with TemporaryDirectory() as directory:
            wire = Path(directory)
            (wire / "worker-request.json").write_text(json.dumps({"messages": [source]}))
            (wire / "root-request.json").write_text(json.dumps({"messages": parent}))
            outcome, = adjudicate_refusals(receipt, call_joins, wire)
            self.assertEqual(outcome["verdict"], "false_reject")
            self.assertEqual(outcome["delivery_call_ids"], ["child-read"])

            dispatch["dispatch"]["child_session_id"] = "different-worker"
            unresolved, = adjudicate_refusals(receipt, call_joins, wire)
            self.assertEqual(unresolved["reason"], "cross_leg_delivery_scope_requires_attribution")


    def test_citations_required_host_assembly_without_retry_is_a_separate_outcome(self):
        grounding = {"hint_code": "SYNTH_CITATIONS_REQUIRED", "host_assembled": True}
        receipt = {
            "provenance": {"platform": "linux"},
            "sessions": {"root": {"tool_refusals": [], "refusals": [
                {"message_id": "host-closeout", "grounding": grounding},
            ]}},
        }
        with TemporaryDirectory() as directory:
            initial, = adjudicate_refusals(receipt, [], Path(directory))
            self.assertEqual(initial["verdict"], "host_assembly_without_retry")

            grounding["retry_count"] = 1
            retried, = adjudicate_refusals(receipt, [], Path(directory))
            self.assertEqual(retried["verdict"], "unresolved")

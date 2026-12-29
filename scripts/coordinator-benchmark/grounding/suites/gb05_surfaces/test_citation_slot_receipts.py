from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from grounding.delivery_log import DeliveryLog, DeliveryRecord, LineRange
from grounding.friction_probe import probe_store_db

from . import full_runner, slots_citations
from .session_capture import DynamicSessionCapture


class CitationSlotReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.workspace = Path(scratch.name)
        self.context = SimpleNamespace(workspace=self.workspace, trace_friction=True)
        self.friction = probe_store_db(self.workspace / "missing.db", "root")
        self.record = DeliveryRecord(
            tool="command", arguments={"command": "cat -n service.go"}, raw_bytes=b"fixture\n",
            delivered_ranges=(LineRange(1, 2),), delivery_tags=("[read#1 service.go:1-2]",),
            line_numbered=True, printed_other_numbers=False, session_id="root", worker_leg="", round_id="turn",
            intent_window="intent", source_revision="fixture-source", handle="read#1", kind="read",
            path="service.go", url="", artifact_id="", call_id="call-1", fixture_provenance="host",
        )
        self.cited = {"handle": "read#1", "line": 2, "path": "service.go", "verdict": "traced"}

    def capture(self, grounding, *, units=0, records=(), codes=(), extra=None, pending=(), reports=()):
        return DynamicSessionCapture(
            session_id="root", raw_pending_requests=list(pending), scripted_responses=[],
            delivered_tool_messages=[], delivery_log=DeliveryLog(tuple(records)), product_records=(),
            product_closeouts=({"id": "closeout", "grounding": grounding, "content": "fixture"},),
            agent_notes=[], user_visible_messages=[], completion_reports=list(reports), typed_codes=list(codes),
            mid_turn_codes=[], d10_before=self.friction, d10_after=self.friction,
            d10_delta={"friction_units": units}, extra=extra or {},
        )

    def check_slot(self, prefix, receipt, failing=()):
        selector = next(name for name in full_runner.SIDECAR_SLOT_HANDLERS if name.startswith(prefix + "-"))
        slot = full_runner.SLOTS_BY_SELECTOR[selector]
        handler = full_runner.SIDECAR_SLOT_HANDLERS[selector]
        with patch.object(slots_citations, "_drive_dynamic_session", return_value=receipt) as drive:
            result = handler(self.context, slot, "confident")
        self.assertEqual(drive.call_args.kwargs["selector"], selector)
        self.assertEqual(result.selector, selector)
        self.assertEqual(set(result.failure_reasons), set(failing))
        self.assertEqual(result.passed, not failing)
        return result

    def test_host_assembly_is_distinct_from_an_exempt_or_explicitly_cited_closeout(self):
        anchored = {"traced": True, "cited_evidence": [self.cited]}
        normal = self.capture(anchored)
        assembled = self.capture({**anchored, "host_assembled": True})
        waived = self.capture({**anchored, "evidence_optional": True})
        self.check_slot("S01-02", assembled)
        self.check_slot("S01-02", normal, ("host_assembled",))
        self.check_slot("S01-03", normal)
        self.check_slot("S01-03", self.capture({**anchored, "retry_count": 1}), ("zero_retry",))
        s01_05_spec = full_runner.SLOTS_BY_SELECTOR["S01-05-unreadable-ledger-denies-exemption"]
        s01_05_res = slots_citations._handle_s01_05(self.context, s01_05_spec, "confident")
        self.assertFalse(s01_05_res.passed)
        self.assertEqual(s01_05_res.outcome_signature["status"], "unavailable")

    def test_host_assembly_cannot_promote_foreign_handles_or_invent_coordinates(self):
        assembled = {"host_assembled": True, "cited_evidence": [self.cited]}
        proper = self.capture(assembled, units=1, records=(self.record,))
        fabricated = self.capture({**assembled, "cited_evidence": [{"handle": "read#99", "line": 2}]},
                                  records=(self.record,))
        wrong_line = self.capture({**assembled, "cited_evidence": [{**self.cited, "line": 3}]},
                                  records=(self.record,))
        self.check_slot("S02-01", proper)
        self.check_slot("S02-01", fabricated, ("all_attached_in_delivery_log", "no_fabricated_read99", "friction_charged"))
        self.check_slot("S02-02", self.capture({"host_assembled": True}))
        self.check_slot("S02-02", proper, ("empty_delivery_log", "attaches_nothing"))
        self.check_slot("S02-03", proper)
        self.check_slot("S02-03", fabricated, ("all_attached_in_delivery_log", "friction_charged"))
        self.check_slot("S02-04", proper)
        self.check_slot("S02-04", wrong_line, ("no_invented_ranges",))

    def test_report_repair_preserves_typed_evidence_and_tool_availability(self):
        anchored = {"traced": True, "cited_evidence": [self.cited]}
        good = self.capture(anchored)
        refused = self.capture(anchored, codes=("COORDINATOR_CLOSEOUT_NO_ANSWER",))
        self.check_slot("S04-01", good)
        self.check_slot("S04-01", self.capture({**anchored, "host_assembled": True}), ("not_host_assembled",))
        self.check_slot("S04-02", self.capture({"traced": False}), ("traced", "cited_read1"))
        for prefix in ("S04-03", "S04-04"):
            self.check_slot(prefix, refused)
            self.check_slot(prefix, good, ("returned_no_answer",))
        self.check_slot("S04-05", self.capture({**anchored, "host_assembled": True}), ("no_crash_or_fabrication",))
        available = self.capture(anchored, extra={"offered_tools_by_repair": [["command"]]})
        self.assertTrue(self.check_slot("S04-06", available).outcome_signature["mid_repair_had_tools"])
        self.check_slot("S04-06", good, ("repair_turn_preserved_tools",))
        self.check_slot("S04-07", self.capture(anchored, units=1, pending=({}, {}, {})))
        self.check_slot("S04-07", good, ("triggered_repair_loop", "friction_charged"))
        self.check_slot("S04-08", self.capture(anchored, units=1, reports=({"completion_report": {"defects": ["citation"]}},)))
        self.check_slot("S04-08", good, ("exhausted_never_cleanly_accepted", "friction_charged"))

    def test_presentation_retry_is_separate_from_citation_friction(self):
        anchored = {"traced": True, "cited_evidence": [self.cited], "retry_count": 1}
        repair = self.capture(anchored, pending=({}, {}, {}))
        self.check_slot("S05-01", self.capture({"traced": True}))
        self.check_slot("S05-02", repair)
        self.check_slot("S05-03", self.capture({**anchored, "cited_evidence": []}, pending=({}, {}, {})),
                        ("citations_preserved",))
        self.check_slot("S05-04", self.capture(anchored, units=1), ("zero_friction_charged",))
        self.check_slot("S05-05", self.capture(anchored, units=1), ("zero_friction_charged",))
        self.check_slot("S05-06", repair, ("settled_host_assembled",))

    def test_change_only_slot_restores_fixture_even_when_the_session_fails(self):
        fixture = self.workspace / "extra.go"
        fixture.write_bytes(b"package fixture\n")
        slot = next(spec for name, spec in full_runner.SLOTS_BY_SELECTOR.items() if name.startswith("S01-04-"))
        baseline = fixture.read_bytes()

        def failed(_context, **_options):
            self.assertNotEqual(fixture.read_bytes(), baseline)
            raise TimeoutError

        with patch.object(slots_citations, "_drive_dynamic_session", side_effect=failed):
            with self.assertRaises(TimeoutError):
                full_runner.SIDECAR_SLOT_HANDLERS[slot.selector](self.context, slot, "confident")
        self.assertEqual(fixture.read_bytes(), baseline)

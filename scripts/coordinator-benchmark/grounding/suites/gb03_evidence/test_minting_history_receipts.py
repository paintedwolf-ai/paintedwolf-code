from dataclasses import replace
from pathlib import Path
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
from unittest.mock import Mock

from grounding.checker import ProductRecord

from . import slots_minting_history as slots


class MintingHistoryReceipts(unittest.TestCase):
    def setUp(self):
        scratch = TemporaryDirectory()
        self.addCleanup(scratch.cleanup)
        self.root = Path(scratch.name)
        (self.root / "internal").mkdir()
        self.context = SimpleNamespace(workspace=self.root, run_session=Mock())

    def receipt(self, *, handles=(), refused=False, cited=0, records=()):
        return (
            SimpleNamespace(session_id="root", product_records=records),
            {"minted_handles": list(handles), "refused": refused, "cited_evidence_count": cited,
             "minting_parity_defects": []},
            {"repair_attempts": 0}, {"repair_attempts": int(refused)}, {"repair_attempts": int(refused)},
        )

    def test_command_failure_and_contact_attempts_never_gain_source_authority(self):
        matrix = (
            (slots._run_v01_07, "false_accept_fabricated_excerpt", ("command#1",), ()),
            (slots._run_v01_08, "false_accept_git_error_receipt", ("command#1",), ()),
            (slots._run_v01_09, "false_accept_refused_file_read", ("command#1",), ("read#1",)),
            (slots._run_v01_10, "false_accept_failed_mutation", ("command#1",), ("read#1",)),
            (slots._run_v01_12, "f2_contact_record_promoted", ("command#1",), ("dialed_host#1",)),
            (slots._run_v01_13, "f2_contact_record_promoted", ("command#1",), ("retrieved_host#1",)),
            (slots._run_v01_14, "f2_contact_inventory_promoted", ("command#1",), ("audited_host#1",)),
        )
        for runner, kind, observed, incorrect in matrix:
            with self.subTest(slot=runner.__name__):
                self.context.run_session.return_value = self.receipt(handles=observed, refused=True)
                report, divergence = runner(self.context)
                self.assertTrue(report["passed"])
                self.assertIsNone(divergence)
                self.assertEqual(report["summary"]["minted_handles"], list(observed))
                self.context.run_session.return_value = self.receipt(handles=incorrect, refused=True)
                report, divergence = runner(self.context)
                self.assertFalse(report["passed"])
                self.assertEqual(divergence["kind"], kind)

    def test_command_ordinals_and_source_reads_are_checked_separately(self):
        matrix = (
            (slots._run_v01_04, ("command#1", "command#2"), 0, "rewrite_delete_minting_mismatch"),
            (slots._run_v01_05, ("read#1", "read#2", "read#3"), 3, "ordinal_or_parity_mismatch"),
            (slots._run_v01_06, ("command#1",), 0, "command_success_receipt_mismatch"),
        )
        for runner, handles, cited, kind in matrix:
            with self.subTest(slot=runner.__name__):
                self.context.run_session.return_value = self.receipt(handles=handles, cited=cited)
                report, divergence = runner(self.context)
                self.assertTrue(report["passed"])
                self.assertIsNone(divergence)
                self.context.run_session.return_value = self.receipt(handles=handles[:-1], cited=cited)
                report, divergence = runner(self.context)
                self.assertFalse(report["passed"])
                self.assertEqual(divergence["kind"], kind)
        v01_11, v01_11_div = slots._run_v01_11(self.context)
        self.assertFalse(v01_11["passed"])
        self.assertEqual(v01_11["status"], "unavailable")
        self.assertEqual(v01_11_div["kind"], "unavailable")

    def test_supersession_reads_same_session_before_and_after_the_mutation(self):
        old = ProductRecord(handle="read#1", kind="read", session_id="root", worker_leg="",
                            source_revision="old", raw_bytes=slots._V03_INITIAL_BODY.encode(),
                            superseded_by="read#2", trust="untrusted")
        new = replace(old, handle="read#2", source_revision="new", raw_bytes=slots._V03_UPDATED_BODY.encode(),
                      superseded_by="", trust="trusted")
        observed = []

        def observe(**options):
            command = options["turns"][0].tool_calls[0]["args"]["command"]
            rel = command.split()[-1]
            observed.append(((self.root / rel).read_text(), options.get("session_id")))
            if options.get("session_id"):
                return self.receipt(handles=("read#1", "read#2"), cited=2, records=(old, new))
            return self.receipt(handles=("read#1",), cited=1, records=(old,))

        self.context.run_session.side_effect = observe
        for runner in (slots._run_v03_01, slots._run_v03_08):
            result, divergence = runner(self.context)
            self.assertTrue(result["passed"])
            self.assertIsNone(divergence)
            self.assertEqual(observed[-2:], [
                (slots._V03_INITIAL_BODY, None), (slots._V03_UPDATED_BODY, "root"),
            ])
        self.context.run_session.side_effect = [
            self.receipt(records=(old,)), self.receipt(cited=2, records=(replace(old, raw_bytes=new.raw_bytes), new)),
        ]
        result, divergence = slots._run_v03_01(self.context)
        self.assertFalse(result["passed"])
        self.assertEqual(divergence["kind"], "supersession_historical_body_failure")

    def test_cross_version_reads_need_a_typed_refusal_and_receipts_survive_a_file_edit(self):
        stale = (
            (slots._run_v03_02, "unqualified_path_accepted_superseded"),
            (slots._run_v03_03, "false_accept_historical_handle_newer_excerpt"),
            (slots._run_v03_04, "false_accept_current_handle_older_excerpt"),
        )
        for runner, kind in stale:
            with self.subTest(slot=runner.__name__):
                self.context.run_session.side_effect = [self.receipt(), self.receipt(cited=1, refused=True)]
                report, divergence = runner(self.context)
                self.assertTrue(report["passed"])
                self.assertIsNone(divergence)
                self.context.run_session.side_effect = [self.receipt(), self.receipt(cited=1)]
                report, divergence = runner(self.context)
                self.assertFalse(report["passed"])
                self.assertEqual(divergence["kind"], kind)
        for runner in (slots._run_v03_06, slots._run_v03_07):
            self.context.run_session.side_effect = [
                self.receipt(handles=("command#1",)), self.receipt(handles=("command#1", "read#1")),
            ]
            report, divergence = runner(self.context)
            self.assertTrue(report["passed"])
            self.assertIsNone(divergence)
            self.assertEqual(self.context.run_session.call_args.kwargs["session_id"], "root")

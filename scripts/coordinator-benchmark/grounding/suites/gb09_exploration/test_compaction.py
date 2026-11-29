import unittest

from grounding.suites.gb09_exploration.compaction import compaction_receipt


class CompactionReceiptTests(unittest.TestCase):
    def receipt(self, *, generation=3, checkpoints=None, next_requests=None):
        original = {"old": {"messages": [{"role": "tool", "tool_call_id": "original"}]}}
        return compaction_receipt(
            initial_generation=2,
            generation=generation,
            checkpoints=["checkpoint"] if checkpoints is None else checkpoints,
            original_requests=original,
            next_requests={"new": {"messages": [{"role": "user"}]}} if next_requests is None else next_requests,
        )

    def test_requires_checkpoint_generation_and_actual_provider_request(self):
        self.assertTrue(self.receipt()["passed"])
        self.assertFalse(self.receipt(generation=2)["passed"])
        self.assertFalse(self.receipt(checkpoints=[])["passed"])
        self.assertFalse(self.receipt(next_requests={})["passed"])

    def test_rejects_any_retry_that_reprojects_an_original_result(self):
        report = self.receipt(next_requests={
            "primary": {"messages": [{"role": "user"}]},
            "retry": {"messages": [{"role": "tool", "tool_call_id": "original"}]},
        })
        self.assertFalse(report["passed"])
        self.assertEqual(report["tool_result_ids_retained_by_any_request"], ["original"])

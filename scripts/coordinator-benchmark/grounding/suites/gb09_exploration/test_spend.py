"""The D11 guard must refuse before a modeled provider request can be sent."""
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from tempfile import TemporaryDirectory
from unittest import TestCase

from grounding.suites.gb09_exploration.fixtures import SCENARIOS
from grounding.suites.gb09_exploration.spend import PLATFORMS, SpendLedger, SpendRefused, Usage


class SpendTests(TestCase):
    def setUp(self):
        directory = TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.path = Path(directory.name) / "spend.db"
        self.ledger = SpendLedger(self.path)
        self.selector = SCENARIOS[0].selector

    def test_admits_each_case_once_per_platform_across_restarts(self):
        for platform in PLATFORMS:
            for case in SCENARIOS:
                self.ledger.admit_chat(platform, case.selector, f"{platform}-{case.selector}")
        resumed = SpendLedger(self.path)
        with self.assertRaises(SpendRefused):
            resumed.admit_chat("linux", self.selector, "replacement")
        with self.assertRaises(SpendRefused):
            resumed.admit_chat("linux", "extra-case", "replacement")
        self.assertEqual(resumed.summary()["chat_count"], 12)

    def test_distinguishes_smoke_repetitions_and_cross_platform_followups(self):
        for platform in PLATFORMS:
            self.ledger.admit_chat(platform, self.selector, f"{platform}-smoke", phase="smoke")
            with self.assertRaises(SpendRefused):
                self.ledger.admit_chat(platform, SCENARIOS[1].selector, f"{platform}-wrong", phase="smoke")
            for case in SCENARIOS:
                for repetition in range(1, 4):
                    self.ledger.admit_chat(
                        platform, case.selector, f"{platform}-{case.selector}-{repetition}",
                        phase="qualification", repetition=repetition,
                    )
            with self.assertRaises(SpendRefused):
                self.ledger.admit_chat(
                    platform, self.selector, f"{platform}-repeat", phase="qualification", repetition=4,
                )
        for repetition, platform in enumerate(PLATFORMS, 1):
            self.ledger.admit_chat(
                platform, self.selector, f"{platform}-followup", phase="followup", repetition=repetition,
                finding_class="path-binding", purpose="Shrink the coordinate mismatch.",
            )
        with self.assertRaises(SpendRefused):
            self.ledger.admit_chat(
                "linux", self.selector, "extra-followup", phase="followup", repetition=1,
                finding_class="path-binding", purpose="Duplicate follow-up.",
            )
        self.assertEqual(self.ledger.summary()["chats_by_phase"], {"smoke": 2, "qualification": 36, "followup": 2})
        self.assertEqual(self.ledger.admission_receipt("linux-followup")["purpose"], "Shrink the coordinate mismatch.")

    def test_reservations_are_transactional_and_reconcile_actual_cached_usage(self):
        self.ledger.admit_chat("linux", self.selector, "session")

        # Each call can reserve US$0.20. Leave room for exactly one concurrent request.
        for index in range(49):
            self.ledger.reserve("session", f"held-{index}", max_input=800_000, max_output=160_000)

        def reserve(index):
            try:
                self.ledger.reserve("session", str(index), max_input=800_000, max_output=160_000)
                return True
            except SpendRefused:
                return False

        with ThreadPoolExecutor(max_workers=2) as execution:
            self.assertEqual(sum(execution.map(reserve, range(2))), 1)
        self.assertEqual(self.ledger.summary()["reserved_nano_usd"], 10_000_000_000)
        self.assertEqual(self.ledger.summary()["cap_nano_usd"], 10_000_000_000)
        request = next(index for index in range(2) if self._settle_if_present(str(index)))
        self.assertEqual(self.ledger.summary()["reserved_nano_usd"], 9_800_000_000)
        self.assertEqual(self.ledger.summary()["charged_nano_usd"], 140_000)
        self.assertEqual(
            self.ledger.reserve("session", str(1 - request), max_input=800_000, max_output=159_000),
            199_500_000,
        )

    def _settle_if_present(self, request):
        try:
            self.ledger.settle(request, Usage(1000, 500, 100))
            return True
        except SpendRefused:
            return False

    def test_provider_bound_violation_preserves_charge_and_closes_admission(self):
        self.ledger.admit_chat("darwin", self.selector, "session")
        self.ledger.reserve("session", "first", max_input=1000, max_output=300)
        with self.assertRaisesRegex(SpendRefused, "exceeded"):
            self.ledger.settle("first", Usage(1001, 1001, 100))
        with self.assertRaisesRegex(SpendRefused, "prior provider"):
            self.ledger.reserve("session", "second", max_input=10, max_output=10)
        self.assertEqual(self.ledger.summary()["charged_nano_usd"], 80_030)
        self.assertEqual(self.ledger.summary()["calls_outside_bound"], 1)

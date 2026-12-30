"""Repository generation actions cannot turn recovery or rotation into ordinary releases."""

from pathlib import Path
import tempfile
import unittest

from scripts.linux_release.repository_objects import activation_plan, encoded, immutable, marker
from scripts.linux_release.repository_operations import identity, transition, retained, mark_withdrawal, archive_trust


class RepositoryOperationsTests(unittest.TestCase):
    def receipt(self, version="1.0.0", signer=1):
        return {"format_version": 1, "family": "deb", "channel": "stable", "version": version,
                "source_commit": "f" * 40, "rehearsal": True, "signing_generation": signer,
                "key_fingerprint": ("A" if signer == 1 else "B") * 40,
                "inventory_sha256": "c" * 64, "packages": [{"file": "application.deb", "sha256": "d" * 64}]}

    def test_ordinary_publication_requires_version_advance_and_same_selected_signer(self):
        first = self.receipt()
        current = transition(first, None, None)
        next_release = self.receipt("1.0.1")
        self.assertEqual(transition(next_release, current, identity(first))["operation"], "publish")
        for receipt in [self.receipt("0.9.0"), self.receipt("1.0.1", 2), {**first, "source_commit": "e" * 40}]:
            with self.subTest(receipt=receipt), self.assertRaises(ValueError):
                transition(receipt, current, identity(first))
        self.assertEqual(transition(first, current, None), current)

    def test_rotation_and_recovery_are_explicit_and_stale_plans_refuse(self):
        first = self.receipt()
        current = transition(first, None, None)
        second = self.receipt("1.0.1", 2)
        rotated = transition(second, current, identity(first), "rotate")
        self.assertEqual(rotated["operation"], "rotate")
        restored = transition(first, rotated, identity(second), "recover")
        self.assertEqual(restored["operation"], "recover")
        for expected in [None, "0" * 64]:
            with self.assertRaises(ValueError):
                transition(second, current, expected, "rotate")
        with self.assertRaises(ValueError):
            transition(self.receipt("1.0.1"), current, identity(first), "rotate")

    def test_withdrawal_retains_content_and_permanently_refuses_reoffering_bad_generation(self):
        good, bad = self.receipt(), self.receipt("1.0.1")
        current = transition(bad, transition(good, None, None), identity(good))
        record = transition(good, current, identity(bad), "withdraw")
        with tempfile.TemporaryDirectory() as temporary:
            store = Path(temporary)
            with self.assertRaises(ValueError):
                retained(store, good, "withdraw")
            archive = store / "generations" / identity(good) / "generation.json"
            immutable(archive, encoded(good))
            retained(store, good, "withdraw")
            mark_withdrawal(store, record)
            mark_withdrawal(store, record)
            retained(store, good, "recover")
            for operation in ["publish", "recover", "rotate"]:
                with self.assertRaises(ValueError):
                    retained(store, bad, operation)
            self.assertEqual(archive.read_bytes(), encoded(good))

    def test_archived_trust_contains_only_public_selected_facts(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            public = directory / "public.asc"
            public.write_bytes(b"public fixture bytes")
            generation = directory / "generation"
            archive_trust(generation, {"generation": 1, "fingerprint": "A" * 40,
                                      "private_key": "must never be archived"}, public, True)
            self.assertNotIn(b"must never", (generation / "key-catalog.json").read_bytes())
            self.assertEqual((generation / "public.asc").read_bytes(), public.read_bytes())

    def test_unknown_current_shapes_and_cross_channel_trust_are_refused(self):
        first = self.receipt()
        current = transition(first, None, None)
        for mutation in [{"format_version": 2}, {"format_version": True}, {"format_version": 1.0},
                         {"operation": "unknown"}, {"channel": "preview"},
                         {"rehearsal": False}, {"rehearsal": 1}, {"signing_generation": 0}, {"key_fingerprint": "short"}]:
            with self.subTest(mutation=mutation), self.assertRaises(ValueError):
                transition(self.receipt("1.0.1"), {**current, **mutation}, identity(first))

    def test_idempotent_retry_requires_the_immutable_generation_facts(self):
        first = self.receipt()
        current = transition(first, None, None)
        for mutation in [{"source_commit": "e" * 40}, {"inventory_sha256": "e" * 64},
                         {"packages": []}, {"signing_generation": 2}, {"version": "2.0.0"}]:
            with self.subTest(mutation=mutation), self.assertRaises(ValueError):
                transition(first, {**current, **mutation}, None)


class PendingActivationTests(unittest.TestCase):
    def setUp(self):
        self.record = {"generation": "a" * 64, "operation": "publish", "version": "1.0.0"}
        self.arguments = {"record": self.record, "expected": None, "storage_prefix": "linux/repositories",
                          "base_url": "https://repository.example.invalid", "phase": "activate",
                          "active": None, "pending": None}
        self.plan = activation_plan(**self.arguments)

    def test_exact_pending_retry_and_completed_current_are_retained(self):
        self.assertEqual(activation_plan(**{**self.arguments, "pending": marker(self.plan, "pending")}), self.plan)
        self.assertEqual(activation_plan(**{**self.arguments, "active": self.record,
                         "pending": marker(self.plan, "completed")}), self.plan)

    def test_pending_retry_after_active_upload_preserves_predecessor_plan(self):
        previous_generation = "0" * 64
        record = {**self.record, "previous": previous_generation}
        stored_plan = activation_plan(**{**self.arguments, "record": record, "expected": previous_generation})
        recovered = activation_plan(**{**self.arguments, "record": record, "expected": record["generation"],
                                       "active": record, "pending": marker(stored_plan, "pending")})
        self.assertEqual(recovered, stored_plan)
        self.assertEqual(recovered["expected"], previous_generation)
        # Active state matching the generation must still refuse unrelated expected or altered fields.
        for changed in [{"expected": "b" * 64}, {"phase": "stage"},
                        {"record": {**record, "operation": "recover"}},
                        {"active": {**record, "version": "0.9.0"}},
                        {"active": None}]:
            with self.subTest(changed=changed), self.assertRaisesRegex(ValueError, "requires exact operation recovery"):
                activation_plan(**{**self.arguments, "record": record, "expected": record["generation"],
                                   "active": record, "pending": marker(stored_plan, "pending"), **changed})

    def test_pending_cannot_be_repurposed_or_expired(self):
        for changed in [{"record": {**self.record, "generation": "b" * 64}},
                        {"expected": "b" * 64}, {"phase": "stage"},
                        {"record": {**self.record, "operation": "recover"}},
                        {"base_url": "https://other.example.invalid"}, {"storage_prefix": "other"}]:
            with self.subTest(changed=changed), self.assertRaises(ValueError):
                activation_plan(**{**self.arguments, "pending": marker(self.plan, "pending"), **changed})

    def test_completed_marker_requires_exact_current_state(self):
        for active in [None, {**self.record, "version": "0.9.0"}]:
            with self.subTest(active=active), self.assertRaisesRegex(ValueError, "active authority"):
                activation_plan(**{**self.arguments, "active": active, "pending": marker(self.plan, "completed")})

    def test_unknown_or_extended_marker_shapes_are_refused(self):
        for pending in [{}, {**marker(self.plan, "pending"), "expires": "later"},
                        marker({**self.plan, "format_version": True}, "pending"),
                        marker({**self.plan, "expected": 1}, "pending"),
                        marker({**self.plan, "generation": "arbitrary"}, "pending"),
                        marker({**self.plan, "phase": "stage"}, "pending")]:
            with self.subTest(pending=pending), self.assertRaises(ValueError):
                activation_plan(**{**self.arguments, "pending": pending})
        with self.assertRaises(ValueError):
            marker(self.plan, "expired")

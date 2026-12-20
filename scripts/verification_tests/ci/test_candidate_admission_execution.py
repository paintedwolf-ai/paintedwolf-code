"""A late draft delivery cannot displace package preparation for a ready PR."""
from itertools import permutations, product
import unittest

from verification_tests.ci.workflows import evaluate, render, truthy, workflow


class CandidateAdmission(unittest.TestCase):
    def test_only_deliveries_for_the_same_ready_pr_can_replace_preparation(self):
        spec = workflow("linux-candidates")
        actions = spec.trigger("pull_request")["types"]
        self.assertTrue({"opened", "ready_for_review"} <= set(actions))
        roots = [job for job in spec.jobs.values() if not job.needs]
        self.assertTrue(roots)
        policy = spec.raw["concurrency"]

        def delivery(name, number, action, draft, run):
            payload = {"action": action, "pull_request": {"number": number, "draft": draft}} if number else {}
            context = {"github": {"event_name": name, "event": payload, "run_id": run}}
            eligible = any(truthy(evaluate(job.condition or "true", context)) for job in roots)
            return render(policy["group"], context).lower(), eligible

        groups = {}
        for number, action, draft in product((1, 2), actions, (True, False)):
            key, eligible = delivery("pull_request", number, action, draft, 10)
            ready = not draft or action == "ready_for_review"
            self.assertEqual(eligible, ready)
            self.assertEqual(groups.setdefault((number, ready), key), key)
        self.assertEqual(len(set(groups.values())), len(groups))

        for stale in (True, False):
            opened = delivery("pull_request", 1, "opened", True, 11)
            ready = delivery("pull_request", 1, "ready_for_review", stale, 12)
            for order in permutations((opened, ready)):
                # Concurrency applies before the skipped job can decline its runner.
                pending = dict(order)
                self.assertTrue(pending[ready[0]])
                self.assertFalse(pending[opened[0]])

        used = set(groups.values())
        for name in set(spec.on) - {"pull_request"}:
            for run in (len(used) + 1, len(used) + 2):
                key, eligible = delivery(name, None, None, None, run)
                self.assertTrue(eligible)
                self.assertNotIn(key, used)
                used.add(key)

import unittest

import replay_eval
from corpus import SCHEMA, Corpus


def corpus(tools):
    return Corpus({"schema": SCHEMA, "catalog_revision": "r1", "surfaces": [],
                   "questions": {"tools": {"load_at": 0.5}, "kind": {"confidence_floor": 0.5, "instructions": "", "options": {}}},
                   "tools": [{"name": name, "description": name, "card": name} for name in tools]})


class ReplayEval(unittest.TestCase):
    def test_saved_bytes_are_counted_from_tool_schemas_alone(self):
        sizes = replay_eval.load_sizes(corpus(["command", "no_such_tool"]))
        self.assertEqual(set(sizes), {"command"})
        self.assertGreater(sizes["command"], 0)

    def test_the_report_has_no_guidance_section(self):
        report = replay_eval.score([], None, corpus(["command"]), {"command": 10}, None, "consensus", timed=False)
        self.assertEqual(report["turns"], 0)
        self.assertNotIn("guides", report)
        self.assertIn("tools", report)

    def test_select_skill_preload_enforces_margin_ceiling_and_zero_limit(self):
        self.assertIsNone(replay_eval.select_skill_preload(["a", "b"], [3.5, 1.0], preload_at=0.0, margin=0.5))
        self.assertIsNone(replay_eval.select_skill_preload(["a", "b"], [3.5, 3.2], preload_at=3.0, margin=0.5))
        self.assertIsNone(replay_eval.select_skill_preload(["a", "b"], [4.5, 1.0], preload_at=3.0, margin=0.5))
        self.assertEqual(
            replay_eval.select_skill_preload(["a", "b"], [3.5, 2.9], preload_at=3.0, margin=0.5),
            "a",
        )

    def test_score_enforces_skill_preload_margin_and_zero_limit(self):
        c = Corpus({
            "schema": SCHEMA,
            "catalog_revision": "r1",
            "surfaces": [],
            "questions": {
                "tools": {"question": "Which tools?", "load_at": 0.5, "options": {"command": "run"}},
                "kind": {"confidence_floor": 0.5, "instructions": "", "options": {}},
                "skills": {"list_at": 1.0, "preload_at": 3.0, "margin": 0.5, "roster_max": 6},
            },
            "tools": [{"name": "command", "description": "run", "card": "run"}],
            "skills": [
                {"name": "alpha", "description": "a", "card": "a"},
                {"name": "beta", "description": "b", "card": "b"},
            ],
        })
        example = {
            "host": "coordinator",
            "session": "s1",
            "receipt": "r1",
            "partial": False,
            "state": {"user": "help", "host": "coordinator"},
            "offered": {"floor": [], "loadable": ["command"]},
            "labels": {
                "kind": "chat",
                "tools": [],
                "requested_names": [],
                "skills": ["alpha"],
                "skill_scores": {"alpha": 4, "beta": 0},
            },
        }

        class FakeEngine:
            def __init__(self, scores):
                self._scores = scores

            def call(self, req):
                if "candidates" in req:
                    return {"scores": self._scores}
                return {"answers": {"tools": {"probabilities": {"command": 0.1}}, "kind": {"choice": "chat", "confidence": 0.9}}}

        close = replay_eval.score([example], FakeEngine([3.5, 3.2]), c, {"command": 10}, None, "consensus", timed=False)
        self.assertEqual(close["skills"]["top1"], 0.0)
        self.assertEqual(close["skills"]["judged"]["preload_rate"], 0.0)

        zero_limit = replay_eval.score([example], FakeEngine([3.5, 1.0]), c, {"command": 10}, 0.0, "consensus", timed=False)
        self.assertEqual(zero_limit["skills"]["top1"], 0.0)
        self.assertEqual(zero_limit["skills"]["judged"]["preload_rate"], 0.0)

        clear = replay_eval.score([example], FakeEngine([3.5, 2.9]), c, {"command": 10}, None, "consensus", timed=False)
        self.assertEqual(clear["skills"]["top1"], 1.0)
        self.assertEqual(clear["skills"]["judged"]["preload_rate"], 1.0)

    def test_score_refuses_missing_tool_option_probability(self):
        c = Corpus({
            "schema": SCHEMA,
            "catalog_revision": "r1",
            "surfaces": [],
            "questions": {
                "tools": {"question": "Which tools?", "load_at": 0.5, "options": {"command": "run"}},
                "kind": {"confidence_floor": 0.5, "instructions": "", "options": {}},
            },
            "tools": [{"name": "command", "description": "run", "card": "run"}],
        })
        example = {
            "host": "coordinator",
            "session": "s1",
            "receipt": "r1",
            "partial": False,
            "state": {"user": "help", "host": "coordinator"},
            "offered": {"floor": [], "loadable": ["command"]},
            "labels": {"kind": "chat", "tools": ["command"], "requested_names": []},
        }

        class MissingToolEngine:
            def call(self, _req):
                return {"answers": {"tools": {"probabilities": {}}, "kind": {"choice": "chat", "confidence": 0.9}}}

        with self.assertRaisesRegex(ValueError, "command"):
            replay_eval.score([example], MissingToolEngine(), c, {"command": 10}, None, "consensus", timed=False)


if __name__ == "__main__":
    unittest.main()

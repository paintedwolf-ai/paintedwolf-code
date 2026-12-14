"""Tests that Bialy scripts bind head roles and veto identity via the shared semantic contract."""

from __future__ import annotations

import importlib.util
import json
import pathlib
import sys
import tempfile
import unittest
from unittest import mock

THIS_DIR = pathlib.Path(__file__).resolve().parent
SCRIPTS_DIR = THIS_DIR.parent
for d in (str(THIS_DIR), str(SCRIPTS_DIR)):
    if d not in sys.path:
        sys.path.insert(0, d)

import adopt_heads
import calibrate
import corpus
import decision_head_contract
import replay_eval


class _FakeCorpus:
    def __init__(self, *, kind_options: dict[str, str], veto_tools: bool = True, confidence_floor: float = 0.6) -> None:
        self.spec = {
            "tools": {"load_at": 0.5},
            "kind": {
                "veto_tools": veto_tools,
                "confidence_floor": confidence_floor,
                "options": kind_options,
            },
            "skills": {"list_at": 1.0, "roster_max": 6, "preload_at": 3.0},
        }
        self.state_spec = {"user_text_chars": 900}
        self.data = {"request": {"load_at": 2.5, "max_loads": 12, "nearest_loads": 0}}

    def skill_cards(self) -> dict[str, str]:
        return {}

    def tool_cards(self) -> dict[str, str]:
        return {"command": "Run a command"}

    def row_questions(self, _ex: dict) -> dict:
        return {
            "tools": {"type": "multi", "options": {"command": "Run a command"}},
            "kind": {"type": "choice", "options": self.spec["kind"]["options"]},
        }


class _FakeEngine:
    def __init__(self, *, kind_choice: str, kind_confidence: float, tool_prob: float = 0.95) -> None:
        self.calls: list[dict] = []
        self._kind_choice = kind_choice
        self._kind_confidence = kind_confidence
        self._tool_prob = tool_prob

    def call(self, req: dict) -> dict:
        self.calls.append(req)
        return {
            "answers": {
                "tools": {"probabilities": {"command": self._tool_prob}, "confidence": 0.9},
                "kind": {"choice": self._kind_choice, "confidence": self._kind_confidence},
            }
        }


def _sample_example(kind_label: str = "answer_only") -> dict:
    return {
        "partial": False,
        "host": "coordinator",
        "session": "s1",
        "receipt": "r1",
        "offered": {"loadable": ["command"]},
        "state": {"user": "explain this concept"},
        "labels": {"kind": kind_label, "tools": [], "requested_names": []},
    }


class BialyVocabWiringTests(unittest.TestCase):
    def test_calibration_and_replay_bind_scores_to_the_same_candidates(self):
        class Corpus(_FakeCorpus):
            def tool_cards(self):
                return {"read": "file", "command": "shell", "search": "index"}

            def skill_cards(self):
                return {"review": "audit", "build": "compile"}

        class Engine(_FakeEngine):
            def call(self, req):
                if req["method"] == "rank":
                    self.calls.append(req)
                    return {"scores": [4 if card in ("index", "audit") else 0 for card in req["candidates"]]}
                return super().call(req)

            def close(self):
                pass

            def rankings(self):
                return {req["task"]: req["candidates"] for req in self.calls if req["method"] == "rank"}

        catalog = Corpus(kind_options={"answer_only": "no tools", "run": "running"})
        for order in (["search", "command", "read"], ["read", "search", "command"]):
            ex = _sample_example("run")
            ex["offered"]["loadable"] = order
            ex["labels"]["requests"] = [{"need": "locate", "exact": ["command"], "after": ["search"]}]
            ex["labels"]["skills"] = ["review"]
            ex["labels"]["skill_scores"] = {"review": 4, "build": 0}
            replay = Engine(kind_choice="run", kind_confidence=0.9)
            report = replay_eval.score([ex], replay, catalog, dict.fromkeys(order, 100), None, "consensus")
            self.assertEqual(report["requests"]["wanted"]["top1"], 1.0)
            self.assertEqual(report["requests"]["wanted"]["served"], 1.0)
            self.assertEqual(report["skills"]["judged"]["preload_precision"], 1.0)
            self.assertEqual(replay.rankings(), {
                "locate": [catalog.tool_cards()[name] for name in order if name != "command"],
                ex["state"]["user"]: ["compile", "audit"],
            })

            calibration = Engine(kind_choice="run", kind_confidence=0.9)
            with (mock.patch.object(calibrate, "Engine", return_value=calibration),
                  mock.patch.object(calibrate.Corpus, "load", return_value=catalog),
                  mock.patch.object(calibrate.rowfile, "load", return_value=[ex]),
                  mock.patch.object(sys, "argv", ["calibrate", "--corpus", "corpus", "--examples", "rows",
                                                  "--engine", "engine"]),
                  mock.patch.object(calibrate, "print", create=True)):
                calibrate.main()
            self.assertEqual(calibration.rankings(), replay.rankings())

    def test_declared_heads_and_kinds_use_semantic_contract(self) -> None:
        expected_preload = decision_head_contract.preload_head_name()
        expected_required = decision_head_contract.required_release_head_names()
        expected_allowed = decision_head_contract.allowed_release_heads()
        expected_veto = decision_head_contract.veto_kind_name(declared_kinds=corpus.KINDS)

        self.assertEqual(expected_preload, "turn-load")
        self.assertEqual(expected_veto, "answer_only")
        self.assertEqual(adopt_heads.HEADS, expected_required)
        self.assertEqual(adopt_heads.PRELOAD_HEAD, expected_preload)
        self.assertEqual(replay_eval.TURN_LOAD_HEAD, expected_preload)
        self.assertEqual(replay_eval.VETO_KIND, expected_veto)
        self.assertIn(expected_veto, corpus.KINDS)

        spec = importlib.util.spec_from_file_location("stage_decide_heads", SCRIPTS_DIR / "stage-decide-heads.py")
        mod = importlib.util.module_from_spec(spec)
        assert spec and spec.loader
        spec.loader.exec_module(mod)
        self.assertEqual(mod.REQUIRED, set(expected_required))
        self.assertEqual(mod.ALLOWED, expected_allowed)
        self.assertEqual(mod.PRELOAD_HEAD, expected_preload)

    def test_veto_kind_ignores_option_order_and_requires_declared_identity(self) -> None:
        reordered = {
            "version": 1,
            "required_heads": ["unit-rank", "turn-load", "code-rank"],
            "optional_heads": ["web-rank"],
            "preload_head": "turn-load",
            "turn_kinds": ["inspect", "change", "answer_only", "run", "delegate"],
            "veto_kind": "answer_only",
        }
        with tempfile.TemporaryDirectory() as tmp:
            reordered_path = pathlib.Path(tmp) / "reordered.json"
            reordered_path.write_text(json.dumps(reordered), encoding="utf-8")
            self.assertEqual(decision_head_contract.turn_kind_names(contract_path=reordered_path)[0], "inspect")
            self.assertEqual(decision_head_contract.veto_kind_name(contract_path=reordered_path), "answer_only")
            with self.assertRaisesRegex(ValueError, "answer_only"):
                decision_head_contract.veto_kind_name(
                    contract_path=reordered_path,
                    declared_kinds=("inspect", "change"),
                )

    def test_structured_release_role_contract_fails_closed(self) -> None:
        valid = {
            "version": 1,
            "required_heads": ["unit-rank", "turn-load", "code-rank"],
            "optional_heads": ["web-rank"],
            "preload_head": "turn-load",
            "turn_kinds": ["inspect", "change", "answer_only", "run", "delegate"],
            "veto_kind": "answer_only",
        }
        with tempfile.TemporaryDirectory() as tmp:
            root = pathlib.Path(tmp)
            with self.assertRaises(FileNotFoundError):
                decision_head_contract.load_contract(contract_path=root / "missing.json")

            reordered_path = root / "reordered.json"
            reordered_path.write_text(json.dumps(valid), encoding="utf-8")
            self.assertTrue(decision_head_contract.is_preload_head("turn-load", contract_path=reordered_path))
            self.assertFalse(decision_head_contract.is_preload_head("unit-rank", contract_path=reordered_path))
            self.assertEqual(decision_head_contract.preload_head_name(contract_path=reordered_path), "turn-load")
            self.assertEqual(
                decision_head_contract.allowed_release_heads(contract_path=reordered_path),
                frozenset({"turn-load", "unit-rank", "code-rank", "web-rank"}),
            )

            invalid_cases = [
                ("bad_version", {**valid, "version": 2}),
                ("empty_required", {**valid, "required_heads": []}),
                ("blank_head", {**valid, "required_heads": ["turn-load", " "]}),
                ("duplicate_head", {**valid, "required_heads": ["turn-load", "turn-load"]}),
                ("overlap", {**valid, "optional_heads": ["unit-rank"]}),
                ("preload_not_required", {**valid, "preload_head": "web-rank"}),
                ("empty_turn_kinds", {**valid, "turn_kinds": []}),
                ("veto_not_in_turn_kinds", {**valid, "veto_kind": "unknown_kind"}),
            ]
            for label, payload in invalid_cases:
                with self.subTest(case=label):
                    bad_path = root / f"{label}.json"
                    bad_path.write_text(json.dumps(payload), encoding="utf-8")
                    with self.assertRaises(ValueError):
                        decision_head_contract.load_contract(contract_path=bad_path)

    def test_replay_eval_veto_preserved_under_reordered_options_and_governed_by_threshold(self) -> None:
        reordered_options = {
            "inspect": "reading",
            "change": "editing",
            "answer_only": "no tools",
            "run": "running",
        }
        fake_corpus = _FakeCorpus(kind_options=reordered_options, veto_tools=True, confidence_floor=0.6)
        examples = [_sample_example()]

        # High-confidence answer_only vetoes tool loading even when inspect is listed first.
        vetoed_engine = _FakeEngine(kind_choice="answer_only", kind_confidence=0.85, tool_prob=0.95)
        vetoed_report = replay_eval.score(examples, vetoed_engine, fake_corpus, {"command": 100}, None, "consensus")
        self.assertEqual(vetoed_engine.calls[0]["head"], "turn-load")
        self.assertEqual(vetoed_report["tools"]["_all"]["loads_per_turn"], 0.0)

        # Below confidence_floor does NOT veto tool loading.
        low_conf_engine = _FakeEngine(kind_choice="answer_only", kind_confidence=0.59, tool_prob=0.95)
        low_conf_report = replay_eval.score(examples, low_conf_engine, fake_corpus, {"command": 100}, None, "consensus")
        self.assertEqual(low_conf_report["tools"]["_all"]["loads_per_turn"], 1.0)

        # Unrelated option listed first with high confidence does NOT veto tool loading.
        inspect_engine = _FakeEngine(kind_choice="inspect", kind_confidence=0.99, tool_prob=0.95)
        inspect_report = replay_eval.score(examples, inspect_engine, fake_corpus, {"command": 100}, None, "consensus")
        self.assertEqual(inspect_report["tools"]["_all"]["loads_per_turn"], 1.0)


if __name__ == "__main__":
    unittest.main()

import argparse
import contextlib
import io
import hashlib
import json
import shutil
import struct
import tempfile
import unittest
from pathlib import Path

import adopt_heads

THRESHOLDS = {"turn.tools.load_at": 0.55, "turn.skills.preload_at": 2.6, "turn.skills.margin": 0.3,
              "request.load_at": 2.1, "request.max_loads": 3, "request.nearest_loads": 1,
              "lookup.read_at": 2.8, "lookup.margin": 0.3,
              "tool_event.read_at": 2.8, "tool_event.pointer_at": 2.4, "tool_event.margin": 0.3}


PRELOAD = {"catalog_revision": "c0ffee", "encoding": "independent", "option_words": 60, "max_len": 1024, "head_tokens": 512,
           "options": {"command": "Run a command", "page_open": "Open a page in the browser"}}
BACKBONE = {"model": "convaiinnovations/laya-multilingual", "revision": "e4e9ddf21a7b1903b7acffd8814ad4307bf63a67"}
TRAINED = {"corpus": "c0ffee", "tool_encoding": "independent", "tool_option_words": "60", "max_len": "1024", "head_max_len": "512"}


def head(path, label, **trained):
    header = json.dumps({"__metadata__": {"format": "pw-decide-head/1", "label": label, **trained}}).encode()
    path.write_bytes(struct.pack("<Q", len(header)) + header + label.encode())
    return hashlib.sha256(path.read_bytes()).hexdigest()


def arguments(**changes):
    values = {"release": "campaign-1", "heads_revision": "a" * 40, "dataset_tag": "campaign-1-data",
              "dataset_revision": "b" * 40, "factory_tag": "heads-campaign-1", "factory_commit": "c" * 40}
    values.update(changes)
    return argparse.Namespace(**values)


class Adoption(unittest.TestCase):
    def setUp(self):
        self.root = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.root)
        self.host = self.root / "host"
        shutil.copytree(adopt_heads.HOST, self.host, ignore=lambda directory, names: [
            name for name in names if name not in ("decisions.yaml", "decision-release.json")])
        self.heads = self.root / "heads"
        self.heads.mkdir()
        self.policy = {"decision_contract": 3, "thresholds": THRESHOLDS, "preload": PRELOAD, "backbone": {**BACKBONE, "sha256": "f" * 64},
                       "heads": {name: {"sha256": head(self.heads / (name + ".safetensors"), "p0-" + name, **TRAINED)}
                                 for name in adopt_heads.HEADS}}

    def test_the_policys_pins_and_thresholds_land_exactly_and_comments_survive(self):
        before = (self.host / "decisions.yaml").read_text()
        adopt_heads.adopt(self.policy, self.heads, arguments(), self.host)
        release = json.loads((self.host / "decision-release.json").read_text())
        self.assertEqual(release["release"], "campaign-1")
        self.assertEqual(release["source"]["heads"]["revision"], "a" * 40)
        self.assertEqual(release["heads"]["unit-rank"], {"sha256": self.policy["heads"]["unit-rank"]["sha256"], "label": "p0-unit-rank"})
        after = (self.host / "decisions.yaml").read_text()
        adopted_scalars = adopt_heads.scalars(after)
        for name, value in THRESHOLDS.items():
            self.assertEqual(adopted_scalars.get(name), value, f"threshold {name} must land exactly")
        self.assertEqual([line for line in before.split("\n") if line.lstrip().startswith("#")],
                         [line for line in after.split("\n") if line.lstrip().startswith("#")])

    def test_the_release_serves_the_vocabulary_the_policy_froze(self):
        before = json.loads((self.host / "decision-release.json").read_text())
        self.assertNotEqual(before["preload"], PRELOAD)
        result = adopt_heads.adopt(self.policy, self.heads, arguments(), self.host)
        release = json.loads((self.host / "decision-release.json").read_text())
        self.assertEqual(release["preload"], PRELOAD)
        self.assertEqual(release["backbone"], before["backbone"])
        self.assertEqual(result["preload"]["options"], 2)

    def test_a_vocabulary_the_host_or_the_head_does_not_encode_is_refused(self):
        for change in ({"head_tokens": 256}, {"option_words": 40}, {"encoding": "joint"}, {"options": {}}, {"max_len": 0}):
            with self.subTest(change=change), self.assertRaises(adopt_heads.AdoptionError):
                adopt_heads.adopt(dict(self.policy, preload={**PRELOAD, **change}), self.heads, arguments(), self.host)
        with self.assertRaises(adopt_heads.AdoptionError):
            adopt_heads.adopt({key: value for key, value in self.policy.items() if key != "preload"}, self.heads, arguments(), self.host)
        for change in ({"catalog_revision": "another"}, {"max_len": 512}):
            with self.subTest(change=change), self.assertRaisesRegex(adopt_heads.AdoptionError, "turn-load head was trained"):
                adopt_heads.adopt(dict(self.policy, preload={**PRELOAD, **change}), self.heads, arguments(), self.host)
        self.assertNotEqual(json.loads((self.host / "decision-release.json").read_text())["preload"], PRELOAD)

    def test_a_policy_over_another_backbone_is_refused(self):
        with self.assertRaisesRegex(adopt_heads.AdoptionError, "backbone"):
            adopt_heads.adopt(dict(self.policy, backbone={**BACKBONE, "revision": "0" * 40}), self.heads, arguments(), self.host)

    def test_a_head_file_unlike_the_policy_is_refused(self):
        head(self.heads / "code-rank.safetensors", "retrained")
        with self.assertRaises(adopt_heads.AdoptionError):
            adopt_heads.adopt(self.policy, self.heads, arguments(), self.host)

    def test_another_contract_a_missing_threshold_or_a_short_revision_is_refused(self):
        with self.assertRaises(adopt_heads.AdoptionError):
            adopt_heads.adopt(dict(self.policy, decision_contract=2), self.heads, arguments(), self.host)
        with self.assertRaises(adopt_heads.AdoptionError):
            adopt_heads.adopt(dict(self.policy, thresholds={**THRESHOLDS, "turn.tools.unload_at": 1}), self.heads, arguments(), self.host)
        omitted = {k: v for k, v in THRESHOLDS.items() if k != "lookup.margin"}
        with self.assertRaises(adopt_heads.AdoptionError):
            adopt_heads.adopt(dict(self.policy, thresholds=omitted), self.heads, arguments(), self.host)
        with self.assertRaises(adopt_heads.AdoptionError):
            adopt_heads.adopt(self.policy, self.heads, arguments(heads_revision="main"), self.host)

    def test_the_command_reports_the_adoption(self):
        policy = self.root / "p0.json"
        policy.write_text(json.dumps(self.policy))
        adopt_heads.HOST, original = self.host, adopt_heads.HOST
        self.addCleanup(setattr, adopt_heads, "HOST", original)
        argv = ["--policy", str(policy), "--heads", str(self.heads), "--release", "campaign-1", "--heads-revision", "a" * 40,
                "--dataset-tag", "d", "--dataset-revision", "b" * 40, "--factory-tag", "f", "--factory-commit", "c" * 40]
        with self.assertRaises(SystemExit) as refused:
            adopt_heads.main([*argv[:-1], "short"])
        self.assertEqual(refused.exception.code, 1)
        with contextlib.redirect_stdout(io.StringIO()) as out:
            self.assertEqual(adopt_heads.main(argv), 0)
        self.assertEqual(json.loads(out.getvalue())["release"], "campaign-1")

    def test_rank_heads_with_corpus_metadata_do_not_trigger_preload_encoding_checks(self):
        # Rank heads may carry their own corpus metadata without preload encoding fields.
        rank_meta = {"corpus": "rank-specific-corpus", "max_len": "512"}
        policy = dict(
            self.policy,
            heads={
                "unit-rank": {"sha256": head(self.heads / "unit-rank.safetensors", "p0-unit-rank", **rank_meta)},
                "code-rank": {"sha256": head(self.heads / "code-rank.safetensors", "p0-code-rank", **rank_meta)},
                "turn-load": {"sha256": head(self.heads / "turn-load.safetensors", "p0-turn-load", **TRAINED)},
            },
        )
        # Reorder keys in decision-release.json so turn-load is not first.
        release_path = self.host / "decision-release.json"
        current = json.loads(release_path.read_text())
        current["heads"] = {
            "unit-rank": current["heads"]["unit-rank"],
            "code-rank": current["heads"]["code-rank"],
            "turn-load": current["heads"]["turn-load"],
        }
        release_path.write_text(json.dumps(current, indent=2) + "\n")

        adopt_heads.adopt(policy, self.heads, arguments(), self.host)
        adopted = json.loads(release_path.read_text())
        self.assertEqual(adopted["heads"]["unit-rank"]["label"], "p0-unit-rank")

        # Wrong preload encoding on turn-load is still refused even when turn-load is last.
        bad_turn_load = dict(TRAINED, tool_encoding="joint")
        bad_policy = dict(
            policy,
            heads={
                **policy["heads"],
                "turn-load": {"sha256": head(self.heads / "turn-load.safetensors", "p0-turn-load", **bad_turn_load)},
            },
        )
        with self.assertRaisesRegex(adopt_heads.AdoptionError, "turn-load head was trained"):
            adopt_heads.adopt(bad_policy, self.heads, arguments(), self.host)

    def test_missing_mandatory_head_in_policy_or_release_is_refused(self):
        partial_policy = dict(self.policy, heads={k: v for k, v in self.policy["heads"].items() if k != "code-rank"})
        with self.assertRaises(adopt_heads.AdoptionError):
            adopt_heads.adopt(partial_policy, self.heads, arguments(), self.host)

        release_path = self.host / "decision-release.json"
        current = json.loads(release_path.read_text())
        current["heads"].pop("unit-rank")
        release_path.write_text(json.dumps(current, indent=2) + "\n")
        with self.assertRaises(adopt_heads.AdoptionError):
            adopt_heads.adopt(self.policy, self.heads, arguments(), self.host)


if __name__ == "__main__":
    unittest.main()

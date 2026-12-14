"""Release staging must never silently substitute missing or different heads."""
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import struct
import subprocess
import sys
import tempfile
import unittest

spec = importlib.util.spec_from_file_location("stage_heads", Path(__file__).with_name("stage-decide-heads.py"))
staging = importlib.util.module_from_spec(spec)
spec.loader.exec_module(staging)


def _write_head(directory: Path, name: str, metadata: dict) -> dict:
    header = json.dumps({"__metadata__": metadata}).encode()
    data = struct.pack("<Q", len(header)) + header
    (directory / f"{name}.safetensors").write_bytes(data)
    return {"sha256": hashlib.sha256(data).hexdigest(), "label": metadata["label"]}


class DecisionReleaseTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.source = self.root / "source"
        self.source.mkdir()
        self.destination = self.root / "engine" / "heads"
        self.destination.mkdir(parents=True)
        (self.destination / "prior-release").write_text("preserve on failure")
        self.manifest = self.root / "release.json"
        source = {"heads": {"repo": "o/heads", "tag": "test", "revision": "a" * 40}, "dataset": {"repo": "o/data", "tag": "d1", "revision": "b" * 40},
                  "factory": {"repo": "o/bialy", "tag": "heads-test", "commit": "c" * 40}}
        self.release = {"version": 1, "release": "test", "source": source, "backbone": {"model": "test-model"}, "heads": {}, "preload": {"catalog_revision": "test-corpus", "encoding": "joint", "max_len": 1024, "head_tokens": 512, "options": {"command": "Run a command"}}}
        for name in sorted(staging.REQUIRED):
            header = json.dumps({"__metadata__": {"format": "pw-decide-head/1", "model": "test-model", "label": name, "corpus": "test-corpus", "max_len": "1024", "head_max_len": "512"}}).encode()
            data = struct.pack("<Q", len(header)) + header
            (self.source / f"{name}.safetensors").write_bytes(data)
            self.release["heads"][name] = {"sha256": hashlib.sha256(data).hexdigest(), "label": name}
        self.save()

    def save(self):
        self.manifest.write_text(json.dumps(self.release))

    def test_complete_release_replaces_old_stage_and_records_manifest(self):
        staging.stage(self.manifest, self.source, self.destination)
        self.assertFalse((self.destination / "prior-release").exists())
        self.assertEqual(json.loads((self.destination / "release.json").read_text()), self.release)
        self.assertEqual(len(list(self.destination.glob("*.safetensors"))), 3)

    def test_a_release_must_name_its_source(self):
        del self.release["source"]["factory"]["commit"]
        self.release["source"]["dataset"].pop("tag")
        self.save()
        with self.assertRaisesRegex(ValueError, "source.dataset needs repo and tag; source.factory.commit must be a full 40-character commit"):
            staging.stage(self.manifest, self.source, self.destination)
        self.assertTrue((self.destination / "prior-release").exists())

    def test_the_downloaded_heads_must_be_the_named_release(self):
        self.release["source"]["heads"]["tag"] = "other"
        self.save()
        with self.assertRaisesRegex(ValueError, "source.heads.tag must be the release"):
            staging.stage(self.manifest, self.source, self.destination)

    def test_the_shipped_manifest_names_its_source(self):
        shipped = json.loads((Path(__file__).resolve().parents[1] / "lycaon/config/packs/painted-wolf/platform/host/decision-release.json").read_text())
        self.assertEqual(staging.source_errors(shipped["source"]), [])
        self.assertEqual(shipped["source"]["heads"]["tag"], shipped["release"])

    def test_partial_cache_is_rejected_without_replacing_stage(self):
        (self.source / "unit-rank.safetensors").unlink()
        with self.assertRaisesRegex(ValueError, "required head missing"):
            staging.stage(self.manifest, self.source, self.destination)
        self.assertTrue((self.destination / "prior-release").exists())

    def test_modified_bytes_are_rejected_without_replacing_stage(self):
        with (self.source / "code-rank.safetensors").open("ab") as output:
            output.write(b"different weights")
        with self.assertRaisesRegex(ValueError, "does not match release"):
            staging.stage(self.manifest, self.source, self.destination)
        self.assertTrue((self.destination / "prior-release").exists())

    def test_empty_manifest_cannot_fall_back_to_the_backbone_head(self):
        self.release["heads"] = {}
        self.save()
        with self.assertRaisesRegex(ValueError, "must pin"):
            staging.stage(self.manifest, self.source, self.destination)

    def test_matching_hash_does_not_override_backbone_or_label_contract(self):
        for key, value in (("model", "different-model"), ("label", "different-label")):
            with self.subTest(key=key):
                if key == "model":
                    self.release["backbone"][key] = value
                else:
                    self.release["backbone"]["model"] = "test-model"
                    self.release["heads"]["turn-load"][key] = value
                self.save()
                with self.assertRaises(ValueError):
                    staging.stage(self.manifest, self.source, self.destination)

    def test_reordered_manifest_and_rank_heads_with_corpus_independent_encoding(self):
        self.release["preload"]["encoding"] = "independent"
        self.release["heads"] = {}
        # Put rank heads before turn-load and give rank heads their own corpus metadata
        # with non-preload encoding/budgets; only turn-load carries the preload contract.
        self.release["heads"]["unit-rank"] = _write_head(
            self.source,
            "unit-rank",
            {"format": "pw-decide-head/1", "model": "test-model", "label": "unit-rank", "corpus": "rank-corpus-v1", "max_len": "512"},
        )
        self.release["heads"]["code-rank"] = _write_head(
            self.source,
            "code-rank",
            {"format": "pw-decide-head/1", "model": "test-model", "label": "code-rank", "corpus": "rank-corpus-v2", "tool_encoding": "joint"},
        )
        self.release["heads"]["turn-load"] = _write_head(
            self.source,
            "turn-load",
            {"format": "pw-decide-head/1", "model": "test-model", "label": "turn-load", "corpus": "test-corpus", "tool_encoding": "independent", "max_len": "1024", "head_max_len": "512"},
        )
        self.save()
        staging.stage(self.manifest, self.source, self.destination)
        self.assertEqual(len(list(self.destination.glob("*.safetensors"))), 3)

    def test_wrong_preload_encoding_rejected_even_when_turn_load_is_not_first(self):
        self.release["preload"]["encoding"] = "independent"
        self.release["heads"] = {
            "unit-rank": _write_head(
                self.source,
                "unit-rank",
                {"format": "pw-decide-head/1", "model": "test-model", "label": "unit-rank", "corpus": "rank-corpus"},
            ),
            "code-rank": _write_head(
                self.source,
                "code-rank",
                {"format": "pw-decide-head/1", "model": "test-model", "label": "code-rank"},
            ),
            "turn-load": _write_head(
                self.source,
                "turn-load",
                {"format": "pw-decide-head/1", "model": "test-model", "label": "turn-load", "corpus": "test-corpus", "tool_encoding": "joint", "max_len": "1024", "head_max_len": "512"},
            ),
        }
        self.save()
        with self.assertRaisesRegex(ValueError, "turn-load: encoding differs"):
            staging.stage(self.manifest, self.source, self.destination)
        self.assertTrue((self.destination / "prior-release").exists())

    def test_missing_mandatory_pin_is_rejected_and_web_rank_is_optional(self):
        for mandatory in sorted(staging.REQUIRED):
            with self.subTest(missing=mandatory):
                heads = dict(self.release["heads"])
                heads.pop(mandatory)
                manifest = dict(self.release, heads=heads)
                self.manifest.write_text(json.dumps(manifest))
                with self.assertRaisesRegex(ValueError, "must pin"):
                    staging.stage(self.manifest, self.source, self.destination)
                self.assertTrue((self.destination / "prior-release").exists())

        # Optional web-rank with its own corpus metadata is accepted alongside mandatory heads.
        self.release["heads"]["web-rank"] = _write_head(
            self.source,
            "web-rank",
            {"format": "pw-decide-head/1", "model": "test-model", "label": "web-rank", "corpus": "web-corpus"},
        )
        self.save()
        staging.stage(self.manifest, self.source, self.destination)
        self.assertEqual(len(list(self.destination.glob("*.safetensors"))), 4)

        # Undeclared/disallowed head name is rejected.
        self.release["heads"]["retention"] = _write_head(
            self.source,
            "retention",
            {"format": "pw-decide-head/1", "model": "test-model", "label": "retention"},
        )
        self.save()
        with self.assertRaisesRegex(ValueError, "must pin"):
            staging.stage(self.manifest, self.source, self.destination)

    def test_cli_runs_cleanly_without_pythonpath_matching_nix_invocation(self):
        script = Path(__file__).with_name("stage-decide-heads.py")
        env = {k: v for k, v in os.environ.items() if k != "PYTHONPATH"}
        result = subprocess.run(
            [sys.executable, str(script), "--manifest", str(self.manifest), "--source", str(self.source), "--destination", str(self.destination)],
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(result.returncode, 0, msg=result.stderr)
        self.assertIn("verified test", result.stdout)


if __name__ == "__main__":
    unittest.main()

"""Release staging must never silently substitute missing or different heads."""
import hashlib
import importlib.util
import json
import os
import shutil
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

    def setup_fixture(self):
        repo_root = Path(__file__).resolve().parents[1]
        scripts = self.root / "scripts"
        scripts.mkdir()
        for name in ("setup-dev.sh", "stage-decide-heads.py"):
            shutil.copyfile(Path(__file__).with_name(name), scripts / name)
        (scripts / "bialy").mkdir()
        shutil.copyfile(
            repo_root / "scripts" / "bialy" / "decision_head_contract.py",
            scripts / "bialy" / "decision_head_contract.py",
        )
        (self.root / "schemas").mkdir()
        shutil.copyfile(
            repo_root / "schemas" / "decision-release-roles.json",
            self.root / "schemas" / "decision-release-roles.json",
        )
        (scripts / "ci_policy").mkdir()
        (scripts / "ci_policy/__init__.py").write_text("")
        (scripts / "ci_policy/download.py").write_text(
            "import hashlib, shutil\n"
            "from pathlib import Path\n"
            "def download_file(url, destination, *, sha256=None, **_kwargs):\n"
            "    with Path('requests').open('a') as log:\n"
            "        log.write(url + '\\n')\n"
            "    src = Path('source') / url.rsplit('/', 1)[-1]\n"
            "    data = src.read_bytes()\n"
            "    if sha256 is not None and hashlib.sha256(data).hexdigest() != sha256:\n"
            "        raise ValueError('download digest mismatch')\n"
            "    Path(destination).write_bytes(data)\n"
            "    return Path(destination)\n"
        )
        self.manifest = self.root / "lycaon/config/packs/painted-wolf/platform/host/decision-release.json"
        self.manifest.parent.mkdir(parents=True)
        self.save()
        (self.root / "lycaon/go.mod").write_text("go 1.26.0\n")
        (self.root / ".bun-version").write_text("1.0.0")
        (self.root / ".node-version").write_text("20.0.0")
        (self.root / "rust-toolchain.toml").write_text('channel = "1.99.0"\n')
        self.cache = self.root / "bin/decide-heads"
        self.calls = self.root / "requests"
        (scripts / "artifact-paths.sh").write_text('export PW_BIN_DIR="$PWD/bin"\n')
        (scripts / "lint-go.sh").write_text("exit 0\n")
        (scripts / "ci_policy" / "host_setup.py").write_text("import sys\nsys.exit(0)\n")
        (scripts / "workflow_lint").mkdir()
        (scripts / "workflow_lint" / "__init__.py").write_text("")
        (scripts / "workflow_lint" / "__main__.py").write_text("import sys\nsys.exit(0)\n")
        (scripts / "generation").mkdir()
        for name in ("generation/run.sh", "gitengine-ensure.sh", "ocrengine-fetch.sh", "licenses-notices.sh"):
            (scripts / name).write_text("exit 0\n")
        (self.root / "lycaon-den").mkdir()
        tools = self.root / "tools"
        tools.mkdir()
        for name, code in {
            "uname": "case $1 in -s) echo Linux;; -m) echo x86_64;; esac",
            "go": "echo go1.26.0", "node": "echo v20.0.0", "rustc": "echo rustc 1.99.0",
            "bun": "echo 1.0.0", "cargo": "exit 0", "direnv": "exit 0",
            "curl": (
                'url="${@: -3:1}"\necho "$url" >> requests\n'
                'cp "source/${url##*/}" "${@: -1}"'
            ),
            "../task": (
                'test "$1" = browser:ensure\n'
                'python3 scripts/stage-decide-heads.py --manifest lycaon/config/packs/painted-wolf/platform/host/decision-release.json '
                '--source "${BIALY_HEADS_DIR:-$PW_BIN_DIR/decide-heads}" --destination engine/heads'
            ),
            "../bin/task": "exit 0",
        }.items():
            tool = tools / name
            tool.parent.mkdir(exist_ok=True)
            tool.write_text("#!/bin/bash\nset -eu\n" + code + "\n")
            tool.chmod(0o755)
        self.env = {
            **{k: v for k, v in os.environ.items() if k != "PYTHONPATH"},
            "BIALY_HEADS_DIR": "",
            "PATH": f"{tools}{os.pathsep}{os.environ['PATH']}",
        }

    def setup_dev(self):
        return subprocess.run(["bash", "scripts/setup-dev.sh"], env=self.env, cwd=self.root,
                              capture_output=True, text=True, check=False)

    def test_full_setup_supplies_a_pinned_release_before_browser_build_then_works_offline(self):
        self.setup_fixture()
        result = self.setup_dev()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual(json.loads((self.destination / "release.json").read_text()), self.release)
        self.assertCountEqual(self.calls.read_text().splitlines(), [
            f"https://huggingface.co/o/heads/resolve/{'a' * 40}/{head}.safetensors" for head in staging.REQUIRED])
        self.calls.unlink()
        shutil.rmtree(self.source)
        shutil.rmtree(self.destination)
        result = self.setup_dev()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.destination / "release.json").exists())
        self.assertFalse(self.calls.exists())

    def test_invalid_download_preserves_previous_release_until_refresh_succeeds(self):
        self.setup_fixture()
        staging.stage(self.manifest, self.source, self.cache)
        prior = {p.name: p.read_bytes() for p in self.cache.iterdir()}
        artifact = self.source / "turn-load.safetensors"
        data = artifact.read_bytes() + b"new weights"
        self.release["heads"]["turn-load"]["sha256"] = hashlib.sha256(data).hexdigest()
        self.save()
        self.assertNotEqual(self.setup_dev().returncode, 0)
        self.assertTrue(self.calls.exists())
        self.assertEqual(prior, {p.name: p.read_bytes() for p in self.cache.iterdir()})
        self.assertTrue((self.destination / "prior-release").exists())
        artifact.write_bytes(data)
        result = self.setup_dev()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((self.destination / artifact.name).read_bytes(), data)

    def test_unpinned_or_unsafe_origin_is_rejected_before_contacting_the_network(self):
        self.setup_fixture()
        self.release["heads"]["unit-rank"]["sha256"] = ""
        self.save()
        self.assertNotEqual(self.setup_dev().returncode, 0)
        self.release["heads"]["unit-rank"]["sha256"] = "a" * 64
        self.release["source"]["heads"]["repo"] = "../somewhere"
        self.save()
        self.assertNotEqual(self.setup_dev().returncode, 0)
        self.assertFalse(self.calls.exists())

    def test_explicit_bundle_is_authoritative_and_never_repaired(self):
        self.setup_fixture()
        self.env["BIALY_HEADS_DIR"] = str(self.source)
        result = self.setup_dev()
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertTrue((self.destination / "release.json").exists())
        (self.source / "unit-rank.safetensors").unlink()
        self.assertNotEqual(self.setup_dev().returncode, 0)
        self.assertFalse(self.cache.exists())
        self.assertFalse(self.calls.exists())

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

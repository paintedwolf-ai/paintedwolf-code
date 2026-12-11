"""Require the source-built application and the owners of its exact native campaign."""
from copy import deepcopy
import hashlib
import json
import os
import stat
from types import SimpleNamespace
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from linux_release.campaign import nix_source_build as builds
from linux_release.installed_cases.development import nix_source_owner as owner
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable
from release_preparation import content_digest

SOURCE, TREE = "a" * 40, "b" * 40
VERSION, SYSTEM = "1.1.0-rc1", "aarch64-linux"
OUTPUT = "/nix/store/" + "1" * 32 + "-painted-wolf-code-" + VERSION
DRV = "/nix/store/" + "2" * 32 + "-painted-wolf-code-" + VERSION + ".drv"


def entry(name, raw):
    return {"path": name, "bytes": len(raw), "sha256": hashlib.sha256(raw).hexdigest()}


class NativeNixSourceBuild(unittest.TestCase):
    def stamp(self, root, *, proof=True, result=OUTPUT, **changes):
        rows = [entry("outputs.txt", (result + "\n").encode())]
        if proof:
            fields = dict(format_version=1, system=SYSTEM, source_commit=SOURCE, source_tree=TREE, run_id=5, run_attempt=1,
                          settings=builds.SETTINGS, output_preexisting=False, local_build_log=True,
                          output=OUTPUT, derivation=DRV)
            raw = json.dumps({**fields, **changes}).encode()
            (root / "source-build.json").write_bytes(raw)
            rows.append(entry("source-build.json", raw))
        record = dict(format_version=1, name="prepared-nix-" + SYSTEM, kind="nix-closure", source_commit=SOURCE,
                      source_tree=TREE, digest=content_digest(rows), files=rows)
        (root / "preparation.json").write_text(json.dumps(record))

    def admit(self, root):
        return builds.admit(root, SOURCE, TREE, SYSTEM, VERSION)

    def test_binds_realization_to_stamped_export_and_requires_local_cache_policy(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.stamp(root)
            self.assertEqual(self.admit(root)["output"], OUTPUT)
            for changes in ({"settings": {**builds.SETTINGS, "substituters": ["https://other.invalid"]}},
                            {"settings": {**builds.SETTINGS, "require_sigs": 1}}, {"local_build_log": False},
                            {"output_preexisting": True}, {"source_tree": SOURCE}, {"system": "x86_64-linux"},
                            {"derivation": DRV.replace(VERSION, "99")}, {"result": OUTPUT + "-other"}):
                with self.subTest(changes=changes), self.assertRaises(ValueError):
                    self.stamp(root, **changes)
                    self.admit(root)
            self.stamp(root)
            (root / "source-build.json").write_text("{}")
            with self.assertRaisesRegex(ValueError, "stamped closure"):
                self.admit(root)
            (root / "source-build.json").unlink()
            self.stamp(root, proof=False)
            self.assertIsNone(self.admit(root))
            with self.assertRaisesRegex(ValueError, "selected native source"):
                builds.admit(root, TREE, SOURCE, SYSTEM, VERSION)

    def test_selects_same_run_and_architecture_server_artifact(self):
        native = dict(repository="owner/repo", repository_id=3, run_id=5, run_attempt=2, artifact_id=11)
        stamp = dict(artifact_id=16, artifact_bytes=100, artifact_sha256="d"*64)
        source = dict(source_commit=SOURCE, source_tree=TREE, version=VERSION)
        api = lambda endpoint: {"head_sha": "c"*40}
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            self.stamp(root)
            with patch.object(builds, "artifact_for_run", return_value=stamp) as select, patch.object(builds, "download") as fetch:
                proof = builds.select(api, native, source, "arm64", root)
                select.assert_called_once_with(api, "owner/repo", 3, 5, "c"*40, "preparation-stamp-prepared-nix-" + SYSTEM)
                fetch.assert_called_once_with({**stamp, "repository": "owner/repo"}, root, limits=builds.LIMITS)
                self.assertEqual((proof["native_artifact_id"], proof["run_id"], proof["stamp"]), (11, 5, stamp))
                self.assertEqual(proof["run_attempt"], 1)
                for changed in ({"run_id": 6}, {"run_attempt": 3}):
                    self.stamp(root, **changed)
                    with self.assertRaisesRegex(ValueError, "another producer"):
                        builds.select(api, native, source, "arm64", root)
                (root / "source-build.json").unlink()
                self.stamp(root, proof=False)
                self.assertIsNone(builds.select(api, native, source, "arm64", root))
                select.side_effect = builds.MissingArtifact("older producer")
                self.assertIsNone(builds.select(api, native, source, "arm64", root))
                select.side_effect = ValueError("ambiguous artifact")
                with self.assertRaisesRegex(ValueError, "ambiguous artifact"):
                    builds.select(api, native, source, "arm64", root)

    def test_root_contract_can_only_join_the_same_native_package_run_and_case(self):
        binding = dict(artifact=dict(id="native.deb", architecture="arm64"), source_commit=SOURCE, execution_nonce="nonce")
        proof = dict(source_commit=SOURCE, source_tree=TREE, system=SYSTEM, run_id=4, run_attempt=2, native_artifact_id=18)
        contract = dict(artifact_id="native.deb", source_commit=SOURCE, execution_nonce="nonce", candidate_selection=dict(
            partial=False, source=dict(source_commit=SOURCE, source_tree=TREE),
            provenance=dict(run_id=4, run_attempt=2, artifact_id=18), nix_source_build=proof))
        self.assertEqual(owner.binding_observation(binding, contract), proof)
        for key, value in (("system", "x86_64-linux"), ("native_artifact_id", 23), ("run_attempt", 3), ("run_id", 3)):
            changed = deepcopy(contract)
            changed["candidate_selection"]["nix_source_build"][key] = value
            with self.subTest(key=key), self.assertRaises(CaseFailed):
                owner.binding_observation(binding, changed)
        with self.assertRaises(CaseFailed):
            owner.binding_observation({**binding, "execution_nonce": "stale"}, contract)
        del contract["candidate_selection"]["nix_source_build"]
        with self.assertRaises(CaseUnavailable):
            owner.binding_observation(binding, contract)
        with tempfile.TemporaryDirectory() as directory, patch.object(owner, "CONTRACT", Path(directory)/"missing"/"contract"):
            with self.assertRaises(CaseUnavailable):
                owner.observation(binding)


    def test_only_a_root_controlled_immutable_contract_is_read(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory).resolve() / "contract.json"
            path.write_text('{"native":"owned"}')
            real_lstat = Path.lstat
            real_fstat = os.fstat
            def owned_lstat(item):
                if item == path.parent:
                    return SimpleNamespace(st_mode=stat.S_IFDIR | 0o755, st_uid=0)
                return real_lstat(item)
            def file_info(fd, *, write=False):
                return SimpleNamespace(st_mode=stat.S_IFREG | (0o644 if write else 0o444), st_uid=0,
                                       st_size=real_fstat(fd).st_size)
            with patch.object(owner, "CONTRACT", path), patch.object(Path, "lstat", owned_lstat):
                with patch.object(owner.os, "fstat", file_info), patch.object(owner, "binding_observation") as bind:
                    owner.observation({"selected": True})
                    bind.assert_called_once_with({"selected": True}, {"native":"owned"})
                with patch.object(owner.os, "fstat", lambda fd: file_info(fd, write=True)), self.assertRaises(CaseFailed):
                    owner.observation({})

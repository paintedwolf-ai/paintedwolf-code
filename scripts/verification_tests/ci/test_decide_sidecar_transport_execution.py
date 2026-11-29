"""Verify the main-only prepared Bialy artifact transport."""

import io
import json
import os
from pathlib import Path
import stat
import tempfile
import unittest
from unittest.mock import Mock, patch
from urllib.error import HTTPError
import warnings
import zipfile

from ci_policy import decide_sidecar, decide_sidecar_transport as transport


NAME = "prepared-bialy-v1-macos15-ARM64-20261002-contents"
HEAD = "a" * 40
TREE = "b" * 40
KEY = "c" * 64


def artifact(name=NAME, run_id=100, artifact_id=200):
    return {
        "id": artifact_id, "name": name, "expired": False, "size_in_bytes": 1024,
        "digest": f"sha256:{'d' * 64}",
        "workflow_run": {"id": run_id, "head_sha": HEAD, "head_branch": "main",
                         "repository_id": transport.REPOSITORY_ID, "head_repository_id": transport.REPOSITORY_ID},
    }


def run(run_id=100, **changes):
    return {
        "id": run_id, "workflow_id": transport.WORKFLOW_ID, "path": transport.WORKFLOW_PATH,
        "head_sha": HEAD, "head_branch": "main", "event": "push", "status": "completed", "conclusion": "success",
        "repository": {"id": transport.REPOSITORY_ID}, "head_repository": {"id": transport.REPOSITORY_ID},
        **changes,
    }


def prepare(directory, features):
    directory.mkdir()
    files = {}
    for name in decide_sidecar.expected_files(features):
        binary = directory / name
        binary.write_text(f"real fixture contents for {name}")
        files[name] = decide_sidecar.file_digest(binary)
    (directory / "manifest.json").write_text(json.dumps({
        "schema": decide_sidecar.SCHEMA, "key": KEY, "producer": {"commit": "e" * 40, "tree": TREE},
        "files": files,
    }))


class DecideSidecarTransportTests(unittest.TestCase):
    def test_newer_different_inputs_bypass_to_earlier_exact_main_publisher(self):
        api = Mock()
        different = artifact(name=NAME + "-newer", run_id=102)
        untrusted = artifact(run_id=101, artifact_id=201)
        exact = artifact()
        api.json.side_effect = [
            {"artifacts": [different, untrusted, exact]},
            run(101, event="workflow_dispatch"), run(),
        ]
        self.assertEqual(transport.select_artifact(api, NAME), exact)
        self.assertEqual([call.args[0] for call in api.json.call_args_list],
                         [f"artifacts?name={NAME}&per_page=8", "runs/101", "runs/100"])

    def test_candidate_artifact_ids_and_source_metadata_are_required(self):
        for bad in ({"expired": True}, {"id": True}, {"size_in_bytes": transport.ARCHIVE_LIMIT + 1},
                    {"digest": "sha256:short"}, {"workflow_run": None}):
            with self.subTest(bad=bad):
                self.assertIsNone(transport.artifact_run({**artifact(), **bad}, NAME))
        for key, value in (("head_sha", "wrong"), ("head_branch", "pr"), ("repository_id", 9),
                           ("head_repository_id", 9), ("id", "100")):
            with self.subTest(key=key):
                entry = artifact()
                entry["workflow_run"][key] = value
                self.assertIsNone(transport.artifact_run(entry, NAME))

    def test_run_must_be_the_exact_successful_main_push_from_pinned_workflow(self):
        metadata = artifact()["workflow_run"]
        for changes in ({"id": 9}, {"workflow_id": 9}, {"path": "arbitrary.yml"}, {"head_sha": "f" * 40},
                        {"head_branch": "fork"}, {"event": "pull_request"}, {"status": "in_progress"},
                        {"conclusion": "failure"}, {"repository": {"id": 9}}, {"head_repository": {"id": 9}}):
            with self.subTest(changes=changes):
                self.assertFalse(transport.trusted_run(metadata, run(**changes)))
        self.assertTrue(transport.trusted_run(metadata, run()))

    def test_exact_miss_does_no_download_and_bounds_distinct_run_reads(self):
        api = Mock()
        entries = [artifact(run_id=100 + number) for number in [1, 1, 2, 3, 4, 5, 6, 7]]
        api.json.side_effect = [{"artifacts": entries}, *(run(n, conclusion="failure") for n in range(101, 105))]
        with tempfile.TemporaryDirectory() as temp:
            directory = Path(temp)
            self.assertEqual(transport.restore(api, NAME, "macos15/20261002", "mlx", directory, directory), {})
            self.assertEqual(list(directory.iterdir()), [])
        self.assertEqual(api.json.call_count, 5)
        api.download.assert_not_called()

    def test_redirect_correlates_exact_id_and_never_forwards_api_token(self):
        api = transport.ActionsAPI("test-token")
        archive_url = "https://asset.example.test/signed.zip"
        with tempfile.TemporaryDirectory() as temp, patch.object(api, "opener") as opener:
            path = Path(temp) / "archive.zip"
            opener.open.side_effect = [
                HTTPError("https://api.github.com", 302, "redirect", {"Location": archive_url}, None),
                io.BytesIO(b"archive"),
            ]
            api.download(12345, path)
            self.assertEqual(path.read_bytes(), b"archive")
            call = opener.open.call_args_list[0].args[0]
            self.assertEqual(call.full_url, f"{transport.API_ROOT}/artifacts/12345/zip")
            self.assertEqual(call.get_header("Authorization"), "Bearer test-token")
            self.assertEqual(opener.open.call_args_list[1].args, (archive_url,))

    def test_restores_exact_valid_linux_and_macos_archives(self):
        for features in ("vulkan", "mlx"):
            with self.subTest(features=features), tempfile.TemporaryDirectory() as temp:
                work = Path(temp)
                origin = work / "origin"
                prepare(origin, features)
                archive = work / "origin.zip"
                with zipfile.ZipFile(archive, "w") as bundle:
                    for entry in origin.iterdir():
                        bundle.write(entry, entry.name)
                exact = artifact()
                exact["digest"] = "sha256:" + decide_sidecar.file_digest(archive)
                api = Mock()
                api.json.side_effect = [{"artifacts": [exact]}, run()]
                api.download.side_effect = lambda _, path: path.write_bytes(archive.read_bytes())
                with patch.object(transport, "git_tree", return_value=TREE) as tree:
                    output = transport.restore(api, NAME, "image", features, work, work)
                tree.assert_called_once_with(work, HEAD)
                self.assertEqual(output["image"], "image")
                payload = output["path"] / KEY
                self.assertEqual(payload.stat().st_mode & 0o777, 0o700)
                self.assertEqual({entry.name: entry.read_bytes() for entry in payload.iterdir()},
                                 {entry.name: entry.read_bytes() for entry in origin.iterdir()})
                self.assertEqual(len(list(work.glob("*download*"))), 0)
                self.assertEqual(api.download.call_args.args[0], exact["id"])

    def test_rejects_bad_archive_digest_path_symlink_duplicate_and_manifest(self):
        for attack in ("tamper", "traversal", "symlink", "duplicate", "oversized", "wrong tree", "file digest"):
            with self.subTest(attack=attack), tempfile.TemporaryDirectory() as temp:
                work = Path(temp)
                origin = work / "origin"
                prepare(origin, "mlx")
                archive = work / "origin.zip"
                if attack == "file digest":
                    (origin / "bialy").write_text("manifest no longer matches")
                with zipfile.ZipFile(archive, "w") as bundle:
                    bundle.write(origin / "manifest.json", "manifest.json")
                    if attack == "symlink":
                        entry = zipfile.ZipInfo("bialy")
                        entry.create_system = 3
                        entry.external_attr = stat.S_IFLNK << 16
                        bundle.writestr(entry, "../../outside")
                    else:
                        bundle.write(origin / "bialy", "../outside" if attack == "traversal" else "bialy")
                    with warnings.catch_warnings():
                        warnings.simplefilter("ignore", UserWarning)
                        bundle.write(origin / "mlx.metallib", "bialy" if attack == "duplicate" else "mlx.metallib")
                exact = artifact()
                if attack != "tamper":
                    exact["digest"] = "sha256:" + decide_sidecar.file_digest(archive)
                with patch.object(transport, "PAYLOAD_LIMIT", 1 if attack == "oversized" else transport.PAYLOAD_LIMIT):
                    with self.assertRaises(ValueError):
                        transport.extract(archive, exact, work / "extracted", "mlx", HEAD if attack == "wrong tree" else TREE)
                self.assertFalse((work / "outside").exists())

    def test_publication_only_accepts_one_compatible_payload_from_checkout_tree(self):
        env = {"RUNNER_OS": "macOS", "RUNNER_ARCH": "ARM64", "ImageOS": "macos15",
               "ImageVersion": "20261002.1", "GITHUB_REPOSITORY": transport.REPOSITORY, "GITHUB_SHA": HEAD}
        with tempfile.TemporaryDirectory() as temp:
            work = Path(temp)
            assets = work / "dir"
            assets.mkdir()
            with patch.object(transport, "git_tree", return_value=TREE), \
                    patch.object(decide_sidecar, "output", return_value=HEAD.encode() + b"\n"), \
                    patch.object(decide_sidecar, "source_digest", return_value="source") as source_digest:
                self.assertEqual(transport.publication(work, assets, {**env, "GITHUB_SHA": "e" * 40}), {})
                source_digest.assert_not_called()
                self.assertRaises(ValueError, transport.publication, work, assets, env)
                prepare(assets / KEY, "mlx")
                outputs = transport.publication(work, assets, env)
                self.assertEqual(outputs["path"], assets / KEY)
                self.assertEqual(outputs["name"], "prepared-bialy-v1-macos15-ARM64-20261002.1-source")

    def test_unavailable_or_invalid_transport_does_not_set_prepared_carriers(self):
        with tempfile.TemporaryDirectory() as temp:
            output = Path(temp) / "outputs"
            for error in (None, ValueError("bad digest")):
                with self.subTest(error=error), patch.dict(os.environ, {"GITHUB_OUTPUT": str(output), "GH_TOKEN": "token"}), \
                        patch.object(transport, "checkout_inputs", return_value=(NAME, "image", "vulkan")), \
                        patch("sys.argv", ["prepared-bialy", "restore", temp]), \
                        patch.object(transport, "restore", return_value={}, side_effect=error):
                    transport.main()
                    self.assertFalse(output.exists())

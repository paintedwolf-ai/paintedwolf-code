"""Unit tests for CF04 family modules (K05, K06, F07) without live sidecars."""

from __future__ import annotations

from contextlib import redirect_stdout
import hashlib
import io
import json
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from catalog_feed_search.families.cf04_common import (
    branch_dir_for_root_id,
    count_workspace_live_watchers,
    sha256_bytes,
    write_sha256sums,
)
from catalog_feed_search.families import cf04_f07, cf04_f07_refined
from catalog_feed_search.families.cf04_f07 import generate_f07_script
from catalog_feed_search.families.cf04_k05 import (
    FILES_PER_DIRECTORY,
    scalefixture_body,
    scalefixture_path,
    write_scalefixture_tree,
)
from catalog_feed_search.families.cf04_k06 import classify_retired_worker_response, generate_k06_spec
from catalog_feed_search.families.cf04_k05_trace import parse_darwin_fs_usage_ops, parse_strace_fixture_ops
from catalog_feed_search.seeds import BASE_SEED_PRIMARY


class TestF07RefinedEvidence(unittest.TestCase):
    def test_detach_requires_preexisting_watches_successful_status_and_exact_cleanup(self) -> None:
        for defect in (None, "absent before detach", "still watched", "detach rejected"):
            with self.subTest(defect=defect):
                roots = []
                client = SimpleNamespace(driver=object())
                sidecar = SimpleNamespace(url="fixture", token="fixture", pid=123, stop=lambda: roots.append("stopped"))

                def create_project(configs):
                    roots.append(Path(configs[0]["path"]))
                    return {"id": "project", "roots": [{"id": "surviving"}]}

                def attach_root(_pid, path, *, label):
                    self.assertEqual(label, "detached")
                    roots.append(path)
                    return SimpleNamespace(status=201, json_body={"roots": [{"id": "detached", "path": str(path)}]})

                def detach_root(pid, rid, *, force):
                    self.assertEqual((pid, rid, force), ("project", "detached", True))
                    return SimpleNamespace(status=409 if defect == "detach rejected" else 204)

                def read_watches(_pid):
                    counts.append(1)
                    if len(counts) == 1:
                        return []
                    watched = [roots[0]]
                    if len(counts) == 2 and defect != "absent before detach":
                        watched.extend((roots[1], roots[1] / "sub"))
                    if len(counts) > 2 and defect == "still watched":
                        watched.append(roots[1] / "sub")
                    return [{"ino": path.stat().st_ino} for path in watched]

                counts = []
                client.create_project = create_project
                client.attach_root = attach_root
                client.detach_root = detach_root
                with patch.object(cf04_f07_refined, "start_sidecar", return_value=sidecar), \
                        patch.object(cf04_f07_refined, "CF04SidecarClient", return_value=client), \
                        patch.object(cf04_f07_refined, "wait_root_watch_state"), \
                        patch.object(cf04_f07_refined, "wait_catalog_settled"), \
                        patch.object(cf04_f07_refined.time, "sleep"), \
                        patch.object(cf04_f07_refined, "read_linux_inotify_entries", side_effect=read_watches):
                    report = cf04_f07_refined.run_linux_inode_detach_check(Path("engine"), Path("product"))
                self.assertEqual(report["verdict"], "PASS" if defect is None else "DEFECT")
                self.assertEqual(report["attached_has_detached_sub"], defect != "absent before detach")
                self.assertEqual(report["detached_root_leaked"], defect == "still watched")
                self.assertEqual(len(report["samples_after_detach"]), 4)
                self.assertEqual(roots[-1], "stopped")

    def test_mount_exit_and_sse_resync_do_not_prove_recovery(self) -> None:
        report = {"check": "F07-2-linux-mountinfo-unmount-remount", "verdict": "PASS"}
        args = (Path("engine"), Path("product"), Path("harness"))
        for child_status in (0, 1):
            result = SimpleNamespace(returncode=child_status, stdout=json.dumps(report), stderr="runtime details")
            with patch.object(cf04_f07_refined.subprocess, "run", return_value=result):
                observed = cf04_f07_refined.run_linux_mountinfo_unmount_check(*args)
            self.assertEqual(observed["verdict"], "PASS" if child_status == 0 else "BLOCKED")

        resync = {"topic": "source_changed", "data": {"resync": True}}
        other = {"topic": "source_changed", "data": {"changes": [{"path": "other.txt"}]}}
        exact = {"topic": "source_changed", "data": {"changes": [{"path": "./post_remount.txt"}]}}
        for frames, expected in (([resync, other], False), ([resync, other, exact], True)):
            def wait(predicate, *, max_wait_s):
                self.assertEqual(max_wait_s, 8)
                return frames, predicate(frames)
            self.assertEqual(
                cf04_f07_refined._wait_sse_path(SimpleNamespace(wait_for_frames=wait), "post_remount.txt", max_wait_s=8),
                (expected, frames),
            )

    def test_cli_persists_blocked_witness_and_fails_admission(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, redirect_stdout(io.StringIO()), \
                patch.object(cf04_f07_refined.platform, "system", return_value="Linux"), \
                patch.object(cf04_f07_refined, "run_linux_inode_detach_check", return_value={"verdict": "PASS"}), \
                patch.object(cf04_f07_refined, "run_linux_mountinfo_unmount_check", return_value={"verdict": "BLOCKED"}), \
                patch.object(cf04_f07_refined, "collect_run_provenance"), \
                patch.object(cf04_f07_refined, "finalize_family_evidence") as finalize:
            status = cf04_f07_refined.main(["--engine-bin", "engine", "--d1-worktree", "product", "--out-dir", tmp])
            saved = json.loads((Path(tmp) / "f07_refined_results.json").read_text())
        self.assertEqual(status, 1)
        self.assertEqual(saved["f07_2_mountinfo_unmount"]["verdict"], "BLOCKED")
        finalize.assert_called_once()


class TestF07LifecycleEvidence(unittest.TestCase):
    def test_watcher_lifecycle_moves_bytes_and_detaches_only_the_attributed_root(self) -> None:
        for defect in (None, "no attributed second root", "stale root identity", "missing write frame"):
            with self.subTest(defect=defect), tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp)
                root = work / "root0"
                second = work / "root1-3"
                driver = object()
                client = Mock(driver=driver)
                client.create_project.return_value = {"id": "project", "roots": [{"id": "root0"}]}
                client.attach_root.return_value = SimpleNamespace(status=201, json_body={"roots": [
                    {"id": "root1", "path": str(work / "other" if defect == "no attributed second root" else second)},
                ]})
                client.detach_root.return_value = SimpleNamespace(status=204)
                root_rows = [{"id": "root0", "watch": {"state": "live"}}]
                second_rows = root_rows + [{"id": "root1", "watch": {"state": "live"}}]
                workspace = {"roots": [{"id": "new", "watch": {"state": "live"}}]} if defect == "stale root identity" else {"roots": root_rows}
                client.get_source_workspace.side_effect = [SimpleNamespace(status=200, json_body=workspace),
                                                           SimpleNamespace(status=200, json_body={"roots": root_rows})]

                def read(_project_id, root_id, path):
                    self.assertEqual((root_id, path), ("root0", "main.txt"))
                    file = root / path
                    if not file.exists():
                        self.assertTrue((work / "root0-moved-2" / path).is_file())
                        return SimpleNamespace(status=404, json_body={})
                    return SimpleNamespace(status=200, json_body={"sha256": sha256_bytes(file.read_bytes())})

                def browse(_project_id, root_id, path):
                    self.assertEqual((root_id, path), ("root0", "."))
                    self.assertFalse(root.exists())
                    return SimpleNamespace(status=404)

                def frames(predicate, *, max_wait_s):
                    self.assertEqual(max_wait_s, 8.0)
                    self.assertEqual((root / "edit_1.txt").read_bytes(), b"edit-1\n")
                    change_path = "different.txt" if defect == "missing write frame" else "./edit_1.txt"
                    observed = [{"topic": "source_changed", "data": {"changes": [{"path": change_path}]}}]
                    return observed, predicate(observed)

                client.get_source_file.side_effect = read
                client.browse_dir.side_effect = browse
                subscriber = Mock()
                subscriber.wait_ready.return_value = True
                subscriber.wait_for_frames.side_effect = frames
                with patch.object(cf04_f07, "LiveSSESubscriber", return_value=subscriber), \
                        patch.object(cf04_f07, "count_linux_inotify_watches", side_effect=[0, 1, 1, 3, 1]), \
                        patch.object(cf04_f07, "wait_catalog_settled") as settled, \
                        patch.object(cf04_f07, "wait_root_watch_state",
                                     side_effect=[(True, {"roots": root_rows}), (True, {"roots": second_rows})]):
                    report = cf04_f07._run_f07_lifecycle_instance(
                        client, 123, "http://127.0.0.1", "fixture", work, name="controlled",
                        selector={"seed": "fixed"}, steps=("attach", "write_observe", "move_away_and_back", "attach_second_then_detach"),
                    )
                self.assertEqual(report["verdict"], "PASS" if defect is None else "DEFECT")
                self.assertEqual((root / "main.txt").read_bytes(), b"f07-controlled-initial\n")
                self.assertEqual(report["step_logs"][2]["read_during_status"], 404)
                self.assertEqual(report["step_logs"][2]["read_after_status"], 200)
                subscriber.close.assert_called_once()
                client.delete_project_async.assert_called_once()
                settled.assert_called_once()
                if defect == "no attributed second root":
                    client.detach_root.assert_not_called()
                    self.assertEqual(report["defects"][-1]["code"], "second_root_not_attributed")
                else:
                    client.detach_root.assert_called_once_with("project", "root1", force=True)


class TestCF04GeneratorsAndHelpers(unittest.TestCase):
    def test_branch_dir_for_root_id_matches_go_sha256(self) -> None:
        rid = "root-abc"
        want = "root-" + hashlib.sha256(rid.encode("utf-8")).hexdigest()
        self.assertEqual(branch_dir_for_root_id(rid), want)
        with self.assertRaises(ValueError):
            branch_dir_for_root_id("   ")

    def test_count_workspace_live_watchers(self) -> None:
        ws = {
            "roots": [
                {"id": "r1", "watch": {"state": "live"}},
                {"id": "r2", "watch": {"state": "partial"}},
                {"id": "r3", "watch": {"state": "faulted"}},
                {"id": "r4", "watch": {"state": "unwatched"}},
            ]
        }
        summary = count_workspace_live_watchers(ws)
        self.assertEqual(summary["root_count"], 4)
        self.assertEqual(summary["live_or_partial_count"], 2)
        self.assertEqual(summary["faulted_count"], 1)
        self.assertEqual(summary["unwatched_count"], 1)

    def test_k06_spec_deterministic_and_within_ledger_ranges(self) -> None:
        s1 = generate_k06_spec(BASE_SEED_PRIMARY, 0)
        s2 = generate_k06_spec(BASE_SEED_PRIMARY, 0)
        self.assertEqual(s1, s2)
        for i in range(100):
            spec = generate_k06_spec(BASE_SEED_PRIMARY, i)
            self.assertGreaterEqual(spec.root_count, 1)
            self.assertLessEqual(spec.root_count, 4)
            self.assertGreaterEqual(spec.worker_count, 0)
            self.assertLessEqual(spec.worker_count, 2)

    def test_f07_script_deterministic_and_within_ledger_ranges(self) -> None:
        s1 = generate_f07_script(BASE_SEED_PRIMARY, 7)
        s2 = generate_f07_script(BASE_SEED_PRIMARY, 7)
        self.assertEqual(s1, s2)
        for i in range(40):
            spec = generate_f07_script(BASE_SEED_PRIMARY, i)
            self.assertGreaterEqual(len(spec.steps), 1)
            self.assertLessEqual(len(spec.steps), 6)
            self.assertEqual(spec.steps[0], "attach")

    def test_scalefixture_exact_parity_with_go(self) -> None:
        self.assertEqual(scalefixture_path(0), "g000/d000/f000.go")
        self.assertEqual(scalefixture_path(1), "g000/d000/f001.ts")
        self.assertEqual(scalefixture_path(FILES_PER_DIRECTORY), "g000/d001/f000.go")
        self.assertEqual(scalefixture_path(FILES_PER_DIRECTORY * 50), "g001/d000/f000.go")
        b0 = scalefixture_body(0)
        self.assertEqual(len(b0), 128)
        self.assertTrue(b0.startswith(b"// scale fixture file 0\n"))
        self.assertTrue(b0.endswith(b"\n"))

        with tempfile.TemporaryDirectory() as tmp:
            shape = write_scalefixture_tree(Path(tmp) / "tree", 2 * FILES_PER_DIRECTORY + 7)
            self.assertEqual(shape.files, 1007)
            self.assertEqual(shape.leaf_directories, 3)
            self.assertEqual(shape.group_directories, 1)
            self.assertEqual(shape.total_directories, 5)
            self.assertTrue((Path(tmp) / "tree" / "g000/d002/f006.ts").is_file())

    def test_write_sha256sums(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "a.txt").write_bytes(b"alpha")
            (root / "sub").mkdir()
            (root / "sub" / "b.txt").write_bytes(b"beta")
            sums = write_sha256sums(root)
            lines = sums.read_text(encoding="utf-8").strip().splitlines()
            self.assertEqual(len(lines), 2)
            self.assertIn(f"{sha256_bytes(b'alpha')}  a.txt", lines)
            self.assertIn(f"{sha256_bytes(b'beta')}  sub/b.txt", lines)

    def test_classify_retired_worker_response_positive_and_negative_controls(self) -> None:
        trunk_bytes = b"trunk content\n"
        trunk_sha = sha256_bytes(trunk_bytes)

        # Positive control 1: conforming raw D1 project-root fallback (corroborated workspace_id + path + digest)
        kind, rec = classify_retired_worker_response(
            retired_worker_id="w-1",
            expected_root_id="r-1",
            expected_path="target.txt",
            expected_workspace_id="ws-primary-1",
            expected_trunk_sha256=trunk_sha,
            status=200,
            json_body={
                "workspace_kind": "project",
                "workspace_id": "ws-primary-1",
                "path": "target.txt",
                "sha256": trunk_sha,
                "content": trunk_bytes.decode("utf-8"),
            },
            body_text="{}",
        )
        self.assertEqual(kind, "observation")
        self.assertEqual(rec["code"], "retired_worker_raw_api_project_fallback")

        # Positive control 2: explicit documented unavailable response
        kind, rec = classify_retired_worker_response(
            retired_worker_id="w-1",
            expected_root_id="r-1",
            expected_path="target.txt",
            expected_workspace_id="ws-primary-1",
            expected_trunk_sha256=trunk_sha,
            status=410,
            json_body={"code": "worker_workspace_unavailable", "message": "retired"},
            body_text="{}",
        )
        self.assertEqual(kind, "observation")
        self.assertEqual(rec["code"], "retired_worker_explicit_unavailable")

        # Negative control 1: arbitrary 404 code must NOT be accepted as documented unavailable
        kind, rec = classify_retired_worker_response(
            retired_worker_id="w-1",
            expected_root_id="r-1",
            expected_path="target.txt",
            expected_workspace_id="ws-primary-1",
            expected_trunk_sha256=trunk_sha,
            status=404,
            json_body={"code": "project_not_found"},
            body_text="{}",
        )
        self.assertEqual(kind, "defect")
        self.assertEqual(rec["code"], "retired_worker_unexpected_http_error")

        # Negative control 2: HTTP 200 with mismatched workspace_id when root_id is omitted
        kind, rec = classify_retired_worker_response(
            retired_worker_id="w-1",
            expected_root_id="r-1",
            expected_path="target.txt",
            expected_workspace_id="ws-primary-1",
            expected_trunk_sha256=trunk_sha,
            status=200,
            json_body={
                "workspace_kind": "project",
                "workspace_id": "ws-wrong",
                "path": "target.txt",
                "sha256": trunk_sha,
                "content": trunk_bytes.decode("utf-8"),
            },
            body_text="{}",
        )
        self.assertEqual(kind, "defect")
        self.assertEqual(rec["code"], "retired_worker_invalid_200_response")

        # Negative control 3: HTTP 200 with mismatched content digest
        kind, rec = classify_retired_worker_response(
            retired_worker_id="w-1",
            expected_root_id="r-1",
            expected_path="target.txt",
            expected_workspace_id="ws-primary-1",
            expected_trunk_sha256=trunk_sha,
            status=200,
            json_body={
                "workspace_kind": "project",
                "root_id": "r-1",
                "path": "target.txt",
                "sha256": trunk_sha,
                "content": "corrupted body\n",
            },
            body_text="{}",
        )
        self.assertEqual(kind, "defect")
        self.assertEqual(rec["code"], "retired_worker_invalid_200_response")

        # Negative control 4: malformed non-JSON body or unexpected HTTP 500
        kind, rec = classify_retired_worker_response(
            retired_worker_id="w-1",
            expected_root_id="r-1",
            expected_path="target.txt",
            expected_workspace_id="ws-primary-1",
            expected_trunk_sha256=trunk_sha,
            status=200,
            json_body=None,
            body_text="not-json",
        )
        self.assertEqual(kind, "defect")
        self.assertEqual(rec["code"], "retired_worker_malformed_response")

    def test_parse_strace_fixture_ops_positive_and_negative_controls(self) -> None:
        root = Path("/tmp/fixroot")
        sample = "\n".join(
            [
                '101 getdents64(5</tmp/fixroot>, 0x1, 8192) = 128',
                '101 getdents64(5</tmp/fixroot>, 0x1, 8192) = 0',
                '102 getdents64(6</tmp/fixroot/sub>, 0x1, 8192 <unfinished ...>',
                '102 <... getdents64 resumed>) = 64',
                '101 getdents64(7</etc>, 0x1, 8192) = 512',
                '101 newfstatat(6</tmp/fixroot/sub>, "a.go", {st_mode=S_IFREG}, 0) = 0',
                '101 newfstatat(AT_FDCWD</home/user>, "/tmp/fixroot/sub/b.go", {st_mode=S_IFREG}, AT_SYMLINK_NOFOLLOW) = 0',
                '101 newfstatat(AT_FDCWD, "/tmp/fixroot/sub", {st_mode=S_IFDIR}, 0) = 0',
                '101 newfstatat(5</tmp/fixroot>, ".git", 0x0, 0) = -1 ENOENT (No such file or directory)',
            ]
        )
        obs = parse_strace_fixture_ops(
            sample,
            root,
            known_dir_rels={".", "sub"},
            known_file_rels={"sub/a.go", "sub/b.go"},
        )
        self.assertEqual(obs["status"], "ok")
        self.assertEqual(obs["distinct_directories_read"], 2)
        self.assertEqual(obs["productive_dir_read_calls"], 2)
        self.assertEqual(obs["eof_dir_read_calls"], 1)
        self.assertEqual(obs["failed_dir_read_calls"], 0)
        self.assertEqual(obs["per_file_metadata_reads"], 2)
        self.assertEqual(obs["distinct_known_files_statted"], 2)
        self.assertEqual(obs["known_directory_metadata_reads"], 1)
        self.assertEqual(obs["unsuccessful_or_unknown_lookups"], 1)

        # Negative control 1: empty trace -> unknown
        empty = parse_strace_fixture_ops("", root, known_dir_rels={"."}, known_file_rels=set())
        self.assertEqual(empty["status"], "unknown")

        # Negative control 2: trace containing ONLY unrelated lines -> unknown (Decision 055)
        unrelated = parse_strace_fixture_ops(
            '101 getdents64(7</etc>, 0x1, 8192) = 512\n101 newfstatat(AT_FDCWD</>, "/etc/hosts", {}, 0) = 0\n',
            root,
            known_dir_rels={"."},
            known_file_rels=set(),
        )
        self.assertEqual(unrelated["status"], "unknown")

    def test_parse_darwin_fs_usage_ops_positive_and_negative_controls(self) -> None:
        root = Path("/private/tmp/fsu-test")
        sample = "\n".join(
            [
                "23:15:46.181  open             F=3  (R__X)  private/tmp/fsu-test   0.000010 python3.1",
                "23:15:46.182  getdirentries64  F=3  B=0x60                         0.000010 python3.1",
                "23:15:46.183  getdirentries64  F=3  B=0x0                          0.000010 python3.1",
                "23:15:46.184  lstat64                       private/tmp/fsu-test/a.txt   0.000010 python3.1",
                "23:15:46.185  lstat64         [  2]         private/tmp/fsu-test/.git    0.000010 python3.1",
            ]
        )
        obs = parse_darwin_fs_usage_ops(sample, root, known_dir_rels={"."}, known_file_rels={"a.txt"})
        self.assertEqual(obs["status"], "ok")
        self.assertEqual(obs["distinct_directories_read"], 1)
        self.assertEqual(obs["productive_dir_read_calls"], 1)
        self.assertEqual(obs["eof_dir_read_calls"], 1)
        self.assertEqual(obs["per_file_metadata_reads"], 1)
        self.assertEqual(obs["unsuccessful_or_unknown_lookups"], 1)

        self.assertEqual(parse_darwin_fs_usage_ops("", root, known_dir_rels={"."})["status"], "unknown")
        self.assertEqual(
            parse_darwin_fs_usage_ops("23:15:46.184 lstat64 private/etc/hosts 0.000010 python3.1\n", root, known_dir_rels={"."})["status"],
            "unknown",
        )



class TestF07QualificationReceipt(unittest.TestCase):
    def test_cli_fails_if_real_mount_witness_is_blocked(self) -> None:
        healthy = {"name": "source lifecycle", "verdict": "PASS", "defects": []}
        for mount in (
            {"name": "real mount", "verdict": "PASS", "defects": []},
            {"name": "real mount", "verdict": "BLOCKED", "defects": [{"code": "unshare_unavailable"}]},
        ):
            with self.subTest(verdict=mount["verdict"]), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                output = io.StringIO()
                with (
                    patch.object(cf04_f07, "start_sidecar") as start,
                    patch.object(cf04_f07, "collect_run_provenance"),
                    patch.object(cf04_f07, "finalize_family_evidence") as evidence,
                    patch.object(cf04_f07, "_run_f07_lifecycle_instance", return_value=healthy),
                    patch.object(cf04_f07.platform, "system", return_value="Linux"),
                    patch.object(cf04_f07, "_run_linux_real_mount_outage_edge", return_value=mount),
                    redirect_stdout(output),
                ):
                    sidecar = start.return_value
                    sidecar.launch_receipt.return_value = {"kind": "fixture"}
                    sidecar.url = "http://127.0.0.1:12345"
                    sidecar.token = "fixture"
                    status = cf04_f07.main([
                        "--engine-bin", str(root / "sidecar"), "--d1-worktree", directory,
                        "--out-dir", directory, "--instances", "1",
                    ])
                failed = int(mount["verdict"] == "BLOCKED")
                self.assertEqual(status, failed)
                summary = json.loads(output.getvalue())
                self.assertEqual(summary["generated_passed"], 1)
                self.assertEqual(summary["edges_passed"], 4 - failed)
                self.assertEqual(summary["edges_failed"], failed)
                recorded = json.loads((root / "f07_results.json").read_text())
                self.assertEqual(recorded["edge_results"][-1], mount)
                artifacts = evidence.call_args.args[2]
                if failed:
                    self.assertEqual(summary["defect_counts"], {"unshare_unavailable": 1})
                    self.assertEqual(json.loads(artifacts["f07_shrunk_failure"].read_text()), mount)
                else:
                    self.assertEqual(summary["defect_counts"], {})
                    self.assertNotIn("f07_shrunk_failure", artifacts)
                sidecar.stop.assert_called_once_with()


if __name__ == "__main__":
    unittest.main()

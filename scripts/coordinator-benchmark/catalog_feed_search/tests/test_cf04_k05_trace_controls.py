"""Controls for CLI qualification, trace collection, and independent index evidence."""

import contextlib
import io
import json
from pathlib import Path
import signal
import sqlite3
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from catalog_feed_search.families import cf04_k05_trace as trace


def _trace_text(root, *, stat_files=False):
    # Match the resolved descriptor paths reported by strace -y through a symlinked temp root.
    root = root.resolve()
    directories = [root, *(p for p in root.rglob("*") if p.is_dir())]
    reads = [f"41 getdents64(7<{d}>, 0x1, 8192) = 64" for d in directories]
    if stat_files:
        reads.extend(f'41 newfstatat(AT_FDCWD</>, "{p}", {{}}) = 0' for p in root.rglob("*") if p.is_file())
    return "\n".join(reads) + "\n"


def _write_index(path, files):
    with contextlib.closing(sqlite3.connect(path)) as db:
        db.executescript("""
            CREATE TABLE meta (id INTEGER, revision INTEGER, complete INTEGER);
            INSERT INTO meta VALUES (1, 8, 1);
            CREATE TABLE nodes (is_dir INTEGER, indexed INTEGER, regular INTEGER);
            INSERT INTO nodes VALUES (1, 1, 0), (0, 0, 1);
            CREATE TABLE faults (name TEXT);
            CREATE TABLE frontier (name TEXT);
        """)
        db.executemany("INSERT INTO nodes VALUES (0,1,1)", [()] * files)
        db.commit()


class TestK05TraceControls(unittest.TestCase):
    def test_streamed_trace_preserves_scoping_and_interleaved_syscalls(self):
        with tempfile.TemporaryDirectory() as tmp:
            target = Path(tmp) / "fixture"
            target.mkdir()
            alias = Path(tmp) / "alias"
            alias.symlink_to(target, target_is_directory=True)
            root = alias.resolve()
            path = Path(tmp) / "capture"
            unknown = trace.parse_strace_fixture_ops_file(path, root)
            self.assertEqual(unknown["status"], "unknown")
            data = "\n".join((
                f"41 getdents64(3<{root}>, 0x1, 8192 <unfinished ...>",
                f'44 newfstatat(3<{root}>, "entry.txt", {{}}) = 0',
                "41 <... getdents64 resumed>) = 128",
                f"44 getdents64(3<{root}>, 0x1, 8192) = 0",
                f"44 getdents64(3<{root}>, 0x1, 8192) = -1",
                f'44 newfstatat(AT_FDCWD</>, "{root}", {{}}) = 0',
                f'44 newfstatat(AT_FDCWD</>, "{root}/.git", {{}}) = -1',
                f'45 statx(3<{root}>, "unexpected.txt", {{}}) = 0',
                f"45 getdents64(9<{root}-other>, 0x1, 8192) = 0",
            ))
            path.write_text(data)
            observed = trace.parse_strace_fixture_ops_file(path, alias, known_file_rels={"entry.txt"})
            self.assertEqual(observed, trace.parse_strace_fixture_ops(data, root, known_file_rels={"entry.txt"}))
            self.assertEqual(observed["distinct_directories_read"], 1)
            self.assertEqual(observed["per_file_metadata_reads"], 1)
            self.assertEqual(observed["eof_dir_read_calls"], 1)
            self.assertEqual(observed["failed_dir_read_calls"], 1)
            self.assertEqual(observed["known_directory_metadata_reads"], 1)
            self.assertEqual(observed["unsuccessful_or_unknown_lookups"], 2)

    def test_index_evidence_distinguishes_missing_partial_and_exact_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            config = Path(tmp)
            (config / "broken.db").write_bytes(b"not an index")
            (config / "empty.db").touch()
            _write_index(config / "store.db", 100)
            self.assertEqual(trace._read_sidecar_index_db_counters(config, 3)["status"], "unknown")
            _write_index(config / "older.db", 2)
            _write_index(config / "partial.db", 1)
            self.assertEqual(trace._read_sidecar_index_db_counters(config, 3)["db_name"], "older.db")
            _write_index(config / "settled.db", 3)
            exact = trace._read_sidecar_index_db_counters(config, 3)
            self.assertEqual(exact["db_name"], "settled.db")
            self.assertEqual(exact["admitted_file_nodes"], 3)
            self.assertEqual(exact["published_revisions"], 8)
            self.assertEqual(exact["meta_complete"], 1)
            self.assertEqual(exact["frontier_remaining"], 0)

    def test_linux_controls_grade_yielding_a_trace_and_own_process_cleanup(self):
        for fault in (None, "early cutoff", "wrong trace", "not linux"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp)
                proc = Mock(pid=301, wait=Mock(side_effect=[subprocess.TimeoutExpired("strace", 8), 0]))
                client = Mock()
                client.create_project.return_value = {"id": "p", "roots": [{"id": "r"}]}

                def run(cmd, **kwargs):
                    target = Path(cmd[cmd.index("-o") + 1])
                    target.write_text(_trace_text(Path(cmd[-1]), stat_files="os.lstat" in cmd[-2]))
                    return SimpleNamespace(returncode=0)

                def spawn(cmd, *, env, **kwargs):
                    output = Path(cmd[cmd.index("-o") + 1])
                    cfg = Path(env["LYCAON_CONFIG_DIR"])
                    _write_index(cfg / "index.db", 50)
                    output.write_text("" if fault == "wrong trace" else _trace_text(cfg.parent / "sidecar-tree"))
                    self.assertEqual(env["LYCAON_LLM_MOCK"], "1")
                    self.assertTrue(kwargs["start_new_session"])
                    return proc

                resp = io.BytesIO()
                resp.status = 200
                with patch.object(trace.platform, "system", return_value="Other" if fault == "not linux" else "Linux"), \
                        patch.object(trace.subprocess, "run", side_effect=run), patch.object(trace.subprocess, "Popen", side_effect=spawn), \
                        patch.object(trace.urllib.request, "urlopen", return_value=resp), patch.object(trace.os, "killpg") as kill, \
                        patch.object(trace, "CF04SidecarClient", return_value=client), \
                        patch.object(trace, "wait_catalog_settled", return_value=(fault != "early cutoff", 1, {"file_count": 50})), \
                        patch.object(trace, "collect_run_provenance", return_value={}), \
                        patch.object(trace, "finalize_family_evidence") as finalize, contextlib.redirect_stdout(io.StringIO()):
                    rc = trace.main(["--engine-bin", str(work / "engine"), "--d1-worktree", str(work), "--out-dir", str(work / "out")])
                self.assertEqual(rc, int(fault is not None))
                report = json.loads((work / "out/k05_trace_controls.json").read_text())
                if fault == "not linux":
                    self.assertEqual(report["status"], "unknown")
                    kill.assert_not_called()
                else:
                    self.assertTrue(report["controls"]["all_controls_passed"])
                    self.assertEqual(report["d1_small_fixture_trace"]["index_db_counters"]["admitted_file_nodes"], 50)
                    self.assertEqual([call.args for call in kill.call_args_list], [(301, signal.SIGINT), (301, signal.SIGTERM)])
                    finalize.assert_called_once()

    def test_scale_requires_typed_incomplete_brackets_and_exact_other_project_hit(self):
        for fault in (None, "missing coverage", "wrong hit", "other unready", "truncated trace"):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                work = Path(tmp)
                client = Mock()
                client.create_project.side_effect = [{"id": "other", "roots": [{"id": "ready"}]},
                                                     {"id": "scale", "roots": [{"id": "target"}]}]
                client.browse_dir.return_value = SimpleNamespace(status=200, json_body={"entries": [{"name": "g000"}]})
                client.get_source_file.return_value = SimpleNamespace(status=200)
                client.driver.search_raw.return_value = {"hits": [{"project_id": "wrong" if fault == "wrong hit" else "other",
                                                                     "path": "ping.txt"}]}

                def snapshot(complete):
                    coverage = {"root_id": "target", "state": "ready" if complete is True else "building"}
                    if isinstance(complete, bool):
                        coverage["discovery_complete"] = complete
                    return SimpleNamespace(status=200, json_body={"coverage": [coverage], "revision": 42,
                                                                   "roots": [{"root_id": "target", "file_count": 4}]})

                incomplete = snapshot(False)
                states = [incomplete, snapshot(None if fault == "missing coverage" else False)]
                if fault != "other unready":
                    states.extend([incomplete, incomplete])
                client.get_source_index.side_effect = [*states, snapshot(True)]

                def spawn(cmd, *, env, **kwargs):
                    target = Path(cmd[cmd.index("-o") + 1])
                    if fault != "truncated trace":
                        target.write_text(_trace_text(target.parent / target.stem))
                    _write_index(Path(env["LYCAON_CONFIG_DIR"]) / "index.db", 4)
                    return Mock(pid=301)

                response = io.BytesIO()
                response.status = 200
                with patch.object(trace, "CF04SidecarClient", return_value=client), \
                        patch.object(trace, "collect_run_provenance", return_value={}), patch.object(trace, "finalize_family_evidence"), \
                        patch.object(trace.os, "killpg") as kill, patch.object(trace.subprocess, "Popen", side_effect=spawn), \
                        patch.object(trace.threading, "Event"), patch.object(trace.urllib.request, "urlopen", return_value=response), \
                        patch.object(trace, "wait_catalog_settled", return_value=(fault != "other unready", 1, {})), \
                        contextlib.redirect_stdout(io.StringIO()):
                    rc = trace.main(["--engine-bin", str(work / "engine"), "--d1-worktree", str(work), "--out-dir", str(work / "out"),
                                     "--scale-sizes", "4"])
                self.assertEqual(rc, int(fault is not None))
                trial = json.loads((work / "out/k05_strace_scale_results.json").read_text())["results"][0]
                self.assertEqual(trial["settled_file_count"], 4)
                self.assertEqual(trial["tree_shape"]["files"], 4)
                self.assertEqual(trial["index_db_counters"]["frontier_remaining"], 0)
                self.assertEqual(trial["foreground_browse"]["causally_during_walk"], fault != "missing coverage")
                self.assertEqual(trial["other_project_ready_before_scale"], fault != "other unready")
                kill.assert_called_once_with(301, signal.SIGINT)

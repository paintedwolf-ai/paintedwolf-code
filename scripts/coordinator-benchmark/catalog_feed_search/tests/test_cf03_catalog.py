"""Unit tests for CF03 sidecar family modules, shrinking, incident replays, and evidence manifests."""

from __future__ import annotations

from contextlib import ExitStack, nullcontext, redirect_stderr, redirect_stdout
import hashlib
import io
import json
import os
from pathlib import Path
import sqlite3
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch
import urllib.error
import urllib.parse

from catalog_feed_search.checker import CatalogItem, ProductCatalogAnswer
from catalog_feed_search.checker_types import CheckResult, Verdict
from catalog_feed_search.driver_provenance import BinaryProvenance, RunProvenance
from catalog_feed_search.driver_sidecar import SidecarDriver
from catalog_feed_search.families import cf03_cli
from catalog_feed_search.families.cf03_common import (
    FamilyReport,
    ManagedSidecar,
    pick_free_port,
    shrink_catalog_failure,
    write_sha256sums,
)
from catalog_feed_search.families.cf03_k01_k02 import run_k01_sidecar, run_k02_sidecar
from catalog_feed_search.families.cf03_k03_k04_k07 import (
    _inspect_snapshot_db,
    run_k03_sidecar,
    run_k04_sidecar,
    run_k07_sidecar,
)
from catalog_feed_search.generators import BoundaryConfig, TreeEntrySpec, TreeSpec
from catalog_feed_search.references import reference_walk
from catalog_feed_search.seeds import BASE_SEED_PRIMARY, ReplaySelector


class _FakeSidecarTransport:
    """Deterministic in-memory HTTP transport mimicking D1 /v1 catalog, browse, & walk endpoints."""

    def __init__(self, boundary_cfg: BoundaryConfig, *, db_path: Path | None = None) -> None:
        self._boundary = boundary_cfg
        self._db_path = db_path
        self._projects: dict[str, dict[str, Path]] = {}
        self._project_sigs: dict[str, tuple[int, tuple[str, ...]]] = {}
        self._counter = 0
        self._snap_seq = 0
        self._rev = 1

    def _current_rev(self, pid: str) -> int:
        root_map = self._projects[pid]
        sig_parts: list[str] = []
        for rid, rpath in sorted(root_map.items()):
            if not os.access(rpath, os.R_OK | os.X_OK):
                sig_parts.append(f"{rid}:unreadable")
            else:
                files, failed_d, bounded_d = self._safe_walk_files(rpath)
                sig_parts.append(f"{rid}:{failed_d}:{bounded_d}:{','.join(files)}")
        sig = tuple(sig_parts)
        prev = self._project_sigs.get(pid)
        if prev is None:
            self._project_sigs[pid] = (self._rev, sig)
            return self._rev
        if prev[1] != sig:
            self._rev += 1
            self._project_sigs[pid] = (self._rev, sig)
            return self._rev
        return prev[0]

    def request(self, path: str, body: dict[str, object] | None = None, *, method: str = "GET") -> dict[str, object]:
        parsed = urllib.parse.urlsplit(path)
        qs = urllib.parse.parse_qs(parsed.query)
        if parsed.path == "/v1/projects" and method == "POST":
            self._counter += 1
            pid = f"proj-{self._counter}"
            roots_in = (body or {}).get("roots") or []
            root_map: dict[str, Path] = {}
            roots_out = []
            for idx, r in enumerate(roots_in):
                rid = f"root-{idx}"
                root_map[rid] = Path(str(r["path"]))
                roots_out.append({"id": rid, "path": str(r["path"])})
            self._projects[pid] = root_map
            return {"id": pid, "roots": roots_out}

        parts = parsed.path.strip("/").split("/")
        if len(parts) >= 5 and parts[0] == "v1" and parts[1] == "projects":
            pid = parts[2]
            root_map = self._projects[pid]
            sub = parts[4]
            if sub == "browse":
                rid = qs.get("root_id", ["root-0"])[0]
                rel_dir = qs.get("dir", ["."])[0]
                target = root_map[rid] if rel_dir in ("", ".") else (root_map[rid] / rel_dir)
                entries_out = []
                if target.is_dir():
                    for de in sorted(os.scandir(target), key=lambda e: e.name):
                        entries_out.append({"name": de.name, "is_dir": de.is_dir(follow_symlinks=False)})
                return {"entries": entries_out}
            if sub == "index":
                cov = []
                overall_state = "ready"
                for rid, rpath in root_map.items():
                    root_unreadable = not os.access(rpath, os.R_OK | os.X_OK)
                    failed_dirs = 1 if root_unreadable else self._count_unreadable_dirs(rpath)
                    bounded_dirs = 0 if root_unreadable else self._count_bounded_dirs(rpath)
                    st = "failed" if root_unreadable else "ready"
                    if st == "failed":
                        overall_state = "failed"
                    cov.append(
                        {
                            "root_id": rid,
                            "state": st,
                            "discovery_complete": not root_unreadable,
                            "refreshing": False,
                            "bounded_directories": bounded_dirs,
                            "failed_directories": failed_dirs,
                            "error": "permission denied" if root_unreadable else "",
                        }
                    )
                return {"state": overall_state, "refreshing": False, "revision": self._current_rev(pid), "coverage": cov}
            if sub == "search":
                rid_filter = qs.get("root_id", [""])[0]
                limit = int(qs.get("limit", ["50"])[0])
                cursor = qs.get("cursor", [""])[0]
                cur_rev = self._current_rev(pid)
                start = 0
                if cursor:
                    if ":" in cursor:
                        c_rev_s, c_off_s = cursor.split(":", 1)
                        if int(c_rev_s) != cur_rev:
                            raise urllib.error.HTTPError(
                                path,
                                409,
                                "Conflict",
                                {},  # type: ignore[arg-type]
                                io.BytesIO(json.dumps({"code": "cursor_generation_expired"}).encode("utf-8")),
                            )
                        start = int(c_off_s)
                    elif cursor.isdigit():
                        start = int(cursor)
                selected_roots = [(rid_filter, root_map[rid_filter])] if rid_filter else list(root_map.items())
                all_matches: list[dict[str, str]] = []
                cov_out: list[dict[str, object]] = []
                for rid, rpath in selected_roots:
                    root_unreadable = not os.access(rpath, os.R_OK | os.X_OK)
                    if root_unreadable:
                        cov_out.append(
                            {
                                "root_id": rid,
                                "state": "failed",
                                "discovery_complete": False,
                                "refreshing": False,
                                "bounded_directories": 0,
                                "failed_directories": 1,
                                "error": "permission denied",
                            }
                        )
                        continue
                    files, failed_dirs, bounded_dirs = self._safe_walk_files(rpath)
                    for p in files:
                        all_matches.append({"root_id": rid, "path": p})
                    cov_out.append(
                        {
                            "root_id": rid,
                            "state": "ready",
                            "discovery_complete": True,
                            "refreshing": False,
                            "bounded_directories": bounded_dirs,
                            "failed_directories": failed_dirs,
                            "error": "",
                        }
                    )
                page = all_matches[start : start + limit]
                next_cur = f"{cur_rev}:{start + limit}" if (start + limit) < len(all_matches) else ""
                return {
                    "revision": cur_rev,
                    "matches": page,
                    "next_cursor": next_cur,
                    "coverage": cov_out,
                }
            if sub == "walk":
                if self._db_path is not None and self._db_path.is_file():
                    self._record_fake_snapshot(root_map)
                return {"items": [], "next_cursor": ""}
        raise AssertionError(f"unexpected fake route: {method} {path}")

    def _record_fake_snapshot(self, root_map: dict[str, Path]) -> None:
        conn = sqlite3.connect(self._db_path)
        try:
            cur = conn.cursor()
            for rpath in root_map.values():
                self._snap_seq += 1
                sid = f"snap-{self._snap_seq}"
                mid = f"man-{self._snap_seq}"
                cid = f"chunk-{self._snap_seq}"
                norm = str(rpath.resolve())
                cur.execute("INSERT INTO source_snapshots(id, created_ts) VALUES (?, ?)", (sid, f"2026-11-27T00:00:{self._snap_seq:02d}Z"))
                cur.execute("INSERT INTO source_manifests(id) VALUES (?)", (mid,))
                cur.execute("INSERT INTO source_snapshot_roots(snapshot_id, root_path, manifest_id) VALUES (?, ?, ?)", (sid, norm, mid))
                cur.execute("INSERT INTO source_manifest_chunks(id) VALUES (?)", (cid,))
                cur.execute("INSERT INTO source_manifest_layout(manifest_id, first_path, chunk_id) VALUES (?, ?, ?)", (mid, "src/main.go", cid))
                if (rpath / "node_modules").is_dir():
                    cur.execute(
                        "INSERT INTO source_snapshot_boundaries(snapshot_id, root_path, path, reason, detail) VALUES (?, ?, ?, ?, ?)",
                        (sid, norm, "node_modules", "scope", "floor"),
                    )
                if (rpath / "locked").is_dir() and not os.access(rpath / "locked", os.R_OK | os.X_OK):
                    cur.execute(
                        "INSERT INTO source_snapshot_boundaries(snapshot_id, root_path, path, reason, detail) VALUES (?, ?, ?, ?, ?)",
                        (sid, norm, "locked", "unreadable", "permission denied"),
                    )
            conn.commit()
        finally:
            conn.close()

    def request_raw(self, path: str, body: dict[str, object] | None = None, *, method: str = "POST") -> tuple[bytes, dict[str, str]]:
        return b"", {}

    def _count_bounded_dirs(self, root: Path) -> int:
        if (root / ".paintedwolf" / "source-scope.yaml").is_file() and (root / "wide").is_dir():
            return 1
        return 0

    def _count_unreadable_dirs(self, root: Path) -> int:
        count = 0
        for dirpath, dirnames, _ in os.walk(root):
            for d in list(dirnames):
                full = Path(dirpath) / d
                if full.is_symlink():
                    dirnames.remove(d)
                    continue
                if not os.access(full, os.R_OK | os.X_OK):
                    count += 1
                    dirnames.remove(d)
        return count

    def _safe_walk_files(self, root: Path) -> tuple[list[str], int, int]:
        failed = self._count_unreadable_dirs(root)
        bounded = self._count_bounded_dirs(root)
        try:
            entries = reference_walk(root, boundary_config=self._boundary, include_hidden=True, prune_nested_checkouts=True)
            files = [e.path for e in entries if e.kind == "file"]
            if bounded:
                files = [p for p in files if not p.startswith("wide/")]
            return files, failed, bounded
        except PermissionError:
            # Walk skipping unreadable directories to mirror real sidecar fault recording.
            files = []
            for dirpath, dirnames, filenames in os.walk(root):
                rel_dir = Path(dirpath).relative_to(root).as_posix()
                kept_dirs = []
                for d in sorted(dirnames):
                    full = Path(dirpath) / d
                    rel = d if rel_dir == "." else f"{rel_dir}/{d}"
                    if full.is_symlink() or self._boundary.is_boundary_dir(rel):
                        continue
                    if not os.access(full, os.R_OK | os.X_OK):
                        continue
                    if (full / ".git").exists():
                        continue
                    kept_dirs.append(d)
                dirnames[:] = kept_dirs
                for f in sorted(filenames):
                    full = Path(dirpath) / f
                    if full.is_symlink():
                        continue
                    rel = f if rel_dir == "." else f"{rel_dir}/{f}"
                    files.append(rel)
            if bounded:
                files = [p for p in files if not p.startswith("wide/")]
            return sorted(files), failed, bounded


class _FakeManagedSidecar:
    def __init__(self, driver: SidecarDriver) -> None:
        self._driver = driver
        self.restarts = 0

    def driver(self) -> SidecarDriver:
        return self._driver

    def restart(self) -> dict[str, object]:
        self.restarts += 1
        return {"restarts": self.restarts}


class TestCF03Families(unittest.TestCase):
    def setUp(self) -> None:
        self.boundary_cfg = BoundaryConfig(boundary_patterns=("node_modules", "target", ".git", "build", "dist"))
        self.transport = _FakeSidecarTransport(self.boundary_cfg)
        self.driver = SidecarDriver(self.transport)

    def test_pick_free_port_and_cli_parser(self) -> None:
        port = pick_free_port()
        self.assertGreater(port, 0)
        sc = ManagedSidecar(Path("/tmp/nonexistent-bin"), Path("/tmp/nonexistent-cfg"), token="tok")
        sc.url = f"http://127.0.0.1:{port}"
        self.assertIsInstance(sc.driver(), SidecarDriver)
        parser = cf03_cli.build_parser()
        args = parser.parse_args(["--engine-bin", "/tmp/bin", "--out-dir", "/tmp/out", "--families", "K01,K02"])
        self.assertEqual(args.families, ("K01", "K02"))
        self.assertEqual(args.seed, BASE_SEED_PRIMARY)

    def test_sidecar_start_failure_never_leaves_the_log_or_child_owned_by_the_fixture(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            for early_exit in (False, True):
                with self.subTest(early_exit=early_exit):
                    binary = root / ("fixture-exit" if early_exit else "does-not-exist")
                    if early_exit:
                        binary.write_text("#!/bin/sh\nprintf 'fixture startup error'\nexit 7\n", encoding="utf-8")
                        binary.chmod(0o755)
                    sidecar = ManagedSidecar(binary, root / binary.name.replace("fixture-", "config-"), repo_root=root)
                    # A confined runner can refuse exec before resolving a missing path.
                    # Inject the launch error and keep the early-exit child real.
                    expected = RuntimeError if early_exit else PermissionError
                    launch = nullcontext() if early_exit else patch(
                        "catalog_feed_search.families.cf03_common.subprocess.Popen",
                        side_effect=PermissionError("fixture launch refused"),
                    )
                    with launch, self.assertRaises(expected):
                        with sidecar:
                            self.fail("failed startup unexpectedly admitted the sidecar")
                    self.assertIsNone(sidecar.proc)
                    self.assertIsNone(sidecar._log_file)
                    if early_exit:
                        self.assertEqual((sidecar.config_dir / "sidecar.log").read_text(encoding="utf-8"),
                                         "fixture startup error")

    def test_cli_rejects_empty_unknown_and_repeated_families_before_writing_evidence(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "evidence"
            for selection, message in (("", "unknown CF03 families"), ("K99", "unknown CF03 families"),
                                       ("K01,K01", "must be selected once each")):
                with self.subTest(selection=selection), redirect_stderr(io.StringIO()) as errors:
                    with self.assertRaises(SystemExit) as result:
                        cf03_cli.main(["--engine-bin", "lycaon-dev", "--out-dir", str(out), "--families", selection])
                    self.assertEqual(result.exception.code, 2)
                    self.assertIn(message, errors.getvalue())
                    self.assertFalse(out.exists())
            with redirect_stderr(io.StringIO()) as errors, self.assertRaises(SystemExit) as result:
                cf03_cli.main(["--engine-bin", "lycaon-dev", "--out-dir", str(out), "--families", "K01", "--k01-count", "0"])
            self.assertEqual(result.exception.code, 2)
            self.assertIn("counts must be positive", errors.getvalue())
            self.assertFalse(out.exists())

    def test_cli_binds_families_incidents_and_replay_to_retained_evidence(self) -> None:
        with tempfile.TemporaryDirectory() as tmp, ExitStack() as scope:
            root = Path(tmp)
            out = root / "evidence"
            binary = root / "lycaon-dev"
            digest = "a" * 64
            provenance = RunProvenance(
                product=BinaryProvenance("product-commit", "product-tree", str(binary), digest,
                                         "", "", "", ""),
                harness_commit="harness-commit", harness_tree="harness-tree", rg_version="rg 15",
                host="fixture", platform_system="Linux", platform_machine="x86_64",
                filesystem="fixture", case_sensitive=True, clock_domain="monotonic",
            )
            sidecar = scope.enter_context(patch.object(cf03_cli, "ManagedSidecar"))
            sidecar.return_value.__enter__.return_value = SimpleNamespace(
                proc=SimpleNamespace(pid=17), started_utc="fixture-start", url="http://127.0.0.1:1234",
                binary_path=binary, driver=lambda: self.driver,
            )
            scope.enter_context(patch.object(cf03_cli, "collect_run_provenance", return_value=provenance))
            scope.enter_context(patch.object(cf03_cli, "load_repo_boundary_config", return_value=self.boundary_cfg))
            scope.enter_context(redirect_stdout(io.StringIO()))

            expected = cf03_cli.ALL_CF03_FAMILIES
            incident = {"incident_id": "K02-INC-03", "verdict": "DEFECT"}
            runners = {}
            for family in expected:
                report = FamilyReport(family, "sidecar", "recorded-seed", planned=1, edge_planned=0,
                                      executed=1, passed=1)
                runners[family] = scope.enter_context(patch.object(
                    cf03_cli, f"run_{family.lower()}_sidecar", return_value=(report, [incident]) if family == "K02" else report,
                ))

            rc = cf03_cli.main([
                "--engine-bin", str(binary), "--repo-root", str(root), "--out-dir", str(out),
                "--d1-commit", "product-commit", "--d1-tree", "product-tree", "--seed", "recorded-seed",
                "--families", "k01, K02,K03,K04,K07",
            ])

            self.assertEqual(rc, 1)
            self.assertEqual([call.args[1].name for call in sidecar.call_args_list], [name.lower() for name in expected])
            for family, runner in runners.items():
                runner.assert_called_once()
                self.assertEqual(runner.call_args.kwargs["base_seed"], "recorded-seed", family)
            manifest = json.loads((out / "manifest.json").read_text(encoding="utf-8"))
            summary = json.loads((out / "cf03_sidecar_summary.json").read_text(encoding="utf-8"))
            self.assertFalse(summary["all_passed"])
            self.assertEqual(tuple(summary["families"]), expected)
            self.assertEqual(summary["incidents"], [incident])
            self.assertEqual(
                manifest["summary"],
                {"all_passed": False, "incomplete": False, "verdict": "defect", "families": list(expected)},
            )
            self.assertEqual(manifest["launch_receipt"]["binary_sha256"], digest)
            self.assertEqual(tuple(manifest["launch_receipt"]["per_family_receipts"]), expected)
            self.assertIn(",".join(expected), manifest["replay_command"])
            artifacts = manifest["artifacts"]
            self.assertEqual(set(artifacts), {"cf03_sidecar_summary", "launch_receipt", "k02_incidents",
                                             *(f"{name.lower()}_sidecar" for name in expected)})
            for artifact in artifacts.values():
                contents = (out / artifact["path"]).read_bytes()
                self.assertEqual(hashlib.sha256(contents).hexdigest(), artifact["sha256"])
            self.assertIn("  manifest.json\n", (out / "SHA256SUMS.txt").read_text(encoding="utf-8"))

    def test_k01_and_k02_runners_with_fake_sidecar(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp)
            r1 = run_k01_sidecar(self.driver, self.boundary_cfg, out, count=4)
            self.assertEqual(r1.executed, 4)
            self.assertEqual(r1.failed, 0)
            self.assertEqual(r1.edge_executed, 8)
            self.assertEqual(r1.edge_failed, 0)

            r2, incidents = run_k02_sidecar(self.driver, self.boundary_cfg, out, count=6)
            self.assertEqual(r2.executed, 6)
            self.assertEqual(r2.failed, 0)
            self.assertEqual(r2.edge_executed, 6)
            self.assertEqual(r2.edge_failed, 0)
            self.assertEqual(len(r2.state_ledger), 6)
            self.assertEqual([i["incident_id"] for i in incidents], ["K02-INC-03", "K02-INC-04"])
            # Fake transport returns settled 2050 files immediately -> must be explicit unreproduced_attempt!
            self.assertEqual(incidents[0]["replay_disposition"], "unreproduced_attempt")
            self.assertEqual(incidents[0]["verdict"], "UNREPRODUCED_ATTEMPT")
            self.assertEqual(incidents[1]["replay_disposition"], "not_reproduced")
            self.assertEqual(incidents[1]["verdict"], "PASS")

    def test_decision_030_cold_query_not_excused_by_earlier_index_frame(self) -> None:
        """Decision 030: an earlier warming /source/index frame must NOT excuse a complete-looking empty /source/search."""

        class _CompleteEmptyAfterWarmingTransport(_FakeSidecarTransport):
            def __init__(self, boundary_cfg: BoundaryConfig) -> None:
                super().__init__(boundary_cfg)
                self._index_calls: dict[str, int] = {}

            def request(self, path: str, body: dict[str, object] | None = None, *, method: str = "GET") -> dict[str, object]:
                parsed = urllib.parse.urlsplit(path)
                parts = parsed.path.strip("/").split("/")
                if len(parts) >= 5 and parts[4] == "index":
                    pid = parts[2]
                    self._index_calls[pid] = self._index_calls.get(pid, 0) + 1
                    if self._index_calls[pid] == 1:
                        return {
                            "state": "warming",
                            "refreshing": True,
                            "revision": 1,
                            "coverage": [
                                {
                                    "root_id": "root-0",
                                    "state": "warming",
                                    "discovery_complete": False,
                                    "refreshing": True,
                                    "bounded_directories": 0,
                                    "failed_directories": 0,
                                    "error": "",
                                }
                            ],
                        }
                if len(parts) >= 5 and parts[4] == "search":
                    # Subsequent catalog answer claims ready & complete with 0 matches!
                    return {
                        "state": "ready",
                        "refreshing": False,
                        "revision": 2,
                        "matches": [],
                        "next_cursor": "",
                        "coverage": [
                            {
                                "root_id": "root-0",
                                "state": "ready",
                                "discovery_complete": True,
                                "refreshing": False,
                                "bounded_directories": 0,
                                "failed_directories": 0,
                                "error": "",
                            }
                        ],
                    }
                return super().request(path, body, method=method)

        bad_driver = SidecarDriver(_CompleteEmptyAfterWarmingTransport(self.boundary_cfg))
        with tempfile.TemporaryDirectory() as tmp:
            r2, incidents = run_k02_sidecar(bad_driver, self.boundary_cfg, Path(tmp), count=1)
            # Instance 0 is cold -> must be graded DEFECT, NOT excused by earlier warming frame!
            self.assertGreaterEqual(r2.failed, 1)
            cold_entries = [e for e in r2.state_ledger if e.get("attempted_state") == "cold"]
            self.assertEqual(len(cold_entries), 1)
            self.assertEqual(cold_entries[0]["verdict"], "DEFECT")
            self.assertEqual(cold_entries[0]["transition_evidence"]["earlier_index_state"], "warming")
            # K02-INC-03 must report reproduced / DEFECT
            self.assertEqual(incidents[0]["replay_disposition"], "reproduced")
            self.assertEqual(incidents[0]["verdict"], "DEFECT")

    def test_k03_k04_k07_runners_with_fake_sidecar(self) -> None:
        fake_sc = _FakeManagedSidecar(self.driver)
        r3 = run_k03_sidecar(fake_sc, self.boundary_cfg, count=4)  # type: ignore[arg-type]
        self.assertEqual(r3.executed, 4)
        self.assertEqual(r3.failed, 0)
        self.assertGreaterEqual(fake_sc.restarts, 3)

        r4 = run_k04_sidecar(self.driver, self.boundary_cfg, count=4)
        self.assertEqual(r4.executed, 4)
        self.assertEqual(r4.failed, 0)
        self.assertEqual(r4.edge_executed, 8)
        self.assertEqual(r4.edge_failed, 0)

        with tempfile.TemporaryDirectory() as cfg_tmp:
            cfg = Path(cfg_tmp)
            db_path = cfg / "store.db"
            # Create minimal SQLite store.db matching root-pinned snapshot schema.
            conn = sqlite3.connect(db_path)
            conn.executescript(
                """
                CREATE TABLE source_snapshots (id TEXT, created_ts TEXT);
                CREATE TABLE source_snapshot_roots (snapshot_id TEXT, root_path TEXT, manifest_id TEXT);
                CREATE TABLE source_snapshot_boundaries (snapshot_id TEXT, root_path TEXT, path TEXT, reason TEXT, detail TEXT);
                CREATE TABLE source_manifests (id TEXT);
                CREATE TABLE source_manifest_chunks (id TEXT);
                CREATE TABLE source_manifest_layout (manifest_id TEXT, first_path TEXT, chunk_id TEXT);
                """
            )
            conn.commit()
            conn.close()
            k07_driver = SidecarDriver(_FakeSidecarTransport(self.boundary_cfg, db_path=db_path))
            r7 = run_k07_sidecar(k07_driver, cfg, count=4)
            self.assertEqual(r7.executed, 4)
            self.assertEqual(r7.failed, 0)
            self.assertEqual(r7.edge_executed, 4)
            self.assertEqual(r7.edge_failed, 0)
            self.assertEqual(_inspect_snapshot_db(cfg)["dangling_chunks"], 0)

    def test_shrink_catalog_failure_and_sha256sums(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp)
            sel = ReplaySelector(BASE_SEED_PRIMARY, "K01", 99)
            spec = TreeSpec(
                selector=sel,
                entries=(
                    TreeEntrySpec("ok1.txt", "file", b"a\n"),
                    TreeEntrySpec("bad.txt", "file", b"b\n"),
                    TreeEntrySpec("ok2.txt", "file", b"c\n"),
                ),
            )

            def _eval_defect(cand: TreeSpec) -> CheckResult:
                if any(e.path == "bad.txt" for e in cand.entries):
                    return CheckResult(Verdict.DEFECT, "catalog", missing_claims=("root-0:bad.txt",), reason="missing bad.txt")
                return CheckResult(Verdict.PASS, "catalog")

            sr = shrink_catalog_failure(sel, spec, "missing bad.txt", _eval_defect, out)
            self.assertIsNotNone(sr)
            assert sr is not None
            self.assertEqual(sr.shrunk_entry_count, 1)
            sums = write_sha256sums(out)
            self.assertTrue(sums.is_file())
            self.assertIn("shrunk/K01_20261127_99.json", sums.read_text(encoding="utf-8"))

            rep = FamilyReport("K01", "sidecar", BASE_SEED_PRIMARY, 1, 0)
            rep.record_generated(
                CheckResult(
                    Verdict.PASS_DECLARED_GAP,
                    "catalog",
                    accounted_gaps=("catalog_failed", "catalog_incomplete", "catalog_refreshing"),
                )
            )
            # Decision 076: one slot with multiple reasons counts ONCE in declared_gap_rate (<= 1.0),
            # while retaining separate per-reason counts.
            self.assertEqual(rep.slots_with_declared_gap, 1)
            self.assertEqual(rep.declared_gap_rate, 1.0)
            self.assertEqual(
                json.loads(json.dumps(rep.to_dict()))["declared_gaps"],
                {"catalog_failed": 1, "catalog_incomplete": 1, "catalog_refreshing": 1},
            )

    def test_cf03_cli_reports_blocked_runs_as_incomplete_not_all_passed(self) -> None:
        from catalog_feed_search.families.cf03_cli import summarize_verdict

        rep = FamilyReport("K02", "sidecar", BASE_SEED_PRIMARY, 1, 0)
        rep.record_blocked("fixture could not be established")
        all_ok, incomplete, verdict = summarize_verdict({"K02": rep}, [])
        self.assertFalse(all_ok)
        self.assertTrue(incomplete)
        self.assertEqual(verdict, "incomplete")

        edge_rep = FamilyReport("K07", "sidecar", BASE_SEED_PRIMARY, 0, 1)
        edge_rep.record_edge("edge_1", False, {"reason": "blocked"}, blocked=True)
        all_ok2, incomplete2, verdict2 = summarize_verdict({"K07": edge_rep}, [])
        self.assertFalse(all_ok2)
        self.assertTrue(incomplete2)
        self.assertEqual(verdict2, "incomplete")

        # Skipped final generated record with planned=2 and only 1 pass must be incomplete, never passed.
        short_rep = FamilyReport("K01", "sidecar", BASE_SEED_PRIMARY, 2, 0)
        short_rep.record_generated(CheckResult(Verdict.PASS, "catalog"))
        all_ok3, incomplete3, verdict3 = summarize_verdict({"K01": short_rep}, [])
        self.assertFalse(all_ok3)
        self.assertTrue(incomplete3)
        self.assertEqual(verdict3, "incomplete")

        # Complete generated and edge accounting passes.
        complete_rep = FamilyReport("K01", "sidecar", BASE_SEED_PRIMARY, 2, 1)
        complete_rep.record_generated(CheckResult(Verdict.PASS, "catalog"))
        complete_rep.record_generated(CheckResult(Verdict.PASS, "catalog"))
        complete_rep.record_edge("edge_1", True, {"ok": True})
        all_ok4, incomplete4, verdict4 = summarize_verdict({"K01": complete_rep}, [])
        self.assertTrue(all_ok4)
        self.assertFalse(incomplete4)
        self.assertEqual(verdict4, "passed")

    def test_snapshot_reflects_edit_rejects_unchanged_snapshot(self) -> None:
        from catalog_feed_search.families.cf03_k03_k04_k07 import _snapshot_reflects_edit

        stale = {"latest_snapshot_id": "s1", "latest_manifest_id": "m1", "chunk_ids": ["c1"]}
        same_manifest = {"latest_snapshot_id": "s2", "latest_manifest_id": "m1", "chunk_ids": ["c1"]}
        edited = {"latest_snapshot_id": "s2", "latest_manifest_id": "m2", "chunk_ids": ["c1", "c2"]}
        self.assertFalse(_snapshot_reflects_edit(stale, prev_snapshot_id="s1", prev_manifest_id="m1", prev_chunk_ids={"c1"}))
        self.assertFalse(_snapshot_reflects_edit(same_manifest, prev_snapshot_id="s1", prev_manifest_id="m1", prev_chunk_ids={"c1"}))
        self.assertTrue(_snapshot_reflects_edit(edited, prev_snapshot_id="s1", prev_manifest_id="m1", prev_chunk_ids={"c1"}))

    def test_k03_http_409_without_error_code_is_defect(self) -> None:
        import io

        class _Untyped409Transport(_FakeSidecarTransport):
            def request(self, path: str, body: dict[str, object] | None = None, *, method: str = "GET") -> dict[str, object]:
                if "/source/search" in path and "cursor=" in path:
                    raise urllib.error.HTTPError(path, 409, "Conflict", {}, io.BytesIO(b"{}"))
                return super().request(path, body, method=method)

        fake_sc = _FakeManagedSidecar(SidecarDriver(_Untyped409Transport(self.boundary_cfg)))
        r3 = run_k03_sidecar(fake_sc, self.boundary_cfg, count=2)  # type: ignore[arg-type]
        self.assertGreaterEqual(r3.failed, 1)

    def test_f07_refined_outage_state_rule_accepts_only_explicit_outage_states(self) -> None:
        from catalog_feed_search.families.cf04_f07_refined import outage_observed_in_polls

        self.assertEqual(
            outage_observed_in_polls([{"status": 200, "watch_state": "unknown"}]),
            (True, False, False),
        )
        self.assertEqual(
            outage_observed_in_polls([{"status": 500, "watch_state": None}]),
            (False, False, False),
        )
        self.assertEqual(
            outage_observed_in_polls([{"status": 200, "watch_state": "live"}, {"status": 200, "watch_state": "faulted"}]),
            (True, False, True),
        )
        self.assertEqual(
            outage_observed_in_polls([{"status": 200, "watch_state": "unwatched"}]),
            (True, False, True),
        )

    def test_run_cf03_cli_marks_blocked_family_incomplete_and_preserves_replay_options(self) -> None:
        from unittest.mock import patch
        from catalog_feed_search.families import cf03_cli

        blocked = FamilyReport("K07", "sidecar", BASE_SEED_PRIMARY, 1, 0)
        blocked.record_blocked("pre-edit snapshot missing")

        class _FakeSidecar:
            def __init__(self, binary_path, *_a, **_kw):
                self.started_utc = "2026-10-01T00:00:00Z"
                self.proc = type("P", (), {"pid": 123})()
                self.url = "http://127.0.0.1:1"
                self.binary_path = binary_path

            def __enter__(self):
                return self

            def __exit__(self, *_a):
                return False

            def driver(self):
                return self.driver

        with tempfile.TemporaryDirectory() as tmp:
            out = Path(tmp) / "out"
            fake_bin = Path(tmp) / "lycaon-dev"
            fake_bin.write_bytes(b"bin")
            fake_rg = Path(tmp) / "rg"
            fake_rg.write_text("#!/bin/sh\necho 'ripgrep 14.0.0'\n", encoding="utf-8")
            fake_rg.chmod(0o755)
            args = cf03_cli.build_parser().parse_args([
                "--engine-bin", str(fake_bin),
                "--out-dir", str(out),
                "--families", "K07",
                "--k07-count", "3",
                "--rg-bin", str(fake_rg),
            ])
            with patch.object(cf03_cli, "ManagedSidecar", _FakeSidecar), \
                    patch.object(cf03_cli, "run_k07_sidecar", return_value=blocked):
                rc = cf03_cli.run_cf03_cli(args)
            self.assertEqual(rc, 1)
            summary = json.loads((out / "cf03_sidecar_summary.json").read_text(encoding="utf-8"))
            self.assertFalse(summary["all_passed"])
            self.assertTrue(summary["incomplete"])
            self.assertEqual(summary["verdict"], "incomplete")
            manifest = json.loads((out / "manifest.json").read_text(encoding="utf-8"))
            replay = manifest["replay_command"]
            self.assertIn("--rg-bin", replay)
            self.assertIn("--repo-root", replay)
            self.assertIn("--k07-count", replay)
            self.assertEqual(replay[replay.index("--k07-count") + 1], "3")


if __name__ == "__main__":  # pragma: no cover
    unittest.main()

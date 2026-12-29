"""Tests for shared benchmark verdict summary, strict selection, and Git env isolation."""

from __future__ import annotations

import os
from pathlib import Path
import random
import stat
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

BENCHMARK_DIR = Path(__file__).resolve().parents[2] / "coordinator-benchmark"
if str(BENCHMARK_DIR) not in sys.path:
    sys.path.insert(0, str(BENCHMARK_DIR))

import benchmark_verdict as bv
import git_fixture


class BenchmarkVerdictPropertyTests(unittest.TestCase):
    def test_random_plans_and_results_enforce_exact_pass_invariant(self):
        rng = random.Random(20261229)
        verdict_pool = [bv.PASS, bv.FAIL, bv.UNKNOWN, bv.UNAVAILABLE, "BOGUS"]

        for trial in range(400):
            plan_size = rng.randint(0, 6)
            planned = [f"case-{i}" for i in range(plan_size)]
            results: list[tuple[str, str]] = []

            for case_id in planned:
                mode = rng.choice(["once", "once", "once", "missing", "duplicate"])
                if mode == "once":
                    results.append((case_id, rng.choice(verdict_pool)))
                elif mode == "duplicate":
                    results.append((case_id, rng.choice(verdict_pool)))
                    results.append((case_id, rng.choice(verdict_pool)))

            if rng.random() < 0.2:
                results.append(("unplanned-extra", rng.choice(verdict_pool)))
            rng.shuffle(results)
            batch_errors = ["source_unverified"] if rng.random() < 0.15 else []

            summary = bv.summarize_verdicts(planned, results, batch_errors=batch_errors)
            code = bv.exit_code_for_summary(summary)

            # Reference oracle: success iff every planned case has exactly 1 result,
            # no unplanned/duplicate/invalid results, no batch errors, >=1 pass, and
            # every other planned case is pass or unavailable.
            by_id: dict[str, list[str]] = {}
            for cid, verdict in results:
                by_id.setdefault(cid, []).append(verdict)
            planned_set = set(planned)
            exact_once = all(len(by_id.get(cid, [])) == 1 for cid in planned)
            no_unplanned = set(by_id.keys()).issubset(planned_set)
            all_valid_pass_or_unavail = exact_once and all(
                by_id[cid][0] in {bv.PASS, bv.UNAVAILABLE} for cid in planned
            )
            at_least_one_pass = exact_once and any(by_id[cid][0] == bv.PASS for cid in planned)
            expected_pass = (
                len(planned) >= 1
                and not batch_errors
                and exact_once
                and no_unplanned
                and all_valid_pass_or_unavail
                and at_least_one_pass
            )

            self.assertEqual(summary["passed"], expected_pass, f"trial={trial} planned={planned} results={results}")
            self.assertEqual(code, 0 if expected_pass else 1, f"trial={trial}")
            self.assertEqual(summary["exit_code"], code)

    def test_all_unavailable_plan_fails_and_reports_nothing_ran(self):
        summary = bv.summarize_verdicts(
            ["slot-a", "slot-b"],
            [("slot-a", bv.UNAVAILABLE), ("slot-b", bv.UNAVAILABLE)],
        )
        self.assertFalse(summary["passed"])
        self.assertEqual(bv.exit_code_for_summary(summary), 1)
        self.assertEqual(summary["unavailable_ids"], ["slot-a", "slot-b"])
        self.assertIn("nothing ran", str(summary["reason"]))
        rendered = bv.format_summary_line(summary)
        self.assertIn("nothing ran", rendered)
        self.assertIn("unavailable_ids=slot-a,slot-b", rendered)

    def test_map_verdict_requires_explicit_known_token(self):
        table = {"PASS": bv.PASS, "DEFECT": bv.FAIL, "blocked": bv.UNAVAILABLE}
        self.assertEqual(bv.map_verdict("PASS", table), bv.PASS)
        self.assertEqual(bv.map_verdict("DEFECT", table), bv.FAIL)
        self.assertEqual(bv.map_verdict("blocked", table), bv.UNAVAILABLE)
        with self.assertRaises(ValueError):
            bv.map_verdict("inconclusive", table)

    def test_select_cases_rejects_unknown_duplicate_cross_group_and_empty(self):
        catalog = [
            {"id": "a1", "group": "g1"},
            {"id": "a2", "group": "g1"},
            {"id": "b1", "group": "g2"},
        ]
        got = bv.select_cases(
            catalog,
            wanted_groups=["g1"],
            wanted_ids=["a2"],
            group_key=lambda x: x["group"],
            id_key=lambda x: x["id"],
        )
        self.assertEqual([x["id"] for x in got], ["a2"])
        with self.assertRaises(ValueError):
            bv.select_cases(catalog, wanted_groups=["missing"], group_key=lambda x: x["group"], id_key=lambda x: x["id"])
        with self.assertRaises(ValueError):
            bv.select_cases(catalog, wanted_ids=["a1", "a1"], id_key=lambda x: x["id"])
        with self.assertRaises(ValueError):
            bv.select_cases(
                catalog,
                wanted_groups=["g1"],
                wanted_ids=["b1"],
                group_key=lambda x: x["group"],
                id_key=lambda x: x["id"],
            )
        with self.assertRaises(ValueError):
            bv.select_cases([], id_key=lambda x: x["id"])


class GitFixtureIsolationTests(unittest.TestCase):
    def test_hostile_git_dir_and_global_signing_and_failing_hook_are_isolated(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            foreign = root / "foreign"
            foreign.mkdir()
            subprocess.run(["git", "init", "-q"], cwd=str(foreign), env=git_fixture.fixture_git_env(), check=True)

            # Hostile global gitconfig under fake HOME forcing GPG signing and a failing pre-commit hook.
            fake_home = root / "home"
            hooks_dir = root / "hooks"
            fake_home.mkdir()
            hooks_dir.mkdir()
            pre_commit = hooks_dir / "pre-commit"
            pre_commit.write_text("#!/bin/sh\necho hostile hook >&2\nexit 1\n", encoding="utf-8")
            pre_commit.chmod(pre_commit.stat().st_mode | stat.S_IXUSR)
            (fake_home / ".gitconfig").write_text(
                f"[commit]\n\tgpgsign = true\n[gpg]\n\tprogram = /nonexistent/gpg-signer\n"
                f"[core]\n\thooksPath = {hooks_dir}\n",
                encoding="utf-8",
            )

            fixture_dir = root / "fixture"
            fixture_dir.mkdir()
            (fixture_dir / "README.md").write_text("hello\n", encoding="utf-8")

            hostile_env = {
                "HOME": str(fake_home),
                "XDG_CONFIG_HOME": str(fake_home / ".config"),
                "GIT_DIR": str(foreign / ".git"),
                "GIT_WORK_TREE": str(foreign),
                "GIT_COMMON_DIR": str(foreign / ".git"),
                "GIT_CONFIG_GLOBAL": str(fake_home / ".gitconfig"),
            }
            with mock.patch.dict(os.environ, hostile_env, clear=False):
                # repo_git_env drops local-env-vars only and preserves GIT_CONFIG_GLOBAL.
                repo_env = git_fixture.repo_git_env()
                self.assertNotIn("GIT_DIR", repo_env)
                self.assertNotIn("GIT_COMMON_DIR", repo_env)
                self.assertEqual(repo_env.get("GIT_CONFIG_GLOBAL"), str(fake_home / ".gitconfig"))

                # fixture_git_env isolates config explicitly to /dev/null and succeeds despite hostile HOME/.gitconfig.
                fix_env = git_fixture.fixture_git_env()
                self.assertEqual(fix_env["GIT_CONFIG_GLOBAL"], os.devnull)
                self.assertEqual(fix_env["GIT_CONFIG_SYSTEM"], os.devnull)
                self.assertEqual(fix_env["GIT_CONFIG_NOSYSTEM"], "1")
                self.assertEqual(fix_env["GIT_TERMINAL_PROMPT"], "0")

                git_fixture.init_git_fixture_repo(fixture_dir)

            head = subprocess.run(
                ["git", "rev-parse", "HEAD"],
                cwd=str(fixture_dir),
                env=git_fixture.fixture_git_env(),
                capture_output=True,
                text=True,
                check=True,
            ).stdout.strip()
            self.assertEqual(len(head), 40)


if __name__ == "__main__":
    unittest.main()

"""An offline Den lane compares the same dependency lockfile that setup caches."""

from contextlib import redirect_stdout
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

import arch_lint_changes as arch_lint
from ci_policy import impact


class DenBasePreparationTests(unittest.TestCase):
    def setUp(self):
        storage = self.enterContext(tempfile.TemporaryDirectory())
        self.root = Path(storage)
        self.den = self.root / "lycaon-den"
        self.den.mkdir()
        self.git("init", "-q", "-b", "main")
        self.first = self.commit_lock("older lock")
        self.git("update-ref", "refs/remotes/origin/main", self.first)
        self.second = self.commit_lock("newer lock")
        self.commit_lock("current lock")
        self.enterContext(patch.object(arch_lint, "ROOT", self.root))
        self.enterContext(patch.object(impact, "ROOT", self.root))

    def git(self, *arguments):
        return arch_lint.run(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test",
                             "-C", str(self.root), *arguments]).strip()

    def commit_lock(self, lock):
        (self.den / "bun.lock").write_text(lock)
        self.git("add", ".")
        self.git("commit", "-qm", lock)
        return self.git("rev-parse", "HEAD")

    def prepare(self, event_name, event, explicit=""):
        event_path = self.root / ".git/event.json"
        event_path.write_text(json.dumps(event))
        calls = []
        run = arch_lint.run

        def capture_install(command, cwd=None):
            if command[0] == "bun":
                calls.append((command, (cwd / "bun.lock").read_text()))
                return ""
            return run(command, cwd=cwd)

        with patch.dict(os.environ, {
            "PW_CHANGE_BASE": explicit,
            "PW_CI_AFFECTED": "1",
            "GITHUB_EVENT_NAME": event_name,
            "GITHUB_EVENT_PATH": str(event_path),
        }), patch.object(arch_lint, "run", side_effect=capture_install), redirect_stdout(io.StringIO()):
            self.assertEqual(arch_lint.main(["--prepare-den-base"]), 0)
        self.assertEqual(self.git("worktree", "list", "--porcelain").count("worktree "), 1)
        return calls

    def test_dispatch_uses_origin_main_with_no_explicit_comparison(self):
        self.assertEqual(self.prepare("workflow_dispatch", {}), [
            (["bun", "install", "--frozen-lockfile", "--ignore-scripts"], "older lock"),
        ])

    def test_pull_request_and_merge_group_use_the_hosted_comparison(self):
        events = [
            ("pull_request", {"pull_request": {"head": {"sha": self.git("rev-parse", "HEAD")},
                                               "base": {"sha": self.second}}}),
            ("merge_group", {"merge_group": {"base_sha": self.second}}),
        ]
        for name, event in events:
            with self.subTest(event=name):
                self.assertEqual(self.prepare(name, event), [
                    (["bun", "install", "--frozen-lockfile", "--ignore-scripts"], "newer lock"),
                ])

    def test_explicit_base_overrides_the_event_base(self):
        event = {"merge_group": {"base_sha": self.second}}
        self.assertEqual(self.prepare("merge_group", event, self.first), [
            (["bun", "install", "--frozen-lockfile", "--ignore-scripts"], "older lock"),
        ])

    def test_same_lock_reuses_the_head_install(self):
        unchanged = self.git("rev-parse", "HEAD")
        (self.den / "src.ts").write_text("export const fixture = 1;")
        self.git("add", ".")
        self.git("commit", "-qm", "change frontend source without changing lock")
        self.assertEqual(self.prepare("workflow_dispatch", {}, unchanged), [])

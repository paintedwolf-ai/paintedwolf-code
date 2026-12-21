"""Exercise the binary's storage decision independently of the machine's mounts."""

from contextlib import ExitStack
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from verification_lifecycle import go_scratch, run_lease
from verification_plan import catalog


class GoScratchTests(unittest.TestCase):
    def setUp(self):
        self.stack = ExitStack()
        self.addCleanup(self.stack.close)
        self.root = Path(self.stack.enter_context(tempfile.TemporaryDirectory()))
        self.disk = self.root / "default"
        self.disk.mkdir()
        self.child = {"TMPDIR": str(self.disk), "GOTMPDIR": str(self.disk), "GOMAXPROCS": "2"}
        self.rule = {"files": 2048, "rss": 512}
        self.env = {**self.child, go_scratch.POLICY: json.dumps({"example/p": self.rule})}

    def test_each_recipe_requires_consent_from_every_consumer_of_the_binary(self):
        recipes = catalog()["go"]
        measured = {}
        for name, recipe in recipes.items():
            for package, rule in recipe.get("scratch_mib", {}).items():
                self.assertEqual(measured.setdefault(package, rule), rule)
                other = "example/other"
                request = (None, {"name": name}, [package, other], 0)
                for shared in ([request], [request, request]):
                    self.assertEqual(json.loads(go_scratch.stage_scratch(recipes, shared)), {package: rule})
                ordinary = (None, {"name": "test:digest"}, [package], 1)
                for shared in ([ordinary, request], [request, ordinary]):
                    self.assertEqual(json.loads(go_scratch.stage_scratch(recipes, shared)), {})
                self.assertEqual(json.loads(go_scratch.stage_scratch(
                    recipes, [(None, {"name": "test:digest"}, [other], 0), request])), {package: rule})
        self.assertTrue(measured)
        self.assertNotIn("github.com/lycaon/lycaon/internal/worker", measured)
        for invalid in ([], {"p": 1}, {"p": {"files": 1}}, {"p": {"files": True, "rss": 1}},
                        {"p": {"files": 1, "rss": 0}}):
            with self.assertRaises(ValueError):
                go_scratch.validate_scratch({"scratch_mib": invalid})

    def check_default(self, reason, package="example/p", race=False, **values):
        with go_scratch.binary_scratch({**self.env, **values}, package, self.child, race) as (child, receipt):
            self.assertIs(child, self.child)
            self.assertEqual((receipt["storage"], receipt["reason"]), ("default", reason))

    def test_only_measured_shared_linux_binaries_with_sufficient_grants_qualify(self):
        self.check_default("recipe", package="example/unknown")
        self.check_default("race", race=True)
        self.check_default("race", GOFLAGS="-race")
        with patch.object(sys, "platform", "darwin"):
            self.check_default("platform")
        with patch.object(sys, "platform", "linux"):
            self.check_default("host", CI="true")
            self.check_default("host", PW_TEST_HOST="dedicated")
            self.child["GOMAXPROCS"] = "1"
            self.check_default("grant")
            self.child["GOMAXPROCS"] = "2"
            with patch.object(go_scratch, "SHM", self.root / "absent"):
                self.check_default("unavailable")

    def test_filesystem_identity_execution_and_free_space(self):
        device = self.disk.stat().st_dev
        actual = f"{os.major(device)}:{os.minor(device)}"
        shm = SimpleNamespace(stat=lambda: SimpleNamespace(st_dev=os.makedev(1, 42)))
        space = SimpleNamespace(f_flag=0, f_frsize=4096, f_bavail=524288)
        with patch.object(sys, "platform", "linux"), patch.object(go_scratch, "SHM", shm), \
                patch.object(Path, "read_text") as mounts, patch.object(os, "statvfs", return_value=space), \
                patch.object(os, "ST_NOEXEC", 8, create=True):
            mounts.return_value = f"1 1 {actual} / / rw - tmpfs tmpfs rw"
            self.check_default("already_memory")
            mounts.return_value = "1 1 1:42 / /dev/shm rw - ext4 disk rw"
            self.check_default("filesystem")
            mounts.return_value = "1 1 1:42 / /dev/shm rw - tmpfs tmpfs rw"
            self.assertIsNone(go_scratch.fallback(self.env, self.rule, 2))
            space.f_bavail -= 1
            self.check_default("space")
            space.f_flag = os.ST_NOEXEC
            self.check_default("mount_options")

    def test_temporary_files_follow_the_lease_through_binary_exit(self):
        with patch.object(go_scratch, "fallback", return_value=None), \
                patch.object(run_lease, "MEMORY_ROOT", self.root / "memory"), \
                patch.object(run_lease, "HOLDERS_EXIT_SECONDS", 0), \
                patch.object(run_lease, "RUN_ROOT", self.root / "runs"):
            with go_scratch.binary_scratch(self.env, "example/p", self.child, False) as (child, receipt):
                self.assertEqual(receipt, {"storage": "tmpfs", "budget_mib": self.rule})
                self.assertEqual(child["GOTMPDIR"], child["TMPDIR"])
                self.assertEqual(child["PW_HOST_TMPDIR"], str(self.disk))
                self.assertEqual(self.child["TMPDIR"], str(self.disk))
                path = Path(child["GOTMPDIR"]) / "test.db"
                path.write_bytes(b"data")
                holder = subprocess.Popen([sys.executable, "-c", "import sys; sys.stdin.read()"],
                                          stdin=subprocess.PIPE, close_fds=False)
                self.addCleanup(holder.kill)
            run_lease.collect_runs()
            self.assertEqual(path.read_bytes(), b"data")
            holder.communicate()
            run_lease.collect_runs()
            self.assertFalse(path.parent.exists())
            with self.assertRaisesRegex(OSError, "test error"):
                with go_scratch.binary_scratch(self.env, "example/p", self.child, False) as (child, _):
                    raise OSError("test error")
            self.assertFalse(Path(child["TMPDIR"]).exists())

    def test_private_root_refuses_a_link_or_open_directory(self):
        root = self.root / "memory"
        with patch.object(run_lease, "MEMORY_ROOT", root), patch.object(go_scratch, "fallback", return_value=None):
            root.symlink_to(self.disk)
            self.check_default("unavailable")
            root.unlink()
            root.mkdir()
            root.chmod(0o755)
            self.check_default("unavailable")
            self.assertEqual(list(root.iterdir()), [])

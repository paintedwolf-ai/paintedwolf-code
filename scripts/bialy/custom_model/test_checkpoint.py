"""Crash recovery contracts for checkpoint publication and cache corruption."""
from pathlib import Path
import tempfile
import unittest

from checkpoint import Checkpoints, exclusive_run


class Recovery(unittest.TestCase):
    def test_replica_survives_loss_of_local_generation(self):
        import shutil
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            store = Checkpoints(root / "local", "identity", mirror=root / "durable")
            source = store.save({"cursor": {"step": 7}, "value": 42})
            shutil.rmtree(source)
            restored, rejected = Checkpoints(root / "durable", "identity").restore()
            self.assertEqual(restored["value"], 42)
            self.assertEqual(rejected, [])

    def test_replication_failure_preserves_local_checkpoints(self):
        from unittest.mock import patch
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            store = Checkpoints(root / "local", "identity", keep=2, mirror=root / "durable")
            first = store.save({"cursor": {"step": 1}})
            store.save({"cursor": {"step": 2}})
            with patch("replication.shutil.copyfile", side_effect=ConnectionResetError):
                with self.assertRaises(ConnectionResetError):
                    store.save({"cursor": {"step": 3}})
            self.assertTrue(first.exists())
            restored, _ = Checkpoints(root / "durable", "identity").restore()
            self.assertEqual(restored["cursor"]["step"], 2)

    def test_partial_and_corrupt_latest_fall_back(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            store = Checkpoints(root / "checkpoints", "identity")
            first = store.save({"cursor":{"step":1},"value":1})
            latest = store.save({"cursor":{"step":2},"value":2})
            (root / "checkpoints/.pending-crashed").mkdir()
            (latest / "state.pt").write_bytes(b"interrupted")
            restored, rejected = store.restore()
            self.assertEqual(restored["value"],1)
            self.assertEqual(len(rejected),1)
            self.assertTrue(first.exists())
            with self.assertRaisesRegex(ValueError,"no intact"):
                Checkpoints(root / "checkpoints", "other").restore()

    def test_lock_and_retention_preserve_intact_generations(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory) / "run"
            with exclusive_run(root, False):
                with self.assertRaisesRegex(ValueError, "another process"):
                    with exclusive_run(root, True):
                        self.fail("second writer admitted")
            with exclusive_run(root, True):
                store = Checkpoints(root / "checkpoints", "identity", keep=2)
                intact = store.save({"cursor":{"step":1}})
                for step in (2, 3):
                    broken = store.save({"cursor":{"step":step}})
                    (broken / "state.pt").write_bytes(b"corrupt")
                store.save({"cursor":{"step":4}})
                self.assertTrue(intact.exists())


if __name__ == "__main__":
    unittest.main()

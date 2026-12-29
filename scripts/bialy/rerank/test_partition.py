import argparse
import contextlib
import io
import json
import random
import tempfile
import unittest
from pathlib import Path

import partition


class Partition(unittest.TestCase):
    def test_explicit_validation_dumps_are_used_whole_and_never_trained_on(self):
        train, validation = partition.partition(range(10), ["v1", "v2"], 0.5, random.Random(7))
        self.assertEqual(sorted(train), list(range(10)))
        self.assertEqual(validation, ["v1", "v2"])

    def test_without_validation_dumps_a_seeded_share_is_held_out(self):
        first = partition.partition(range(10), [], 0.2, random.Random(7))
        again = partition.partition(range(10), [], 0.2, random.Random(7))
        self.assertEqual(first, again)
        self.assertEqual((len(first[0]), len(first[1])), (8, 2))
        self.assertEqual(sorted(first[0] + first[1]), list(range(10)))

    def test_a_row_limit_applies_to_training_rows(self):
        train, validation = partition.partition(range(10), ["v"], 0.1, random.Random(1), limit=3)
        self.assertEqual((len(train), validation), (3, ["v"]))

    def test_examples_come_from_the_dumps_the_arguments_name(self):
        parser = argparse.ArgumentParser()
        parser.add_argument("--dump", action="append", default=[])
        parser.add_argument("--val-fraction", type=float, default=0.1)
        parser.add_argument("--max-rows", type=int, default=0)
        partition.arguments(parser)
        args = parser.parse_args(["--dump", "train-a", "--dump", "train-b", "--val-dump", "held"])
        dumps = {"train-a": [1, 2], "train-b": [3], "held": [9]}
        with contextlib.redirect_stderr(io.StringIO()) as log:
            train, validation = partition.examples(args, random.Random(7), dumps.__getitem__, lambda rows, rng: sorted(rows))
        self.assertEqual((train, validation), ([1, 2, 3], [9]))
        self.assertIn("rows 4: 3 train examples, 1 validation examples", log.getvalue())

    def test_the_saved_epochs_measures_are_written_when_asked(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "metrics.json"
            value = partition.measures(path, 3, 512, 0.4, 0.7, 0.2, 100, 20)
            self.assertEqual(json.loads(path.read_text()), value)
            self.assertEqual(value["val_acc"], 0.7)
            self.assertEqual((value["epoch"], value["val_examples"]), (3, 20))
        self.assertEqual(partition.measures(None, 1, 512, 0.5, 0.6, 0.3, 10, 2)["val_loss"], 0.5)

    def test_explicit_empty_val_dump_is_refused(self):
        parser = argparse.ArgumentParser()
        parser.add_argument("--dump", action="append", default=[])
        parser.add_argument("--val-fraction", type=float, default=0.1)
        parser.add_argument("--max-rows", type=int, default=0)
        partition.arguments(parser)
        args = parser.parse_args(["--dump", "train-a", "--val-dump", "empty"])
        dumps = {"train-a": [1, 2, 3, 4], "empty": []}
        with self.assertRaisesRegex(ValueError, "empty|no rows"):
            partition.examples(args, random.Random(7), dumps.__getitem__, lambda rows, rng: sorted(rows))

    def test_train_rerank_requires_validation_labels_and_writes_model_before_metrics(self):
        import sys
        import types
        from unittest import mock

        torch_stub = types.ModuleType("torch")
        torch_stub.no_grad = contextlib.nullcontext
        torch_nn = types.ModuleType("torch.nn")
        torch_nn_f = types.ModuleType("torch.nn.functional")
        torch_utils = types.ModuleType("torch.utils")
        torch_data = types.ModuleType("torch.utils.data")
        torch_data.DataLoader = object
        torch_data.Dataset = object
        laya_stub = types.ModuleType("laya")
        laya_common = types.ModuleType("laya.common")
        laya_common.QTYPES = {}
        laya_common.build_sequence = None
        laya_common.collate_items = None
        laya_stub.common = laya_common
        headfile_stub = types.ModuleType("headfile")
        stubs = {
            "torch": torch_stub,
            "torch.nn": torch_nn,
            "torch.nn.functional": torch_nn_f,
            "torch.utils": torch_utils,
            "torch.utils.data": torch_data,
            "laya": laya_stub,
            "laya.common": laya_common,
            "headfile": headfile_stub,
        }
        with mock.patch.dict(sys.modules, stubs):
            import train_rerank

            class DummyModel:
                def eval(self):
                    pass

            with self.subTest("empty_validation_labels"):
                with self.assertRaisesRegex(ValueError, "no usable labels"):
                    train_rerank.evaluate(DummyModel(), [], "cpu")

            with self.subTest("model_saved_before_metrics"):
                with tempfile.TemporaryDirectory() as directory:
                    out = Path(directory) / "head.safetensors"
                    metrics = Path(directory) / "metrics.json"
                    args = argparse.Namespace(label="code-rank", model="m", metrics=str(metrics))

                    def fail_save(*a, **kw):
                        raise OSError("disk full")

                    train_rerank.headfile.save = fail_save
                    with self.assertRaises(OSError):
                        train_rerank.save_best(out, DummyModel(), args, 1, 512, 0.4, 0.7, 0.2, 10, 2)
                    self.assertFalse(metrics.exists())

                    order = []

                    def ok_save(*a, **kw):
                        order.append(("save", metrics.exists()))

                    train_rerank.headfile.save = ok_save
                    train_rerank.save_best(out, DummyModel(), args, 1, 512, 0.4, 0.7, 0.2, 10, 2)
                    self.assertEqual(order, [("save", False)])
                    self.assertTrue(metrics.exists())


if __name__ == "__main__":
    unittest.main()

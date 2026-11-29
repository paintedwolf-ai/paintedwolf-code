"""Contract tests for the immutable collections shipped in the WASI image."""

import copy
from pathlib import Path
import runpy
import unittest

PACKAGE = runpy.run_path(str(Path(__file__).with_name("rpds_wasi") / "rpds" / "__init__.py"))
HashTrieMap = PACKAGE["HashTrieMap"]
HashTrieSet = PACKAGE["HashTrieSet"]
List = PACKAGE["List"]
Queue = PACKAGE["Queue"]


class CollectionTests(unittest.TestCase):
    def assert_preserved_across_copies(self, item):
        self.assertEqual(item, copy.copy(item))
        reconstruct, args = item.__reduce__()
        self.assertEqual(item, reconstruct(*args))
        self.assertEqual(hash(item), hash(reconstruct(*args)))
        self.assertEqual(repr(item), repr(reconstruct(*args)))

    def test_map_updates_keep_the_original(self):
        original = HashTrieMap({"a": 1}, b=2)
        self.assertEqual(original["a"], 1)
        self.assertEqual(len(original), 2)
        self.assertIn("b", original)
        self.assertEqual(set(original.keys()), {"a", "b"})
        self.assertEqual(set(original.values()), {1, 2})
        self.assertEqual(dict(original.items()), {"a": 1, "b": 2})
        self.assertEqual(original.get("missing", 0), 0)
        self.assertEqual(original.insert("a", 3), {"a": 3, "b": 2})
        self.assertEqual(original.remove("a"), {"b": 2})
        self.assertIs(original.discard("missing"), original)
        self.assertEqual(original.discard("b"), {"a": 1})
        self.assertEqual(original.update(HashTrieMap({"a": 2}), [("c", 3)], d=4), {"a": 2, "b": 2, "c": 3, "d": 4})
        self.assertEqual(original | {"a": 3}, {"a": 3, "b": 2})
        self.assertEqual({"a": 3, "c": 5} | original, {"a": 1, "b": 2, "c": 5})
        self.assertIs(original.update(), original)
        self.assertIs(HashTrieMap.convert(original), original)
        self.assertEqual(HashTrieMap.convert([("x", 1)]), {"x": 1})
        self.assertEqual(HashTrieMap.fromkeys(("x", "y"), 1), {"x": 1, "y": 1})
        self.assertEqual(original, {"a": 1, "b": 2})
        with self.assertRaises(KeyError):
            original.remove("missing")
        self.assert_preserved_across_copies(original)
        self.assertEqual(hash(original), hash(original))

    def test_set_operations_keep_the_original(self):
        original = HashTrieSet([1, 2])
        self.assertEqual(list(sorted(original)), [1, 2])
        self.assertEqual(len(original), 2)
        self.assertIn(1, original)
        self.assertIs(original.insert(1), original)
        self.assertEqual(original.insert(3), {1, 2, 3})
        self.assertEqual(original.remove(1), {2})
        with self.assertRaises(KeyError):
            original.remove(3)
        self.assertEqual(original.discard(2), {1})
        self.assertIs(original.discard(3), original)
        self.assertIs(original.update(), original)
        self.assertEqual(original.update([3]), {1, 2, 3})
        self.assertEqual(original.union([3]), {1, 2, 3})
        self.assertEqual(original.intersection([2]), {2})
        self.assertEqual(original.difference([2]), {1})
        self.assertEqual(original.symmetric_difference([2, 3]), {1, 3})
        self.assertTrue(original.issubset({1, 2, 3}))
        self.assertTrue(original.issuperset({2}))
        self.assertTrue(original.isdisjoint({3}))
        self.assertEqual(original | {3}, {1, 2, 3})
        self.assertEqual(original & {2}, {2})
        self.assertEqual(original - {2}, {1})
        self.assertEqual(original ^ {2, 3}, {1, 3})
        self.assertEqual(original, {1, 2})
        self.assert_preserved_across_copies(original)

    def test_list_and_queue_preserve_order(self):
        items = List([1, 2])
        self.assertTrue(items)
        self.assertEqual(len(items), 2)
        self.assertEqual(list(items), [1, 2])
        self.assertEqual(items.first, 1)
        self.assertEqual(list(items.rest), [2])
        self.assertEqual(list(items.push_front(0)), [0, 1, 2])
        self.assertEqual(list(items.drop_first()), [2])
        self.assertEqual(list(items.reverse()), [2, 1])
        self.assertEqual(list(items), [1, 2])
        self.assert_preserved_across_copies(items)
        self.assertFalse(List())
        with self.assertRaises(IndexError):
            _ = List().first
        with self.assertRaises(IndexError):
            List().drop_first()

        queue = Queue([1, 2])
        self.assertTrue(queue)
        self.assertEqual(len(queue), 2)
        self.assertEqual(list(queue), [1, 2])
        self.assertEqual(queue.peek, 1)
        self.assertEqual(list(queue.enqueue(3)), [1, 2, 3])
        self.assertEqual(list(queue.dequeue()), [2])
        self.assertEqual(list(queue), [1, 2])
        self.assert_preserved_across_copies(queue)
        self.assertFalse(Queue())
        self.assertTrue(Queue().is_empty)
        with self.assertRaises(IndexError):
            _ = Queue().peek
        with self.assertRaises(IndexError):
            Queue().dequeue()

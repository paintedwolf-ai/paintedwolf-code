import json
import unittest

from grounding.suites.gb03_evidence.recall_projection import compare_recall_search


class RecallProjectionTest(unittest.TestCase):
    def compare(self, *, path="first.go", source="package demo\n\nreturn 1", index=1):
        stored = json.dumps({
            "hits": [{"path": "first.go", "hit_id": "internal-id", "body": ["package demo", "", "return 1"]}],
            "receipt": {"tool": "recall"},
        }).encode()
        model_metadata = json.dumps({
            "hits": [{"body_part": index, "path": path}],
            "receipt": {"tool": "recall"},
        })
        projection = (
            f"Data from tool (recall_metadata):\n[recall#1]\n{model_metadata}\n\n"
            f"Data from tool (recorded):\n~~~\n{source}\n~~~\n\n"
            "Data from host (tool_feedback):\n{}"
        )
        return compare_recall_search(delivered=projection, stored=stored, handle="recall#1", path="first.go")

    def test_visible_body_and_metadata_match_under_projection(self):
        proof = self.compare()
        self.assertTrue(proof["matches"])
        self.assertEqual(proof["wire_recorded_sha256"], proof["stored_recorded_sha256"])
        self.assertEqual(proof["wire_canonical_sha256"], proof["stored_visible_canonical_sha256"])
        self.assertNotEqual(proof["wire_sha256"], proof["stored_body_sha256"])
        self.assertEqual(proof["stored_hit_ids_omitted_on_wire"], ["internal-id"])

    def test_path_or_source_changes_fail_the_comparison(self):
        self.assertFalse(self.compare(path="other.go")["matches"])
        self.assertFalse(self.compare(source="package demo\n\nreturn 2")["matches"])

    def test_invalid_source_reference_fails_closed(self):
        with self.assertRaisesRegex(ValueError, "Invalid recorded recall reference"):
            self.compare(index=2)

"""Check the typed GB08 native receipt before any desktop is acquired."""
from unittest import TestCase

from grounding.suites.gb08_presentation.native_cases import NATIVE_CASES, native_api_state


class NativeCaseTests(TestCase):
    def test_native_slots_have_distinct_producers(self):
        self.assertEqual(len(NATIVE_CASES), 6)
        self.assertEqual(len({case.headless_selector for case in NATIVE_CASES}), 6)

    def test_grounded_requires_the_specific_delivered_target(self):
        grounded = next(case for case in NATIVE_CASES if case.state == "grounded")
        cite = {"handle": "read#1", "path": "app.go", "line": 3, "openable": True, "verdict": "traced"}
        message = {
            "id": "assistant-a", "role": "assistant",
            "grounding": {"traced": True, "cited_evidence": [cite]},
        }
        self.assertTrue(native_api_state(grounded, [message], {})["passed"])
        cite["line"] = 4
        self.assertFalse(native_api_state(grounded, [message], {})["passed"])

    def test_empty_link_requires_the_positive_control_and_no_empty_destination(self):
        empty = next(case for case in NATIVE_CASES if case.state == "empty")
        message = {
            "id": "assistant-a", "role": "assistant",
            "grounding": {"traced": True, "cited_evidence": []},
        }
        self.assertFalse(native_api_state(empty, [message], {})["passed"])
        message["grounding"]["cited_evidence"] = [
            {"handle": "read#1", "path": "app.go", "line": 3, "openable": True, "verdict": "traced"},
        ]
        self.assertTrue(native_api_state(empty, [message], {})["passed"])
        message["navigation_refs"] = [{"mention": "", "path": "app.go"}]
        self.assertFalse(native_api_state(empty, [message], {})["passed"])

    def test_withheld_requires_the_typed_counter_and_absent_note(self):
        withheld = next(case for case in NATIVE_CASES if case.state == "withheld_note")
        closeout = {"id": "closeout", "role": "assistant", "grounding": {"traced": True}}
        note = {"id": "note", "role": "assistant", "kind": "agent_note"}
        self.assertFalse(native_api_state(withheld, [closeout, note], {"withheld_notes": 1})["passed"])
        self.assertFalse(native_api_state(withheld, [closeout], {"withheld_notes": 0})["passed"])
        self.assertTrue(native_api_state(withheld, [closeout], {"withheld_notes": 1})["passed"])

    def test_linux_empty_link_rejects_an_actionable_nowhere(self):
        from grounding.suites.gb08_presentation.native_desktop import _native_linux_presentation
        from grounding.suites.gb08_presentation.native_linux import LinuxWindow

        self.assertEqual(LinuxWindow(1, "fixture").window, "fixture")
        nowhere = {"role": "text", "name": "nowhere", "text": ""}
        valid = {"role": "push button", "name": "app.go:3", "text": ""}
        self.assertTrue(_native_linux_presentation("empty", [nowhere, valid], None)["passed"])
        nowhere["role"] = "link"
        self.assertFalse(_native_linux_presentation("empty", [nowhere, valid], None)["passed"])

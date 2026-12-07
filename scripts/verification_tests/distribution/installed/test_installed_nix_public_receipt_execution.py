"""Cross-check exact GUI tool identity against the independent receipt table."""
from contextlib import nullcontext
import sqlite3
import unittest
from unittest.mock import patch

from linux_release.installed_cases.development import nix_receipt

PROJECT = "10000000-0000-4000-8000-000000000001"
SESSION = "10000000-0000-4000-8000-000000000002"
RECEIPT = "10000000-0000-4000-8000-000000000003"


class NixGuiReceiptTests(unittest.TestCase):
    def test_only_a_single_completed_invocation_for_the_exact_command_qualifies(self):
        connection = sqlite3.connect(":memory:")
        self.addCleanup(connection.close)
        read = lambda: nix_receipt.command_receipt(None, PROJECT, SESSION, "call-1")
        with patch.object(nix_receipt, "_database", return_value=nullcontext(connection)):
            with self.assertRaisesRegex(ValueError, "table"):
                read()
            connection.execute("CREATE TABLE invocation_receipts(id TEXT,project_id TEXT,session_id TEXT,"
                               "tool_call_id TEXT,tool_name TEXT,status TEXT,invoked INTEGER)")
            insert = "INSERT INTO invocation_receipts VALUES(?,?,?,?,?,?,?)"
            row = (RECEIPT, PROJECT, SESSION, "call-1", "command", "completed", 1)
            for wrong in [(RECEIPT, SESSION, SESSION, *row[3:]), (*row[:3], "other", *row[4:]),
                          (*row[:4], "read", *row[5:]), (*row[:5], "error", 1), (*row[:6], 0)]:
                connection.execute(insert, wrong)
                with self.assertRaisesRegex(ValueError, "unique"):
                    read()
                connection.execute("DELETE FROM invocation_receipts")
            connection.execute(insert, row)
            self.assertEqual(read(), {"receipt_id": RECEIPT, "invoked": True})
            connection.execute(insert, row)
            with self.assertRaisesRegex(ValueError, "unique"):
                read()
            with self.assertRaisesRegex(ValueError, "bounded"):
                nix_receipt.command_receipt(None, PROJECT, SESSION, "bad call ID")

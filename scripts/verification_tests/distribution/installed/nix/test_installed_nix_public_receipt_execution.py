"""Cross-check exact GUI tool identity against the independent receipt table."""
from contextlib import nullcontext
from pathlib import Path
import sqlite3
import unittest
from unittest.mock import patch

from linux_release.installed_cases.development import nix_receipt

PROJECT = "10000000-0000-4000-8000-000000000001"
SESSION = "10000000-0000-4000-8000-000000000002"
RECEIPT = "10000000-0000-4000-8000-000000000003"


class NixGuiReceiptTests(unittest.TestCase):
    def test_unavailable_control_keeps_its_bounded_role_and_inventory_facts(self):
        from linux_release.installed_cases.native_package import development as driver
        error = driver.CaseUnavailable("normal-native-control-observation-deadline")
        control = {"role": 29, "name": "Other choices", "match_count": 0, "inventory_complete": False}
        error.observations = {"desktop_control": {**control, "text_value": "private"}, "extra": "ignored"}
        with patch.object(driver, "require_owned_guest"), patch.object(driver, "_exercise_nix_daemon_or_dev_shell", side_effect=error), \
                patch.object(driver, "retain", side_effect=lambda *args: args) as retain:
            driver.execute({"artifact": {"installation":"deb"}}, "development", "nix-store-and-dev-shell", Path("unused"))
            self.assertEqual(retain.call_args.args[4], "unverified")
            self.assertEqual(retain.call_args.args[5]["desktop_control"], control)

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

    def test_sealed_package_uses_two_public_projects_and_requires_native_and_receipt_evidence(self):
        from contextlib import ExitStack
        from types import SimpleNamespace
        from unittest.mock import MagicMock
        from linux_release.installed_cases.native_package import development as native

        phases = [dict(socket_errno=13, exit_code=1, pid_namespace=41, stdout=""),
                  dict(socket_errno=0, exit_code=0, pid_namespace=40, stdout='{"version":"2.35.3"}')]
        binding = {"artifact": {"installation": "deb"}}
        for settled, receipt in [(True, True), (False, True), (True, False)]:
            with self.subTest(settled=settled, receipt=receipt), ExitStack() as scope:
                app = MagicMock()
                app.observations = {"private_api_available": False}
                scope.enter_context(patch.object(native, "InstalledApp", return_value=nullcontext(app)))
                scope.enter_context(patch.object(native, "native_nix_client", return_value=Path("/usr/bin/nix")))
                scope.enter_context(patch.object(native, "_host_pid_namespace", return_value=40))
                scope.enter_context(patch.object(native.ProviderFixture, "gui",
                                    return_value=nullcontext(SimpleNamespace(observations={}))))
                locations = []
                def open_turn(_app, _provider, project):
                    locations.append(project)
                    turn = MagicMock()
                    turn.session_id = SESSION
                    turn.observations = {"project_id": PROJECT}
                    turn.wait.return_value = [{"tool": "command", "tool_call_id": "call-1", "outcome": "completed"}]
                    return nullcontext(turn)
                scope.enter_context(patch.object(native, "GuiToolTurn", side_effect=open_turn))
                approval = scope.enter_context(patch.object(native, "approve_nix_host_once"))
                scope.enter_context(patch.object(native, "command_receipt", return_value={"invoked": True},
                                                 side_effect=None if receipt else ValueError("no receipt")))
                scope.enter_context(patch.object(native, "_wait_session_idle", return_value=(settled, "idle")))
                scope.enter_context(patch.object(native, "witness", side_effect=phases))
                if not (settled and receipt):
                    with self.assertRaises(ValueError):
                        native._exercise_nix_daemon_or_dev_shell(binding, "daemon")
                    approval.assert_not_called()
                    continue
                status, observed, _ = native._exercise_nix_daemon_or_dev_shell(binding, "daemon")
                self.assertEqual(status, "passed")
                self.assertEqual([p.name for p in locations], ["ordinary", "approved"])
                self.assertEqual(len(set(locations)), 2)
                self.assertEqual([r["native"] for r in observed["phases"]], phases)
                self.assertEqual(approval.call_args.args[1]["capability_request"], {"host_execution": True})

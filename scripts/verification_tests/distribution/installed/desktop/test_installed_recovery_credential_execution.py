"""Exercise metadata-only custody and the ordered snapshot, credential and restoration witnesses."""
from contextlib import nullcontext
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases.recovery import credential as case
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class RecoveryCredentialTests(unittest.TestCase):
    def test_custody_observes_private_file_metadata_only(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            vault = root / "credential-vault.age"
            vault.write_bytes(b"opaque")
            vault.chmod(0o600)
            with patch.object(Path, "read_bytes", side_effect=AssertionError("vault contents were read")):
                self.assertEqual(case.vault_custody(root), {"owner_verified":True, "mode":"0o600"})
                vault.chmod(0o644)
                with self.assertRaises(CaseFailed):
                    case.vault_custody(root)
                moved = root / "other"
                vault.rename(moved)
                vault.symlink_to(moved)
                with self.assertRaises(CaseFailed):
                    case.vault_custody(root)

    def test_live_engine_fails_closed_before_changing_unavailable_history(self):
        app = SimpleNamespace(observations={"engine_identity":{"pid":123,"start_time_ticks":77}})
        with patch.object(case,"process_identity",return_value={"start_time_ticks":77}):
            with self.assertRaises(CaseUnavailable):
                case.engine_stopped(app)
        with patch.object(case,"process_identity",side_effect=ProcessLookupError()):
            case.engine_stopped(app)
        with patch.object(case,"process_identity",return_value={"start_time_ticks":88}):
            case.engine_stopped(app)

    def test_refuses_arbitrary_corpus_and_unapproved_profile(self):
        for spec in (None, {"format_version":True,"fixture":"released-corpus-1.0.2"}, {}, {"path":"/other"}):
            with self.subTest(spec=spec), self.assertRaises(ValueError):
                case.run({"case_inputs":{"recovery":spec}})
        with patch.object(case,"require_owned_guest",side_effect=CaseUnavailable("not a disposable account")):
            with self.assertRaises(CaseUnavailable):
                case.run({"case_inputs":{"recovery":case.FIXTURE}})

    def run_fixture(self, *, revisions=None, target_id="tool-after", selected="device-provider", health=200):
        real = MagicMock()
        real.__enter__.return_value = real
        real.request.return_value = {"status":health}
        self.events = []
        def note(phase, result=None):
            def call(*args, **kwargs):
                self.events.append(phase)
                return result
            return call
        corpus = {"schema_identity":{"revision":4},"app_version":"1.0.2","project_id":"project","session_id":"session"}
        self.enterContext(patch.object(case,"require_owned_guest"))
        self.enterContext(patch.object(case.interrupted_recovery,"seed",return_value=(corpus,Path("fixture"))))
        self.enterContext(patch.object(case.interrupted_recovery,"stored",side_effect=revisions or [(4,"old"),(5,"old"),(5,"old")]))
        self.enterContext(patch.object(case.ProviderFixture,"gui",return_value=nullcontext(object())))
        self.enterContext(patch.object(case,"InstalledApp",return_value=real))
        self.enterContext(patch.object(case,"interactive_window"))
        self.enterContext(patch.object(case,"published",side_effect=note("snapshot",{"id":"original-point"})))
        self.enterContext(patch.object(case,"seed_definition",return_value=("label","device-provider")))
        self.enterContext(patch.object(case,"save_and_use",side_effect=note("store_credential",{
            "provider_id":"device-provider","turn":{"tool_call_id":"tool-before"}})))
        self.enterContext(patch.object(case,"vault_custody",side_effect=note("custody",{"mode":"0o600"})))
        self.enterContext(patch.object(case,"engine_stopped",side_effect=note("stopped")))
        self.enterContext(patch.object(case.interrupted_recovery,"incompatible_copy",side_effect=note("negative_control")))
        ui = MagicMock()
        ui.__enter__.return_value.click.side_effect = note("public_restore")
        self.enterContext(patch.object(case,"DesktopUI",return_value=ui))
        self.enterContext(patch.object(case,"restored",side_effect=note("restored")))
        self.enterContext(patch.object(case,"restored_credential_turn",side_effect=note("reconnect",{
            "turn":{"tool_call_id":target_id},"default_model":{"provider_id":selected},"window":{"visible":True},"authenticated_discovery":True})))
        return case.run({"case_inputs":{"recovery":case.FIXTURE}})

    def test_authenticated_turn_occurs_after_the_snapshot_and_after_restoration(self):
        obs, streams = self.run_fixture()
        self.assertEqual(self.events,["snapshot","store_credential","custody","stopped","negative_control",
                                      "public_restore","restored","custody","reconnect"])
        self.assertEqual(obs["sub_assertions"],{"restart_credential_custody":"passed","recovery_point_restore":"passed"})
        self.assertEqual(streams,{})

    def test_wrong_restored_selection_or_reused_turn_is_refused(self):
        for args in [{"selected":"other"},{"target_id":"tool-before"},{"health":503},
                     {"revisions":[(5,"old")]},{"revisions":[(4,"old"),(5,"old"),(5,"new")]}]:
            with self.subTest(args=args), self.assertRaises(CaseFailed):
                self.run_fixture(**args)

    def test_failure_keeps_only_bounded_recovery_phase(self):
        with self.assertRaises(CaseFailed) as raised:
            self.run_fixture(health=503)
        self.assertEqual(raised.exception.observations, {
            "recovery_progress":{"phase":"first installed launch","released_revision":4}})
        self.assertEqual(raised.exception.streams, {})

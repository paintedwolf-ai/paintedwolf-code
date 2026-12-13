"""Unit and broken-app negative-control tests for git/lfs-and-signing installed driver."""
from __future__ import annotations

import hashlib
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock

from scripts.linux_release.installed_cases import desktop, desktop_git_lfs_signing
from scripts.linux_release.installed_cases.records import CaseFailed, CaseUnavailable


def _binding(install_root: Path, installed_paths: dict | None = None) -> dict:
    b = {
        "source_commit": "0" * 40,
        "artifact": {"id": "deb-amd64", "path": "/tmp/painted-wolf-code.deb", "sha256": "a" * 64},
        "install_root": str(install_root),
        "case_inputs": {"desktop": {"format_version": 1}},
    }
    if installed_paths is not None:
        b["installed_paths"] = installed_paths
    return b


def _make_install_root(base: Path) -> tuple[Path, Path, Path]:
    root = base / "opt" / "painted-wolf-code"
    git_bin = root / "gitengine" / "bin" / "git"
    lfs_bin = root / "gitengine" / "bin" / "git-lfs"
    git_bin.parent.mkdir(parents=True, exist_ok=True)
    git_bin.write_text("#!/bin/sh\n", encoding="utf-8")
    lfs_bin.write_text("#!/bin/sh\n", encoding="utf-8")
    return root, git_bin, lfs_bin


class GitLfsSigningHelperTests(unittest.TestCase):
    def test_resolve_bundled_git_tools_strict_root_and_errors(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root, git_bin, lfs_bin = _make_install_root(base)
            r, g, gl = desktop_git_lfs_signing._resolve_bundled_git_tools(_binding(root))
            self.assertEqual((r, g, gl), (root.resolve(), git_bin.resolve(), lfs_bin.resolve()))

            # Explicit installed_paths inside install_root
            r2, g2, gl2 = desktop_git_lfs_signing._resolve_bundled_git_tools(
                _binding(root, {"git-observer": str(git_bin), "git-lfs-observer": str(lfs_bin)})
            )
            self.assertEqual((r2, g2, gl2), (root.resolve(), git_bin.resolve(), lfs_bin.resolve()))

            # Escaped binary outside install_root -> CaseFailed
            outside = base / "outside-git"
            outside.write_text("#!/bin/sh\n", encoding="utf-8")
            with self.assertRaises(CaseFailed):
                desktop_git_lfs_signing._resolve_bundled_git_tools(
                    _binding(root, {"git-observer": str(outside), "git-lfs-observer": str(lfs_bin)})
                )

            # Missing install_root -> CaseUnavailable
            with self.assertRaises(CaseUnavailable):
                desktop_git_lfs_signing._resolve_bundled_git_tools(_binding(base / "does-not-exist"))

            # Missing git-lfs -> CaseUnavailable
            lfs_bin.unlink()
            with self.assertRaises(CaseUnavailable):
                desktop_git_lfs_signing._resolve_bundled_git_tools(_binding(root))

    def test_run_cmd_and_thin_env(self) -> None:
        env = desktop_git_lfs_signing._thin_git_env(Path("/opt/pw/gitengine/bin"), Path("/tmp/h"))
        self.assertEqual(env["PATH"], "/opt/pw/gitengine/bin:/usr/bin:/bin")
        self.assertEqual(env["GIT_CONFIG_NOSYSTEM"], "1")

        with mock.patch("subprocess.run", return_value=subprocess.CompletedProcess([], 0, b"ok\n", b"")):
            res = desktop_git_lfs_signing._run_cmd(["/opt/pw/gitengine/bin/git", "--version"], env=env)
        self.assertEqual(res, {"exit_code": 0, "stdout": "ok", "stderr": ""})

        with mock.patch("subprocess.run", side_effect=OSError("enoent")):
            with self.assertRaises(CaseUnavailable):
                desktop_git_lfs_signing._run_cmd(["/opt/pw/gitengine/bin/git"], env=env)


class GitLfsSigningExecutionTests(unittest.TestCase):
    def _run_simulated(
        self,
        *,
        escape_exec_path: bool = False,
        corrupt_pointer: bool = False,
        corrupt_smudge: bool = False,
        fail_verify: bool = False,
        ssh_keygen_present: bool = True,
    ) -> tuple[dict, dict]:
        payload = b"painted-wolf-lfs-binary-fixture-" * 128
        payload_sha = hashlib.sha256(payload).hexdigest()

        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            install_root, _git_bin, _lfs_bin = _make_install_root(base)
            evidence_root = base / "evidence"
            fake_keygen = base / "ssh-keygen"
            if ssh_keygen_present:
                fake_keygen.write_text("#!/bin/sh\n", encoding="utf-8")

            def fake_run(argv, *, cwd=None, env, timeout=30):
                if argv[0] == str(fake_keygen):
                    key_path = Path(argv[-1])
                    key_path.write_text("PRIVATE\n", encoding="utf-8")
                    Path(f"{key_path}.pub").write_text("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest\n", encoding="utf-8")
                    return {"exit_code": 0, "stdout": "", "stderr": ""}
                if argv[1:] == ["--exec-path"]:
                    p = "/usr/lib/git-core" if escape_exec_path else str(install_root / "gitengine/libexec/git-core")
                    return {"exit_code": 0, "stdout": p, "stderr": ""}
                if argv[1:] == ["show", "HEAD:sample.bin"]:
                    if corrupt_pointer:
                        return {"exit_code": 0, "stdout": "raw-not-an-lfs-pointer", "stderr": ""}
                    return {
                        "exit_code": 0,
                        "stdout": (
                            "version https://git-lfs.github.com/spec/v1\n"
                            f"oid sha256:{payload_sha}\n"
                            f"size {len(payload)}"
                        ),
                        "stderr": "",
                    }
                if argv[1:] == ["lfs", "ls-files", "--long"]:
                    return {"exit_code": 0, "stdout": f"{payload_sha} * sample.bin", "stderr": ""}
                if argv[1:] == ["checkout", "--", "sample.bin"]:
                    assert cwd is not None
                    (Path(cwd) / "sample.bin").write_bytes(b"corrupted" if corrupt_smudge else payload)
                    return {"exit_code": 0, "stdout": "", "stderr": ""}
                if argv[1:] == ["verify-commit", "HEAD"]:
                    if fail_verify:
                        return {"exit_code": 1, "stdout": "", "stderr": "No signature"}
                    return {
                        "exit_code": 0,
                        "stdout": "",
                        "stderr": 'Good "git" signature for pw-release-test@paintedwolf.local with ED25519 key',
                    }
                return {"exit_code": 0, "stdout": "", "stderr": ""}

            with mock.patch.object(desktop_git_lfs_signing, "SSH_KEYGEN_BIN", str(fake_keygen)), \
                 mock.patch.object(desktop_git_lfs_signing, "_run_cmd", side_effect=fake_run), \
                 mock.patch.object(desktop_git_lfs_signing, "_installed_gui_signing",
                                   return_value={"explicit_signing": {"signature_verified": True}}):
                result = desktop.execute(_binding(install_root), "git", "lfs-and-signing", evidence_root)
            doc = json.loads((evidence_root / "git/lfs-and-signing/execution.json").read_text())
            return result, doc

    def test_bundled_lfs_and_ssh_signing_pass_after_desktop_proof(self) -> None:
        result, doc = self._run_simulated()
        self.assertEqual(result["status"], "passed")
        subs = doc["observations"]["sub_assertions"]
        self.assertEqual(subs["bundled_git_exec_path"], "passed")
        self.assertEqual(subs["lfs_track_commit_smudge_clean"], "passed")
        self.assertEqual(subs["ssh_commit_signing_and_verify"], "passed")
        self.assertEqual(subs["installed_app_gui_signing_flow"], "passed")
        self.assertTrue(doc["observations"]["installed_app_gui_signing"]["explicit_signing"]["signature_verified"])

    def test_desktop_signing_distinguishes_explicit_action_and_repository_default(self):
        for signed, unexpected_signature in [(False, False), (False, True), (True, False)]:
            with self.subTest(signed=signed, unexpected_signature=unexpected_signature):
                ui, checkbox = mock.MagicMock(), mock.MagicMock()
                git_chip = mock.MagicMock()
                git_chip.getState.return_value.contains.return_value = False
                panel = mock.MagicMock()
                ui.find.side_effect = [git_chip]
                ui.api.RELATION_CONTROLLER_FOR = 3
                region = mock.MagicMock()
                region.getRelationType.return_value = 3
                region.getNTargets.return_value = 1
                region.getTarget.return_value = panel
                panel.name = 'Git'
                panel.get_application.return_value = git_chip.get_application.return_value
                panel.getRole.return_value = ui.api.ROLE_LANDMARK
                panel.getState.return_value.contains.side_effect = lambda state: state == ui.api.STATE_SHOWING
                git_chip.getRelationSet.return_value = [region]
                ui.descendants.return_value = [checkbox]
                ui.api.ROLE_CHECK_BOX = 7
                checkbox.name = 'Sign commit'
                checkbox.getRole.return_value = 7
                ui._x11_session_env.return_value = None
                checkbox.getState.return_value.contains.side_effect = [False, True]
                checkbox.queryAction.return_value.nActions = 1
                checkbox.queryAction.return_value.doAction.return_value = True
                name = 'signed' if signed else 'unsigned'
                word = f'Installed desktop {name} qualification'
                headers = 'tree test'
                if signed or unexpected_signature:
                    headers += '\ngpgsig -----BEGIN SSH SIGNATURE-----'
                git = mock.Mock(side_effect=['original', 'signed.txt', 'created', word, headers, ''])
                with tempfile.TemporaryDirectory() as directory:
                    fixture = Path(directory) / 'signed.txt'
                    if unexpected_signature:
                        with self.assertRaisesRegex(CaseFailed, 'without explicit consent'):
                            desktop_git_lfs_signing._desktop_commit(ui, git, fixture, word, signed=signed)
                    else:
                        evidence = desktop_git_lfs_signing._desktop_commit(ui, git, fixture, word, signed=signed)
                        self.assertEqual(evidence['signature_verified'], signed)
                        if signed:
                            git.assert_called_with('verify-commit', 'created')
                            checkbox.queryAction.return_value.doAction.assert_called_once_with(0)
                        else:
                            checkbox.queryAction.assert_not_called()
                        ui.fill.assert_called_once_with(
                            ui.api.ROLE_ENTRY, 'Commit message… (⏎ commit · ⇧⏎ newline)', word, prefer_keyboard=False,
                        )
                        self.assertEqual(ui.click.call_args_list, [mock.call('Git'), mock.call('Stage & commit')])

    def test_git_region_rejects_an_ambiguous_control_relationship(self):
        ui, chip, relation = mock.MagicMock(), mock.MagicMock(), mock.MagicMock()
        relation.getRelationType.return_value = ui.api.RELATION_CONTROLLER_FOR
        relation.getNTargets.return_value = 2
        chip.getRelationSet.return_value = [relation]
        with self.assertRaisesRegex(CaseUnavailable, 'unique panel'):
            desktop_git_lfs_signing._git_region(ui, chip)
        ui.find.assert_not_called()

    def test_missing_git_region_retains_exact_disclosure_state(self):
        ui, chip = mock.MagicMock(), mock.MagicMock()
        chip.getRelationSet.return_value = []
        chip.getState.return_value.contains.return_value = True
        unavailable = CaseUnavailable('installed Git landmark is unavailable')
        unavailable.observations = {'desktop_control': {'inventory_complete': True}}
        ui.find.side_effect = unavailable
        with mock.patch.object(desktop_git_lfs_signing.time, 'monotonic', side_effect=[0, 0, 5]), \
                mock.patch.object(desktop_git_lfs_signing.time, 'sleep'):
            with self.assertRaises(CaseUnavailable) as failure:
                desktop_git_lfs_signing._git_region(ui, chip)
        self.assertEqual(failure.exception.observations, {
            'desktop_control': {'inventory_complete': True},
            'git_disclosure': {'expanded': True},
        })

    def test_git_region_requires_a_unique_visible_signing_checkbox(self):
        ui = mock.MagicMock()
        ui.api.ROLE_CHECK_BOX = 7
        wanted = mock.MagicMock(name='sign control')
        wanted.name = 'Sign commit'
        wanted.getRole.return_value = 7
        ui.descendants.return_value = [wanted, wanted]
        with self.assertRaisesRegex(CaseUnavailable, 'one visible signing checkbox') as failure:
            desktop_git_lfs_signing._find_signing_checkbox(ui, object())
        self.assertEqual(failure.exception.observations['git_panel']['signing_checkbox_count'], 2)
        ui.visible.return_value = False
        with mock.patch.object(desktop_git_lfs_signing.time, 'monotonic', side_effect=[0, 1, 16]):
            with self.assertRaises(CaseUnavailable):
                desktop_git_lfs_signing._find_signing_checkbox(ui, object())

    def test_waits_for_git_status_to_expose_signing(self):
        ui = mock.MagicMock()
        checkbox = mock.MagicMock()
        checkbox.name = 'Sign commit'
        checkbox.getRole.return_value = 7
        ui.api.ROLE_CHECK_BOX = 7
        ui.descendants.side_effect = [[], [checkbox]]
        with mock.patch.object(desktop_git_lfs_signing.time, 'sleep') as wait:
            self.assertIs(desktop_git_lfs_signing._find_signing_checkbox(ui, object()), checkbox)
        wait.assert_called_once_with(0.1)

    def test_desktop_signing_fixture_preserves_a_preexisting_global_config(self):
        with tempfile.TemporaryDirectory() as directory:
            guest = Path(directory)
            config = guest / '.gitconfig'
            config.write_text('existing configuration', encoding='utf-8')
            with mock.patch.object(desktop_git_lfs_signing, 'require_owned_guest'), \
                    mock.patch.object(desktop_git_lfs_signing.Path, 'home', return_value=guest), \
                    mock.patch.object(desktop_git_lfs_signing, 'InstalledApp') as launch:
                with self.assertRaisesRegex(CaseUnavailable, 'unused guest Git configuration'):
                    desktop_git_lfs_signing._installed_gui_signing(
                        {}, guest / 'git', guest, {}, guest / 'key', guest / 'allowed')
            launch.assert_not_called()
            self.assertEqual(config.read_text(encoding='utf-8'), 'existing configuration')

    def test_desktop_signing_fixture_retains_partial_evidence_and_cleans_owned_config(self):
        app, ui = mock.MagicMock(), mock.MagicMock()
        app.__enter__.return_value = app
        ui.__enter__.return_value = ui
        app.observations = {'capture_complete': True, 'output_limit': False}
        for refused in [False, True]:
            with self.subTest(refused=refused), tempfile.TemporaryDirectory() as directory:
                guest = Path(directory)
                config = guest / '.gitconfig'
                unsigned = {'commit': 'unsigned-fixture'}
                signed = {'commit': 'signed-fixture'}

                def desktop_commit(_ui, _git, fixture, message, *, signed: bool):
                    self.assertEqual(fixture.read_text(encoding='utf-8'), message + '\n')
                    self.assertIn(f'signingkey = {guest / "key"}', config.read_text(encoding='utf-8'))
                    self.assertEqual(config.stat().st_mode & 0o777, 0o600)
                    if signed and refused:
                        raise CaseFailed('second fixture refused')
                    return {'commit': 'signed-fixture'} if signed else unsigned

                with mock.patch.object(desktop_git_lfs_signing, 'require_owned_guest'), \
                        mock.patch.object(desktop_git_lfs_signing.Path, 'home', return_value=guest), \
                        mock.patch.object(desktop_git_lfs_signing, 'InstalledApp', return_value=app), \
                        mock.patch.object(desktop_git_lfs_signing, 'interactive_window', return_value={'visible': True}), \
                        mock.patch.object(desktop_git_lfs_signing, 'DesktopUI', return_value=ui), \
                        mock.patch.object(desktop_git_lfs_signing, 'dismiss_first_run_gate'), \
                        mock.patch.object(desktop_git_lfs_signing, 'run', return_value={'exit_code': 0}), \
                        mock.patch.object(desktop_git_lfs_signing, '_confirm_open_project_if_prompted'), \
                        mock.patch.object(desktop_git_lfs_signing, '_poll_project_for_root', return_value={'project': 'owned'}), \
                        mock.patch.object(desktop_git_lfs_signing, '_run_cmd', return_value={'exit_code': 0, 'stdout': ''}), \
                        mock.patch.object(desktop_git_lfs_signing, '_desktop_commit', side_effect=desktop_commit):
                    args = ({}, guest / 'git', guest, {}, guest / 'key', guest / 'allowed')
                    if refused:
                        with self.assertRaisesRegex(CaseFailed, 'second fixture refused') as failure:
                            desktop_git_lfs_signing._installed_gui_signing(*args)
                        self.assertEqual(failure.exception.observations['unsigned_default_under_local_config'], unsigned)
                    else:
                        proof = desktop_git_lfs_signing._installed_gui_signing(*args)
                        self.assertEqual(proof['explicit_signing'], signed)
                self.assertFalse(config.exists())

    def test_negative_control_fails_when_exec_path_escapes_install_root(self) -> None:
        result, doc = self._run_simulated(escape_exec_path=True)
        self.assertEqual(result["status"], "failed")
        self.assertIn("bundled-git-exec-path-escaped-install-root", doc["observations"]["reason"])

    def test_negative_control_fails_on_invalid_lfs_pointer(self) -> None:
        result, doc = self._run_simulated(corrupt_pointer=True)
        self.assertEqual(result["status"], "failed")
        self.assertIn("git-lfs-pointer-mismatch", doc["observations"]["reason"])

    def test_negative_control_fails_on_lfs_smudge_sha_mismatch(self) -> None:
        result, doc = self._run_simulated(corrupt_smudge=True)
        self.assertEqual(result["status"], "failed")
        self.assertIn("git-lfs-smudge-sha-mismatch", doc["observations"]["reason"])

    def test_negative_control_fails_on_verify_commit_failure(self) -> None:
        result, doc = self._run_simulated(fail_verify=True)
        self.assertEqual(result["status"], "failed")
        self.assertIn("git-verify-commit-failed", doc["observations"]["reason"])

    def test_honest_unverified_when_ssh_keygen_unavailable(self) -> None:
        result, doc = self._run_simulated(ssh_keygen_present=False)
        self.assertEqual(result["status"], "unverified")
        self.assertEqual(doc["observations"]["sub_assertions"]["lfs_track_commit_smudge_clean"], "passed")
        self.assertIn("ssh-keygen-unavailable", doc["observations"]["sub_assertions"]["ssh_commit_signing_and_verify"])


if __name__ == "__main__":
    unittest.main()

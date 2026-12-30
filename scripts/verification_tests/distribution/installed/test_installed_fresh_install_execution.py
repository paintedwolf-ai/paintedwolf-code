"""A launch cannot replace an observed fresh native installation transaction."""
import base64
import copy
import hashlib
import json
from pathlib import Path
import tempfile
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import desktop
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable
from linux_release.installed_results import admit
from linux_release.support_matrix import CATALOG, expand, variants

from linux_release.installed_cases.desktop import installation_transaction
from linux_release.installed_cases.records import retain


class InstalledFreshInstallTests(unittest.TestCase):
    def prepared(self, root):
        binding = {'source_commit': 'a' * 40, 'artifact': {'id': 'native-deb-amd64'}}
        observed = {'operation': 'fresh-install', 'expected_absent': True, 'installed': True,
                    'recovery_required': False, 'output_limit': False, 'profile_absent': True, 'webview_profile_absent': True}
        result = retain(binding, 'installation', 'preinstallation-transaction', root, 'passed', observed,
                        {'installer': b'bounded output'})
        binding['installation_transaction'] = {'format_version': 1, 'status': 'passed',
            'source_commit': binding['source_commit'], 'artifact_id': binding['artifact']['id'],
            'evidence': result['evidence'], 'observations': observed}
        return binding

    def test_only_complete_matching_retained_transaction_supplies_install_authority(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            binding = self.prepared(root)
            self.assertEqual(installation_transaction(binding, root), binding['installation_transaction']['evidence'])
            for changes in ({'status': 'failed'}, {'source_commit': 'b' * 40}, {'artifact_id': 'other'},
                            {'format_version': True}, {'evidence': []}):
                changed = copy.deepcopy(binding)
                changed['installation_transaction'].update(changes)
                with self.assertRaises(ValueError):
                    installation_transaction(changed, root)
            missing = copy.deepcopy(binding)
            missing['installation_transaction']['evidence'] *= 2
            with self.assertRaises(ValueError):
                installation_transaction(missing, root)

    def test_tampered_journal_and_claimed_effects_are_refused(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            binding = self.prepared(root)
            changed = copy.deepcopy(binding)
            changed['installation_transaction']['observations']['installed'] = False
            with self.assertRaises(ValueError):
                installation_transaction(changed, root)
            path = root / 'installation/preinstallation-transaction/execution.json'
            path.write_text('{}')
            with self.assertRaises(ValueError):
                installation_transaction(binding, root)
        self.assertIsNone(installation_transaction({}, Path('/does-not-exist')))

    def test_clean_install_consumes_the_immediate_first_launch_without_launching_again(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            binding = self.prepared(root)
            binding['execution_nonce'] = 'c' * 32
            app = MagicMock()
            app.__enter__.return_value = app
            app.observations = {'capture_complete': True, 'output_limit': False}
            app.request.return_value = {'status': 200}
            app.streams.return_value = {'app-stdout': b'owned first launch'}
            interactive = {'visible': True, 'sensitive': True, 'defunct': False, 'normal_actionable_control': True}
            with patch.object(desktop, 'InstalledApp', return_value=app), \
                    patch.object(desktop, 'interactive_window', return_value=interactive):
                first = desktop.prepare_first_launch(binding, root)
            self.assertEqual(first['status'], 'passed')
            binding['first_launch_transaction'] = first
            with patch.object(desktop, 'InstalledApp', side_effect=AssertionError('must not launch again')):
                result = desktop.execute(binding, 'installation', 'clean-install-and-launch', root)
            self.assertEqual(result['status'], 'passed')
            self.assertTrue(any('first-launch-transaction/' in item['path'] for item in result['evidence']))
            binding['execution_nonce'] = 'd' * 32
            with self.assertRaises(ValueError):
                desktop.observed_journal(binding, root, first, 'first-launch-transaction', first_launch=True)

    def test_first_launch_failure_or_unavailable_ui_is_retained_without_later_reinterpretation(self):
        for error, status in ((CaseFailed('captured crash'), 'failed'), (CaseUnavailable('missing UI'), 'unverified')):
            with self.subTest(status=status), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                binding = self.prepared(root)
                binding['execution_nonce'] = 'c' * 32
                app = MagicMock()
                app.__enter__.side_effect = error
                app.observations = {'capture_complete': True, 'output_limit': False, 'exit_code': -11}
                app.streams.return_value = {'app-stderr': b'owned failure output'}
                with patch.object(desktop, 'InstalledApp', return_value=app):
                    first = desktop.prepare_first_launch(binding, root)
                binding['first_launch_transaction'] = first
                self.assertEqual(first['status'], status)
                with patch.object(desktop, 'InstalledApp', side_effect=AssertionError('must not retry first launch')):
                    result = desktop.execute(binding, 'installation', 'clean-install-and-launch', root)
                self.assertEqual(result['status'], status)

    def _nix_binding(self, installation: str, *, store_path: str = '/nix/store/' + 'f' * 32 + '-painted-wolf-code',
                     sha256_hex: str = 'e' * 64, nonce: str = 'c' * 32,
                     environment_id: str = 'ubuntu-floor-gnome-wayland', variant_id: str = 'ubuntu-24-04-wayland-scale-100'):
        nar_hash = 'sha256-' + base64.b64encode(bytes.fromhex(sha256_hex)).decode()
        artifact = {
            'id': f'candidate-{installation}',
            'installation': installation,
            'architecture': 'amd64',
            'source_commit': 'a' * 40,
            'identity': {
                'kind': 'nix-closure',
                'sha256': sha256_hex,
                'store_path': store_path,
                'lock_sha256': '1' * 64,
            },
        }
        return {
            'source_commit': 'a' * 40,
            'artifact': artifact,
            'execution_nonce': nonce,
            'environment_id': environment_id,
            'variant_id': variant_id,
            'install_root': store_path + '/lib/painted-wolf-code',
            'payload': {
                'status': 'passed',
                'store_path': store_path,
                'nar_hash': nar_hash,
                'content_verified': True,
                'publisher_or_custody_authority': False,
            },
            'launcher': {'path': store_path + '/bin/painted-wolf-code'},
        }

    def test_nix_fresh_start_proves_clean_install_and_launch_for_all_nix_kinds_and_refuses_drift(self):
        interactive = {'visible': True, 'sensitive': True, 'defunct': False, 'normal_actionable_control': True}

        def healthy_app():
            app = MagicMock()
            app.__enter__.return_value = app
            app.observations = {'capture_complete': True, 'output_limit': False}
            app.request.return_value = {'status': 200}
            app.streams.return_value = {'app-stdout': b'owned nix first launch'}
            return app

        for kind in ('nixos-system', 'nix-package', 'nix-profile', 'home-manager', 'nix-run'):
            with self.subTest(nix_kind=kind), tempfile.TemporaryDirectory() as directory:
                base = Path(directory)
                fake_home = base / 'home'
                fake_home.mkdir()
                root = base / 'evidence'
                root.mkdir()
                store_dir = base / 'nix-store-target'
                launcher_file = store_dir / 'bin' / 'painted-wolf-code'
                launcher_file.parent.mkdir(parents=True)
                launcher_file.write_text('#!/bin/sh\nexit 0\n')
                binding = self._nix_binding(kind)
                store_path = binding['artifact']['identity']['store_path']
                expected_launcher = store_path + '/bin/painted-wolf-code'

                # Wire per-kind installed command link for kinds that install a command.
                sys_cmd = base / 'run-current-system' / 'sw' / 'bin' / 'painted-wolf-code'
                if kind == 'nixos-system':
                    sys_cmd.parent.mkdir(parents=True)
                    sys_cmd.symlink_to(expected_launcher)
                elif kind == 'nix-profile':
                    cmd = fake_home / '.nix-profile' / 'bin' / 'painted-wolf-code'
                    cmd.parent.mkdir(parents=True)
                    cmd.symlink_to(expected_launcher)
                elif kind == 'home-manager':
                    cmd = fake_home / '.local' / 'state' / 'nix' / 'profiles' / 'home-manager' / 'home-path' / 'bin' / 'painted-wolf-code'
                    cmd.parent.mkdir(parents=True)
                    cmd.symlink_to(expected_launcher)

                real_resolve = Path.resolve
                def fake_resolve(path_self, strict=False):
                    if path_self.is_symlink() and str(path_self.readlink()) == expected_launcher:
                        return Path(expected_launcher)
                    return real_resolve(path_self, strict=strict)

                with patch.object(Path, 'home', return_value=fake_home), \
                        patch.object(desktop, 'NIXOS_SYSTEM_COMMAND', sys_cmd), \
                        patch.object(Path, 'resolve', fake_resolve), \
                        patch.object(desktop, 'InstalledApp', return_value=healthy_app()), \
                        patch.object(desktop, 'interactive_window', return_value=interactive):
                    first = desktop.prepare_first_launch(binding, root)
                self.assertEqual(first['status'], 'passed')
                obs = first['observations']
                self.assertIn('profile_observation', obs)
                self.assertTrue(obs['profile_observation']['profile']['absent'])
                self.assertTrue(obs['profile_observation']['webview_profile']['absent'])
                self.assertIn('observed_at', obs['profile_observation'])
                self.assertEqual(obs['selected_artifact_identity']['store_path'], store_path)
                self.assertEqual(obs['nix_installation_observation']['installation'], kind)
                if kind in ('nixos-system', 'nix-profile', 'home-manager'):
                    self.assertEqual(obs['nix_installation_observation']['invocation_act'], 'installed-command-link')
                    self.assertEqual(obs['nix_installation_observation']['resolved_path'], expected_launcher)
                else:
                    self.assertEqual(obs['nix_installation_observation']['invocation_act'], 'direct-store-package-launcher')

                binding['first_launch_transaction'] = first
                with patch.object(desktop, 'InstalledApp', side_effect=AssertionError('must not launch again')):
                    result = desktop.execute(binding, 'installation', 'clean-install-and-launch', root)
                self.assertEqual(result['status'], 'passed')
                paths = [item['path'] for item in result['evidence']]
                self.assertIn('installation/clean-install-and-launch/execution.json', paths)
                self.assertIn('installation/first-launch-transaction/execution.json', paths)

        # Refused: installed command link missing or pointing to another store path.
        other_launcher = '/nix/store/' + '0' * 32 + '-other-build/bin/painted-wolf-code'
        for kind in ('nixos-system', 'nix-profile', 'home-manager'):
            for mode in ('missing', 'wrong_target'):
                with self.subTest(installed_link_kind=kind, mode=mode), tempfile.TemporaryDirectory() as directory:
                    base = Path(directory)
                    fake_home = base / 'home'
                    fake_home.mkdir()
                    root = base / 'evidence'
                    root.mkdir()
                    binding = self._nix_binding(kind)
                    sys_cmd = base / 'run-current-system' / 'sw' / 'bin' / 'painted-wolf-code'
                    if mode == 'wrong_target':
                        if kind == 'nixos-system':
                            target_link = sys_cmd
                        elif kind == 'nix-profile':
                            target_link = fake_home / '.nix-profile' / 'bin' / 'painted-wolf-code'
                        else:
                            target_link = fake_home / '.local' / 'state' / 'nix' / 'profiles' / 'home-manager' / 'home-path' / 'bin' / 'painted-wolf-code'
                        target_link.parent.mkdir(parents=True)
                        target_link.symlink_to(other_launcher)

                    real_resolve = Path.resolve
                    def fake_resolve_other(path_self, strict=False):
                        if path_self.is_symlink() and str(path_self.readlink()) == other_launcher:
                            return Path(other_launcher)
                        return real_resolve(path_self, strict=strict)

                    with patch.object(Path, 'home', return_value=fake_home), \
                            patch.object(desktop, 'NIXOS_SYSTEM_COMMAND', sys_cmd), \
                            patch.object(desktop, 'NIXOS_PER_USER_PROFILES', base / 'etc-profiles-per-user'), \
                            patch.object(Path, 'resolve', fake_resolve_other), \
                            self.assertRaisesRegex(ValueError, 'installed Nix command'):
                        desktop.prepare_first_launch(binding, root)

        # Fallback candidate command paths for nix-profile (XDG) and home-manager (~/.nix-profile, /etc/profiles/per-user).
        for kind, make_link in (
            ('nix-profile', lambda h, _p: h / '.local/state/nix/profile/bin/painted-wolf-code'),
            ('home-manager', lambda h, _p: h / '.nix-profile/bin/painted-wolf-code'),
            ('home-manager', lambda _h, p: p / 'alice/bin/painted-wolf-code'),
        ):
            with self.subTest(fallback_kind=kind, make_link=make_link), tempfile.TemporaryDirectory() as directory:
                base = Path(directory)
                fake_home = base / 'home'
                fake_home.mkdir()
                per_user = base / 'etc-profiles-per-user'
                root = base / 'evidence'
                root.mkdir()
                binding = self._nix_binding(kind)
                expected_launcher = binding['artifact']['identity']['store_path'] + '/bin/painted-wolf-code'
                cmd_link = make_link(fake_home, per_user)
                cmd_link.parent.mkdir(parents=True)
                cmd_link.symlink_to(expected_launcher)

                real_resolve = Path.resolve
                def fake_resolve_fb(path_self, strict=False):
                    if path_self.is_symlink() and str(path_self.readlink()) == expected_launcher:
                        return Path(expected_launcher)
                    return real_resolve(path_self, strict=strict)

                with patch.object(Path, 'home', return_value=fake_home), \
                        patch.object(desktop, 'NIXOS_PER_USER_PROFILES', per_user), \
                        patch.dict('os.environ', {'USER': 'alice'}), \
                        patch.object(Path, 'resolve', fake_resolve_fb), \
                        patch.object(desktop, 'InstalledApp', return_value=healthy_app()), \
                        patch.object(desktop, 'interactive_window', return_value=interactive):
                    first = desktop.prepare_first_launch(binding, root)
                self.assertEqual(first['status'], 'passed')
                self.assertEqual(first['observations']['nix_installation_observation']['command_path'], str(cmd_link))
                self.assertEqual(first['observations']['nix_installation_observation']['resolved_path'], expected_launcher)

        # Campaign-level test through campaign/execution.py:
        # 1) First execution in a clean guest passes clean-install-and-launch and writes campaign.json.
        # 2) Second execution in the same guest (profile now present) does NOT abort the campaign:
        #    campaign.json is written, no first-launch journal is written, clean-install-and-launch is
        #    unverified with the existing-profile reason, and other cases still run.
        from linux_release.campaign import execution as campaign_execution
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            fake_home = base / 'home'
            fake_home.mkdir()
            catalog = json.loads(CATALOG.read_text())
            env = copy.deepcopy(catalog['environments'][0])
            env['architectures'] = ['amd64']
            env['installations'] = ['deb', 'nix-package']
            env['qualification']['scaling']['uniform_percent'] = [100, 150]
            env['qualification']['scaling']['uniform_capabilities'] = []
            env['qualification']['scaling']['mixed_capabilities'] = []
            install_cap = copy.deepcopy(next(c for c in catalog['capabilities'] if c['id'] == 'installation'))
            install_cap['cases'] = ['clean-install-and-launch', 'all-helpers-and-resources']
            catalog['environments'] = [env]
            catalog['architectures'] = [a for a in catalog['architectures'] if a['id'] == 'amd64']
            catalog['installations'] = [i for i in catalog['installations'] if i['id'] in {'deb', 'nix-package'}]
            catalog['capabilities'] = [install_cap]
            planned = variants(env, 'installation', {'installation'})
            variant = planned[0]
            release = variant['release']
            snapshot = {
                'kind': release['snapshot_kind'],
                'channel': release['channel'],
                'value': hashlib.sha256(release['id'].encode()).hexdigest(),
            }
            binding_template = self._nix_binding('nix-package', environment_id=env['id'], variant_id=variant['id'])
            final = {'format_version': 1, 'source_commit': 'a' * 40, 'artifacts': [binding_template['artifact']]}
            facts = {k: 'recorded' for k in catalog['recorded_environment_facts']}
            env_obs = {
                'os_release': {'ID': release['os_ids'][0], 'VERSION_ID': release['version_id']},
                'session': {'Type': variant['display']['protocol']},
            }
            variant_obs = {
                'format_version': 1,
                'variant': variant,
                'snapshot': snapshot,
                'monitors': {'scales_percent': variant['scales_percent']},
                'factory': None,
            }
            other_case_runs = []
            real_execute_case = campaign_execution.execute_case
            def spy_execute_case(b, cap, case, r):
                if (cap, case) == ('installation', 'all-helpers-and-resources'):
                    other_case_runs.append(case)
                    return desktop.retain(b, cap, case, r, 'passed', {'checked': True})
                return real_execute_case(b, cap, case, r)

            def app_creating_profile():
                app = healthy_app()
                def enter_side_effect():
                    (fake_home / '.config/paintedwolf').mkdir(parents=True, exist_ok=True)
                    return app
                app.__enter__.side_effect = enter_side_effect
                return app

            out1 = base / 'run-1'
            out2 = base / 'run-2'
            with patch.object(Path, 'home', return_value=fake_home), \
                    patch.object(campaign_execution, 'current_tree', return_value='d' * 40), \
                    patch.object(campaign_execution, 'require_owned_guest', return_value={'owned': True}), \
                    patch.object(campaign_execution, 'bind', side_effect=lambda *a, **kw: copy.deepcopy(binding_template)), \
                    patch.object(campaign_execution, 'collect', return_value=(facts, copy.deepcopy(env_obs))), \
                    patch.object(campaign_execution, 'prepare_monitors', return_value={}), \
                    patch.object(campaign_execution, 'observe', return_value=variant_obs), \
                    patch.object(campaign_execution, 'execute_case', side_effect=spy_execute_case), \
                    patch.object(desktop, 'InstalledApp', side_effect=lambda _b: app_creating_profile()), \
                    patch.object(desktop, 'interactive_window', return_value=interactive):
                camp1 = campaign_execution.execute(
                    catalog, final, 'a' * 40, binding_template['artifact']['id'],
                    base, Path(binding_template['install_root']), env['id'], out1, 'd' * 40,
                    execution_nonce='c' * 32, variant_id=variant['id'], snapshot=snapshot,
                )
                self.assertTrue((out1 / 'campaign.json').is_file())
                c1_map = {c['id']: c for c in camp1['results'][0]['cases']}
                self.assertEqual(c1_map['clean-install-and-launch']['status'], 'passed')
                self.assertEqual(c1_map['all-helpers-and-resources']['status'], 'passed')
                self.assertTrue((out1 / 'evidence/installation/first-launch-transaction/execution.json').is_file())

                # Second execution in the same guest: profile now exists!
                camp2 = campaign_execution.execute(
                    catalog, final, 'a' * 40, binding_template['artifact']['id'],
                    base, Path(binding_template['install_root']), env['id'], out2, 'd' * 40,
                    execution_nonce='e' * 32, variant_id=variant['id'], snapshot=snapshot,
                )
                self.assertTrue((out2 / 'campaign.json').is_file())
                self.assertFalse((out2 / 'evidence/installation/first-launch-transaction/execution.json').exists())
                c2_map = {c['id']: c for c in camp2['results'][0]['cases']}
                self.assertEqual(c2_map['clean-install-and-launch']['status'], 'unverified')
                self.assertEqual(c2_map['all-helpers-and-resources']['status'], 'passed')
                c2_journal = json.loads((out2 / 'evidence/installation/clean-install-and-launch/execution.json').read_text())
                self.assertIn('profile', c2_journal['observations']['reason'].lower())
                self.assertEqual(len(other_case_runs), 2)

        # Admission accepts a Nix clean-install-and-launch result via AUXILIARY_CASE_JOURNALS with no special path.
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            fake_home = base / 'home'
            fake_home.mkdir()
            root = base / 'evidence'
            root.mkdir()
            catalog = json.loads(CATALOG.read_text())
            env = copy.deepcopy(catalog['environments'][0])
            env['architectures'] = ['amd64']
            env['installations'] = ['deb', 'nix-profile']
            env['qualification']['scaling']['uniform_percent'] = [100, 150]
            env['qualification']['scaling']['uniform_capabilities'] = []
            env['qualification']['scaling']['mixed_capabilities'] = []
            install_cap = copy.deepcopy(next(c for c in catalog['capabilities'] if c['id'] == 'installation'))
            install_cap['cases'] = ['clean-install-and-launch']
            catalog['environments'] = [env]
            catalog['architectures'] = [a for a in catalog['architectures'] if a['id'] == 'amd64']
            catalog['installations'] = [i for i in catalog['installations'] if i['id'] in {'deb', 'nix-profile'}]
            catalog['capabilities'] = [install_cap]
            planned = variants(env, 'installation', {'installation'})
            self.assertEqual(len(planned), 1)
            variant = planned[0]
            nix_row_meta = next(r for r in expand(catalog) if r['installation'] == 'nix-profile')
            binding = self._nix_binding('nix-profile', environment_id=env['id'], variant_id=variant['id'])
            expected_launcher = binding['artifact']['identity']['store_path'] + '/bin/painted-wolf-code'
            profile_cmd = fake_home / '.nix-profile' / 'bin' / 'painted-wolf-code'
            profile_cmd.parent.mkdir(parents=True)
            profile_cmd.symlink_to(expected_launcher)
            real_resolve = Path.resolve
            def fake_resolve_admit(path_self, strict=False):
                if path_self.is_symlink() and str(path_self.readlink()) == expected_launcher:
                    return Path(expected_launcher)
                return real_resolve(path_self, strict=strict)
            with patch.object(Path, 'home', return_value=fake_home), \
                    patch.object(Path, 'resolve', fake_resolve_admit), \
                    patch.object(desktop, 'InstalledApp', return_value=healthy_app()), \
                    patch.object(desktop, 'interactive_window', return_value=interactive):
                first = desktop.prepare_first_launch(binding, root)
            binding['first_launch_transaction'] = first
            with patch.object(desktop, 'InstalledApp', side_effect=AssertionError('must not launch again')):
                case_result = desktop.execute(binding, 'installation', 'clean-install-and-launch', root)
            release = variant['release']
            final = {'format_version': 1, 'source_commit': 'a' * 40, 'artifacts': [binding['artifact']]}
            campaign = {
                **copy.deepcopy(final),
                'results': [{
                    'row_id': nix_row_meta['id'],
                    'source_commit': 'a' * 40,
                    'artifact_id': binding['artifact']['id'],
                    'tier': nix_row_meta['tier'],
                    'execution': 'native',
                    'status': 'passed',
                    'environment_facts': {k: 'recorded' for k in catalog['recorded_environment_facts']},
                    'cases': [case_result],
                    'variants': [{
                        'id': variant['id'],
                        'status': 'passed',
                        'observed': {
                            'os_id': release['os_ids'][0],
                            'version_id': release['version_id'],
                            'snapshot': {
                                'kind': release['snapshot_kind'],
                                'channel': release['channel'],
                                'value': hashlib.sha256(release['id'].encode()).hexdigest(),
                            },
                            'display_protocol': variant['display']['protocol'],
                            'scales_percent': variant['scales_percent'],
                        },
                    }],
                }],
            }
            report = admit(catalog, campaign, final, 'a' * 40, root)
            nix_row = next(r for r in report['rows'] if r['id'] == nix_row_meta['id'])
            self.assertEqual(nix_row['status'], 'passed', nix_row)
            self.assertEqual(nix_row['errors'], [], nix_row)

        # Refused 1: product or webview profile already exists before start.
        for existing_rel in ('.config/paintedwolf', '.local/share/dev.paintedwolf.code'):
            with self.subTest(existing_profile=existing_rel), tempfile.TemporaryDirectory() as directory:
                base = Path(directory)
                fake_home = base / 'home'
                (fake_home / existing_rel).mkdir(parents=True)
                root = base / 'evidence'
                root.mkdir()
                binding = self._nix_binding('nix-package')
                with patch.object(Path, 'home', return_value=fake_home), \
                        self.assertRaisesRegex(desktop.ExistingProfilePrecludesFirstLaunch, 'absent product and webview profiles'):
                    desktop.prepare_first_launch(binding, root)

        # Refused 2: another store path or mismatched NAR hash started.
        other_store = '/nix/store/' + '0' * 32 + '-other-build'
        for label, mutate in (
            ('launcher_other_store', lambda b: b['launcher'].update(path=other_store + '/bin/painted-wolf-code')),
            ('install_root_other_store', lambda b: b.update(install_root=other_store + '/lib/painted-wolf-code')),
            ('payload_other_store', lambda b: b['payload'].update(store_path=other_store)),
            ('payload_wrong_nar_hash', lambda b: b['payload'].update(nar_hash='sha256-wrong')),
        ):
            with self.subTest(store_drift=label), tempfile.TemporaryDirectory() as directory:
                base = Path(directory)
                fake_home = base / 'home'
                fake_home.mkdir()
                root = base / 'evidence'
                root.mkdir()
                binding = self._nix_binding('nix-run')
                mutate(binding)
                with patch.object(Path, 'home', return_value=fake_home), \
                        self.assertRaisesRegex(ValueError, 'store path or NAR hash'):
                    desktop.prepare_first_launch(binding, root)

        # Refused 3: second start (continued-startup or stale nonce) passed off as the first.
        with tempfile.TemporaryDirectory() as directory:
            base = Path(directory)
            fake_home = base / 'home'
            fake_home.mkdir()
            root = base / 'evidence'
            root.mkdir()
            binding = self._nix_binding('home-manager')
            with patch.object(desktop, 'InstalledApp', return_value=healthy_app()), \
                    patch.object(desktop, 'interactive_window', return_value=interactive):
                continued = desktop.observe_startup(
                    binding, root, 'continued-startup',
                    {'execution_nonce': binding['execution_nonce'], 'existing_profile_preserved': True},
                )
            binding['first_launch_transaction'] = continued
            with self.assertRaises(ValueError):
                desktop.execute(binding, 'installation', 'clean-install-and-launch', root)

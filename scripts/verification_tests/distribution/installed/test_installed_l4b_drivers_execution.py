"""Unit tests (with negative controls) for Lane L4b installed drivers per Decision 080."""
from __future__ import annotations

import json
from pathlib import Path
import stat
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import (
    browser_capture,
    ui_adapter,
    conversation,
    profile_observer,
    security,
    security_session,
    security_vault,
    workspace,
)
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


def _fake_app(health_status=200, rev=4, pid=1001, stderr=b'', private_api=True, capture_complete=True):
    app = MagicMock()
    app.__enter__.return_value = app
    app.observations = {
        'engine_identity': {'pid': pid},
        'private_api_available': private_api,
        'capture_complete': capture_complete,
    }
    app.request.return_value = {'status': health_status, 'body': {'store_revision': rev}}
    app.streams.return_value = {'app-stdout': b'', 'app-stderr': stderr}
    return app


class InstalledL4bDriversTests(unittest.TestCase):
    def test_security_probes_register_all_nine_new_cases(self):
        expected = {
            ('browser', 'capture-and-download'),
            ('session', 'initial-lock-state'),
            ('session', 'lock-during-presence'),
            ('session', 'suspend-and-resume'),
            ('session', 'provider-loss-and-reconnect'),
            ('vault', 'service-and-password-onboarding'),
            ('vault', 'presence-cancel-and-expiry'),
            ('vault', 'service-unavailable-retry'),
            ('vault', 'reinstall-with-healthy-credentials'),
        }
        self.assertTrue(expected.issubset(set(security.PROBES)))

    def test_browser_capture_and_download_fails_closed_without_proxy_pass(self):
        with self.assertRaises(CaseUnavailable):
            browser_capture.capture_and_download({})

    @staticmethod
    def _capture_row(call_id, downloads):
        return {'tool': 'capture_page', 'tool_call_id': call_id, 'outcome': 'completed',
                'content': json.dumps({'capture': 'screenshot', 'mime': 'image/png',
                    'width': browser_capture.WIDTH, 'height': browser_capture.HEIGHT,
                    'snapshot': {'text': browser_capture.MARKER}, 'downloads': downloads})}

    def test_installed_browser_download_persists_exact_bytes_only_in_chosen_destination(self):
        import hashlib
        import tempfile
        with tempfile.TemporaryDirectory() as tmp:
            dest = Path(tmp, 'chosen')
            dest.mkdir()
            payload = b'payload\n'
            digest = hashlib.sha256(payload).hexdigest()
            saved = dest / 'qualification-attachment.txt'
            saved.write_bytes(payload)
            rows = [self._capture_row('denied', [{'state': 'denied', 'suggested_filename': 'q.txt'}]),
                    self._capture_row('chosen', [{'state': 'completed', 'path': str(saved),
                                                  'bytes': len(payload), 'sha256': digest}])]
            facts = browser_capture.capture_result(rows, dest, digest, len(payload))
            self.assertEqual(facts['chosen_destination']['sha256'], digest)
            self.assertEqual(facts['without_destination']['download_states'], ['denied'])
            saved.write_bytes(b'tampered')
            with self.assertRaisesRegex(CaseFailed, 'different attachment bytes|differ'):
                browser_capture.capture_result(rows, dest, digest, len(payload))
            saved.write_bytes(payload)
            silent = [self._capture_row('denied', []), rows[1]]
            with self.assertRaisesRegex(CaseFailed, 'did not report the attachment denied'):
                browser_capture.capture_result(silent, dest, digest, len(payload))
            outside = [rows[0], self._capture_row('chosen', [{
                'state': 'completed', 'path': str(Path(tmp, 'elsewhere.txt')), 'bytes': len(payload), 'sha256': digest}])]
            with self.assertRaisesRegex(CaseFailed, 'outside the chosen destination'):
                browser_capture.capture_result(outside, dest, digest, len(payload))
            both_saved = [self._capture_row('a', [{'state': 'completed', 'path': str(saved), 'bytes': len(payload), 'sha256': digest}])] * 2
            with self.assertRaisesRegex(CaseFailed, 'separate'):
                browser_capture.capture_result(both_saved, dest, digest, len(payload))

    def _drive_capture_and_download(self, save, stray=False, extra=False):
        """Run capture_and_download against a fake desktop that saves like the product."""
        import hashlib
        import struct
        expected_png = (b'\x89PNG\r\n\x1a\n\0\0\0\x0dIHDR'
                        + struct.pack('!II', *browser_capture.RASTER_SIZE) + bytes(9))
        provider = SimpleNamespace(images=[expected_png])
        provider_cm = MagicMock()
        provider_cm.__enter__.return_value = provider
        app = _fake_app()
        app.require_running = MagicMock()

        class FakeTurn:
            def __init__(self, app_, provider_, project, *, vision):
                self.app, self.project, self.observations = app_, Path(project), {'vision': vision}

            def __enter__(self):
                return self

            def __exit__(self, *exc):
                return False

            def submit(self):
                pass

            def wait(self, *, include_result=False):
                assert include_result is True
                payload = (self.project / 'fixture.txt').read_bytes()
                digest = hashlib.sha256(payload).hexdigest()
                saved = self.project / 'chosen-downloads' / 'qualification-attachment.txt'
                chosen = []
                if save:
                    saved.write_bytes(payload)
                    chosen = [{'state': 'completed', 'path': str(saved), 'bytes': len(payload), 'sha256': digest}]
                if extra:
                    (saved.parent / 'unexpected.txt').write_bytes(b'x')
                if stray:
                    (self.project / 'stray-copy.txt').write_bytes(payload)
                return [InstalledL4bDriversTests._capture_row('denied', [{'state': 'denied'}]),
                        InstalledL4bDriversTests._capture_row('chosen', chosen)]

        with patch.object(browser_capture.VisualProvider, 'gui', return_value=provider_cm) as gui, \
                patch.object(browser_capture, 'InstalledApp', return_value=app), \
                patch.object(browser_capture, 'interactive_window', return_value={'id': 1}), \
                patch.object(browser_capture, 'GuiToolTurn', FakeTurn), \
                patch.object(browser_capture, 'scan_roots', side_effect=lambda project: [str(project)]):
            result = browser_capture.capture_and_download({'artifact': 'deb'})
        calls = gui.call_args.args[0]
        self.assertNotIn('download_dir', calls[0]['arguments'])
        self.assertEqual(calls[1]['arguments']['download_dir'], 'chosen-downloads')
        return result

    def test_installed_browser_capture_and_download_passes_on_exact_chosen_bytes(self):
        status, facts, _ = self._drive_capture_and_download(save=True)
        self.assertEqual(status, 'passed')
        self.assertEqual(facts['outside_destination']['copies'], [])
        self.assertEqual(facts['destination_entries'], ['qualification-attachment.txt'])
        self.assertEqual(facts['capture']['chosen_destination']['sha256'], facts['payload']['sha256'])
        self.assertEqual(facts['raster']['width'], browser_capture.RASTER_SIZE[0])

    def test_installed_browser_capture_and_download_fails_on_missing_stray_or_extra_files(self):
        with self.assertRaisesRegex(CaseFailed, 'separate') as missing:
            self._drive_capture_and_download(save=False)
        facts = missing.exception.observations
        self.assertIn('turn', facts)
        self.assertIn('separate', facts['failure'])
        self.assertEqual([c['downloads'] for c in facts['captures']],
                         [[{'state': 'denied', 'suggested_filename': None, 'bytes': None, 'sha256': None, 'path': None}], []])
        self.assertEqual(facts['destination_entries'], [])
        self.assertEqual(browser_capture.capture_summary([{'tool': 'capture_page', 'content': '[page#1]\nnot json'},
                                                          {'tool': 'read'}])[0]['parse_error'], 'JSONDecodeError')
        with self.assertRaisesRegex(CaseFailed, 'outside the chosen destination') as stray:
            self._drive_capture_and_download(save=True, stray=True)
        self.assertEqual(len(stray.exception.observations['outside_destination']['copies']), 1)
        with self.assertRaisesRegex(CaseFailed, 'unexpected files'):
            self._drive_capture_and_download(save=True, extra=True)

    def test_gui_turn_waits_on_a_repeated_tool_once(self):
        provider = SimpleNamespace(calls=[{'name': 'capture_page', 'arguments': {}}] * 2)
        turn = ui_adapter.GuiToolTurn(MagicMock(), provider, Path('/tmp/proj'))
        turn.session_id = 'session'
        rows = [{'tool_call_id': 'a', 'tool': 'capture_page', 'outcome': 'completed', 'content': '{}'}]
        with patch.object(ui_adapter, 'time') as clock, \
                patch.object(ui_adapter, 'invocations', return_value=rows) as observed:
            clock.monotonic.side_effect = [0, 0]
            clock.sleep.side_effect = AssertionError('a complete result must settle on its first observation')
            self.assertEqual(turn.wait(include_result=True), rows)
        observed.assert_called_once()
        self.assertEqual(observed.call_args.args[2], ['capture_page'])
        self.assertTrue(observed.call_args.kwargs['include_result'])

    def test_installed_browser_capture_keeps_facts_on_a_contract_error(self):
        provider = SimpleNamespace(images=[], errors=['image bound exceeded'])
        provider_cm = MagicMock()
        provider_cm.__enter__.return_value = provider
        turn = MagicMock()
        turn.__enter__.return_value = turn
        turn.observations = {'session_id': 's'}
        turn.wait.side_effect = ValueError('profile observer encountered an undeclared tool identity or outcome')
        with patch.object(browser_capture.VisualProvider, 'gui', return_value=provider_cm), \
                patch.object(browser_capture, 'InstalledApp', return_value=_fake_app()), \
                patch.object(browser_capture, 'interactive_window', return_value={'id': 1}), \
                patch.object(browser_capture, 'GuiToolTurn', return_value=turn):
            with self.assertRaises(ValueError) as raised:
                browser_capture.capture_and_download({'artifact': 'deb'})
        facts = raised.exception.observations
        self.assertIn('undeclared tool identity', facts['contract_error'])
        self.assertEqual(facts['provider_errors'], ['image bound exceeded'])
        self.assertEqual(facts['turn'], {'session_id': 's'})

    def test_installed_browser_stray_copy_scan_finds_only_unallowed_matches(self):
        import hashlib
        import tempfile
        import time as _time
        with tempfile.TemporaryDirectory() as tmp:
            payload = b'attachment-bytes\n'
            digest = hashlib.sha256(payload).hexdigest()
            allowed = Path(tmp, 'chosen.txt')
            allowed.write_bytes(payload)
            Path(tmp, 'other.txt').write_bytes(b'x' * len(payload))
            since = _time.time() - 5
            self.assertEqual(browser_capture.stray_copies([tmp], digest, len(payload), since, [allowed]), [])
            stray = Path(tmp, 'Downloads', 'qualification-attachment.txt')
            stray.parent.mkdir()
            stray.write_bytes(payload)
            self.assertEqual(browser_capture.stray_copies([tmp], digest, len(payload), since, [allowed]), [str(stray)])
        roots = browser_capture.scan_roots(Path('/work/project'))
        self.assertEqual(roots[-1], '/work/project')
        self.assertIn(str(Path.home()), roots)
        self.assertEqual(len(roots), len(set(roots)))

    def test_installed_browser_capture_rejects_screenshot_before_attachment_action(self):
        rows = [{'tool': 'capture_page', 'tool_call_id': f'capture-{i}', 'outcome': 'completed',
                 'content': json.dumps({'capture': 'screenshot', 'mime': 'image/png',
                    'width': browser_capture.WIDTH, 'height': browser_capture.HEIGHT,
                    'snapshot': {'text': 'Ready'}})} for i in range(2)]
        with self.assertRaisesRegex(CaseFailed, 'did not show'):
            browser_capture.capture_result(rows, Path('/nonexistent'), '0' * 64, 1)

    def test_installed_browser_capture_requires_emitted_raster_at_the_expected_size(self):
        import struct
        png_header = b'\x89PNG\r\n\x1a\n\0\0\0\x0dIHDR'
        small = png_header + struct.pack('!II', 16, 16) + bytes(9)
        expected = png_header + struct.pack('!II', *browser_capture.RASTER_SIZE) + bytes(9)
        provider = SimpleNamespace(images=[small])
        turn = MagicMock()
        with patch.object(browser_capture.time, 'monotonic', side_effect=[0, 1, 11]), \
                patch.object(browser_capture.time, 'sleep'):
            with self.assertRaisesRegex(CaseFailed, 'expected PNG raster'):
                browser_capture.observed_raster(provider, turn)
        provider.images.append(expected)
        self.assertEqual(browser_capture.observed_raster(provider, turn)['bytes'], len(expected))

    def test_session_initial_lock_state_positive_and_negative_controls(self):
        ctx = {'Active': True, 'Remote': False, 'Type': 'x11', 'session_object': '/org/freedesktop/login1/session/1'}
        # Headless SSH/TTY session returns unverified instead of false-failing
        tty_ctx = {'Active': True, 'Remote': True, 'Type': 'tty', 'session_object': '/org/freedesktop/login1/session/_38569'}
        with patch.object(security_session, 'execution_session', return_value=tty_ctx):
            st_tty, obs_tty, _ = security_session.initial_lock_state({})
        self.assertEqual(st_tty, 'unverified')
        self.assertEqual(obs_tty['reason'], 'initial-lock-state-requires-local-graphical-logind-session')
        facts_false = b'Step-away capability facts: ' + json.dumps({
            'mode': 'logind', 'system_connected': True, 'session': {'path': ctx['session_object'], 'locked': False, 'can_lock': True},
        }).encode() + b'\n'
        facts_true = b'Step-away capability facts: ' + json.dumps({
            'mode': 'logind', 'system_connected': True, 'session': {'path': ctx['session_object'], 'locked': True, 'can_lock': True},
        }).encode() + b'\n'

        # Positive control: installed app reports locked=False matching logind LockedHint=False
        with patch.object(security_session, 'execution_session', return_value=ctx), \
                patch.object(security_session, '_bus_property', return_value=False), \
                patch.object(security_session, 'InstalledApp', return_value=_fake_app(stderr=facts_false)):
            status, obs, _ = security_session.initial_lock_state({})
        self.assertEqual(status, 'passed')
        self.assertEqual(obs['expected_locked'], False)
        self.assertEqual(obs['observed_locked'], False)

        # Negative control: broken app reports locked=True when logind LockedHint=False -> failed
        with patch.object(security_session, 'execution_session', return_value=ctx), \
                patch.object(security_session, '_bus_property', return_value=False), \
                patch.object(security_session, 'InstalledApp', return_value=_fake_app(stderr=facts_true)):
            status_bad, obs_bad, _ = security_session.initial_lock_state({})
        self.assertEqual(status_bad, 'failed')
        self.assertNotEqual(obs_bad['expected_locked'], obs_bad['observed_locked'])

        # Negative control: broken app health != 200 -> failed
        with patch.object(security_session, 'execution_session', return_value=ctx), \
                patch.object(security_session, '_bus_property', return_value=False), \
                patch.object(security_session, 'InstalledApp', return_value=_fake_app(health_status=500, stderr=facts_false)):
            status_h, _, _ = security_session.initial_lock_state({})
        self.assertEqual(status_h, 'failed')

    def test_session_observes_drained_stderr_and_only_the_selected_session(self):
        ctx = {'Active': True, 'Type': 'x11', 'session_object': '/org/freedesktop/login1/session/_33'}
        for probe, expected in ((security_session.initial_lock_state, 'passed'),
                                (security_session.lock_during_presence, 'unverified'),
                                (security_session.provider_loss_and_reconnect, 'unverified')):
            app = _fake_app()
            facts = {'mode': 'idle_fallback', 'system_connected': True,
                     'session': {'locked': False, 'path': ctx['session_object'], 'can_lock': True}}
            def close(*_):
                app.streams.return_value['app-stderr'] = b'Step-away capability facts: ' + json.dumps(facts).encode()
                return False
            app.streams.side_effect = lambda: dict(app.streams.return_value)
            app.__exit__.side_effect = close
            with patch.object(security_session, 'execution_session', return_value=ctx), \
                    patch.object(security_session, '_bus_property', return_value=False), \
                    patch.object(security_session, 'InstalledApp', return_value=app):
                status, observations, streams = probe({})
                self.assertEqual(status, expected)
                self.assertEqual(observations['step_away_facts'], facts)
                self.assertTrue(streams['app-stderr'])
                facts['session']['path'] = '/org/freedesktop/login1/session/_44'
                self.assertEqual(security_session.initial_lock_state({})[0], 'failed')
                facts['session'] = ['malformed']
                self.assertEqual(security_session.initial_lock_state({})[0], 'failed')
                app.observations['output_limit'] = True
                with self.assertRaises(security_session.CaseFailed):
                    probe({})

    def test_session_remaining_drivers_unverified_and_negative_controls(self):
        ctx = {'Active': True, 'session_object': '/org/freedesktop/login1/session/1'}
        facts_can_lock = b'Step-away capability facts: {"mode":"logind","system_connected":true,"session":{"locked":false,"can_lock":true}}\n'
        facts_no_lock = b'Step-away capability facts: {"mode":"logind","system_connected":true,"session":{"locked":false,"can_lock":false}}\n'

        with patch.object(security_session, 'execution_session', return_value=ctx), \
                patch.object(security_session, 'InstalledApp', return_value=_fake_app(stderr=facts_can_lock)):
            st_lock, obs_lock, _ = security_session.lock_during_presence({})
            st_loss, obs_loss, _ = security_session.provider_loss_and_reconnect({})
        self.assertEqual(st_lock, 'unverified')
        self.assertEqual(obs_lock['reason'], 'interactive-presence-lock-trigger-requires-vm-seat')
        self.assertEqual(st_loss, 'unverified')
        self.assertEqual(obs_loss['reason'], 'disposable-session-provider-loss-fixture-required')

        # Negative control: unhealthy app fails both lock_during_presence and provider_loss_and_reconnect
        with patch.object(security_session, 'execution_session', return_value=ctx), \
                patch.object(security_session, 'InstalledApp', return_value=_fake_app(health_status=503, stderr=facts_can_lock)):
            self.assertEqual(security_session.lock_during_presence({})[0], 'failed')
            self.assertEqual(security_session.provider_loss_and_reconnect({})[0], 'failed')

        with patch.object(security_session, 'execution_session', return_value=ctx), \
                patch.object(security_session, 'InstalledApp', return_value=_fake_app(stderr=facts_no_lock)):
            with self.assertRaises(CaseUnavailable) as unavailable:
                security_session.lock_during_presence({})
            self.assertEqual(unavailable.exception.observations['reason'], 'session-lock-trigger-unavailable-on-host')
            self.assertEqual(unavailable.exception.streams['app-stderr'], facts_no_lock)

        completed = subprocess.CompletedProcess(['busctl'], 0, b'{"type":"s","data":["yes"]}', b'')
        with patch.object(security_session.subprocess, 'run', return_value=completed):
            status_susp, obs_susp, _ = security_session.suspend_and_resume({})
        self.assertEqual(status_susp, 'unverified')
        self.assertEqual(obs_susp['logind_can_suspend'], 'yes')

    def test_vault_drivers_verify_custody_and_negative_controls(self):
        app1 = _fake_app(rev=4, pid=1001)
        app2 = _fake_app(rev=5, pid=1002)
        sock_stat = SimpleNamespace(st_mode=stat.S_IFSOCK | 0o660, st_uid=0)
        parent_stat = SimpleNamespace(st_mode=stat.S_IFDIR | 0o755, st_uid=0)
        fake_sock = MagicMock()
        fake_sock.lstat.return_value = sock_stat
        fake_sock.parent.stat.return_value = parent_stat

        with patch.object(security_vault, '_service_active', return_value=(True, 'active')), \
                patch.object(security_vault, 'SOCKET', fake_sock), \
                patch.object(security_vault, 'InstalledApp', return_value=app1), \
                patch.object(security_vault, 'interactive_window', return_value={'visible': True}):
            status, obs, _ = security_vault.service_and_password_onboarding({})
        self.assertEqual(status, 'passed')
        self.assertEqual(obs['custody_contract'], 'identity_service')
        self.assertFalse(obs['password_onboarding_supported'])
        self.assertTrue(obs['unattended_startup'])
        self.assertEqual(obs['sub_assertions'], {
            'service_backed_custody_observed': True,
            'unattended_service_startup_observed': True,
        })

        # Fresh-install systemd socket activation: service is inactive until InstalledApp connects
        events = []
        app_sock_act = _fake_app(rev=3, pid=1004)

        def _enter_and_activate(*_args):
            events.append('app_enter')
            return app_sock_act

        app_sock_act.__enter__.side_effect = _enter_and_activate

        def _socket_activated_service():
            events.append('service_check')
            return (True, 'active') if 'app_enter' in events else (False, 'inactive')

        with patch.object(security_vault, '_service_active', side_effect=_socket_activated_service), \
                patch.object(security_vault, 'SOCKET', fake_sock), \
                patch.object(security_vault, 'InstalledApp', return_value=app_sock_act), \
                patch.object(security_vault, 'interactive_window', return_value={'visible': True}):
            st_sa, obs_sa, _ = security_vault.service_and_password_onboarding({})
        self.assertEqual(st_sa, 'passed')
        self.assertTrue(obs_sa['service_active'])
        self.assertEqual(obs_sa['service_state'], 'active')
        self.assertEqual(events, ['app_enter', 'service_check'])

        # Negative control: unexpected legacy password onboarding prompt fails identity_service contract
        app_with_pw = _fake_app(rev=4, pid=1003)
        app_with_pw.observations['onboarding'] = {'mode': 'create'}
        with patch.object(security_vault, '_service_active', return_value=(True, 'active')), \
                patch.object(security_vault, 'SOCKET', fake_sock), \
                patch.object(security_vault, 'InstalledApp', return_value=app_with_pw), \
                patch.object(security_vault, 'interactive_window', return_value={'visible': True}):
            st_pw, obs_pw, _ = security_vault.service_and_password_onboarding({})
        self.assertEqual(st_pw, 'failed')
        self.assertFalse(obs_pw['unattended_startup'])

        # Negative control: missing vault socket fails cleanly without raising FileNotFoundError
        missing_sock = MagicMock()
        missing_sock.lstat.side_effect = FileNotFoundError('/run/painted-wolf-code/vault-identity.sock')
        with patch.object(security_vault, '_service_active', return_value=(True, 'active')), \
                patch.object(security_vault, 'SOCKET', missing_sock), \
                patch.object(security_vault, 'InstalledApp', return_value=app1), \
                patch.object(security_vault, 'interactive_window', return_value={'visible': True}):
            st_miss, obs_miss, _ = security_vault.service_and_password_onboarding({})
        self.assertEqual(st_miss, 'failed')
        self.assertFalse(obs_miss['socket_root_owned'])

        # Negative control: broken app health fails service_and_password_onboarding
        with patch.object(security_vault, '_service_active', return_value=(True, 'active')), \
                patch.object(security_vault, 'SOCKET', fake_sock), \
                patch.object(security_vault, 'InstalledApp', return_value=_fake_app(health_status=500)), \
                patch.object(security_vault, 'interactive_window', return_value={'visible': True}):
            self.assertEqual(security_vault.service_and_password_onboarding({})[0], 'failed')

        # Negative control: vault service outage during app startup propagates CaseUnavailable fail-closed
        outage_err = CaseUnavailable('vault-identity-service-unavailable')
        outage_err.observations = {
            'vault_service_outage': {
                'custody_mode': 'unavailable',
                'actionable_retry_visible': True,
                'credentials_preserved_notice': True,
            },
        }
        outage_app = MagicMock()
        outage_app.__enter__.side_effect = outage_err
        with patch.object(security_vault, 'SOCKET', fake_sock), \
                patch.object(security_vault, 'InstalledApp', return_value=outage_app):
            with self.assertRaisesRegex(CaseUnavailable, 'vault-identity-service-unavailable') as caught_outage:
                security_vault.service_and_password_onboarding({})
        self.assertTrue(caught_outage.exception.observations['vault_service_outage']['credentials_preserved_notice'])

        with patch.object(security_vault, '_service_active', return_value=(True, 'active')), \
                patch.object(security_vault, 'InstalledApp', side_effect=[app1, app2]), \
                patch.object(security_vault, 'interactive_window', return_value={'visible': True}):
            status_r, obs_r, _ = security_vault.reinstall_with_healthy_credentials({})
        self.assertEqual(status_r, 'unverified')
        self.assertTrue(obs_r['store_revision_monotonic'])
        self.assertEqual(obs_r['sub_assertions'], {
            'consecutive_launch_custody_observed': True,
            'package_reinstall_observed': False,
        })

        # Negative control: store_revision regression fails reinstall_with_healthy_credentials
        with patch.object(security_vault, '_service_active', return_value=(True, 'active')), \
                patch.object(security_vault, 'InstalledApp', side_effect=[_fake_app(rev=5, pid=1), _fake_app(rev=2, pid=2)]), \
                patch.object(security_vault, 'interactive_window', return_value={'visible': True}):
            self.assertEqual(security_vault.reinstall_with_healthy_credentials({})[0], 'failed')

        with patch.object(security_vault, '_service_active', return_value=(True, 'active')):
            self.assertEqual(security_vault.presence_cancel_and_expiry({})[0], 'unverified')
            self.assertEqual(security_vault.service_unavailable_retry({})[0], 'unverified')

        with patch.object(security_vault, '_service_active', return_value=(False, 'inactive')):
            with self.assertRaises(CaseUnavailable):
                security_vault.presence_cancel_and_expiry({})

    def test_workspace_drivers_positive_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            root.chmod(0o700)
            open_ok = {'exit_code': 0, 'timed_out': False, 'output_limit': False, 'stdout': b'', 'stderr': b''}

            # restore_after_restart: positive control (same durable project_id restored in store.db)
            proj = {'project_id': '11111111-1111-1111-1111-111111111111',
                    'root_id': '22222222-2222-2222-2222-222222222222'}
            with patch.object(workspace, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=2001), _fake_app(rev=4, pid=2002)]), \
                    patch.object(workspace, 'interactive_window', return_value={'visible': True}), \
                    patch.object(workspace, 'run', return_value=open_ok), \
                    patch.object(profile_observer, 'project_for_owned_root', side_effect=[proj, proj]):
                st_r, obs_r, _ = workspace.restore_after_restart({}, root)
            self.assertEqual(st_r, 'passed')
            self.assertTrue(obs_r['project_restored'])

            # restore_after_restart: pw open auto-creates project without dialog when no extension suggestions exist
            open_confirm = {'exit_code': 0, 'timed_out': False, 'output_limit': False,
                            'stdout': b'Confirm the new project in Painted Wolf Code.\n', 'stderr': b''}
            with patch.object(workspace, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=2001), _fake_app(rev=4, pid=2002)]), \
                    patch.object(workspace, 'interactive_window', return_value={'visible': True}), \
                    patch.object(workspace, 'run', return_value=open_confirm), \
                    patch.object(profile_observer, 'project_for_owned_root', side_effect=[proj, proj]):
                st_auto, obs_auto, _ = workspace.restore_after_restart({}, root)
            self.assertEqual(st_auto, 'passed')
            self.assertTrue(obs_auto['project_restored'])

            # restore_after_restart: pw open requiring GUI confirmation clicks "Open project" via DesktopUI
            fake_ui = MagicMock()
            fake_ui.__enter__.return_value = fake_ui
            with patch.object(workspace, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=2001), _fake_app(rev=4, pid=2002)]), \
                    patch.object(workspace, 'interactive_window', return_value={'visible': True}), \
                    patch.object(workspace, 'run', return_value=open_confirm), \
                    patch.object(workspace, 'DesktopUI', return_value=fake_ui), \
                    patch.object(profile_observer, 'project_for_owned_root', side_effect=[None, proj, proj]):
                st_rc, obs_rc, _ = workspace.restore_after_restart({}, root)
            self.assertEqual(st_rc, 'passed')
            fake_ui.click.assert_called_once_with('Open project')

            # restore_after_restart: unavailable AT-SPI confirmation UI when project never opens -> unverified
            fake_ui_missing = MagicMock()
            fake_ui_missing.__enter__.return_value = fake_ui_missing
            fake_ui_missing.click.side_effect = CaseUnavailable('normal-native-control-is-missing-or-ambiguous')
            ticks = iter([0.0, 0.0, 20.0])
            with patch.object(workspace, 'InstalledApp', return_value=_fake_app(rev=4, pid=2001)), \
                    patch.object(workspace, 'interactive_window', return_value={'visible': True}), \
                    patch.object(workspace, 'run', return_value=open_confirm), \
                    patch.object(workspace, 'DesktopUI', return_value=fake_ui_missing), \
                    patch.object(profile_observer, 'project_for_owned_root', return_value=None), \
                    patch.object(workspace.time, 'monotonic', side_effect=lambda: next(ticks, 20.0)), \
                    patch.object(workspace.time, 'sleep'):
                st_ru, obs_ru, _ = workspace.restore_after_restart({}, root)
            self.assertEqual(st_ru, 'unverified')
            self.assertEqual(obs_ru['reason'], 'project-open-confirmation-ui-unavailable')

            # Negative control: project NOT restored after restart -> failed
            with patch.object(workspace, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=2001), _fake_app(rev=4, pid=2002)]), \
                    patch.object(workspace, 'interactive_window', return_value={'visible': True}), \
                    patch.object(workspace, 'run', return_value=open_ok), \
                    patch.object(profile_observer, 'project_for_owned_root', side_effect=[proj, None]):
                st_r_bad, obs_r_bad, _ = workspace.restore_after_restart({}, root)
            self.assertEqual(st_r_bad, 'failed')
            self.assertFalse(obs_r_bad['project_restored'])

    def test_conversation_drivers_positive_and_negative_controls(self):
        provider = MagicMock()
        provider.__enter__.return_value = provider
        provider.observations = {'requests': 1}
        turn_ok = MagicMock()
        turn_ok.__enter__.return_value = turn_ok
        turn_ok.session_id = 'sess-123'
        turn_ok.observations = {'results': [{'outcome': 'completed'}]}
        turn_ok.wait.return_value = [{'outcome': 'completed'}]

        # Capture state becomes available when the app releases its readers.
        app = _fake_app(pid=3001)
        del app.observations['capture_complete']
        app.__exit__.side_effect = lambda *_: app.observations.update(capture_complete=True)
        with patch.object(conversation, 'InstalledApp', return_value=app), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}), \
                patch('linux_release.installed_cases.workflow.ToolTurn', return_value=turn_ok), \
                patch('linux_release.installed_cases.workflow.wait_settled'):
            self.assertEqual(conversation.chat_and_workflow({})[0], 'passed')
            app.__exit__.side_effect = lambda *_: app.observations.update(output_limit=True)
            self.assertEqual(conversation.chat_and_workflow({})[0], 'failed')

        # chat_and_workflow negative control: tool outcome error -> failed
        turn_err = MagicMock()
        turn_err.__enter__.return_value = turn_err
        turn_err.session_id = 'sess-123'
        turn_err.observations = {'results': [{'outcome': 'error'}]}
        turn_err.wait.return_value = [{'outcome': 'error'}]
        with patch.object(conversation, 'InstalledApp', return_value=_fake_app(pid=3001)), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}), \
                patch('linux_release.installed_cases.workflow.ToolTurn', return_value=turn_err), \
                patch('linux_release.installed_cases.workflow.wait_settled'):
            self.assertEqual(conversation.chat_and_workflow({})[0], 'failed')

        # chat_and_workflow honest unverified when private_api_available is False
        with patch.object(conversation, 'InstalledApp', return_value=_fake_app(private_api=False)), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}):
            self.assertEqual(conversation.chat_and_workflow({})[0], 'unverified')

        # approvals_and_mcp: unverified when healthy, failed when unhealthy
        with patch.object(conversation, 'InstalledApp', return_value=_fake_app()), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}):
            self.assertEqual(conversation.approvals_and_mcp({})[0], 'unverified')
        with patch.object(conversation, 'InstalledApp', return_value=_fake_app(health_status=500)), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}):
            self.assertEqual(conversation.approvals_and_mcp({})[0], 'failed')

        # restart_and_reconnect positive control
        with patch.object(conversation, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=3001), _fake_app(rev=5, pid=3002)]), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation, 'accepted', return_value={'id': 'sess-123'}), \
                patch('linux_release.installed_cases.workflow.ToolTurn', return_value=turn_ok), \
                patch('linux_release.installed_cases.workflow.wait_settled'):
            st_rr, obs_rr, _ = conversation.restart_and_reconnect({})
        self.assertEqual(st_rr, 'passed')
        self.assertTrue(obs_rr['pre_restart_session_retained'])

        # restart_and_reconnect negative control: pre-restart turn failed -> failed even if session record exists
        with patch.object(conversation, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=3001), _fake_app(rev=5, pid=3002)]), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation, 'accepted', return_value={'id': 'sess-123'}), \
                patch('linux_release.installed_cases.workflow.ToolTurn', return_value=turn_err), \
                patch('linux_release.installed_cases.workflow.wait_settled'):
            st_rr_err, obs_rr_err, _ = conversation.restart_and_reconnect({})
        self.assertEqual(st_rr_err, 'failed')
        self.assertFalse(obs_rr_err['pre_restart_turn_completed'])

        # Negative control: incomplete capture fails all 4 passing drivers
        ctx = {'Active': True, 'Remote': False, 'Type': 'x11', 'session_object': '/org/freedesktop/login1/session/1'}
        facts_false = b'Step-away capability facts: {"mode":"logind","system_connected":true,"session":{"locked":false,"can_lock":true}}\n'
        with patch.object(security_session, 'execution_session', return_value=ctx), \
                patch.object(security_session, '_bus_property', return_value=False), \
                patch.object(security_session, 'InstalledApp', return_value=_fake_app(stderr=facts_false, capture_complete=False)):
            with self.assertRaises(security_session.CaseFailed):
                security_session.initial_lock_state({})
        with patch.object(conversation, 'InstalledApp', return_value=_fake_app(pid=3001, capture_complete=False)), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}), \
                patch('linux_release.installed_cases.workflow.ToolTurn', return_value=turn_ok), \
                patch('linux_release.installed_cases.workflow.wait_settled'):
            self.assertEqual(conversation.chat_and_workflow({})[0], 'failed')

        # restart_and_reconnect negative control: session lost after restart -> failed
        with patch.object(conversation, 'InstalledApp', side_effect=[_fake_app(rev=4, pid=3001), _fake_app(rev=5, pid=3002)]), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation, 'accepted', return_value={'id': 'different-session'}), \
                patch('linux_release.installed_cases.workflow.ToolTurn', return_value=turn_ok), \
                patch('linux_release.installed_cases.workflow.wait_settled'):
            st_rr_bad, obs_rr_bad, _ = conversation.restart_and_reconnect({})
        self.assertEqual(st_rr_bad, 'failed')
        self.assertFalse(obs_rr_bad['pre_restart_session_retained'])

    def test_security_session_resolves_active_local_graphical_session_when_sessionless(self):
        original = CaseUnavailable('typed-native-session-observation-unavailable')
        original.observations = {'native_session_error': {'remote_name': None, 'domain': 'g-io-error-quark', 'code': 0}}
        props = {
            'User': [1002, '/org/freedesktop/login1/user/_1002'],
            'Remote': False,
            'Active': True,
            'Type': 'x11',
            'LockedHint': True,
        }
        facts_true = b'Step-away capability facts: {"mode":"lock_observed","system_connected":true,"session":{"path":"/org/freedesktop/login1/session/_33","locked":true,"can_lock":false}}\n'
        with patch.object(security_session, 'execution_session', side_effect=original), \
                patch.object(security_session, 'graphical_session', return_value={'id': '3', 'Type': 'x11', 'Active': 'yes', 'Remote': 'no'}), \
                patch.object(security_session, '_bus_session_object', return_value='/org/freedesktop/login1/session/_33'), \
                patch.object(security_session, '_bus_property', side_effect=lambda svc, path, iface, prop: props[prop]), \
                patch.object(security_session.os, 'getuid', return_value=1002), \
                patch.object(security_session, 'InstalledApp', return_value=_fake_app(stderr=facts_true)):
            status, obs, _ = security_session.initial_lock_state({})
        self.assertEqual(status, 'passed')
        self.assertEqual(obs['execution_session']['binding'], 'active-local-graphical-session')
        self.assertEqual(obs['execution_session']['session_object'], '/org/freedesktop/login1/session/_33')
        self.assertTrue(obs['observed_locked'])

        # Direct remote session returned by execution_session() is never overridden.
        remote_ctx = {'Active': True, 'Remote': True, 'Type': 'tty', 'session_object': '/org/freedesktop/login1/session/9'}
        with patch.object(security_session, 'execution_session', return_value=remote_ctx), \
                patch.object(security_session, 'graphical_session') as gs:
            status_r, obs_r, _ = security_session.initial_lock_state({})
        self.assertEqual(status_r, 'unverified')
        self.assertEqual(obs_r['reason'], 'initial-lock-state-requires-local-graphical-logind-session')
        gs.assert_not_called()

        # When graphical_session() is unavailable, the original CaseUnavailable is preserved.
        with patch.object(security_session, 'execution_session', side_effect=original), \
                patch.object(security_session, 'graphical_session', side_effect=ValueError('no graphical session')):
            with self.assertRaises(CaseUnavailable) as caught:
                security_session._resolve_graphical_session()
        self.assertIs(caught.exception, original)

    def test_security_session_bus_session_object_parses_and_fails_closed(self):
        ok = subprocess.CompletedProcess(
            ['busctl'], 0, b'{"type":"o","data":["/org/freedesktop/login1/session/_33"]}', b'',
        )
        with patch.object(security_session.subprocess, 'run', return_value=ok):
            self.assertEqual(
                security_session._bus_session_object('3'),
                '/org/freedesktop/login1/session/_33',
            )

        for bad in (
            subprocess.CompletedProcess(['busctl'], 1, b'', b'Unknown session'),
            subprocess.CompletedProcess(['busctl'], 0, b'x' * 65537, b''),
            subprocess.CompletedProcess(['busctl'], 0, b'{"type":"o","data":[]}', b''),
            subprocess.CompletedProcess(['busctl'], 0, b'{"type":"o","data":[123]}', b''),
        ):
            with patch.object(security_session.subprocess, 'run', return_value=bad):
                self.assertIsNone(security_session._bus_session_object('3'))

    def test_security_session_sessionless_fallback_rejects_invalid_session_metadata(self):
        original = CaseUnavailable('typed-native-session-observation-unavailable')

        # Missing/empty session id from graphical_session() preserves original error.
        with patch.object(security_session, 'execution_session', side_effect=original), \
                patch.object(security_session, 'graphical_session', return_value={'id': ''}):
            with self.assertRaises(CaseUnavailable) as caught:
                security_session._resolve_graphical_session()
        self.assertIs(caught.exception, original)

        # Unexpected logind object path (non-session or None) preserves original error.
        for bad_obj in (None, '/org/freedesktop/login1/user/_1002'):
            with patch.object(security_session, 'execution_session', side_effect=original), \
                    patch.object(security_session, 'graphical_session', return_value={'id': '3'}), \
                    patch.object(security_session, '_bus_session_object', return_value=bad_obj):
                with self.assertRaises(CaseUnavailable) as caught:
                    security_session._resolve_graphical_session()
            self.assertIs(caught.exception, original)

        # Session owned by another UID preserves original error.
        with patch.object(security_session, 'execution_session', side_effect=original), \
                patch.object(security_session, 'graphical_session', return_value={'id': '3'}), \
                patch.object(security_session, '_bus_session_object', return_value='/org/freedesktop/login1/session/_33'), \
                patch.object(security_session, '_bus_property', return_value=[2000, '/org/freedesktop/login1/user/_2000']), \
                patch.object(security_session.os, 'getuid', return_value=1002):
            with self.assertRaises(CaseUnavailable) as caught:
                security_session._resolve_graphical_session()
        self.assertIs(caught.exception, original)

        # Mistyped logind session properties preserve original error.
        bad_props = {
            'User': [1002, '/org/freedesktop/login1/user/_1002'],
            'Remote': 'no',
            'Active': True,
            'Type': 'x11',
        }
        with patch.object(security_session, 'execution_session', side_effect=original), \
                patch.object(security_session, 'graphical_session', return_value={'id': '3'}), \
                patch.object(security_session, '_bus_session_object', return_value='/org/freedesktop/login1/session/_33'), \
                patch.object(security_session, '_bus_property', side_effect=lambda svc, path, iface, prop: bad_props[prop]), \
                patch.object(security_session.os, 'getuid', return_value=1002):
            with self.assertRaises(CaseUnavailable) as caught:
                security_session._resolve_graphical_session()
        self.assertIs(caught.exception, original)

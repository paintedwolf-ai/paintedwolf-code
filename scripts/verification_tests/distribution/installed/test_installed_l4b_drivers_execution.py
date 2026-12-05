"""Unit tests for Lane L4b installed security, workspace, and conversation drivers."""
from __future__ import annotations

import json
import os
from pathlib import Path
import stat
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import (
    browser_capture,
    conversation,
    security,
    security_session,
    security_vault,
    workspace,
)
from linux_release.installed_cases.records import CaseUnavailable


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

    def test_browser_capture_and_download_passes_and_fails_closed(self):
        def fake_run(_binding, binary, args, timeout=60):
            self.assertEqual(binary, 'browser-observer')
            if args[0] == '--dump-dom' and args[1].endswith('/capture'):
                return {'exit_code': 0, 'timed_out': False, 'output_limit': False,
                        'stdout': browser_capture.PAGE_HTML, 'stderr': b''}
            if args[0].startswith('--screenshot='):
                Path(args[0].split('=', 1)[1]).write_bytes(b'\x89PNG\r\n\x1a\nfake-png')
                return {'exit_code': 0, 'timed_out': False, 'output_limit': False, 'stdout': b'', 'stderr': b''}
            if args[0] == '--dump-dom' and args[1].endswith('/download.txt'):
                return {'exit_code': 0, 'timed_out': False, 'output_limit': False,
                        'stdout': browser_capture.DOWNLOAD_BYTES, 'stderr': b''}
            raise AssertionError(f'unexpected args: {args}')

        with patch.object(browser_capture, 'run', side_effect=fake_run):
            status, obs, _ = browser_capture.capture_and_download({})
        self.assertEqual(status, 'passed')
        self.assertTrue(obs['dom_capture_ok'] and obs['screenshot_ok'] and obs['download_ok'])

        with patch.object(browser_capture, 'run', return_value={
            'exit_code': 1, 'timed_out': False, 'output_limit': False, 'stdout': b'', 'stderr': b'err',
        }):
            status_bad, obs_bad, _ = browser_capture.capture_and_download({})
        self.assertEqual(status_bad, 'failed')
        self.assertFalse(obs_bad['dom_capture_ok'])

    def test_session_drivers_cover_initial_lock_presence_suspend_and_provider_loss(self):
        facts_line = b'Step-away capability facts: ' + json.dumps({
            'mode': 'logind', 'system_connected': True, 'session': {'locked': False, 'can_lock': True},
        }).encode() + b'\n'
        app = _fake_app(stderr=facts_line)
        with patch.object(security_session, 'execution_session', return_value={'Active': True}), \
                patch.object(security_session, 'InstalledApp', return_value=app):
            status, obs, _ = security_session.initial_lock_state({})
            self.assertEqual(status, 'passed')
            self.assertFalse(obs['step_away_facts']['session']['locked'])

            status_lock, obs_lock, _ = security_session.lock_during_presence({})
            self.assertEqual(status_lock, 'unverified')
            self.assertEqual(obs_lock['reason'], 'interactive-presence-lock-trigger-requires-vm-seat')

            status_loss, obs_loss, _ = security_session.provider_loss_and_reconnect({})
            self.assertEqual(status_loss, 'unverified')
            self.assertEqual(obs_loss['reason'], 'disposable-session-provider-loss-fixture-required')

        # Absent can_lock raises CaseUnavailable
        no_lock = _fake_app(stderr=b'Step-away capability facts: {"mode":"logind","system_connected":true,"session":{"locked":false,"can_lock":false}}\n')
        with patch.object(security_session, 'execution_session', return_value={'Active': True}), \
                patch.object(security_session, 'InstalledApp', return_value=no_lock):
            with self.assertRaises(CaseUnavailable):
                security_session.lock_during_presence({})

        # Suspend probes logind CanSuspend honestly without suspending host
        completed = subprocess.CompletedProcess(['busctl'], 0, b'{"type":"s","data":["yes"]}', b'')
        with patch.object(security_session.subprocess, 'run', return_value=completed):
            status_susp, obs_susp, _ = security_session.suspend_and_resume({})
        self.assertEqual(status_susp, 'unverified')
        self.assertEqual(obs_susp['logind_can_suspend'], 'yes')

    def test_vault_drivers_verify_custody_and_separate_unobserved_sub_assertions(self):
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
        self.assertEqual(status, 'unverified')
        self.assertEqual(obs['sub_assertions'], {
            'service_backed_custody_observed': True,
            'password_fallback_onboarding_observed': False,
        })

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

        with patch.object(security_vault, '_service_active', return_value=(True, 'active')):
            st_c, obs_c, _ = security_vault.presence_cancel_and_expiry({})
            st_u, obs_u, _ = security_vault.service_unavailable_retry({})
        self.assertEqual(st_c, 'unverified')
        self.assertEqual(obs_c['reason'], 'interactive-vault-presence-cancel-responder-required')
        self.assertEqual(st_u, 'unverified')
        self.assertEqual(obs_u['reason'], 'disposable-vault-service-outage-fixture-required')

        with patch.object(security_vault, '_service_active', return_value=(False, 'inactive')):
            with self.assertRaises(CaseUnavailable):
                security_vault.presence_cancel_and_expiry({})

    def test_workspace_drivers_watch_trash_and_restore_after_restart(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            root.chmod(0o700)
            app1 = _fake_app(rev=4, pid=2001)
            app2 = _fake_app(rev=4, pid=2002)
            open_ok = {'exit_code': 0, 'timed_out': False, 'output_limit': False, 'stdout': b'', 'stderr': b''}

            with patch.object(workspace, 'InstalledApp', return_value=app1), \
                    patch.object(workspace, 'run', return_value=open_ok):
                st_w, obs_w, _ = workspace.watch_exhaustion_recovery({}, root)
            self.assertEqual(st_w, 'unverified')
            self.assertEqual(obs_w['reason'], 'inotify-exhaustion-requires-low-limit-disposable-namespace')
            self.assertTrue(obs_w['disk_observed']['expected_content'])

            with patch.object(workspace, 'InstalledApp', side_effect=[app1, app2]), \
                    patch.object(workspace, 'interactive_window', return_value={'visible': True}), \
                    patch.object(workspace, 'run', return_value=open_ok):
                st_r, obs_r, _ = workspace.restore_after_restart({}, root)
            self.assertEqual(st_r, 'passed')
            self.assertTrue(obs_r['fixture_intact'])

            # Same-volume trash with mocked gio and XDG_DATA_HOME
            xdg = root / 'xdg'
            info_dir = xdg / 'Trash' / 'info'
            info_dir.mkdir(parents=True)
            def fake_gio(cmd, **_kwargs):
                target = Path(cmd[2])
                target.unlink()
                (info_dir / (target.name + '.trashinfo')).write_text('[Trash Info]\n')
                return subprocess.CompletedProcess(cmd, 0, b'', b'')
            with patch.dict(os.environ, {'XDG_DATA_HOME': str(xdg)}), \
                    patch('shutil.which', return_value='/usr/bin/gio'), \
                    patch('subprocess.run', side_effect=fake_gio):
                st_t, obs_t, _ = workspace.same_and_cross_volume_trash({}, root)
            self.assertEqual(st_t, 'unverified')
            self.assertTrue(obs_t['same_volume_trash_ok'])
            self.assertEqual(obs_t['reason'], 'cross-volume-secondary-mount-required')

    def test_conversation_drivers_chat_approvals_and_restart_reconnect(self):
        app1 = _fake_app(rev=4, pid=3001, private_api=True)
        app2 = _fake_app(rev=5, pid=3002, private_api=True)
        provider = MagicMock()
        provider.__enter__.return_value = provider
        provider.observations = {'requests': 1}
        turn = MagicMock()
        turn.__enter__.return_value = turn
        turn.session_id = 'sess-123'
        turn.observations = {'results': [{'outcome': 'completed'}]}
        turn.wait.return_value = [{'outcome': 'completed'}]

        with patch.object(conversation, 'InstalledApp', return_value=app1), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}), \
                patch('linux_release.installed_cases.workflow.ToolTurn', return_value=turn), \
                patch('linux_release.installed_cases.workflow.wait_settled'):
            st_c, obs_c, _ = conversation.chat_and_workflow({})
        self.assertEqual(st_c, 'passed')
        self.assertEqual(obs_c['provider_requests'], {'requests': 1})

        # Native-memory-token-blocked chat returns honest unverified
        app_no_api = _fake_app(private_api=False)
        with patch.object(conversation, 'InstalledApp', return_value=app_no_api), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}):
            st_c2, obs_c2, _ = conversation.chat_and_workflow({})
        self.assertEqual(st_c2, 'unverified')
        self.assertEqual(obs_c2['reason'], 'chat-workflow-requires-private-api-or-atspi-turn-adapter')

        with patch.object(conversation, 'InstalledApp', return_value=app1), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}):
            st_a, obs_a, _ = conversation.approvals_and_mcp({})
        self.assertEqual(st_a, 'unverified')
        self.assertEqual(obs_a['reason'], 'disposable-mcp-server-and-approval-fixture-required')

        with patch.object(conversation, 'InstalledApp', side_effect=[app1, app2]), \
                patch.object(conversation, 'ProviderFixture', return_value=provider), \
                patch.object(conversation, 'interactive_window', return_value={'visible': True}), \
                patch.object(conversation, 'accepted', return_value={'id': 'sess-123'}), \
                patch('linux_release.installed_cases.workflow.ToolTurn', return_value=turn), \
                patch('linux_release.installed_cases.workflow.wait_settled'):
            st_rr, obs_rr, _ = conversation.restart_and_reconnect({})
        self.assertEqual(st_rr, 'passed')
        self.assertTrue(obs_rr['pre_restart_session_retained'])

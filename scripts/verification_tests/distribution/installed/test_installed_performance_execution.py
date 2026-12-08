"""Installed performance samples cannot manufacture a qualified baseline."""
import itertools
import json
import os
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from linux_release.installed_cases import performance, workflow
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable


class InstalledPerformanceTests(unittest.TestCase):
    def test_distributions_require_enough_samples_for_tail_claims(self):
        self.assertNotIn('p95', performance.distribution([1] * 19))
        report = performance.distribution(list(range(1, 21)))
        self.assertEqual(report['p50'], 10.5)
        self.assertEqual(report['p95'], 19)
        self.assertNotIn('p99', report)
        self.assertEqual(performance.distribution(list(range(1, 101)))['p99'], 99)
        for samples in [[], [True], [-1], [float('nan')], [float('inf')], ['2']]:
            with self.subTest(samples=samples), self.assertRaises(ValueError):
                performance.distribution(samples)

    def test_shipped_resource_limits_refuse_invalid_or_forged_values(self):
        report = performance.limits()
        self.assertEqual(set(report), {'peak_rss_bytes', 'rss_growth_bytes'})
        self.assertEqual(report['peak_rss_bytes'], 512 << 20)
        document = json.loads(performance.BUDGET_PATH.read_text())
        for value in [True, 0, -1, float('nan'), '7500']:
            document['resources']['peak_rss_bytes'] = value
            with self.subTest(value=value), patch.object(Path, 'read_text', return_value=json.dumps(document)):
                with self.assertRaises(ValueError):
                    performance.limits()
        for section, name, reader in [('launch', 'warm_interactive_ms', performance.launch_limits),
                                      ('idle', 'engine_wakeups_per_second', performance.idle_limits),
                                      ('parallel', 'scan_complete_ms', performance.parallel_limits)]:
            document = json.loads(performance.BUDGET_PATH.read_text())
            self.assertGreater(reader()[name], 0)
            for value in [None, True, 0, float('inf'), '25000']:
                document[section][name] = value
                with self.subTest(section=section, value=value), \
                        patch.object(Path, 'read_text', return_value=json.dumps(document)), self.assertRaises(ValueError):
                    reader()

    def test_resource_measurement_is_identity_bound_and_never_counts_missing_rss_as_zero(self):
        identity = {'pid': 42, 'parent_pid': 7, 'start_time_ticks': 9}
        fields = ['S'] + ['0'] * 21
        fields[11], fields[12] = '3', '4'
        raw_stat = '42 (engine with ) spaces) ' + ' '.join(fields)
        status = 'VmRSS:\t1024 kB\nvoluntary_ctxt_switches:\t2\nnonvoluntary_ctxt_switches:\t3\n'
        def read(path, *args, **kwargs):
            return raw_stat if path.name == 'stat' else status
        with patch.object(performance, 'process_identity', return_value=identity), patch.object(Path, 'read_text', read):
            report = performance.resources(identity)
            self.assertEqual(report['rss_bytes'], 1 << 20)
            self.assertEqual(report['cpu_ticks'], 7)
            self.assertEqual(report['context_switches'], 5)
            for changed in ['', status.replace('1024 kB', '0 kB'), status + 'VmRSS: 1024 kB\n']:
                status_before, status = status, changed
                with self.assertRaises(ValueError):
                    performance.resources(identity)
                status = status_before
        with patch.object(performance, 'process_identity', return_value=dict(identity, start_time_ticks=10)):
            with self.assertRaises(ValueError):
                performance.resources(identity)

    def test_settlement_requires_normal_session_idle_after_tool_completion(self):
        app = SimpleNamespace()
        with patch.object(workflow, 'accepted', side_effect=[{'status': 'running'}, {'status': 'idle'}]) as request, \
                patch.object(workflow.time, 'sleep'):
            workflow.wait_settled(app, 'session')
            self.assertEqual(request.call_count, 2)
        with patch.object(workflow, 'accepted', return_value={'status': 'error'}):
            with self.assertRaises(ValueError):
                workflow.wait_settled(app, 'session')

    def test_architecture_contract_cannot_pass_without_actual_baseline(self):
        binding = {'artifact': {'architecture': 'amd64'}}
        with patch.object(performance.platform, 'system', return_value='Linux'), \
                patch.object(performance.platform, 'machine', return_value='x86_64'), \
                patch.object(performance, 'retain', side_effect=lambda *args: args) as retain:
            result = performance.execute(binding, 'performance', 'architecture-specific-thresholds', Path('/unused'))
            self.assertEqual(result[4], 'unverified')
            self.assertIs(result[5]['baseline_qualified'], False)
            self.assertIsNone(result[5]['regression_budget'])
            self.assertEqual(result[5]['launch_limits'], performance.launch_limits())
            self.assertEqual(result[5]['idle_limits'], performance.idle_limits())
            self.assertEqual(result[5]['parallel_limits'], performance.parallel_limits())
            self.assertEqual(result[5]['remaining_requirements'], ['complete-installed-measurement-table'])
            retain.assert_called_once()
        with patch.object(performance.platform, 'system', return_value='Linux'), \
                patch.object(performance.platform, 'machine', return_value='aarch64'):
            with self.assertRaises(CaseUnavailable):
                performance.execute(binding, 'performance', 'architecture-specific-thresholds', Path('/unused'))
        binding['case_inputs'] = {'performance': {'absolute_limit': 999999}}
        with self.assertRaises(ValueError):
            performance.execute(binding, 'performance', 'architecture-specific-thresholds', Path('/unused'))

    def test_missing_wider_case_requirements_remain_unverified_but_regressions_fail(self):
        binding = {'artifact': {'architecture': 'amd64'}}
        for failures, status in [([], 'unverified'), ([{'metric': 'peak_rss_bytes'}], 'failed')]:
            with self.subTest(failures=failures), \
                    patch.object(performance.platform, 'system', return_value='Linux'), \
                    patch.object(performance.platform, 'machine', return_value='x86_64'), \
                    patch.object(performance, 'resource_samples', return_value=({'failures': failures}, {})), \
                    patch.object(performance, 'retain', side_effect=lambda *args: args):
                result = performance.execute(binding, 'performance', 'memory-and-sustained-load', Path('/unused'))
                self.assertEqual(result[4], status)

    def test_gpu_probe_measures_facts_and_fails_closed_when_hardware_gpu_required(self):
        hw_session = {'graphical_session_active': True, 'session_type': 'wayland'}
        hw_renderer = {
            'probes_present': ['glxinfo', 'vulkaninfo'],
            'renderer_lines': ['OpenGL renderer string: AMD Radeon RX 7900 XT (radeonsi, navi31)'],
            'software_renderer_matches': [],
            'hardware_renderer_detected': True,
        }
        sw_renderer = {
            'probes_present': ['glxinfo'],
            'renderer_lines': ['OpenGL renderer string: llvmpipe (LLVM 19.1.0, 256 bits)'],
            'software_renderer_matches': ['llvmpipe'],
            'hardware_renderer_detected': False,
        }
        hw_fds = {
            'tree_pids': [100, 101],
            'gpu_device_fds': [{'pid': 101, 'comm': 'painted-wolf-code', 'device': '/dev/dri/renderD128'}],
            'hardware_gpu_fd_open': True,
        }
        no_fds = {'tree_pids': [100, 101], 'gpu_device_fds': [], 'hardware_gpu_fd_open': False}

        # Hardware GPU confirmed (both required and optional modes).
        with patch.object(performance, '_probe_graphical_session', return_value=hw_session), \
                patch.object(performance, '_probe_graphics_renderer', return_value=hw_renderer), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value=hw_fds):
            report = performance.probe_gpu_and_session(100, require_hardware_gpu=True)
            self.assertTrue(report['gpu_available'])
            self.assertTrue(report['hardware_gpu_confirmed'])
            self.assertEqual(report['graphics_mode'], 'hardware-accelerated')

        # Representative CPU-only host (require_hardware_gpu=False): records software/CPU-only facts without failing.
        with patch.object(performance, '_probe_graphical_session', return_value=hw_session), \
                patch.object(performance, '_probe_graphics_renderer', return_value=sw_renderer), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value=no_fds):
            report = performance.probe_gpu_and_session(100, require_hardware_gpu=False)
            self.assertFalse(report['gpu_available'])
            self.assertEqual(report['graphics_mode'], 'software-rendered')

        # Negative control 1 (accelerated profile): llvmpipe software renderer -> CaseFailed -> status='failed'.
        binding = {'artifact': {'architecture': 'amd64'}, 'hardware_profile': {'require_hardware_gpu': True}}
        with patch.object(performance.platform, 'system', return_value='Linux'), \
                patch.object(performance.platform, 'machine', return_value='x86_64'), \
                patch.object(performance, '_probe_graphical_session', return_value=hw_session), \
                patch.object(performance, '_probe_graphics_renderer', return_value=sw_renderer), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value=hw_fds), \
                patch.object(performance, 'resource_samples', side_effect=lambda b: performance.probe_gpu_and_session(100, require_hardware_gpu=True)), \
                patch.object(performance, 'retain', side_effect=lambda *args: args):
            result = performance.execute(binding, 'performance', 'memory-and-sustained-load', Path('/unused'))
            self.assertEqual(result[4], 'failed')
            self.assertEqual(result[5]['reason'], 'software-renderer-detected')

        # Negative control 2 (accelerated profile): missing GPU FD on desktop tree -> failed.
        with patch.object(performance.platform, 'system', return_value='Linux'), \
                patch.object(performance.platform, 'machine', return_value='x86_64'), \
                patch.object(performance, '_probe_graphical_session', return_value=hw_session), \
                patch.object(performance, '_probe_graphics_renderer', return_value=hw_renderer), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value=no_fds), \
                patch.object(performance, 'resource_samples', side_effect=lambda b: performance.probe_gpu_and_session(100, require_hardware_gpu=True)), \
                patch.object(performance, 'retain', side_effect=lambda *args: args):
            result = performance.execute(binding, 'performance', 'memory-and-sustained-load', Path('/unused'))
            self.assertEqual(result[4], 'failed')
            self.assertEqual(result[5]['reason'], 'desktop-process-tree-no-hardware-gpu-fd')

    def test_evaluate_status_passes_only_when_no_remaining_requirements_and_contract_holds(self):
        binding = {'artifact': {'architecture': 'amd64'}}
        complete_hw = {
            'failures': [],
            'remaining_requirements': [],
            'gpu_probe': {
                'graphical_session_active': True,
                'hardware_gpu_required': True,
                'host_hardware_gpu_available': 'observed',
                'app_hardware_gpu_usage': 'observed',
                'hardware_gpu_confirmed': True,
            },
        }
        complete_cpu_only = {
            'failures': [],
            'remaining_requirements': [],
            'gpu_probe': {'graphical_session_active': True, 'hardware_gpu_required': False, 'hardware_gpu_confirmed': False},
        }
        incomplete_hw = {
            'failures': [],
            'remaining_requirements': ['qualified-macos-reference'],
            'gpu_probe': {
                'graphical_session_active': True,
                'hardware_gpu_required': True,
                'host_hardware_gpu_available': 'observed',
                'app_hardware_gpu_usage': 'observed',
                'hardware_gpu_confirmed': True,
            },
        }
        with patch.object(performance.platform, 'system', return_value='Linux'), \
                patch.object(performance.platform, 'machine', return_value='x86_64'), \
                patch.object(performance, 'retain', side_effect=lambda *args: args):
            with patch.object(performance, 'resource_samples', return_value=(complete_hw, {})):
                self.assertEqual(performance.execute(binding, 'performance', 'memory-and-sustained-load', Path('/unused'))[4], 'passed')
            with patch.object(performance, 'resource_samples', return_value=(complete_cpu_only, {})):
                self.assertEqual(performance.execute(binding, 'performance', 'memory-and-sustained-load', Path('/unused'))[4], 'passed')
            with patch.object(performance, 'resource_samples', return_value=(incomplete_hw, {})):
                self.assertEqual(performance.execute(binding, 'performance', 'memory-and-sustained-load', Path('/unused'))[4], 'unverified')

        # Negative controls on _evaluate_status: inactive session, unconfirmed required GPU, and non-empty failures
        self.assertEqual(
            performance._evaluate_status({
                'failures': [],
                'remaining_requirements': [],
                'gpu_probe': {'graphical_session_active': False, 'hardware_gpu_required': False, 'hardware_gpu_confirmed': False},
            }),
            'unverified',
        )
        self.assertEqual(
            performance._evaluate_status({
                'failures': [],
                'remaining_requirements': [],
                'gpu_probe': {'graphical_session_active': True, 'hardware_gpu_required': True, 'hardware_gpu_confirmed': False},
            }),
            'unverified',
        )
        self.assertEqual(
            performance._evaluate_status({
                'failures': [{'metric': 'peak_rss_bytes', 'measured': 600 << 20, 'absolute_limit': 512 << 20}],
                'remaining_requirements': [],
                'gpu_probe': {'graphical_session_active': True, 'hardware_gpu_required': True, 'hardware_gpu_confirmed': True},
            }),
            'failed',
        )

    def test_tree_resources_aggregates_desktop_process_tree(self):
        identity = {'pid': 200, 'parent_pid': 100, 'start_time_ticks': 55}
        engine_sample = {'at_monotonic': 10.0, 'rss_bytes': 100 << 20, 'cpu_ticks': 10, 'context_switches': 50, 'identity': identity}
        tree_rows = {
            100: {'pid': 100, 'rss_bytes': 20 << 20, 'cpu_ticks': 2, 'context_switches': 10},
            101: {'pid': 101, 'rss_bytes': 80 << 20, 'cpu_ticks': 8, 'context_switches': 30},
            200: {'pid': 200, 'rss_bytes': 100 << 20, 'cpu_ticks': 10, 'context_switches': 50},
        }
        with patch.object(performance, 'resources', return_value=engine_sample), \
                patch.object(performance, '_descendant_pids', return_value=[100, 101, 200]), \
                patch.object(performance, '_read_pid_metrics', side_effect=lambda pid: tree_rows.get(pid)):
            combined = performance.tree_resources(100, identity)
            self.assertEqual(combined['rss_bytes'], 100 << 20)
            self.assertEqual(combined['desktop_tree_rss_bytes'], 200 << 20)
            self.assertEqual(combined['desktop_tree_cpu_ticks'], 20)
            self.assertEqual(combined['desktop_tree_context_switches'], 90)
            self.assertEqual(combined['desktop_tree_process_count'], 3)

    def test_descendant_pids_read_pid_metrics_and_gpu_fds_direct(self):
        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp)
            fields = ['S', '1'] + ['0'] * 20
            fields[11], fields[12] = '4', '6'
            for pid, ppid, rss_kb in ((100, 1, 200), (101, 100, 300), (200, 101, 400)):
                pdir = proc / str(pid)
                (pdir / 'fd').mkdir(parents=True)
                row = list(fields)
                row[1] = str(ppid)
                (pdir / 'stat').write_text(f'{pid} (proc{pid}) ' + ' '.join(row))
                (pdir / 'status').write_text(
                    f'VmRSS:\t{rss_kb} kB\nvoluntary_ctxt_switches:\t5\nnonvoluntary_ctxt_switches:\t2\n'
                )
                (pdir / 'comm').write_text(f'proc{pid}\n')

            orig_path = performance.Path

            def fake_path(arg):
                s = str(arg)
                if s == '/proc':
                    return proc
                if s.startswith('/proc/'):
                    return proc / s[len('/proc/'):]
                return orig_path(arg)

            with patch.object(performance, 'Path', side_effect=fake_path):
                self.assertEqual(performance._descendant_pids(100), [100, 101, 200])
                m = performance._read_pid_metrics(101)
                self.assertEqual(m['rss_bytes'], 300 * 1024)
                self.assertEqual(m['cpu_ticks'], 10)
                self.assertEqual(m['context_switches'], 7)
                self.assertIsNone(performance._read_pid_metrics(999))

                (proc / '101' / 'fd' / '3').write_text('')
                (proc / '101' / 'fd' / '4').write_text('')

                def fake_readlink(p):
                    return '/dev/dri/renderD128' if str(p).endswith('/3') else '/dev/null'

                with patch.object(performance.os, 'readlink', side_effect=fake_readlink):
                    fds = performance._inspect_process_tree_gpu_fds(100)
                self.assertTrue(fds['hardware_gpu_fd_open'])
                self.assertEqual(fds['gpu_device_fds'], [{'pid': 101, 'comm': 'proc101', 'device': '/dev/dri/renderD128'}])

    def test_run_probe_command_graphical_session_renderer_and_require_gpu_direct(self):
        with patch.object(performance.shutil, 'which', return_value=None):
            self.assertIsNone(performance._run_probe_command(['glxinfo', '-B']))
        with patch.object(performance.shutil, 'which', return_value='/usr/bin/glxinfo'), \
                patch.object(performance.subprocess, 'run', return_value=SimpleNamespace(returncode=0, stdout='ok\n')):
            self.assertEqual(performance._run_probe_command(['glxinfo', '-B']), 'ok')
        with patch.object(performance.shutil, 'which', return_value='/usr/bin/glxinfo'), \
                patch.object(performance.subprocess, 'run', side_effect=subprocess.TimeoutExpired('glxinfo', 5)):
            self.assertIsNone(performance._run_probe_command(['glxinfo', '-B']))

        # _probe_graphical_session
        with patch.dict(os.environ, {'DISPLAY': ':0', 'WAYLAND_DISPLAY': '', 'XDG_SESSION_ID': '3', 'XDG_SESSION_TYPE': 'x11'}, clear=False), \
                patch.object(performance.shutil, 'which', return_value='/usr/bin/loginctl'), \
                patch.object(performance, '_run_probe_command', return_value='Type=x11\nState=active\nRemote=no\n'):
            sess = performance._probe_graphical_session()
            self.assertTrue(sess['graphical_session_active'])
            self.assertEqual(sess['session_type'], 'x11')

        # _probe_graphics_renderer: glxinfo llvmpipe overrides nvidia-smi
        def fake_probe_sw(cmd, timeout=10, env=None):
            if cmd[0] == 'glxinfo':
                return 'OpenGL renderer string: llvmpipe (LLVM 19.1.0, 256 bits)'
            if cmd[0] == 'nvidia-smi':
                return 'NVIDIA GeForce RTX 4090, 570.00'
            return None

        with patch.object(performance, '_run_probe_command', side_effect=fake_probe_sw):
            r_sw = performance._probe_graphics_renderer()
            self.assertFalse(r_sw['hardware_renderer_detected'])
            self.assertIn('llvmpipe', r_sw['software_renderer_matches'])

        # _probe_graphics_renderer: vulkaninfo hardware + llvmpipe coexistence without glxinfo
        def fake_probe_vk(cmd, timeout=10, env=None):
            if cmd[0] == 'vulkaninfo':
                return 'deviceName = NVIDIA RTX 4090\ndeviceName = llvmpipe (LLVM 19.1.0)'
            return None

        with patch.object(performance, '_run_probe_command', side_effect=fake_probe_vk):
            r_vk = performance._probe_graphics_renderer()
            self.assertTrue(r_vk['hardware_renderer_detected'])
            self.assertEqual(r_vk['software_renderer_matches'], [])

        # _require_hardware_gpu from binding vs env
        self.assertTrue(performance._require_hardware_gpu({'hardware_profile': {'require_hardware_gpu': True}}))
        self.assertFalse(performance._require_hardware_gpu({'hardware_profile': {'require_hardware_gpu': False}}))
        with patch.dict(os.environ, {'PW_REQUIRE_HARDWARE_GPU': '1'}, clear=False):
            self.assertTrue(performance._require_hardware_gpu({}))

    def test_installed_gpu_probe_uses_the_launched_session_and_checks_it_is_active(self):
        captured = {'id': '3', 'Type': 'x11'}
        environment = {'XDG_SESSION_ID': '3', 'XDG_SESSION_TYPE': 'x11', 'DISPLAY': ':77', 'PATH': '/usr/bin'}

        def probe(command, *, timeout, env):
            self.assertEqual(env, environment)
            if command[0] == 'loginctl':
                self.assertEqual(command[2], '3')
                return 'Type=x11\nState=active\nRemote=no'
            if command[0] == 'glxinfo':
                return 'OpenGL renderer string: llvmpipe'
            return None

        with patch.dict(os.environ, {'DISPLAY': ':0', 'LIBGL_ALWAYS_SOFTWARE': '1'}), \
                patch.object(performance, 'session_environment', return_value=environment) as launch_environment, \
                patch.object(performance, '_run_probe_command', side_effect=probe), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value={'hardware_gpu_fd_open': False}):
            result = performance.probe_gpu_and_session(100, app_session=captured)
        launch_environment.assert_called_once_with(captured)
        self.assertTrue(result['graphical_session_active'])
        self.assertEqual(result['session']['display'], ':77')
        self.assertEqual(result['graphics_mode'], 'software-rendered')
        self.assertEqual(result['app_software_env_matches'], [])
        with patch.object(performance, '_run_probe_command', return_value=None):
            self.assertFalse(performance._probe_graphical_session(environment)['graphical_session_active'])

    def test_resource_samples_attaches_streams_on_gpu_probe_case_failed(self):
        class _FakeApp:
            def __init__(self, binding):
                self.observations = {'engine_identity': {'pid': 200}, 'launch_identity': {'pid': 100}, 'session': {'id': '3'}}
                self.stopped = False

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def stop(self):
                self.stopped = True

            def streams(self):
                return {'app-stdout': b'out', 'app-stderr': b'err'}

        with patch.object(performance, 'InstalledApp', _FakeApp), \
                patch.object(performance, 'probe_gpu_and_session', side_effect=CaseFailed('software-renderer-detected')):
            with self.assertRaises(CaseFailed) as ctx:
                performance.resource_samples({'artifact': {'architecture': 'amd64'}})
            self.assertEqual(ctx.exception.streams, {'app-stdout': b'out', 'app-stderr': b'err'})

    def test_non_dumpable_eaccess_with_hardware_renderer_avoids_false_fail_and_still_fails_closed_without_hw(self):
        # 1. Direct _inspect_process_tree_gpu_fds tracks PermissionError PIDs
        with tempfile.TemporaryDirectory() as tmp:
            proc = Path(tmp)
            (proc / '100' / 'fd').mkdir(parents=True)
            (proc / '100' / 'comm').write_text('pw-launch\n')
            (proc / '100' / 'fd' / '3').write_text('')

            orig_path = performance.Path

            def fake_path(arg):
                s = str(arg)
                if s.startswith('/proc/'):
                    return proc / s[len('/proc/'):]
                return orig_path(arg)

            with patch.object(performance, 'Path', side_effect=fake_path), \
                    patch.object(performance, '_descendant_pids', return_value=[100]), \
                    patch.object(performance.os, 'readlink', side_effect=PermissionError('EACCES')):
                fds = performance._inspect_process_tree_gpu_fds(100)
            self.assertFalse(fds['hardware_gpu_fd_open'])
            self.assertTrue(fds['gpu_fd_inspection_blocked_by_non_dumpable'])
            self.assertEqual(fds['fd_permission_denied_pids'], [100])

        session_ok = {'graphical_session_active': True, 'session_type': 'x11'}
        fds_blocked = {
            'tree_pids': [100, 101],
            'gpu_device_fds': [],
            'hardware_gpu_fd_open': False,
            'fd_permission_denied_pids': [101],
            'gpu_fd_inspection_blocked_by_non_dumpable': True,
        }
        fds_readable_empty = {
            'tree_pids': [100, 101],
            'gpu_device_fds': [],
            'hardware_gpu_fd_open': False,
            'fd_permission_denied_pids': [],
            'gpu_fd_inspection_blocked_by_non_dumpable': False,
        }
        renderer_rx7900 = {
            'probes_present': ['glxinfo'],
            'hardware_devices': ['OpenGL renderer string: AMD Radeon RX 7900 XT (radeonsi, navi31)'],
            'software_devices': [],
            'software_renderer_matches': [],
            'hardware_renderer_detected': True,
        }
        renderer_sw = {
            'probes_present': ['glxinfo'],
            'hardware_devices': [],
            'software_devices': ['OpenGL renderer string: llvmpipe'],
            'software_renderer_matches': ['llvmpipe'],
            'hardware_renderer_detected': False,
        }
        renderer_none = {
            'probes_present': [],
            'hardware_devices': [],
            'software_devices': [],
            'software_renderer_matches': [],
            'hardware_renderer_detected': False,
        }

        # 2. Decision 098: Non-dumpable EACCES + real RX 7900 XT host renderer (no positive app GPU evidence)
        # -> host_hardware_gpu_available='observed', app_hardware_gpu_usage='unverified', NEVER passes accelerated gate!
        with patch.object(performance, '_probe_graphical_session', return_value=session_ok), \
                patch.object(performance, '_probe_graphics_renderer', return_value=renderer_rx7900), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value=fds_blocked):
            res = performance.probe_gpu_and_session(100, require_hardware_gpu=True)
        self.assertEqual(res['host_hardware_gpu_available'], 'observed')
        self.assertEqual(res['app_hardware_gpu_usage'], 'unverified')
        self.assertEqual(res['app_gpu_usage_reason'], 'unobservable_non_dumpable_eaccess')
        self.assertFalse(res['hardware_gpu_confirmed'])
        self.assertEqual(res['graphics_mode'], 'host-hardware-app-unverified')
        self.assertEqual(
            performance._evaluate_status({'failures': [], 'remaining_requirements': [], 'gpu_probe': res}),
            'unverified',
        )

        # 2b. Decision 098 negative control: accelerated host + software-rendered app + unreadable child FDs
        with patch.dict(os.environ, {'LIBGL_ALWAYS_SOFTWARE': '1'}, clear=False), \
                patch.object(performance, '_probe_graphical_session', return_value=session_ok), \
                patch.object(performance, '_probe_graphics_renderer', return_value=renderer_rx7900), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value=fds_blocked):
            res_fact = performance.probe_gpu_and_session(100, require_hardware_gpu=False)
            self.assertEqual(res_fact['host_hardware_gpu_available'], 'observed')
            self.assertEqual(res_fact['app_hardware_gpu_usage'], 'software')
            self.assertFalse(res_fact['hardware_gpu_confirmed'])
            with self.assertRaisesRegex(CaseFailed, 'software-renderer-detected'):
                performance.probe_gpu_and_session(100, require_hardware_gpu=True)

        # 2c. Decision 098 measurement preservation: resource_samples preserves timing/RSS/CPU when app GPU usage is unverified
        class _MeasuringFakeApp:
            def __init__(self, binding):
                self.observations = {
                    'engine_identity': {'pid': 200},
                    'launch_identity': {'pid': 100},
                    'session': {'id': '3'},
                    'capture_complete': True,
                    'output_limit': False,
                }

            def __enter__(self):
                return self

            def __exit__(self, *args):
                return False

            def stop(self):
                pass

            def streams(self):
                return {'app-stdout': b'ok', 'app-stderr': b''}

        tick = {'n': 0}

        def fake_tree_resources(root_pid, identity):
            n = tick['n']
            tick['n'] += 1
            return {
                'at_monotonic': float(100 + n),
                'rss_bytes': 120 * 1024 * 1024,
                'desktop_tree_rss_bytes': 220 * 1024 * 1024,
                'cpu_ticks': 10 + n,
                'context_switches': 50 + n,
            }

        with patch.object(performance, 'InstalledApp', _MeasuringFakeApp), \
                patch.object(performance, 'session_environment', return_value={'DISPLAY': ':3'}), \
                patch.object(performance, '_probe_graphical_session', return_value=session_ok), \
                patch.object(performance, '_probe_graphics_renderer', return_value=renderer_rx7900), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value=fds_blocked), \
                patch.object(performance, 'tree_resources', side_effect=fake_tree_resources), \
                patch.object(performance, 'thread_wakeups', side_effect=itertools.count(0, 10)), \
                patch.object(performance, 'engine_work', side_effect=lambda _app, reads=itertools.count(1): {
                    'sequence': (index := next(reads)), 'goroutines': 20,
                    **dict.fromkeys(performance.ENGINE_WORK_COUNTS, 0), 'store_statements': 10 * index}), \
                patch.object(performance.work_snapshot, 'enable_snapshot', return_value=None), \
                patch.object(performance, 'tree_wakeups', return_value=0), \
                patch.object(performance, 'idle_limits', return_value={'engine_cpu_percent': 2.0, 'engine_wakeups_per_second': 250}), \
                patch.object(performance, '_mixed_soak', return_value={
                    'samples': [], 'turns': 3, 'engine_wakeups_per_turn': [1000] * 3,
                    'engine_cpu_ticks_per_turn': [100] * 3,
                    'engine_work_per_turn': [{'store_statements': 10, 'process_launches': 0}] * 3}), \
                patch.object(performance.time, 'sleep', return_value=None):
            obs, _streams = performance.resource_samples({
                'artifact': {'architecture': 'amd64'},
                'hardware_profile': {'require_hardware_gpu': True},
            })
        self.assertEqual(obs['peak_rss_bytes'], 120 * 1024 * 1024)
        self.assertEqual(obs['desktop_tree_peak_rss_bytes'], 220 * 1024 * 1024)
        self.assertGreater(obs['elapsed_seconds'], 0)
        self.assertIn('idle_cpu_percent', obs)
        self.assertIn('app-hardware-gpu-usage-unverified', obs['remaining_requirements'])
        self.assertEqual(obs['gpu_probe']['host_hardware_gpu_available'], 'observed')
        self.assertEqual(obs['gpu_probe']['app_hardware_gpu_usage'], 'unverified')
        self.assertEqual(performance._evaluate_status(obs), 'unverified')

        # 3. Non-dumpable EACCES + software renderer -> STILL fails closed
        with patch.object(performance, '_probe_graphical_session', return_value=session_ok), \
                patch.object(performance, '_probe_graphics_renderer', return_value=renderer_sw), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value=fds_blocked):
            with self.assertRaisesRegex(CaseFailed, 'software-renderer-detected'):
                performance.probe_gpu_and_session(100, require_hardware_gpu=True)

        # 4. Non-dumpable EACCES + no hardware renderer -> STILL fails closed
        with patch.object(performance, '_probe_graphical_session', return_value=session_ok), \
                patch.object(performance, '_probe_graphics_renderer', return_value=renderer_none), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value=fds_blocked):
            with self.assertRaisesRegex(CaseFailed, 'hardware-renderer-not-detected'):
                performance.probe_gpu_and_session(100, require_hardware_gpu=True)

        # 5. Readable FDs (not blocked) + zero GPU FDs + hardware renderer -> STILL fails closed
        with patch.object(performance, '_probe_graphical_session', return_value=session_ok), \
                patch.object(performance, '_probe_graphics_renderer', return_value=renderer_rx7900), \
                patch.object(performance, '_inspect_process_tree_gpu_fds', return_value=fds_readable_empty):
            with self.assertRaisesRegex(CaseFailed, 'desktop-process-tree-no-hardware-gpu-fd'):
                performance.probe_gpu_and_session(100, require_hardware_gpu=True)

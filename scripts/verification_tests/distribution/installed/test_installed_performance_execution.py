"""Installed performance samples cannot manufacture a qualified baseline."""
import json
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import patch

from linux_release.installed_cases import performance, workflow
from linux_release.installed_cases.records import CaseUnavailable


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
            self.assertIn('qualified-macos-reference', result[5]['remaining_requirements'])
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

        # Negative control 2 (accelerated profile): missing /dev/dri/renderD* FD on desktop tree -> CaseFailed -> status='failed'.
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
            'gpu_probe': {'graphical_session_active': True, 'hardware_gpu_required': True, 'hardware_gpu_confirmed': True},
        }
        complete_cpu_only = {
            'failures': [],
            'remaining_requirements': [],
            'gpu_probe': {'graphical_session_active': True, 'hardware_gpu_required': False, 'hardware_gpu_confirmed': False},
        }
        incomplete_hw = {
            'failures': [],
            'remaining_requirements': ['qualified-macos-reference'],
            'gpu_probe': {'graphical_session_active': True, 'hardware_gpu_required': True, 'hardware_gpu_confirmed': True},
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

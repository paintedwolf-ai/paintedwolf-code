import copy
import importlib.util
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import types
import unittest
from unittest.mock import patch

from ci_policy import hosted_plan as ci
from ci_policy import impact, evidence, resources
from verification_lifecycle.stage_events import StageEvents


class AdmissionTests(unittest.TestCase):
    def test_a_pull_request_merge_is_measured_from_the_branch_it_merges_into(self):
        event = {"pull_request": {"head": {"sha": "head"}, "base": {"sha": "stale"}}}
        answers = {("rev-list", "--parents", "-n", "1", "HEAD"): "merge main head",
                   ("merge-base", "HEAD", "stale"): "old"}
        with patch.object(impact, "git", side_effect=lambda *args: answers[args]):
            self.assertEqual(impact.event_base(event, "pull_request"), "main")
        answers[("rev-list", "--parents", "-n", "1", "HEAD")] = "head parent"
        with patch.object(impact, "git", side_effect=lambda *args: answers[args]):
            self.assertEqual(impact.event_base(event, "pull_request"), "old")

    def test_shared_unknown_deleted_inputs_expand_not_skip(self):
        for paths in [['docs/openapi/api.yaml'], ['lycaon/go.mod'], ['scripts/x.py'], ['new-area/data.bin'],
                      ['lycaon/config/gitengine/pin.yaml']]:
            full, reasons = impact.broad_scope(paths)
            self.assertTrue(full)
            self.assertEqual(reasons, paths)
        self.assertFalse(impact.broad_scope(['lycaon/internal/a/a.go'])[0])

    def test_frontend_change_preserves_contracts_and_build(self):
        self.assertEqual(impact.change_areas(dict(full=False, paths=['lycaon-den/src/a.ts'])), {'always', 'den'})
        full = {row['lane'] for row in ci.matrix('integration', scope=dict(full=True))['include']}
        self.assertEqual(full, {name for name, lane in ci.lanes().items() if 'integration' in lane['profiles']})

    def test_broad_changes_run_every_queue_lane_their_paths_reach(self):
        queue = {name for name, lane in ci.lanes().items() if 'integration' in lane['profiles']}
        full = {row['lane'] for row in ci.matrix('integration', scope=dict(full=True))['include']}
        self.assertEqual(full, queue)
        # Lanes for the scripts, the dependencies and changed Go code wait for paths that reach them.
        broad = dict(full=True, paths=['new-area/data.bin'])
        gated = ci.lanes_of(ci.lanes(), {'scripts', 'dependencies', 'go-code'}) - ci.lanes_of(ci.lanes(), ci.areas() - {'scripts', 'dependencies', 'go-code'})
        self.assertTrue(gated)
        self.assertEqual({row['lane'] for row in ci.matrix('integration', scope=broad)['include']}, queue - gated)
        dependencies = dict(full=True, paths=['lycaon/go.sum'])
        self.assertIn('dependencies', impact.change_areas(dependencies))
        # The check itself, its probe, and the harness fixtures widen the scope.
        for path in ['scripts/den-webkit-atspi.sh', 'scripts/harness/webkit_atspi_text_attributes.py',
                     'scripts/harness/webkit-atspi/2.54.Containerfile', 'lycaon/test/fixtures/e2e/minimal-go-project/go.mod',
                     'lycaon/test/fixtures/e2e/minimal-go-project/internal/app/app.go',
                     'lycaon-den/src/assets/icon.svg']:
            self.assertTrue(impact.broad_scope([path])[0], path)
        self.assertEqual(impact.change_areas(dict(full=False, paths=['lycaon/internal/a/a.go'])), {'always', 'go'})

    def test_command_language_changes_run_the_live_differential(self):
        for path in ['lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/sed.json',
                     'lycaon/internal/commandsurface/program_parse.go', 'lycaon/internal/commandprogram/evaluate_simple.go',
                     'lycaon/internal/tools/native/search/grep.go', 'lycaon/test/commandconformance/corpus_live.go',
                     'lycaon/test/wiring/conformance/differential_test.go']:
            with self.subTest(path=path):
                self.assertIn('command-language', impact.change_areas(dict(full=False, paths=[path])))
        for path in ['lycaon/internal/commandsurfaces/a.go', 'lycaon/internal/tools/web/a.go', 'lycaon/internal/commandline/a.go']:
            with self.subTest(path=path):
                self.assertNotIn('command-language', impact.change_areas(dict(full=False, paths=[path])))

    def test_prose_runs_only_the_scope_every_change_runs(self):
        paths = ['docs/test-strategy.md', 'docs/operations/runbook.md', 'AGENTS.md', 'lycaon/AGENTS.md',
                 'lycaon-den/AGENTS.md', 'README.md']
        self.assertEqual(impact.broad_scope(paths), (False, []))
        scope = dict(full=False, paths=paths)
        self.assertEqual(impact.change_areas(scope), {'always'})
        with patch.object(impact.subprocess, 'run') as run:
            run.return_value = impact.subprocess.CompletedProcess([], 0, stdout=json.dumps({
                'ImportPath': 'github.com/lycaon/lycaon/test/smoke', 'Dir': str(impact.ROOT / 'lycaon/test/smoke')}))
            self.assertEqual(impact.go_scope(scope), ['./test/smoke'])
        # Prose beside code adds nothing to the code's own scope.
        self.assertEqual(impact.change_areas(dict(full=False, paths=['docs/git.md', 'lycaon/internal/a/a.go'])), {'always', 'go'})
        # Documentation that a build or contract parses still widens the gate.
        for path in ['CHANGELOG.md', 'docs/openapi/vocab/README.md', 'docs/openapi.yaml']:
            self.assertTrue(impact.broad_scope([path])[0], path)

    def test_confinement_changes_admit_the_other_architecture(self):
        for path in ['lycaon/internal/confine/boundary_linux.go', 'lycaon/internal/confine/linuxsandbox/seccomp_linux_arm64.go',
                     'lycaon/internal/confine/helper_main.go', 'lycaon/internal/exec/supervisor_tree_linux.go',
                     'lycaon/internal/exec/nice_linux.go', 'lycaon/internal/exec/supervisor_other.go',
                     'lycaon/internal/sandboxmark/mark_darwin.go']:
            self.assertIn('confinement', impact.change_areas(dict(full=False, paths=[path])), path)
        for path in ['lycaon/internal/exec/runner.go', 'lycaon/internal/exec/sub/supervisor.go',
                     'lycaon/internal/execution/supervisor_linux.go', 'lycaon-den/src/a.ts']:
            self.assertNotIn('confinement', impact.change_areas(dict(full=False, paths=[path])), path)
        fixture = dict(full=False, paths=['lycaon/internal/confine/testdata/fixture.json'])
        self.assertIn('confinement', impact.change_areas(fixture))
        # The lane and its target run every platform lane.
        for path in ['scripts/test-confine-linux.sh', 'scripts/verification-plan.json']:
            self.assertTrue(impact.broad_scope([path])[0], path)

    def test_reverse_graph_reaches_test_importers_and_cycles(self):
        graph = {'a': [], 'b': ['a', 'c'], 'c': ['b'], 'test': ['c'], 'unrelated': []}
        self.assertEqual(impact.reverse_closure(graph, {'a'}), {'a', 'b', 'c', 'test'})

    def test_machinery_tests_run_for_what_they_import_or_read_not_for_every_change(self):
        module = 'github.com/lycaon/lycaon/'
        records = [('internal/db', {}), ('internal/other', {}), ('test/contract/authority', {}),
                   ('test/contract/release', {'TestImports': ['internal/db']}),
                   ('test/contract/runner', {}), ('test/contract/runners', {}), ('test/smoke', {})]
        output = '\n'.join(json.dumps({
            'ImportPath': module + directory, 'Dir': str(impact.ROOT / 'lycaon' / directory),
            **{kind: [module + dependency for dependency in dependencies] for kind, dependencies in edges.items()},
        }) for directory, edges in records)
        result = impact.subprocess.CompletedProcess([], 0, stdout=output, stderr='')
        unconditional = ['./test/contract/authority', './test/contract/runners', './test/smoke']
        for paths, expected in (
                (['lycaon/internal/other/a.go'], ['./internal/other', *unconditional]),
                (['lycaon/internal/db/a.go'], ['./internal/db', './test/contract/release', *unconditional]),
                (['.github/workflows/release.yml'],
                 sorted([*unconditional, './test/contract/release', './test/contract/runner']))):
            with self.subTest(paths=paths), patch.object(impact.subprocess, 'run', return_value=result):
                self.assertEqual(impact.go_scope({'full': False, 'paths': paths}), sorted(expected))

    def test_owner_change_selects_production_and_relocated_test_callers(self):
        module = 'github.com/lycaon/lycaon/'
        owner = 'internal/tools/toolcontext'
        records = [
            ('internal/api/contractfixture', {'Imports': ['internal/api/sessionfixture']}),
            ('internal/api/sessionfixture', {'XTestImports': ['internal/app/sessionfixture']}),
            ('internal/app/sessionfixture', {'TestImports': ['internal/app/sessions']}),
            ('internal/app/sessions', {'Imports': [owner]}),
            (owner, {}),
            ('internal/unrelated', {}),
            ('test/contract/authority', {}),
            ('test/smoke', {}),
        ]
        output = '\n'.join(json.dumps({
            'ImportPath': module + directory,
            'Dir': str(impact.ROOT / 'lycaon' / directory),
            **{kind: [module + dependency for dependency in dependencies]
               for kind, dependencies in edges.items()},
        }) for directory, edges in records)
        result = impact.subprocess.CompletedProcess([], 0, stdout=output, stderr='')
        with patch.object(impact.subprocess, 'run', return_value=result):
            packages = impact.go_scope({
                'full': False, 'paths': [f'lycaon/{owner}/context.go'],
            })
        self.assertEqual(packages, sorted([
            './internal/api/contractfixture', './internal/api/sessionfixture',
            './internal/app/sessionfixture', './internal/app/sessions',
            './' + owner, './test/contract/authority', './test/smoke',
        ]))

    def test_no_graph_evidence_runs_full_recipe(self):
        with patch.object(impact.subprocess, 'run') as run:
            run.return_value.returncode = 1
            self.assertIsNone(impact.go_scope({'full': False, 'paths': ['lycaon/internal/a/a.go']}))

    def test_runner_oom_needs_a_measured_increment_and_no_source_failure(self):
        record = {'oom_before': 0, 'oom_after': 1}
        self.assertEqual(evidence.classify(record, []), 'runner_oom')
        self.assertEqual(evidence.classify(record, [{'tests': ['TestA']}]), 'test_failure')
        self.assertEqual(evidence.classify(record, [{'resource_limit': {'kind': 'package_rss'}}]), 'test_failure')
        self.assertEqual(evidence.classify(record, [{'exit_code': 1}]), 'test_failure')
        self.assertEqual(evidence.classify(record, [{'exit_code': -9}]), 'runner_oom')
        self.assertEqual(evidence.classify({'exit_code': 137}, []), 'unknown')
        self.assertEqual(evidence.classify({**record, 'status': 'passed'}, []), 'passed')

    def test_signature_ignores_output_and_test_order(self):
        first = {'stage': 'go', 'subject': 'pkg', 'tests': ['TestB', 'TestA'], 'log': '/one'}
        second = {**first, 'tests': ['TestA', 'TestB'], 'log': '/two'}
        self.assertEqual(evidence.failure_signature(first), evidence.failure_signature(second))
        self.assertNotEqual(evidence.failure_signature(first), evidence.failure_signature({**first, 'subject': 'other'}))

    def test_package_memory_guard_attributes_own_process(self):
        monitor = resources.Monitor(123, 100)
        with patch.object(resources, 'proc_status_memory', return_value=(101, 105)):
            self.assertEqual(monitor.sample(), [123])
        self.assertEqual(monitor.violation, {'kind': 'package_rss', 'measured_bytes': 101, 'limit_bytes': 100})
        self.assertEqual(monitor.peak, 101)
        self.assertEqual(monitor.hwm, 105)
        self.assertEqual(monitor.finalize(), {
            'peak_bytes': 105, 'limit_bytes': 100, 'ratio': 1.05, 'source': 'proc_vmhwm', 'lower_bound': True,
        })
        rss_only = resources.Monitor(123, 200)
        with patch.object(resources, 'proc_status_memory', return_value=(80, None)):
            self.assertEqual(rss_only.sample(), [])
        self.assertEqual(rss_only.finalize(), {
            'peak_bytes': 80, 'limit_bytes': 200, 'ratio': 0.4, 'source': 'proc_vmrss', 'lower_bound': True,
        })
        missing = resources.Monitor(123, 200)
        with patch.object(resources, 'proc_status_memory', return_value=(None, None)):
            self.assertEqual(missing.sample(), [])
        self.assertEqual(missing.finalize(), {
            'peak_bytes': None, 'limit_bytes': 200, 'ratio': None, 'source': 'unavailable', 'lower_bound': False,
        })

    def test_proc_status_memory_reads_rss_and_hwm_without_substituting_zero(self):
        with tempfile.TemporaryDirectory() as directory:
            status = Path(directory) / 'status'
            status.write_text('Name:\tpkg.test\nVmHWM:\t   2048 kB\nVmRSS:\t   1024 kB\n')
            with patch.object(resources, 'Path', return_value=status):
                self.assertEqual(resources.proc_status_memory(123), (1024 * 1024, 2048 * 1024))
            status.write_text('Name:\tpkg.test\nState:\tZ (zombie)\n')
            with patch.object(resources, 'Path', return_value=status):
                self.assertEqual(resources.proc_status_memory(123), (None, None))
            status.unlink()
            with patch.object(resources, 'Path', return_value=status):
                self.assertEqual(resources.proc_status_memory(123), (None, None))

    @unittest.skipIf(os.name == 'nt', 'go-test-exec requires POSIX fork and waitpid')
    def test_go_test_exec_records_peak_rss_for_passing_breaching_and_reaped_fixtures(self):
        wrapper_path = Path(__file__).resolve().parents[2] / 'go-test-exec.py'
        spec = importlib.util.spec_from_file_location('go_test_exec_mu01', wrapper_path)
        wrapper = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(wrapper)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            passing = root / 'pass.sh'
            passing.write_text('#!/bin/sh\necho ok\n')
            passing.chmod(0o755)
            breaching = root / 'breach.sh'
            breaching.write_text('#!/bin/sh\nsleep 30\n')
            breaching.chmod(0o755)
            env = {'PATH': os.environ['PATH']}
            limit = 64 * 1024 * 1024
            with patch.object(wrapper.Path, 'is_dir', return_value=True):
                with tempfile.NamedTemporaryFile(dir=root) as owner, \
                        patch.object(resources, 'proc_status_memory', return_value=(12 * 1024 * 1024, 16 * 1024 * 1024)):
                    status, _, _, violation, leaked, memory = wrapper.execute(
                        str(passing), [], env, owner, False, lambda: {}, limit)
                self.assertEqual(os.waitstatus_to_exitcode(status), 0)
                self.assertIsNone(violation)
                self.assertEqual(leaked, {})
                self.assertEqual(memory, {
                    'peak_bytes': 16 * 1024 * 1024, 'limit_bytes': limit, 'ratio': 0.25,
                    'source': 'proc_vmhwm', 'lower_bound': True,
                })

                with tempfile.NamedTemporaryFile(dir=root) as owner, \
                        patch.object(resources, 'proc_status_memory', return_value=(limit + 4096, limit + 4096)):
                    status, _, _, violation, leaked, memory = wrapper.execute(
                        str(breaching), [], env, owner, False, lambda: {}, limit)
                self.assertEqual(os.waitstatus_to_exitcode(status), -signal.SIGKILL)
                self.assertEqual(violation, {'kind': 'package_rss', 'measured_bytes': limit + 4096, 'limit_bytes': limit})
                self.assertEqual(leaked, {})
                self.assertEqual(memory, {
                    'peak_bytes': limit + 4096, 'limit_bytes': limit, 'ratio': round((limit + 4096) / limit, 4),
                    'source': 'proc_vmhwm', 'lower_bound': True,
                })

                with tempfile.NamedTemporaryFile(dir=root) as owner, \
                        patch.object(resources, 'proc_status_memory', return_value=(None, None)):
                    status, _, _, violation, leaked, memory = wrapper.execute(
                        str(passing), [], env, owner, False, lambda: {}, limit)
                self.assertEqual(os.waitstatus_to_exitcode(status), 0)
                self.assertIsNone(violation)
                self.assertEqual(memory, {
                    'peak_bytes': None, 'limit_bytes': limit, 'ratio': None,
                    'source': 'unavailable', 'lower_bound': False,
                })
                events = root / 'stage-001-events.jsonl'
                module = root / 'mod'
                pkg = module / 'p'
                pkg.mkdir(parents=True)
                (module / 'go.mod').write_text('module example.com/m\n')
                main_env = {**env, 'GOMAXPROCS': '1', 'GO_TEST_PARALLEL': '1', 'PW_TEST_STAGE_EVENTS': str(events),
                            'PW_TEST_SCRATCH_ROOT': str(root), 'PW_TEST_MODULE_ROOT': str(module)}
                with patch.object(wrapper.sys, 'argv', ['go-test-exec.py', str(passing)]), \
                        patch.dict(wrapper.os.environ, main_env, clear=True), \
                        patch.object(wrapper.os, 'getcwd', return_value=str(pkg)), \
                        patch.object(wrapper, 'write_all'), \
                        patch.object(wrapper, 'fork_observable', return_value=False), \
                        patch.object(wrapper, 'settle_package_children', return_value={}), \
                        patch.object(resources, 'proc_status_memory', return_value=(12 * 1024 * 1024, 16 * 1024 * 1024)):
                    self.assertEqual(wrapper.main(), 0)
                emitted = json.loads(events.read_text().splitlines()[-1])
                self.assertEqual(emitted['memory']['source'], 'proc_vmhwm')
                self.assertEqual(emitted['memory']['peak_bytes'], 16 * 1024 * 1024)

    @unittest.skipUnless(sys.platform == 'linux', 'per-PID /proc/<pid>/status scope requires Linux')
    def test_every_process_of_the_test_binary_is_held_to_the_ceiling(self):
        wrapper_path = Path(__file__).resolve().parents[2] / 'go-test-exec.py'
        spec = importlib.util.spec_from_file_location('go_test_exec_restarted', wrapper_path)
        wrapper = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(wrapper)
        limit = 96 * 1024 * 1024
        grow = 'import signal; held = bytearray(b"x") * (160 << 20); signal.pause()'
        with tempfile.TemporaryDirectory() as directory:
            for name, launcher in (
                    ('itself', f'#!{sys.executable}\nheld = bytearray(b"x") * (160 << 20)\nimport signal\nsignal.pause()\n'),
                    ('restarted', f'#!{sys.executable}\nimport subprocess, sys\n'
                                  f'sys.exit(3 if subprocess.run([sys.executable, "-c", {grow!r}], close_fds=False).returncode == -9 else 4)\n')):
                binary = Path(directory) / name
                binary.write_text(launcher)
                binary.chmod(0o755)
                with self.subTest(process=name), tempfile.NamedTemporaryFile(dir=directory) as owner:
                    status, _, _, violation, _, memory = wrapper.execute(
                        str(binary), [], {'PATH': os.environ['PATH']}, owner, False, lambda: {}, limit)
                    self.assertEqual(os.waitstatus_to_exitcode(status), -signal.SIGKILL if name == 'itself' else 3)
                    self.assertGreater(violation['measured_bytes'], limit)
                    self.assertGreater(memory['peak_bytes'], limit)
            told = grow.replace('signal.pause()', 'print("grown", flush=True); signal.pause()')
            tool = subprocess.Popen(['/bin/sh', '-c', f'"$0" -c \'{told}\'; exit', sys.executable],
                                    start_new_session=True, stdout=subprocess.PIPE, text=True)
            try:
                self.assertEqual(tool.stdout.readline(), 'grown\n')
                self.assertGreater(resources.proc_status_memory(resources.child_processes(tool.pid)[0])[0], limit)
                self.assertEqual(resources.Monitor(tool.pid, limit).observe(), [])
            finally:
                os.killpg(tool.pid, signal.SIGKILL)
                tool.communicate()

    @unittest.skipUnless(sys.platform == 'linux', 'per-PID /proc/<pid>/status scope requires Linux')
    def test_go_test_exec_excludes_reaped_descendant_rss_from_package_peak(self):
        wrapper_path = Path(__file__).resolve().parents[2] / 'go-test-exec.py'
        spec = importlib.util.spec_from_file_location('go_test_exec_descendant', wrapper_path)
        wrapper = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(wrapper)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            report_path = root / 'report.json'
            release_fifo = root / 'release.fifo'
            os.mkfifo(release_fifo)
            alloc_bytes = 48 * 1024 * 1024
            fixture = root / 'with_helper.py'
            fixture.write_text(
                f'#!{sys.executable}\n'
                'import json, os, resource\n'
                'from pathlib import Path\n'
                'def self_vmhwm():\n'
                '    for line in Path("/proc/self/status").read_text().splitlines():\n'
                '        if line.startswith("VmHWM:"):\n'
                '            return int(line.split()[1]) * 1024\n'
                '    raise RuntimeError("VmHWM missing")\n'
                'read_fd, write_fd = os.pipe()\n'
                'pid = os.fork()\n'
                'if pid == 0:\n'
                '    os.close(read_fd)\n'
                f'    buf = bytearray({alloc_bytes})\n'
                '    for i in range(0, len(buf), 4096):\n'
                '        buf[i] = 1\n'
                '    os.write(write_fd, str(self_vmhwm()).encode())\n'
                '    os.close(write_fd)\n'
                '    os._exit(0)\n'
                'os.close(write_fd)\n'
                'helper_hwm = int(os.read(read_fd, 64).decode())\n'
                'os.close(read_fd)\n'
                '_, wait_status = os.waitpid(pid, 0)\n'
                'children_ru_maxrss = resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss * 1024\n'
                'report = {"helper_exit": os.waitstatus_to_exitcode(wait_status),\n'
                '          "helper_hwm": helper_hwm, "self_hwm": self_vmhwm(),\n'
                '          "children_ru_maxrss": children_ru_maxrss}\n'
                f'tmp = Path({str(report_path)!r} + ".tmp")\n'
                'tmp.write_text(json.dumps(report))\n'
                f'tmp.replace({str(report_path)!r})\n'
                'print("ready", flush=True)\n'
                f'Path({str(release_fifo)!r}).read_text()\n'
            )
            fixture.chmod(0o755)
            orig_proc_status_memory = resources.proc_status_memory
            released = False

            def synchronized_proc_status_memory(pid):
                nonlocal released
                # Before exec the PID still has the test runner's address space.
                # The fixture reports once its helper is reaped.
                if not report_path.exists():
                    return None, None
                rss, hwm = orig_proc_status_memory(pid)
                if not released and hwm is not None:
                    released = True
                    with open(release_fifo, 'w') as stream:
                        stream.write('go')
                return rss, hwm

            # Hold the launcher's image over two reads of its output. The first
            # observable event gives the monitor a full iteration before exec.
            original_exec = os.execve
            before_exec = b'holding wrapper image\n'
            ack_read, ack_write = os.pipe()
            def delayed_exec(binary, argv, env):
                for _ in range(2):
                    os.write(1, before_exec)
                    os.read(ack_read, 1)
                original_exec(binary, argv, env)

            def acknowledge_output(data):
                if data == before_exec:
                    os.write(ack_write, b'x')

            sampled_launchers = []
            def sample_package(pid):
                try:
                    command = Path(f'/proc/{pid}/cmdline').read_bytes()
                except FileNotFoundError:
                    command = b''
                if command and os.fsencode(fixture) not in command.split(b'\0'):
                    sampled_launchers.append(command)
                return synchronized_proc_status_memory(pid)

            limit = 256 * 1024 * 1024
            try:
                with tempfile.NamedTemporaryFile(dir=root) as owner, \
                        patch.object(wrapper.os, 'execve', delayed_exec), \
                        patch.object(wrapper, 'write_all', acknowledge_output), \
                        patch.object(resources, 'proc_status_memory', side_effect=sample_package):
                    status, _, _, violation, leaked, memory = wrapper.execute(
                        str(fixture), [], {'PATH': os.environ['PATH']}, owner, False, lambda: {}, limit)
            finally:
                os.close(ack_read)
                os.close(ack_write)
            self.assertFalse(sampled_launchers)
            self.assertEqual(os.waitstatus_to_exitcode(status), 0)
            self.assertIsNone(violation)
            self.assertEqual(leaked, {})
            self.assertTrue(released)
            report = json.loads(report_path.read_text())
            self.assertEqual(report['helper_exit'], 0)
            self.assertGreaterEqual(report['helper_hwm'], alloc_bytes)
            self.assertGreaterEqual(report['children_ru_maxrss'], alloc_bytes)
            self.assertEqual(memory['source'], 'proc_vmhwm')
            self.assertTrue(memory['lower_bound'])
            self.assertIsInstance(memory['peak_bytes'], int)
            self.assertGreaterEqual(memory['peak_bytes'], report['self_hwm'])
            self.assertLess(memory['peak_bytes'], report['helper_hwm'])
            self.assertLess(memory['peak_bytes'], report['children_ru_maxrss'])

    def test_stage_publish_carries_package_memory_for_passing_and_failing_packages(self):
        from contextlib import nullcontext
        import verification_execute as execution
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            events_path = root / 'stage-001-events.jsonl'
            raw_path = root / 'stage-001-go.json'
            result_path = root / 'stage-001.json'
            log = root / 'stage-001.log'
            log.write_text('')
            pass_mem = {'peak_bytes': 1024, 'limit_bytes': 4096, 'ratio': 0.25,
                        'source': 'proc_vmhwm', 'lower_bound': True}
            fail_mem = {'peak_bytes': 4097, 'limit_bytes': 4096, 'ratio': 1.0002,
                        'source': 'proc_vmhwm', 'lower_bound': True}
            events_path.write_text(
                json.dumps({'package': 'example/pass', 'exit_code': 0, 'memory': pass_mem}) + '\n'
                + json.dumps({'package': 'example/fail', 'exit_code': 1, 'memory': fail_mem,
                              'resource_limit': {'kind': 'package_rss', 'measured_bytes': 4097, 'limit_bytes': 4096}}) + '\n'
            )
            result_path.write_text(json.dumps({
                'completed': True, 'process_exit_code': 1, 'digest_exit_code': 1,
                'packages': {'example/pass': 'pass', 'example/fail': 'fail'},
            }))
            queue = types.SimpleNamespace(root=root, history=root, locked=nullcontext)
            executor = types.SimpleNamespace(queue=queue, directory=root, running={'req': {0}},
                                             cache={}, finished=set(), stages=[])
            job = {
                'first': {'kind': 'go', 'name': 'test:short', 'options': [], 'flags': [], 'exclude': ''},
                'key': 'go:test:short',
                'packages': ['example/pass', 'example/fail'],
                'result': {'stage_id': 'stage-001', 'names': ['test:short'], 'queued_at': 100,
                           'consumers': ['req'], 'log': str(log)},
                'result_path': result_path,
                'events_path': events_path,
                'events': StageEvents(events_path, raw_path),
                'failures': {},
                'future': types.SimpleNamespace(result=lambda: 1),
                'reservation': types.SimpleNamespace(entry={'started_at': 100, 'admitted_workers': 2}),
                'needs': [({'ticket': 'req'}, 0, {}, ['example/pass', 'example/fail'])],
            }
            execution.Executor.publish_stage(executor, job)
            self.assertEqual(executor.cache['go:test:short']['example/pass']['memory'], pass_mem)
            self.assertEqual(executor.cache['go:test:short']['example/fail']['memory'], fail_mem)

    def test_package_memory_ceiling_scales_for_race_builds_only(self):
        with tempfile.TemporaryDirectory() as directory:
            policy = Path(directory) / 'resources.json'
            policy.write_text(json.dumps({'default': {'rss_mib': 1000}, 'race_scale': 1.5,
                                          'packages': {'example.com/m/big': {'rss_mib': 2000}}}))
            with patch.object(resources, 'POLICY', policy):
                self.assertEqual(resources.budget('example.com/m/a'), 1000 * 1024 * 1024)
                self.assertEqual(resources.budget('example.com/m/a', race=True), 1500 * 1024 * 1024)
                self.assertEqual(resources.budget('example.com/m/big', race=True), 3000 * 1024 * 1024)
            policy.write_text(json.dumps({'default': {'rss_mib': 1000}, 'race_scale': 8, 'packages': {}}))
            with patch.object(resources, 'POLICY', policy):
                self.assertEqual(resources.budget('example.com/m/a'), 1000 * 1024 * 1024)
                with self.assertRaises(ValueError):
                    resources.budget('example.com/m/a', race=True)

    def test_package_memory_guard_sets_a_soft_runtime_limit_below_the_ceiling(self):
        self.assertEqual(resources.runtime_environment({'A': '1'}, 1000), {'A': '1', 'GOMEMLIMIT': '800'})
        self.assertEqual(resources.runtime_environment({'GOMEMLIMIT': '5MiB'}, 1000), {'GOMEMLIMIT': '5MiB'})

    def test_offline_namespace_drops_root_and_preserves_argument_boundaries(self):
        from ci_policy.offline import command
        argv = command(['python3', 'runner.py', 'lane;false'], 1001, 1001, 'linux')
        self.assertEqual(argv[-3:], ['python3', 'runner.py', 'lane;false'])
        shell = argv[argv.index('-c') + 1]
        self.assertIn('set -e; ip link set lo up', shell)
        self.assertIn('setpriv --reuid="$uid" --regid="$gid"', shell)
        self.assertNotIn('lane;false', shell)

    def test_offline_macos_lane_denies_only_network_beyond_the_machine(self):
        from ci_policy.offline import command
        argv = command(['python3', 'runner.py', 'lane;false'], 501, 20, 'darwin')
        self.assertEqual(argv[:2], ['sandbox-exec', '-p'])
        self.assertEqual(argv[3:], ['python3', 'runner.py', 'lane;false'])
        self.assertIn('(deny network-outbound)', argv[2])
        self.assertIn('(allow network-outbound (remote ip "localhost:*"))', argv[2])

    def test_health_counts_distinct_runs_not_repeated_artifacts(self):
        from ci_policy.health import summarize, queue_times
        runs = [{'id': n, 'html_url': str(n)} for n in range(3)]
        def get(_run):
            return ([{'lane': 'behavior', 'started_at': 0, 'finished_at': 10}],
                    [{'signature': 'a' * 20}, {'signature': 'a' * 20}])
        report = summarize(runs, get)
        self.assertEqual(report['recurring'], {'a' * 20: ['0', '1', '2']})
        self.assertEqual(report['lanes']['behavior']['p95_seconds'], 10)
        self.assertEqual(report['runs_without_receipts'], [])
        self.assertEqual(summarize(runs, lambda _: ([], []))['runs_without_receipts'], [0, 1, 2])
        self.assertEqual(summarize(runs[:2], get)['recurring'], {})
        times = queue_times([{'number': 1, 'mergedAt': '2026-10-08T12:20:00Z', 'timelineItems': {'nodes': [
            {'__typename': 'AddedToMergeQueueEvent', 'createdAt': '2026-10-08T10:00:00Z'},
            {'__typename': 'AddedToMergeQueueEvent', 'createdAt': '2026-10-08T12:00:00Z'}]}}])
        self.assertEqual(times, [{'pr': 1, 'seconds': 1200}])

    def test_queue_settings_preserve_every_unrelated_protection(self):
        from ci_policy.queue_settings import proposed
        current = {'name': 'main', 'target': 'branch', 'enforcement': 'active', 'conditions': {'ref_name': {}},
                   'bypass_actors': [], 'rules': [{'type': 'required_status_checks', 'parameters': {'required': ['check']}},
                                                {'type': 'merge_queue', 'parameters': {'max_entries_to_build': 3}}]}
        result = proposed(current)
        self.assertEqual(result['rules'][0], current['rules'][0])
        reviewed = json.loads((Path(__file__).resolve().parents[2] / 'ci_policy' / 'queue-settings.json').read_text())
        self.assertEqual(result['rules'][1]['parameters'], reviewed)
        self.assertEqual(current['rules'][1]['parameters'], {'max_entries_to_build': 3})

    def test_dependency_snapshot_does_not_depend_on_the_current_module_graph(self):
        import importlib.util
        spec = importlib.util.spec_from_file_location('vulndb', Path(__file__).resolve().parents[2] / 'vendor-vulndb.py')
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            db = root / 'db'
            (db / 'index').mkdir(parents=True)
            (db / 'index/modules.json').write_text(json.dumps([{'path': 'stdlib'}, {'path': 'toolchain'}]))
            pin = root / 'pin.json'
            pin.write_text(json.dumps({
                'coverage': 'complete',
                'covered_modules': 2,
                'entries': 0,
                'tree_sha256': module.tree_digest(db),
            }))
            with patch.object(module, 'VENDOR', db), patch.object(module, 'PROVENANCE', pin):
                self.assertEqual(module.check(), 0)
                # Byte drift without updating pin fails.
                (db / 'index/modules.json').write_text('[]')
                self.assertEqual(module.check(), 1)
                # Each distribution module is independently required even with a freshly matching tree digest.
                for surviving in ([{'path': 'stdlib'}], [{'path': 'toolchain'}], []):
                    (db / 'index/modules.json').write_text(json.dumps(surviving))
                    pin.write_text(json.dumps({'coverage': 'complete', 'tree_sha256': module.tree_digest(db)}))
                    self.assertEqual(module.check(), 1, surviving)

    def test_require_nix_bun_checks_lock_expression_and_generator_revision(self):
        from ci_policy import admission_metadata
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            (root / 'lycaon-den').mkdir()
            (root / 'packaging/nix').mkdir(parents=True)
            lock_bytes = b'{ "packages": {}, }\n'
            expr_bytes = b'{ fetchurl, ... }: { }\n'
            (root / 'lycaon-den/bun.lock').write_bytes(lock_bytes)
            (root / 'packaging/nix/bun.nix').write_bytes(expr_bytes)
            (root / 'flake.lock').write_text(json.dumps({'nodes': {'bun2nix': {'locked': {'rev': 'rev1'}}}}))
            import hashlib
            valid = {
                'source_sha256': hashlib.sha256(lock_bytes).hexdigest(),
                'expression_sha256': hashlib.sha256(expr_bytes).hexdigest(),
                'generator_revision': 'rev1',
            }
            (root / 'packaging/nix/bun-lock.json').write_text(json.dumps(valid))
            admission_metadata.require_nix_bun(root)
            for field in ('source_sha256', 'expression_sha256', 'generator_revision'):
                with self.subTest(field=field):
                    bad = {**valid, field: 'stale'}
                    (root / 'packaging/nix/bun-lock.json').write_text(json.dumps(bad))
                    with self.assertRaisesRegex(ValueError, field):
                        admission_metadata.require_nix_bun(root)

    def test_vendor_vulndb_reuses_unchanged_entries_and_refetches_modified(self):
        import importlib.util
        spec = importlib.util.spec_from_file_location('vulndb', Path(__file__).resolve().parents[2] / 'vendor-vulndb.py')
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            db = root / 'db'
            (db / 'ID').mkdir(parents=True)
            unchanged = {'id': 'GO-2026-0001', 'modified': '2026-11-01T00:00:00Z', 'summary': 'kept'}
            stale = {'id': 'GO-2026-0002', 'modified': '2026-10-01T00:00:00Z', 'summary': 'old'}
            (db / 'ID/GO-2026-0001.json').write_text(json.dumps(unchanged))
            (db / 'ID/GO-2026-0002.json').write_text(json.dumps(stale))
            pin = root / 'pin.json'
            pin.write_text(json.dumps({'source': module.UPSTREAM, 'coverage': 'complete',
                                       'tree_sha256': module.tree_digest(db)}))

            fetched: list[str] = []
            responses = {
                'index/modules': [{'path': 'stdlib', 'vulns': [{'id': 'GO-2026-0001'}, {'id': 'GO-2026-0002'}]},
                                  {'path': 'toolchain', 'vulns': [{'id': 'GO-2026-0003'}]}],
                'index/db': {'modified': '2026-12-01T00:00:00Z'},
                'index/vulns': [
                    {'id': 'GO-2026-0001', 'modified': '2026-11-01T00:00:00Z'},
                    {'id': 'GO-2026-0002', 'modified': '2026-11-15T00:00:00Z'},
                    {'id': 'GO-2026-0003', 'modified': '2026-11-20T00:00:00Z'},
                ],
                'ID/GO-2026-0001': unchanged,
                'ID/GO-2026-0002': {'id': 'GO-2026-0002', 'modified': '2026-11-15T00:00:00Z', 'summary': 'updated'},
                'ID/GO-2026-0003': {'id': 'GO-2026-0003', 'modified': '2026-11-20T00:00:00Z', 'summary': 'new'},
            }

            def fake_fetch(endpoint: str) -> bytes:
                fetched.append(endpoint)
                return json.dumps(responses[endpoint]).encode()

            with patch.object(module, 'VENDOR', db), patch.object(module, 'PROVENANCE', pin), \
                 patch.object(module, 'fetch', side_effect=fake_fetch):
                self.assertEqual(module.refresh(), 0)
                self.assertEqual(module.check(), 0)

            self.assertNotIn('ID/GO-2026-0001', fetched)
            self.assertIn('ID/GO-2026-0002', fetched)
            self.assertIn('ID/GO-2026-0003', fetched)
            self.assertEqual(json.loads((db / 'ID/GO-2026-0002.json').read_text())['summary'], 'updated')
            self.assertEqual(json.loads((db / 'ID/GO-2026-0003.json').read_text())['summary'], 'new')

            kept = db / 'ID/GO-2026-0001.json'
            kept.write_text(json.dumps({**unchanged, 'summary': 'edited locally'}))
            fetched.clear()
            with patch.object(module, 'VENDOR', db), patch.object(module, 'PROVENANCE', pin), \
                 patch.object(module, 'fetch', side_effect=fake_fetch):
                self.assertEqual(module.refresh(), 0)
                self.assertEqual(module.check(), 0)

            self.assertIn('ID/GO-2026-0001', fetched)
            self.assertEqual(json.loads(kept.read_text()), unchanged)

            # Mismatched pin counts must fail check() even when tree_sha256 matches.
            pin_data = json.loads(pin.read_text())
            for bad_field, bad_val in (('entries', 999), ('covered_modules', 999)):
                with self.subTest(bad_field=bad_field):
                    pin.write_text(json.dumps({**pin_data, bad_field: bad_val}))
                    with patch.object(module, 'VENDOR', db), patch.object(module, 'PROVENANCE', pin):
                        self.assertEqual(module.check(), 1)
            pin.write_text(json.dumps(pin_data))

            # Mismatched fetched advisory id must raise and preserve existing snapshot and pin.
            bad_vulns = [
                {**entry, 'modified': '2026-12-01T00:00:00Z'} if entry['id'] == 'GO-2026-0003' else entry
                for entry in responses['index/vulns']
            ]
            bad_responses = {
                **responses,
                'index/vulns': bad_vulns,
                'ID/GO-2026-0003': {'id': 'GO-9999-9999', 'modified': '2026-12-01T00:00:00Z', 'summary': 'wrong'},
            }
            before_pin = pin.read_text()
            with patch.object(module, 'VENDOR', db), patch.object(module, 'PROVENANCE', pin), \
                 patch.object(module, 'fetch', side_effect=lambda ep: json.dumps(bad_responses[ep]).encode()):
                with self.assertRaises(ValueError):
                    module.refresh()
            self.assertEqual(pin.read_text(), before_pin)
            self.assertEqual(json.loads((db / 'ID/GO-2026-0003.json').read_text())['id'], 'GO-2026-0003')

    def test_vendor_vulndb_persistent_fetch_and_error_paths(self):
        import gzip
        import http.client
        import importlib.util
        import io
        import urllib.error
        import urllib.parse

        spec = importlib.util.spec_from_file_location('vulndb', Path(__file__).resolve().parents[2] / 'vendor-vulndb.py')
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)

        class FakeResponse:
            def __init__(self, status: int, body: bytes = b'', headers: dict[str, str] | None = None, reason: str = 'OK'):
                self.status = status
                self._body = body
                self.headers = headers or {}
                self.reason = reason

            def read(self) -> bytes:
                return self._body

            def getheader(self, name: str, default: str | None = None) -> str | None:
                return self.headers.get(name, default)

        class FakeConn:
            def __init__(self, script: list[object], fail_close: bool = False):
                self._script = script
                self._fail_close = fail_close
                self.requests: list[tuple[str, str]] = []
                self.closed = False

            def request(self, method: str, path: str, headers: dict[str, str] | None = None) -> None:
                self.requests.append((method, path))

            def getresponse(self) -> FakeResponse:
                item = self._script.pop(0)
                if isinstance(item, Exception):
                    raise item
                return item

            def close(self) -> None:
                self.closed = True
                if self._fail_close:
                    raise OSError('already closed')

        try:
            # Connection caching by origin, scheme dispatch, and unsupported scheme error.
            module._close_thread_connection()
            with patch.object(http.client, 'HTTPSConnection', side_effect=lambda *a, **k: FakeConn([], fail_close=True)) as https_ctor, \
                 patch.object(http.client, 'HTTPConnection', side_effect=lambda *a, **k: FakeConn([])) as http_ctor:
                c1 = module._get_connection(urllib.parse.urlsplit('https://vuln.go.dev/a'))
                c2 = module._get_connection(urllib.parse.urlsplit('https://vuln.go.dev/b'))
                self.assertIs(c1, c2)
                self.assertEqual(https_ctor.call_count, 1)
                c3 = module._get_connection(urllib.parse.urlsplit('http://example.test/c'))
                self.assertIsNot(c1, c3)
                self.assertTrue(c1.closed)
                self.assertEqual(http_ctor.call_count, 1)
                with self.assertRaises(ValueError):
                    module._get_connection(urllib.parse.urlsplit('ftp://example.test/d'))

            # transient() classification for HTTP and transport errors.
            self.assertTrue(module.transient(urllib.error.HTTPError('https://x', 429, 'rate', {}, None)))
            self.assertTrue(module.transient(urllib.error.HTTPError('https://x', 503, 'down', {}, None)))
            self.assertFalse(module.transient(urllib.error.HTTPError('https://x', 404, 'missing', {}, None)))
            self.assertTrue(module.transient(OSError('reset')))

            # fetch(): transient OSError + 503 retry, 200 gzip decode, 302 redirect, and non-transient 404 SystemExit.
            payload = gzip.compress(b'{"ok":true}')
            redirected_payload = gzip.compress(b'{"redirected":true}')
            script: list[object] = [
                OSError('connection reset'),
                FakeResponse(503, b'', reason='Service Unavailable'),
                FakeResponse(200, payload),
                FakeResponse(302, b'', headers={'Location': 'https://mirror.example/item.json.gz'}, reason='Found'),
                FakeResponse(404, b'', reason='Not Found'),
            ]
            created: list[FakeConn] = []

            def make_conn(*_args, **_kwargs) -> FakeConn:
                conn = FakeConn(script)
                created.append(conn)
                return conn

            module._close_thread_connection()
            with patch.object(http.client, 'HTTPSConnection', side_effect=make_conn), \
                 patch.object(module.time, 'sleep') as sleep_mock, \
                 patch.object(module.urllib.request, 'urlopen', return_value=io.BytesIO(redirected_payload)):
                self.assertEqual(module.fetch('index/db'), b'{"ok":true}')
                self.assertEqual(sleep_mock.call_count, 2)
                self.assertEqual(len(created), 3)
                self.assertEqual(module.fetch('index/redirect'), b'{"redirected":true}')
                self.assertEqual(len(created), 3)  # reused keep-alive connection
                with self.assertRaises(SystemExit):
                    module.fetch('index/missing')

            # cached_entry() empty modified and corrupt JSON handling.
            with tempfile.TemporaryDirectory() as directory:
                db = Path(directory)
                (db / 'ID').mkdir()
                (db / 'ID/GO-2026-BAD.json').write_text('{not-json', encoding='utf-8')
                with patch.object(module, 'VENDOR', db):
                    self.assertIsNone(module.cached_entry('GO-2026-BAD', ''))
                    self.assertIsNone(module.cached_entry('GO-2026-BAD', '2026-12-01T00:00:00Z'))
        finally:
            module._close_thread_connection()

    def test_vendor_vulndb_refresh_cleans_stale_backup_rolls_back_rename_and_unlinks_tmp_provenance(self):
        import importlib.util
        import os

        spec = importlib.util.spec_from_file_location('vulndb', Path(__file__).resolve().parents[2] / 'vendor-vulndb.py')
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)

        responses = {
            'index/modules': [{'path': 'stdlib', 'vulns': [{'id': 'GO-2026-0001'}]},
                              {'path': 'toolchain', 'vulns': []}],
            'index/db': {'modified': '2026-12-02T00:00:00Z'},
            'index/vulns': [{'id': 'GO-2026-0001', 'modified': '2026-12-02T00:00:00Z'}],
            'ID/GO-2026-0001': {'id': 'GO-2026-0001', 'modified': '2026-12-02T00:00:00Z', 'summary': 'fresh'},
        }

        def fake_fetch(endpoint: str) -> bytes:
            return json.dumps(responses[endpoint]).encode()

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            db = root / 'db'
            pin = root / 'pin.json'
            (db / 'ID').mkdir(parents=True)
            old_entry = {'id': 'GO-2026-0001', 'modified': '2026-11-01T00:00:00Z', 'summary': 'old'}
            (db / 'ID/GO-2026-0001.json').write_text(json.dumps(old_entry), encoding='utf-8')
            old_pin = {'source': module.UPSTREAM, 'coverage': 'complete', 'tree_sha256': module.tree_digest(db)}
            pin.write_text(json.dumps(old_pin), encoding='utf-8')

            # 1. Staging rename failure restores backup to VENDOR and removes staging directory.
            stale_backup = root / f'.vulndb-backup-{os.getpid()}'
            stale_backup.mkdir()
            (stale_backup / 'leftover').write_text('stale', encoding='utf-8')

            real_rename = Path.rename

            def fail_staging_rename(self_path: Path, target: Path) -> Path:
                if self_path.name.startswith('.vulndb-staging-') and target == db:
                    raise OSError('simulated staging rename failure')
                return real_rename(self_path, target)

            with patch.object(module, 'VENDOR', db), patch.object(module, 'PROVENANCE', pin), \
                 patch.object(module, 'fetch', side_effect=fake_fetch), \
                 patch.object(Path, 'rename', fail_staging_rename):
                with self.assertRaises(OSError):
                    module.refresh()

            self.assertEqual(json.loads((db / 'ID/GO-2026-0001.json').read_text())['summary'], 'old')
            self.assertFalse(stale_backup.exists())
            self.assertEqual(list(root.glob('.vulndb-staging-*')), [])

            # 2. Provenance replace failure unlinks temporary provenance file and preserves existing pin.
            with patch.object(module, 'VENDOR', db), patch.object(module, 'PROVENANCE', pin), \
                 patch.object(module, 'fetch', side_effect=fake_fetch), \
                 patch.object(module.os, 'replace', side_effect=OSError('simulated provenance replace failure')):
                with self.assertRaises(OSError):
                    module.refresh()

            self.assertEqual(json.loads(pin.read_text()), old_pin)
            self.assertEqual(list(root.glob(f'.{pin.name}.tmp-*')), [])

    def test_vendor_vulndb_restores_db_and_provenance_when_pin_replace_fails(self):
        import importlib.util

        spec = importlib.util.spec_from_file_location('vulndb', Path(__file__).resolve().parents[2] / 'vendor-vulndb.py')
        module = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(module)

        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            db = root / 'vulndb'
            pin = root / 'vulndb-provenance.json'

            before_entry = {'id': 'GO-2026-0001', 'modified': '2026-11-01T00:00:00Z', 'summary': 'before'}
            before_responses = {
                'index/modules': [
                    {'path': 'stdlib', 'vulns': [{'id': 'GO-2026-0001'}]},
                    {'path': 'toolchain', 'vulns': []},
                ],
                'index/db': {'modified': '2026-11-01T00:00:00Z'},
                'index/vulns': [{'id': 'GO-2026-0001', 'modified': '2026-11-01T00:00:00Z'}],
                'ID/GO-2026-0001': before_entry,
            }
            with patch.object(module, 'VENDOR', db), patch.object(module, 'PROVENANCE', pin), \
                 patch.object(module, 'fetch', side_effect=lambda ep: json.dumps(before_responses[ep]).encode()):
                self.assertEqual(module.refresh(), 0)
                self.assertEqual(module.check(), 0)

            original_pin = json.loads(pin.read_text(encoding='utf-8'))
            original_digest = module.tree_digest(db)

            after_entry = {'id': 'GO-2026-0001', 'modified': '2026-12-01T00:00:00Z', 'summary': 'after'}
            after_responses = {
                'index/modules': [
                    {'path': 'stdlib', 'vulns': [{'id': 'GO-2026-0001'}]},
                    {'path': 'toolchain', 'vulns': []},
                ],
                'index/db': {'modified': '2026-12-01T00:00:00Z'},
                'index/vulns': [{'id': 'GO-2026-0001', 'modified': '2026-12-01T00:00:00Z'}],
                'ID/GO-2026-0001': after_entry,
            }
            with patch.object(module, 'VENDOR', db), patch.object(module, 'PROVENANCE', pin), \
                 patch.object(module, 'fetch', side_effect=lambda ep: json.dumps(after_responses[ep]).encode()), \
                 patch.object(module.os, 'replace', side_effect=OSError('simulated pin replace failure')):
                with self.assertRaises(OSError):
                    module.refresh()
                self.assertEqual(json.loads(pin.read_text(encoding='utf-8')), original_pin)
                self.assertEqual(json.loads((db / 'ID/GO-2026-0001.json').read_text(encoding='utf-8'))['summary'], 'before')
                self.assertEqual(module.tree_digest(db), original_digest)
                self.assertEqual(module.check(), 0)
                leftovers = [p.name for p in root.iterdir() if p.name.startswith('.')]
                self.assertEqual(leftovers, [])

            # Positive control: refresh succeeds when replacing pin.json succeeds and cleans up backup.
            with patch.object(module, 'VENDOR', db), patch.object(module, 'PROVENANCE', pin), \
                 patch.object(module, 'fetch', side_effect=lambda ep: json.dumps(after_responses[ep]).encode()):
                self.assertEqual(module.refresh(), 0)
                self.assertEqual(module.check(), 0)
                self.assertEqual(json.loads((db / 'ID/GO-2026-0001.json').read_text(encoding='utf-8'))['summary'], 'after')
                self.assertEqual(json.loads(pin.read_text(encoding='utf-8'))['database_modified'], '2026-12-01T00:00:00Z')
                leftovers = [p.name for p in root.iterdir() if p.name.startswith('.')]
                self.assertEqual(leftovers, [])

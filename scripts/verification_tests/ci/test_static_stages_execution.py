"""Check the static job against every stage it takes from the fast matrix."""
import os
from pathlib import Path
import runpy
import shlex
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import yaml

from ci_policy import hosted_plan, static_stages
from verification_tests.ci.workflows import ROOT, taskfile, workflow


def expected(name):
    task = taskfile()[name]
    for command in task['cmds']:
        if isinstance(command, dict):
            yield from expected(command['task'])
        else:
            args = [part.replace('{{.SCRIPTS_DIR}}', str(ROOT / 'scripts'))
                    for part in shlex.split(command) if part != '{{.CLI_ARGS}}']
            yield ROOT / task.get('dir', '.'), args


class StaticStages(unittest.TestCase):
    def setUp(self):
        self.enterContext(patch.object(sys, 'path', list(sys.path)))
        self.enterContext(patch.object(static_stages.python_tools, 'provision', return_value=Path(yaml.__file__).parents[1]))

    def test_each_task_command_runs_once_and_every_failure_reaches_the_verdict(self):
        required = [call for stage in sorted(hosted_plan.STATIC_STAGES) for call in expected(stage)]
        self.assertTrue(required)
        for fail in [None, *range(len(required))]:
            calls = []

            def record(argv, *, cwd):
                shell, flags, script = argv
                self.assertEqual((shell, flags), ('bash', '-ec'))
                calls.append((cwd, shlex.split(script)))
                return subprocess.CompletedProcess(argv, int(len(calls) - 1 == fail))

            with self.subTest(fail=fail), patch.object(subprocess, 'run', record):
                with self.assertRaises(SystemExit) as result:
                    runpy.run_path(static_stages.__file__, run_name='__main__')
                self.assertEqual(result.exception.code, int(fail is not None))
                self.assertEqual(calls, required)

    def test_unhandled_task_features_cannot_silently_remove_an_obligation(self):
        cases = [{'cmds': [{'task': 'stage'}]}, {'cmds': []}, {'deps': ['another'], 'cmds': ['true']},
                 {'dir': '{{.DIR}}', 'cmds': ['true']}, {'cmds': [{'cmd': 'true', 'ignore_error': True}]},
                 {'cmds': ['tool {{.OTHER}}']}, {'cmds': ['{{.CLI_ARGS}}']}]
        for task in cases:
            data = {'vars': {'SCRIPTS_DIR': 'scripts'}, 'tasks': {'stage': task}}
            with self.subTest(task=task), patch.object(static_stages, 'STATIC_STAGES', {'stage'}), \
                    patch.object(yaml, 'safe_load', return_value=data), self.assertRaises(ValueError):
                static_stages.main()

    def test_static_job_propagates_the_task_verdict(self):
        job = workflow('ci').jobs['static']
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            policy = root / 'scripts/ci_policy'
            policy.mkdir(parents=True)
            shutil.copy(ROOT / 'scripts/ci_policy/static-checks.sh', policy)
            (root / 'scripts/release-preflight.sh').write_text('exit 0\n')
            (root / 'git').write_text('#!/bin/sh\nif [ "$1" = grep ]; then exit 1; fi\nexit 0\n')
            (root / 'gofmt').write_text('#!/bin/sh\nexit 0\n')
            (root / 'python3').write_text(
                '#!/bin/sh\nif [ "$1" = -m ] && [ "$2" = ci_policy.static_stages ]; then\n'
                '  echo called >> calls\n  exit "$VERDICT"\nfi\n')
            for command in ('git', 'gofmt', 'python3'):
                (root / command).chmod(0o755)
            step, = [step for step in job.steps if step.run]
            self.assertFalse(step.continues)
            for verdict in (0, 1):
                (root / 'calls').write_text('')
                env = {**os.environ, 'PATH': str(root) + os.pathsep + os.environ['PATH'], 'VERDICT': str(verdict)}
                result = subprocess.run(['bash', '-ec', step.run], cwd=root, env=env, text=True, capture_output=True)
                self.assertEqual(result.returncode, verdict, result.stderr)
                self.assertEqual((root / 'calls').read_text().splitlines(), ['called'])

    def test_static_checks_distinguishes_tool_failure_from_nothing_found(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            policy = root / 'scripts/ci_policy'
            policy.mkdir(parents=True)
            shutil.copy(ROOT / 'scripts/ci_policy/static-checks.sh', policy)
            (root / 'scripts/release-preflight.sh').write_text('exit 0\n')
            (root / 'python3').write_text(
                '#!/bin/sh\nif [ "$1" = -m ] && [ "$2" = ci_policy.static_stages ]; then\n'
                '  echo called >> calls\nfi\nexit 0\n')
            (root / 'python3').chmod(0o755)
            cases = [
                ('ls-files-error', '#!/bin/sh\nif [ "$1" = ls-files ]; then exit 2; fi\nif [ "$1" = grep ]; then exit 1; fi\nexit 0\n', '#!/bin/sh\nexit 0\n'),
                ('gofmt-error', '#!/bin/sh\nif [ "$1" = ls-files ]; then echo lycaon/a.go; exit 0; fi\nif [ "$1" = grep ]; then exit 1; fi\nexit 0\n', '#!/bin/sh\nexit 2\n'),
                ('gofmt-error-with-unformatted', '#!/bin/sh\nif [ "$1" = ls-files ]; then echo lycaon/a.go; exit 0; fi\nif [ "$1" = grep ]; then exit 1; fi\nexit 0\n', '#!/bin/sh\necho lycaon/other.go\nexit 2\n'),
                ('grep-error', '#!/bin/sh\nif [ "$1" = grep ]; then exit 2; fi\nexit 0\n', '#!/bin/sh\nexit 0\n'),
            ]
            for name, git_script, gofmt_script in cases:
                with self.subTest(case=name):
                    (root / 'calls').write_text('')
                    (root / 'git').write_text(git_script)
                    (root / 'gofmt').write_text(gofmt_script)
                    (root / 'git').chmod(0o755)
                    (root / 'gofmt').chmod(0o755)
                    env = {**os.environ, 'PATH': str(root) + os.pathsep + os.environ['PATH']}
                    result = subprocess.run(['bash', 'scripts/ci_policy/static-checks.sh'], cwd=root, env=env, text=True, capture_output=True)
                    self.assertNotEqual(result.returncode, 0, f'{name} should fail')
                    self.assertEqual((root / 'calls').read_text().splitlines(), ['called'])
                    if name == 'gofmt-error-with-unformatted':
                        self.assertIn('lycaon/other.go', result.stderr)
                        self.assertIn('gofmt failed', result.stderr)

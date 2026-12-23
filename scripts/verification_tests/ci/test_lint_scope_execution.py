import os
import unittest
from unittest.mock import patch

from ci_policy import lint_scope
from verification_lifecycle.go_flags import cgo_analysis_cflags


class LintScopeTests(unittest.TestCase):
    @patch.dict(os.environ, PW_TEST_WORKERS="6")
    def test_explicit_scope_reaches_analysis_without_appending_the_whole_module(self):
        commands = lint_scope.commands('full', '/tool/golangci-lint',
                                       ['--scope', './internal/launchguard', '--show-stats'])
        self.assertEqual(commands, [['/tool/golangci-lint', 'run', '--concurrency=2', '--show-stats', './internal/launchguard']])

    def test_analysis_uses_the_grant_without_widening_go_list(self):
        for workers, width in [(1, 1), (5, 1), (6, 2), (7, 5), (8, 7), (12, 12)]:
            env = dict(PW_TEST_WORKERS=str(workers), GOFLAGS=f'-p={workers}', GOMAXPROCS='1')
            with self.subTest(workers=workers), patch.dict(os.environ, env), \
                    patch.object(lint_scope.subprocess, 'call', return_value=0) as run:
                self.assertEqual(lint_scope.main(['full', 'lint', '--verbose']), 0)
                run.assert_called_once()
                args, kwargs = run.call_args
                self.assertEqual(args, (['lint', 'run', f'--concurrency={width}', '--verbose', './...'],))
                self.assertEqual(kwargs['cwd'], lint_scope.ROOT / 'lycaon')
                self.assertEqual(kwargs['env']['CGO_CFLAGS'], cgo_analysis_cflags(os.environ, lint_scope.ROOT / 'lycaon'))
                self.assertEqual({key: os.environ[key] for key in env}, env)

    @patch.dict(os.environ, PW_TEST_WORKERS='6')
    def test_explicit_concurrency_can_narrow_analysis(self):
        for flags, width in [(['-j', '1'], 1), (['--concurrency=4'], 2), (['-j3'], 2), (['-j0'], 2)]:
            with self.subTest(flags=flags):
                self.assertEqual(lint_scope.commands('full', 'lint', flags),
                                 [['lint', 'run', f'--concurrency={width}', './...']])
        with self.assertRaises(ValueError):
            lint_scope.commands('full', 'lint', ['-j', '-1'])

    def test_default_and_fast_modes_keep_their_original_obligations(self):
        commands = lint_scope.commands('fast', 'golangci-lint', ['--show-stats'])
        self.assertEqual(commands, [
            ['golangci-lint', 'run', '--enable-only', 'govet', '--show-stats', './...'],
            ['golangci-lint', 'run', '--fast-only', '--show-stats', './...'],
        ])
        for scope in ('../outside', './internal/no_such_package'):
            with self.assertRaises(ValueError):
                lint_scope.commands('full', 'golangci-lint', ['--scope', scope])

    def test_first_failure_stops_later_checks_and_preserves_the_exit_code(self):
        with patch.object(lint_scope.subprocess, 'call', side_effect=[0, 1]) as run:
            self.assertEqual(lint_scope.main(['fast', 'golangci-lint', '--scope', './internal/launchguard']), 1)
            self.assertEqual(run.call_count, 2)

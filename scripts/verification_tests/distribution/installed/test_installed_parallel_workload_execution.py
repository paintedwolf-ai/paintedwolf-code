"""Parallel index, search and scan run against a real HTTP engine and are judged against declared ceilings."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import tempfile
import threading
import unittest
from unittest.mock import MagicMock, patch

from linux_release.installed_cases import parallel_workload, performance
from linux_release.installed_cases.records import CaseUnavailable

CEILINGS = {'index_ready_ms': 2000.0, 'search_request_ms': 100.0, 'scan_complete_ms': 30000.0}
FILES = parallel_workload.DIRECTORIES * parallel_workload.FILES_PER_DIRECTORY


class Engine(BaseHTTPRequestHandler):
    index_polls_before_ready = 2
    security_polls_before_done = 2
    state: dict

    def log_message(self, *args):
        pass

    def reply(self, code, body):
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_POST(self):
        payload = json.loads(self.rfile.read(int(self.headers['Content-Length'])))
        self.state['auth'].add(self.headers['Authorization'])
        if self.path == '/v1/projects':
            self.state['roots'] = payload['roots']
            return self.reply(201, {'id': 'p1'})
        if self.path == '/v1/projects/p1/scans' and payload == {'kind': 'full'}:
            return self.reply(202, {'passes': [{'assessment_id': 'a1'}]})
        self.reply(404, {})

    def do_GET(self):
        polls = self.state.setdefault(self.path.split('?')[0], 0)
        self.state[self.path.split('?')[0]] = polls + 1
        if self.path == '/v1/projects/p1/source/index':
            if polls < self.index_polls_before_ready:
                return self.reply(202, {'state': 'warming', 'refreshing': False, 'file_count': 0, 'retry_after_ms': 1})
            return self.reply(200, {'state': 'ready', 'refreshing': False, 'file_count': FILES})
        if self.path.startswith('/v1/projects/p1/source/search?'):
            return self.reply(200, {'matches': [{'path': parallel_workload.SEARCH_QUERY}]})
        if self.path == '/v1/projects/p1/security':
            if polls < self.security_polls_before_done:
                return self.reply(200, {'running': {'assessment_id': 'a1'}})
            return self.reply(200, {'last_full': {'assessment_id': 'a1', 'completed_at': '2026-12-07T00:00:00Z',
                                                  'coverage_status': 'complete',
                                                  'members': [{'scanner_id': 'lycaon-sast', 'scan': {'status': 'completed'}}]}})
        self.reply(404, {})


class ParallelWorkloadTests(unittest.TestCase):
    def serve(self, **overrides):
        handler = type('Handler', (Engine,), {'state': {'auth': set()}, **overrides})
        server = ThreadingHTTPServer(('127.0.0.1', 0), handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return parallel_workload.API(f'http://127.0.0.1:{server.server_port}', 'token'), handler.state

    def run_workload(self, api):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        with patch.object(parallel_workload, 'SEARCH_INTERVAL', 0.0), \
                patch.object(parallel_workload, 'SEARCHES_AFTER_INDEX', 3):
            return parallel_workload.run(api, Path(directory.name) / 'fixture'), Path(directory.name) / 'fixture'

    def test_index_search_and_scan_complete_concurrently_on_one_project(self):
        api, state = self.serve()
        result, fixture = self.run_workload(api)
        self.assertEqual(result['errors'], [])
        self.assertEqual(result['index_file_count'], FILES)
        self.assertEqual(len(list(fixture.rglob('*.py'))), FILES)
        self.assertEqual(state['roots'], [{'path': str(fixture)}])
        self.assertEqual(state['auth'], {'Bearer token'})
        self.assertEqual(state['/v1/projects/p1/source/index'], 3)
        self.assertEqual(result['scan_coverage_status'], 'complete')
        self.assertEqual(result['scan_members'], [{'scanner_id': 'lycaon-sast', 'status': 'completed'}])
        self.assertGreaterEqual(result['search_request_ms']['samples'], 3)
        self.assertIn('search_first_match_ms', result)
        for key in ('index_ready_ms', 'scan_complete_ms', 'elapsed_ms'):
            self.assertIn(key, result)

    def test_unfinished_phases_are_errors_at_the_deadline(self):
        api, _ = self.serve(index_polls_before_ready=10 ** 9, security_polls_before_done=10 ** 9)
        with patch.object(parallel_workload, 'DEADLINE_SECONDS', 0.3):
            result, _ = self.run_workload(api)
        self.assertIn({'index': 'deadline'}, result['errors'])
        self.assertIn({'scan': 'deadline'}, result['errors'])
        self.assertNotIn('index_ready_ms', result)
        self.assertNotIn('scan_complete_ms', result)


def measured(index=500.0, search=20.0, scan=20000.0, coverage='complete', errors=()):
    return {'index_ready_ms': index, 'search_request_ms': {'maximum': search}, 'scan_complete_ms': scan,
            'scan_coverage_status': coverage, 'errors': list(errors)}


class InstalledParallelSampleTests(unittest.TestCase):
    def measure(self, result, healthy=True):
        process = MagicMock()
        process.poll.return_value = None if healthy else 1
        with patch.object(performance, 'unchanged', return_value=Path('/opt/paintedwolf/bin/pw')) as engine, \
                patch.object(performance, 'parallel_limits', return_value=CEILINGS), \
                patch.object(performance.subprocess, 'Popen', return_value=process) as popen, \
                patch.object(parallel_workload.API, 'call', return_value=(200 if healthy else 503, {}, 1.0)), \
                patch.object(parallel_workload, 'ENGINE_SETTLE_SECONDS', 0), \
                patch.object(parallel_workload, 'run', return_value=result) as run:
            facts = performance.parallel_samples({'install_root': '/opt/paintedwolf'})
        return facts, engine, popen, process, run

    def test_installed_engine_runs_standalone_in_a_scratch_home_and_is_stopped(self):
        facts, engine, popen, process, run = self.measure(measured())
        engine.assert_called_once_with({'install_root': '/opt/paintedwolf'}, 'pw')
        argv, environment = popen.call_args.args[0], popen.call_args.kwargs['env']
        self.assertEqual(argv, ['/opt/paintedwolf/bin/pw', 'serve'])
        self.assertTrue(environment['HOME'].startswith(tempfile.gettempdir()))
        self.assertEqual(run.call_args.args[0].token, environment['LYCAON_API_TOKEN'])
        self.assertEqual(run.call_args.args[0].origin, 'http://' + environment['LYCAON_ADDR'])
        process.terminate.assert_called_once_with()
        self.assertEqual(facts['failures'], [])
        self.assertEqual(facts['parallel_limits'], CEILINGS)

    def test_every_metric_beyond_its_ceiling_or_missing_is_a_failure(self):
        facts, *_ = self.measure(measured(index=2500.0, search=None, scan=31000.0))
        self.assertEqual([(item['metric'], item['measured']) for item in facts['failures']],
                         [('parallel.index_ready_ms', 2500.0), ('parallel.search_request_ms', None),
                          ('parallel.scan_complete_ms', 31000.0)])

    def test_errors_or_partial_scan_coverage_fail(self):
        for result in (measured(errors=[{'scan': 'deadline'}]), measured(coverage='partial')):
            with self.subTest(result=result):
                facts, *_ = self.measure(result)
                self.assertEqual([item['metric'] for item in facts['failures']], ['parallel.completion'])

    def test_an_engine_that_never_becomes_healthy_is_unavailable_and_stopped(self):
        with self.assertRaises(CaseUnavailable):
            self.measure(measured(), healthy=False)

    def test_workflow_case_carries_parallel_failures_and_drops_the_requirement(self):
        gui = {'failures': [{'metric': 'prompt_settle_ms'}],
               'remaining_requirements': ['parallel-index-search-scan', 'bialy-latency']}
        parallel = {'failures': [{'metric': 'parallel.scan_complete_ms'}]}
        with patch.object(performance, 'workflow_samples_gui', return_value=(gui, {'s': b''})), \
                patch.object(performance, 'parallel_samples', return_value=parallel):
            facts, streams = performance.workflow_and_parallel_samples({})
        self.assertEqual(streams, {'s': b''})
        self.assertEqual(facts['parallel_index_search_scan'], parallel)
        self.assertEqual([item['metric'] for item in facts['failures']], ['prompt_settle_ms', 'parallel.scan_complete_ms'])
        self.assertEqual(facts['remaining_requirements'], ['bialy-latency'])


if __name__ == '__main__':
    unittest.main()

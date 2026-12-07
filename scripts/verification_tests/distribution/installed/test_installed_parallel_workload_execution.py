"""The shared parallel workload indexes, searches and scans one project concurrently against an engine API."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import tempfile
import threading
import unittest
from unittest.mock import patch

from linux_release.installed_cases import parallel_workload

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


if __name__ == '__main__':
    unittest.main()

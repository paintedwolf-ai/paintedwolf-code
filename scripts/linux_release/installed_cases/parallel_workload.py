"""Parallel source indexing, path search and a full code scan against one standalone engine.

Stdlib only, so the identical workload also runs against the signed macOS reference engine:
    python3 parallel_workload.py --origin http://127.0.0.1:PORT --token-file PATH --fixture DIR --output FILE
"""
from __future__ import annotations

import argparse
import hashlib
import json
import math
from pathlib import Path
import statistics
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

DIRECTORIES = 40
FILES_PER_DIRECTORY = 50
SEARCH_QUERY = 'module_17/file_23.py'
SEARCH_INTERVAL = 0.25
SEARCHES_AFTER_INDEX = 20
DEADLINE_SECONDS = 600
ENGINE_SETTLE_SECONDS = 10


def write_fixture(root: Path) -> str:
    digest = hashlib.sha256()
    for d in range(DIRECTORIES):
        folder = root / f'module_{d}'
        folder.mkdir(parents=True)
        for f in range(FILES_PER_DIRECTORY):
            body = ''.join(
                f'def function_{d}_{f}_{n}(value):\n    total = value * {n}\n    return eval(str(total))\n\n'
                for n in range(12))
            (folder / f'file_{f}.py').write_text(body)
            digest.update(body.encode())
    return digest.hexdigest()


class API:
    def __init__(self, origin: str, token: str):
        self.origin, self.token = origin, token
        self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    def call(self, method: str, path: str, payload=None) -> tuple[int, object, float]:
        data = None if payload is None else json.dumps(payload).encode()
        request = urllib.request.Request(self.origin + path, data=data, method=method, headers={
            'Authorization': 'Bearer ' + self.token, 'Content-Type': 'application/json'})
        started = time.monotonic()
        try:
            response = self.opener.open(request, timeout=30)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            body = json.loads(response.read() or b'null')
        return response.code, body, (time.monotonic() - started) * 1000


def distribution(values: list[float]) -> dict:
    ordered = sorted(values)
    result = {'samples': len(ordered), 'p50': statistics.median(ordered), 'maximum': ordered[-1]}
    if len(ordered) >= 20:
        result['p95'] = ordered[math.ceil(len(ordered) * 0.95) - 1]
    return result


def run(api: API, fixture: Path) -> dict:
    """Index, search and scan one fresh project concurrently; every phase is bounded by the deadline."""
    result = {'workload': {'directories': DIRECTORIES, 'files': DIRECTORIES * FILES_PER_DIRECTORY,
                           'fixture_sha256': write_fixture(fixture), 'search_query': SEARCH_QUERY},
              'errors': []}
    status, project, _ = api.call('POST', '/v1/projects', {'name': 'parallel-workload', 'roots': [{'path': str(fixture)}]})
    if status != 201:
        result['errors'].append({'project': status, 'body': project})
        return result
    pid = project['id']
    started = time.monotonic()
    index_done = threading.Event()

    def index():
        while time.monotonic() - started < DEADLINE_SECONDS:
            code, body, _ = api.call('GET', f'/v1/projects/{pid}/source/index')
            if code == 200 and body['state'] == 'ready' and not body['refreshing'] \
                    and body['file_count'] >= DIRECTORIES * FILES_PER_DIRECTORY:
                result['index_ready_ms'] = (time.monotonic() - started) * 1000
                result['index_file_count'] = body['file_count']
                break
            if code not in (200, 202):
                result['errors'].append({'index': code, 'body': body})
                break
            time.sleep(max(0.1, ((body or {}).get('retry_after_ms') or 100) / 1000))
        else:
            result['errors'].append({'index': 'deadline'})
        index_done.set()

    def search():
        latencies, after = [], 0
        query = urllib.parse.urlencode({'q': SEARCH_QUERY, 'limit': 10})
        while time.monotonic() - started < DEADLINE_SECONDS and after < SEARCHES_AFTER_INDEX:
            code, body, ms = api.call('GET', f'/v1/projects/{pid}/source/search?{query}')
            if code not in (200, 202):
                result['errors'].append({'search': code, 'body': body})
                break
            latencies.append(ms)
            if code == 200 and body.get('matches') and 'search_first_match_ms' not in result:
                result['search_first_match_ms'] = (time.monotonic() - started) * 1000
            if index_done.is_set():
                after += 1
            time.sleep(SEARCH_INTERVAL)
        if latencies:
            result['search_request_ms'] = distribution(latencies)

    def scan():
        code, body, _ = api.call('POST', f'/v1/projects/{pid}/scans', {'kind': 'full'})
        assessment = (((body or {}).get('passes') or [{}])[0]).get('assessment_id')
        if code != 202 or not assessment:
            result['errors'].append({'scan_start': code, 'body': body})
            return
        while time.monotonic() - started < DEADLINE_SECONDS:
            code, view, _ = api.call('GET', f'/v1/projects/{pid}/security')
            last = (view or {}).get('last_full') or {}
            if code == 200 and not view.get('running') and last.get('assessment_id') == assessment \
                    and last.get('completed_at'):
                result['scan_complete_ms'] = (time.monotonic() - started) * 1000
                result['scan_coverage_status'] = last.get('coverage_status')
                result['scan_members'] = [{'scanner_id': m.get('scanner_id'), 'status': (m.get('scan') or {}).get('status')}
                                          for m in last.get('members', [])]
                return
            time.sleep(0.25)
        result['errors'].append({'scan': 'deadline'})

    threads = [threading.Thread(target=target) for target in (index, search, scan)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    result['elapsed_ms'] = (time.monotonic() - started) * 1000
    return result


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--origin', required=True)
    parser.add_argument('--token-file', required=True, type=Path)
    parser.add_argument('--fixture', required=True, type=Path)
    parser.add_argument('--output', required=True, type=Path)
    args = parser.parse_args()
    result = run(API(args.origin, args.token_file.read_text().strip()), args.fixture.resolve())
    args.output.write_text(json.dumps(result, indent=1, sort_keys=True))
    print(json.dumps(result, sort_keys=True))


if __name__ == '__main__':
    main()

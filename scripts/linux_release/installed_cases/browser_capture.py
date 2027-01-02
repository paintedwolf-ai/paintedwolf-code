"""Observe installed browser capture and downloads that persist only into a chosen destination."""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import stat
import struct
import tempfile
import time
import uuid
import zlib

from .app import InstalledApp
from .desktop_ui import interactive_window
from .documents import VisualProvider
from .profile_observer import fixture_call_ids
from .records import CaseFailed, CaseUnavailable
from .ui_adapter import GuiToolTurn

MARKER = 'Qualification attachment requested'
WIDTH, HEIGHT = 480, 320
# This small CSS viewport is below the browser's raster budget at its 2x scale cap.
RASTER_SIZE = (2 * WIDTH, 2 * HEIGHT)
PAGE = """<!doctype html><meta charset="utf-8">
<title>Installed browser attachment fixture</title>
<a id="download" download="qualification-attachment.txt" href="fixture.txt">Download fixture</a>
<p id="status">Ready</p>
<script>
document.querySelector('#download').addEventListener('click', event => {
  if (event.isTrusted) document.querySelector('#status').textContent = 'Qualification attachment requested';
});
</script>
"""


def _capture_rows(results: list[dict]) -> list[dict]:
    rows = [row for row in results if row.get('tool') == 'capture_page']
    if len(rows) != 2 or any(row.get('outcome') != 'completed' for row in rows):
        raise CaseFailed('installed desktop did not complete both capture tool calls')
    parsed = []
    for row in rows:
        content = row.get('content')
        try:
            if isinstance(content, str) and content.startswith('[page#') and '\n' in content:
                content = content.split('\n', 1)[1]
            result = json.loads(content)
        except (TypeError, ValueError):
            raise CaseFailed('installed browser capture omitted its structured result') from None
        if (not isinstance(result, dict) or result.get('capture') != 'screenshot'
                or result.get('mime') != 'image/png'
                or result.get('width') != WIDTH or result.get('height') != HEIGHT
                or not isinstance(result.get('snapshot'), dict)
                or MARKER not in json.dumps(result['snapshot'])):
            raise CaseFailed('installed browser capture did not show the requested attachment action')
        parsed.append((row['tool_call_id'], result))
    return parsed


def capture_summary(results: list[dict]) -> list[dict]:
    """Bounded facts about each capture result, retained when the case refuses them."""
    summary = []
    for row in results:
        if not isinstance(row, dict) or row.get('tool') != 'capture_page':
            continue
        content = row.get('content')
        fact = {'tool_call_id': row.get('tool_call_id'), 'outcome': row.get('outcome'),
                'content_bytes': len(content) if isinstance(content, str) else None}
        try:
            text = content.split('\n', 1)[1] if content.startswith('[page#') and '\n' in content else content
            result = json.loads(text)
            fact['keys'] = sorted(result)[:24] if isinstance(result, dict) else type(result).__name__
            downloads = result.get('downloads') if isinstance(result, dict) else None
            fact['downloads'] = [{k: d.get(k) for k in ('state', 'suggested_filename', 'bytes', 'sha256', 'path')}
                                 for d in downloads[:4] if isinstance(d, dict)] if isinstance(downloads, list) else downloads
        except (AttributeError, TypeError, ValueError) as error:
            fact['parse_error'] = type(error).__name__
        summary.append(fact)
    return summary


def capture_result(
    results: list[dict],
    destination: Path,
    digest: str,
    size: int,
    *,
    without_destination_ids: set[str] | None = None,
    chosen_destination_ids: set[str] | None = None,
) -> dict:
    """Split the two drives: one without a destination, one into the user-chosen folder."""
    denied, chosen = [], []
    for call_id, result in _capture_rows(results):
        downloads = result.get('downloads') or []
        if not isinstance(downloads, list):
            raise CaseFailed('installed browser capture returned malformed downloads')
        completed = [d for d in downloads if isinstance(d, dict) and d.get('state') == 'completed']
        (chosen if completed else denied).append((call_id, downloads, completed))
    if len(denied) != 1 or len(chosen) != 1:
        raise CaseFailed('installed browser did not separate the denied and chosen-destination downloads')
    denied_id, denied_downloads, _ = denied[0]
    chosen_id, chosen_downloads, completed = chosen[0]
    if without_destination_ids is not None and denied_id not in without_destination_ids:
        raise CaseFailed('installed browser denied download did not match the call without a destination')
    if chosen_destination_ids is not None and chosen_id not in chosen_destination_ids:
        raise CaseFailed('installed browser completed download did not match the chosen-destination call')
    if any(d.get('path') for d in denied_downloads if isinstance(d, dict)):
        raise CaseFailed('installed browser reported a saved file without a chosen destination')
    if [d.get('state') for d in denied_downloads if isinstance(d, dict)] != ['denied']:
        raise CaseFailed('installed browser did not report the attachment denied without a destination')
    if len(completed) != 1:
        raise CaseFailed('installed browser saved an unexpected number of attachments')
    record = completed[0]
    path = Path(str(record.get('path', ''))).resolve()
    if path.parent != destination.resolve():
        raise CaseFailed('installed browser saved the attachment outside the chosen destination')
    if record.get('sha256') != digest or record.get('bytes') != size:
        raise CaseFailed('installed browser reported different attachment bytes')
    try:
        data = path.read_bytes()
    except OSError:
        raise CaseFailed('installed browser attachment is missing at its reported path') from None
    observed = hashlib.sha256(data).hexdigest()
    if observed != digest or len(data) != size:
        raise CaseFailed('installed browser attachment bytes differ from the served payload')
    return {
        'trusted_attachment_action': True, 'mode': 'screenshot', 'width': WIDTH, 'height': HEIGHT,
        'without_destination': {'tool_call_id': denied_id,
                                'download_states': [d.get('state') for d in denied_downloads if isinstance(d, dict)]},
        'chosen_destination': {'tool_call_id': chosen_id, 'path': str(path), 'bytes': len(data),
                               'sha256': observed, 'reported_sha256': record['sha256'],
                               'suggested_filename': record.get('suggested_filename')},
    }


SCAN_SKIP = ('/proc', '/sys', '/dev', '/run')


def stray_copies(roots, digest: str, size: int, since: float, allowed) -> list[str]:
    """Find files written during the case whose bytes equal the attachment, outside allowed paths."""
    allowed = {Path(p).resolve() for p in allowed}
    found = []
    for root in roots:
        for top, dirs, files in os.walk(root, followlinks=False):
            if top.startswith(SCAN_SKIP):
                dirs[:] = []
                continue
            for name in files:
                path = Path(top, name)
                try:
                    info = path.lstat()
                    if not stat.S_ISREG(info.st_mode) or info.st_size != size or info.st_mtime < since:
                        continue
                    if path.resolve() in allowed:
                        continue
                    if hashlib.sha256(path.read_bytes()).hexdigest() == digest:
                        found.append(str(path))
                except OSError:
                    continue
    return sorted(set(found))


def scan_roots(project: Path) -> list[str]:
    """Writable places a browser could leave an attachment the user did not choose."""
    return list(dict.fromkeys([str(Path.home()), tempfile.gettempdir(), '/tmp', '/var/tmp', str(project)]))


PNG_SIGNATURE = b'\x89PNG\r\n\x1a\n'
_PNG_CHANNELS_BY_COLOR_TYPE = {
    0: (1, {1, 2, 4, 8, 16}),
    2: (3, {8, 16}),
    3: (1, {1, 2, 4, 8}),
    4: (2, {8, 16}),
    6: (4, {8, 16}),
}
_ADAM7_PASSES = (
    (0, 0, 8, 8),
    (4, 0, 8, 8),
    (0, 4, 4, 8),
    (2, 0, 4, 4),
    (0, 2, 2, 4),
    (1, 0, 2, 2),
    (0, 1, 1, 2),
)


def _expected_png_raw_length(width: int, height: int, bit_depth: int, color_type: int, interlace: int) -> int | None:
    spec = _PNG_CHANNELS_BY_COLOR_TYPE.get(color_type)
    if spec is None or bit_depth not in spec[1] or width <= 0 or height <= 0:
        return None
    channels = spec[0]
    if interlace == 0:
        row_bytes = (width * channels * bit_depth + 7) // 8
        return height * (1 + row_bytes)
    if interlace == 1:
        total = 0
        for x0, y0, dx, dy in _ADAM7_PASSES:
            pw = (width - x0 + dx - 1) // dx if width > x0 else 0
            ph = (height - y0 + dy - 1) // dy if height > y0 else 0
            if pw > 0 and ph > 0:
                total += ph * (1 + (pw * channels * bit_depth + 7) // 8)
        return total
    return None


def _valid_png_raster(image: bytes, expected_size: tuple[int, int]) -> bool:
    if len(image) < 33 or not image.startswith(PNG_SIGNATURE):
        return False
    offset = len(PNG_SIGNATURE)
    ihdr: tuple[int, int, int, int, int, int, int] | None = None
    idat_chunks: list[bytes] = []
    saw_iend = False
    while offset + 12 <= len(image):
        length = struct.unpack('!I', image[offset:offset + 4])[0]
        chunk_type = image[offset + 4:offset + 8]
        data_start = offset + 8
        data_end = data_start + length
        crc_end = data_end + 4
        if crc_end > len(image):
            return False
        payload = image[data_start:data_end]
        if chunk_type == b'IHDR':
            if length != 13 or ihdr is not None:
                return False
            ihdr = struct.unpack('!IIBBBBB', payload)
        elif chunk_type == b'IDAT':
            idat_chunks.append(payload)
        elif chunk_type == b'IEND':
            if length != 0:
                return False
            saw_iend = True
            break
        offset = crc_end
    if ihdr is None or not saw_iend or not idat_chunks:
        return False
    width, height, bit_depth, color_type, compression, filter_method, interlace = ihdr
    if (width, height) != expected_size or compression != 0 or filter_method != 0:
        return False
    expected_raw_len = _expected_png_raw_length(width, height, bit_depth, color_type, interlace)
    if expected_raw_len is None:
        return False
    try:
        raw_pixels = zlib.decompress(b''.join(idat_chunks))
    except zlib.error:
        return False
    return len(raw_pixels) == expected_raw_len


def observed_raster(provider, turn, timeout: float = 10) -> dict:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        turn.app.require_running()
        for image in tuple(provider.images):
            if _valid_png_raster(image, RASTER_SIZE):
                return {'sha256': hashlib.sha256(image).hexdigest(), 'bytes': len(image),
                        'width': RASTER_SIZE[0], 'height': RASTER_SIZE[1]}
        time.sleep(0.05)
    raise CaseFailed('installed browser capture did not deliver the expected PNG raster')


def capture_and_download(binding: dict) -> tuple[str, dict, dict]:
    if not binding:
        raise CaseUnavailable('installed browser capture requires a selected package binding')
    with tempfile.TemporaryDirectory(prefix='paintedwolf-browser-capture-') as scratch:
        project = Path(scratch).resolve()
        destination = project / 'chosen-downloads'
        destination.mkdir()
        payload = f'Installed browser attachment payload {uuid.uuid4().hex}.\n'.encode()
        digest, size = hashlib.sha256(payload).hexdigest(), len(payload)
        (project / 'index.html').write_text(PAGE, encoding='utf-8')
        (project / 'fixture.txt').write_bytes(payload)
        base = {'project_dir': '.', 'path': 'index.html', 'capture': 'screenshot',
                'viewport': {'width': WIDTH, 'height': HEIGHT},
                'actions': [{'type': 'click', 'selector': '#download'}]}
        calls = [{'name': 'capture_page', 'arguments': dict(base)},
                 {'name': 'capture_page', 'arguments': {**base, 'download_dir': destination.name}}]
        started = time.time() - 1
        with VisualProvider.gui(calls) as provider:
            with InstalledApp(binding) as app:
                facts = {'interactive_window': interactive_window(app),
                         'payload': {'sha256': digest, 'bytes': size}}
                with GuiToolTurn(app, provider, project, vision=True) as turn:
                    turn.submit()
                    results = []
                    try:
                        results = turn.wait(include_result=True)
                        without_ids = fixture_call_ids(app, turn.session_id, 'capture_page', calls[0]['arguments'])
                        chosen_ids = fixture_call_ids(app, turn.session_id, 'capture_page', calls[1]['arguments'])
                        facts['capture'] = capture_result(
                            results, destination, digest, size,
                            without_destination_ids=without_ids,
                            chosen_destination_ids=chosen_ids,
                        )
                        facts['raster'] = observed_raster(provider, turn)
                    except CaseFailed as error:
                        error.observations = {**facts, 'turn': turn.observations, 'failure': str(error)[:512],
                                              'captures': capture_summary(results),
                                              'destination_entries': sorted(p.name for p in destination.iterdir())[:16]}
                        raise
                    except (ValueError, TypeError, KeyError) as error:
                        error.observations = {**facts, 'turn': turn.observations,
                                              'contract_error': f'{type(error).__name__}: {error}'[:512],
                                              'provider_errors': [str(e)[:256] for e in list(provider.errors)[:4]]}
                        raise
                    facts['turn'] = turn.observations
                facts['app'] = app.observations
            roots = scan_roots(project)
            allowed = [project / 'fixture.txt', facts['capture']['chosen_destination']['path']]
            strays = stray_copies(roots, digest, size, started, allowed)
            facts['outside_destination'] = {'roots': roots, 'copies': strays}
            if strays:
                error = CaseFailed('installed browser wrote the attachment outside the chosen destination')
                error.observations = facts
                raise error
            facts['destination_entries'] = sorted(p.name for p in destination.iterdir())
            if facts['destination_entries'] != [Path(allowed[1]).name]:
                error = CaseFailed('chosen destination holds unexpected files')
                error.observations = facts
                raise error
            return 'passed', facts, app.streams()

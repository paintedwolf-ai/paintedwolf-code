"""Observe a real installed browser capture and its bounded download attempt."""
from __future__ import annotations

import hashlib
import json
from pathlib import Path
import struct
import tempfile
import time

from .app import InstalledApp
from .desktop_ui import interactive_window
from .documents import VisualProvider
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


def capture_result(results: list[dict]) -> dict:
    rows = [row for row in results if row.get('tool') == 'capture_page']
    if len(rows) != 1 or rows[0].get('outcome') != 'completed':
        raise CaseFailed('installed desktop did not complete its unique capture tool call')
    content = rows[0].get('content')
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
    return {'tool_call_id': rows[0]['tool_call_id'], 'mode': 'screenshot',
            'trusted_attachment_action': True, 'width': WIDTH, 'height': HEIGHT}


def observed_raster(provider, turn, timeout: float = 10) -> dict:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        turn.app.require_running()
        for image in tuple(provider.images):
            if len(image) >= 33 and image[12:16] == b'IHDR' and struct.unpack('!II', image[16:24]) == RASTER_SIZE:
                return {'sha256': hashlib.sha256(image).hexdigest(), 'bytes': len(image),
                        'width': RASTER_SIZE[0], 'height': RASTER_SIZE[1]}
        time.sleep(0.05)
    raise CaseFailed('installed browser capture did not deliver the expected PNG raster')


def capture_and_download(binding: dict) -> tuple[str, dict, dict]:
    if not binding:
        raise CaseUnavailable('installed browser capture requires a selected package binding')
    with tempfile.TemporaryDirectory(prefix='paintedwolf-browser-capture-') as scratch:
        project = Path(scratch).resolve()
        (project / 'index.html').write_text(PAGE, encoding='utf-8')
        (project / 'fixture.txt').write_text('Installed browser attachment payload.\n', encoding='utf-8')
        arguments = {'project_dir': '.', 'path': 'index.html', 'capture': 'screenshot',
                     'viewport': {'width': WIDTH, 'height': HEIGHT},
                     'actions': [{'type': 'click', 'selector': '#download'}]}
        with VisualProvider.gui([{'name': 'capture_page', 'arguments': arguments}]) as provider:
            with InstalledApp(binding) as app:
                facts = {'interactive_window': interactive_window(app)}
                with GuiToolTurn(app, provider, project, vision=True) as turn:
                    turn.submit()
                    try:
                        facts['capture'] = capture_result(turn.wait())
                        facts['raster'] = observed_raster(provider, turn)
                    except CaseFailed as error:
                        error.observations = {**facts, 'turn': turn.observations}
                        raise
                    facts['turn'] = turn.observations
                facts['app'] = app.observations
                facts['reason'] = 'installed-browser-attachment-persistence-unverified'
            return 'unverified', facts, app.streams()

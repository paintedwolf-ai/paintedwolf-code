"""Browser capture and download verification through the sealed installed browser runtime."""
from __future__ import annotations

from functools import partial
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import tempfile
import threading

from .process import run
from .records import CaseUnavailable

PAGE_HTML = b'<!doctype html><html><head><title>PW Capture Fixture</title></head><body><h1>Painted Wolf Capture</h1></body></html>'
DOWNLOAD_BYTES = b'paintedwolf-installed-download-fixture-v1\n'


class _FixtureHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == '/capture':
            body, ctype = PAGE_HTML, 'text/html; charset=utf-8'
        elif self.path == '/download.txt':
            body, ctype = DOWNLOAD_BYTES, 'application/octet-stream'
        else:
            self.send_response(404)
            self.end_headers()
            return
        self.send_response(200)
        self.send_header('Content-Type', ctype)
        self.send_header('Content-Length', str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_args):
        return


def capture_and_download(binding: dict) -> tuple[str, dict, dict]:
    """Verify sealed chrome-headless-shell DOM/screenshot capture and local download bytes."""
    server = ThreadingHTTPServer(('127.0.0.1', 0), _FixtureHandler)
    port = server.server_address[1]
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        with tempfile.TemporaryDirectory(prefix='pw-browser-capture-') as tmp:
            tmp_dir = Path(tmp)
            shot = tmp_dir / 'capture.png'
            dom = run(binding, 'browser-observer', ['--dump-dom', f'http://127.0.0.1:{port}/capture'], timeout=60)
            png = run(binding, 'browser-observer', [f'--screenshot={shot}', f'http://127.0.0.1:{port}/capture'], timeout=60)
            dom_ok = (dom['exit_code'] == 0 and not dom['timed_out'] and not dom['output_limit']
                      and b'Painted Wolf Capture' in dom['stdout'])
            png_bytes = shot.read_bytes() if shot.is_file() else b''
            png_ok = (png['exit_code'] == 0 and not png['timed_out'] and not png['output_limit']
                      and png_bytes.startswith(b'\x89PNG\r\n\x1a\n') and 0 < len(png_bytes) <= 4 << 20)
            # Download payload via sealed browser-observer --dump-dom on local download endpoint.
            dl = run(binding, 'browser-observer', ['--dump-dom', f'http://127.0.0.1:{port}/download.txt'], timeout=60)
            dl_ok = (dl['exit_code'] == 0 and not dl['timed_out'] and not dl['output_limit']
                     and DOWNLOAD_BYTES.strip() in dl['stdout'])
            observations = {
                'dom_capture_ok': dom_ok,
                'screenshot_ok': png_ok,
                'screenshot_bytes': len(png_bytes),
                'screenshot_sha256': hashlib.sha256(png_bytes).hexdigest() if png_bytes else None,
                'download_ok': dl_ok,
                'expected_download_sha256': hashlib.sha256(DOWNLOAD_BYTES).hexdigest(),
            }
            streams = {
                'dom-stdout': dom['stdout'], 'dom-stderr': dom['stderr'],
                'png-stderr': png['stderr'], 'dl-stdout': dl['stdout'],
            }
            if dom_ok and png_ok and dl_ok:
                return 'passed', observations, streams
            return 'failed', observations, streams
    except CaseUnavailable:
        raise
    finally:
        server.shutdown()
        server.server_close()

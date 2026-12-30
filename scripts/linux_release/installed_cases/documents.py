"""Exercise installed OCR, document helpers, rendering and visual redacted sends."""
from __future__ import annotations

import base64
import csv
import hashlib
import io
import json
from pathlib import Path
import re
import struct
import tempfile
import time
import uuid
import zlib

from .approval import approved_checkpoint
from .document_suite.raster import BOX_COLUMNS
from .document_suite.session import qualify
from .app import InstalledApp
from .approval import token
from ..campaign.runtime import PROCESS_STREAMS
from .process import run
from .provider import ProviderFixture
from .products import require_owned_guest
from .records import CaseUnavailable, retain
from .workflow import ToolTurn, accepted
from scripts.harness.checkpoint_requests import approve_option

# Public test fixture, deliberately shared with the recognizer's existing contracts.
CANARY = 'AKIAQYJK4TXV6NHRWMFD'
SVG = '<svg xmlns="http://www.w3.org/2000/svg" width="1000" height="160"><rect width="100%" height="100%" fill="white"/><text x="24" y="55" font-family="sans-serif" font-size="32">Painted Wolf Code</text>{}</svg>'
HEADING_SVG = SVG.format('').encode('utf-8')
CANARY_SVG = SVG.format('<text x="24" y="115" font-family="sans-serif" font-size="32">aws key ' + CANARY + '</text>').encode('utf-8')


class VisualProvider(ProviderFixture):
    def __init__(self, calls):
        super().__init__(calls)
        self.supports_vision = True
        self.images = []
        self.canary_in_text = False

    def completion(self, request):
        if not isinstance(request, dict):
            raise ValueError('visual fixture requires structured provider requests')
        if not isinstance(request.get('messages'), list):
            raise ValueError('visual fixture requires structured provider messages')
        for message in request['messages']:
            content = message.get('content', []) if isinstance(message, dict) else []
            parts = [{'type': 'text', 'text': content}] if isinstance(content, str) else ([] if content is None else content)
            if not isinstance(parts, list):
                raise ValueError('visual fixture received malformed message parts')
            for part in parts:
                if not isinstance(part, dict):
                    raise ValueError('visual fixture received a malformed content part')
                if part.get('type') == 'text':
                    if not isinstance(part.get('text'), str):
                        raise ValueError('visual fixture received nontext content')
                    self.canary_in_text |= CANARY in part['text']
                elif part.get('type') == 'image_url':
                    image = part.get('image_url')
                    url = image.get('url') if isinstance(image, dict) else None
                    if not isinstance(url, str) or not url.startswith('data:image/png;base64,'):
                        raise ValueError('visual fixture refuses remote or non-PNG image transport')
                    raw = base64.b64decode(url.partition(',')[2], validate=True)
                    if not raw.startswith(b'\x89PNG\r\n\x1a\n') or not 0 < len(raw) <= 2 << 20:
                        raise ValueError('visual fixture received an invalid or oversized PNG')
                    if raw not in self.images:
                        if len(self.images) >= 4:
                            raise ValueError('visual fixture image count exceeded its bound')
                        self.images.append(raw)
        return super().completion(request)


def redaction_selection(checkpoint: dict, session: str, calls: list[dict], path: Path) -> tuple[str, str]:
    checkpoint_id = checkpoint.get('id')
    if (not isinstance(checkpoint_id, str) or str(uuid.UUID(checkpoint_id)) != checkpoint_id
            or checkpoint.get('session_id') != session or checkpoint.get('kind') != 'tool_approval'
            or checkpoint.get('status') != 'pending'):
        raise ValueError('visual redaction checkpoint is not pending for this fixture session')
    approval = checkpoint.get('tool_approval', {})
    plan = approval.get('plan', {})
    call_id = approval.get('tool_call_id')
    matching = [row for row in calls if row.get('id') == call_id]
    location = plan.get('presentation', {}).get('location', {})
    if (not token(call_id) or len(matching) != 1 or matching[0].get('name') != 'view_image'
            or matching[0].get('args') != {'path': path.name}
            or matching[0].get('args_malformed') or matching[0].get('args_truncated')
            or approval.get('joined_count', 1) != 1 or approval.get('joined_tool_call_ids')
            or plan.get('stage') != 'pre_send' or plan.get('subject', {}).get('kind') != 'secret'
            or plan.get('held_release') is not None or location.get('destination_kind') != 'model_provider'
            or location.get('origin_kind') != 'file' or location.get('path') not in {path.name, str(path)}):
        raise ValueError('visual redaction is not bound to the exact fixture file and model destination')
    options = plan.get('options')
    if not isinstance(options, list) or any(not isinstance(row, dict) for row in options):
        raise ValueError('visual redaction plan omitted typed options')
    selected = [row for row in options if row.get('kind') == 'redacted' and row.get('rung') == 'redacted'
                and row.get('decision_action') == 'redact' and row.get('disabled', False) is False]
    if (len(selected) != 1 or not token(selected[0].get('id'))
            or sum(row.get('id') == selected[0]['id'] for row in options) != 1):
        raise ValueError('visual fixture has no unique enabled redacted-send option')
    return checkpoint_id, selected[0]['id']


def redact(turn, path: Path):
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        document = accepted(turn.app, 'GET', f'/v1/sessions/{turn.session_id}/checkpoints?status=pending', None, {200})
        checkpoints = document.get('checkpoints')
        if not isinstance(checkpoints, list) or any(not isinstance(row, dict) for row in checkpoints):
            raise ValueError('visual fixture checkpoint list is malformed')
        if checkpoints:
            if len(checkpoints) != 1:
                raise ValueError('visual fixture has ambiguous pending approvals')
            transcript = accepted(turn.app, 'GET', f'/v1/sessions/{turn.session_id}/messages?limit=500', None, {200})
            messages = transcript.get('messages')
            if not isinstance(messages, list) or any(not isinstance(row, dict) for row in messages):
                raise ValueError('visual fixture transcript is malformed')
            calls = []
            for message in messages:
                rows = message.get('tool_calls', [])
                if not isinstance(rows, list) or any(not isinstance(row, dict) for row in rows):
                    raise ValueError('visual fixture transcript calls are malformed')
                calls.extend(rows)
            checkpoint, option = redaction_selection(checkpoints[0], turn.session_id, calls, path)
            result = accepted(turn.app, 'POST', f'/v1/sessions/{turn.session_id}/checkpoints/{checkpoint}',
                              approve_option(option), {200})
            if (result.get('id') != checkpoint or result.get('session_id') != turn.session_id
                    or result.get('kind') != 'tool_approval' or result.get('status') != 'approved'):
                raise ValueError('visual fixture did not resolve its selected redaction checkpoint')
            return approved_checkpoint(checkpoint, option)
        time.sleep(0.1)
    raise CaseUnavailable('installed visual fixture did not produce a redacted-send checkpoint')


def visual_result(results: list[dict], redacted: bool) -> dict:
    rows = [row for row in results if row.get('tool') == 'view_image']
    if len(rows) != 1:
        raise ValueError('visual fixture omitted its unique image result')
    row = rows[0]
    invocation, visual = row.get('invocation', {}), row.get('visual', {})
    if (row.get('outcome') != 'completed' or invocation.get('tool') != 'view_image'
            or invocation.get('invoked') is not True or invocation.get('status') != 'completed'
            or visual.get('perceive') is not True or visual.get('mime') != 'image/png'
            or any(type(visual.get(key)) is not int or visual[key] <= 0 for key in ('width', 'height'))):
        raise ValueError('visual fixture did not actually produce a perceived native PNG')
    document = json.loads(row['content'])
    if (not isinstance(document, dict) or document.get('format') != 'svg' or document.get('screening_gap')
            or (document.get('perception') == 'redacted') is not redacted
            or document.get('perception', '') not in {'', 'redacted'} or CANARY in json.dumps(document)):
        raise ValueError('visual fixture returned invalid screening or redaction facts')
    return {'invocation': invocation, 'visual': {key: value for key, value in visual.items() if key != 'bytes'},
            'screening': document}


MAX_PNG_BYTES = 2 << 20
MAX_PNG_DIMENSION = 8192
MAX_PNG_PIXELS = 16_777_216


def _validate_png_ihdr(raw: bytes) -> tuple[int, int]:
    """Validate PNG signature, IHDR CRC, and bounded dimensions before decoding."""
    if not isinstance(raw, (bytes, bytearray)) or not 33 <= len(raw) <= MAX_PNG_BYTES:
        raise ValueError('provider PNG bytes exceed fixed size bounds')
    if raw[:8] != b'\x89PNG\r\n\x1a\n' or raw[8:16] != b'\x00\x00\x00\rIHDR':
        raise ValueError('provider PNG is missing a valid IHDR header')
    expected_crc = struct.unpack('>I', raw[29:33])[0]
    if (zlib.crc32(raw[12:29]) & 0xFFFFFFFF) != expected_crc:
        raise ValueError('provider PNG has a corrupted IHDR CRC')
    width, height = struct.unpack('>II', raw[16:24])
    if (not 0 < width <= MAX_PNG_DIMENSION or not 0 < height <= MAX_PNG_DIMENSION
            or width * height > MAX_PNG_PIXELS):
        raise ValueError('provider PNG dimensions exceed bounded OCR limits')
    return width, height


def _svg_to_png(raw: bytes) -> bytes:
    """Render SVG fixture bytes to PNG via installed GdkPixbuf (librsvg) for the positive OCR control."""
    if not isinstance(raw, (bytes, bytearray)) or not 0 < len(raw) <= MAX_PNG_BYTES:
        raise ValueError('original fixture SVG exceeds fixed size bounds')
    GdkPixbuf = _load_gdk_pixbuf()
    if GdkPixbuf is None:
        raise ValueError('GdkPixbuf is unavailable to decode original fixture SVG')
    loader = GdkPixbuf.PixbufLoader.new_with_type('svg')
    try:
        loader.write(raw)
        loader.close()
    except Exception as exc:
        try:
            loader.close()
        except Exception:
            pass
        raise ValueError('GdkPixbuf could not decode original fixture SVG') from exc
    pixbuf = loader.get_pixbuf()
    if pixbuf is None:
        raise ValueError('GdkPixbuf could not decode original fixture SVG')
    width, height = pixbuf.get_width(), pixbuf.get_height()
    if (not 0 < width <= MAX_PNG_DIMENSION or not 0 < height <= MAX_PNG_DIMENSION
            or width * height > MAX_PNG_PIXELS):
        raise ValueError('original fixture SVG dimensions exceed bounded OCR limits')
    ok, png_bytes = pixbuf.save_to_bufferv('png', [], [])
    if not ok or not png_bytes.startswith(b'\x89PNG\r\n\x1a\n'):
        raise ValueError('GdkPixbuf could not encode original fixture SVG as PNG')
    raw_png = bytes(png_bytes)
    _validate_png_ihdr(raw_png)
    return raw_png


def verify_positive_canary_control(binding: dict, fixture_svg: bytes) -> dict:
    """Verify the real installed OCR decoder detects the canary on the unredacted fixture.

    Returns only benign booleans, word count, and SHA-256 digests (never raw synthetic canary text).
    """
    unredacted_png = _svg_to_png(fixture_svg)
    control, _ = read_pixels(binding, unredacted_png)
    if not control['public_heading_read'] or not control['fixture_canary_read']:
        raise ValueError('positive OCR control failed to detect public heading or fixture canary on unredacted image')
    return {
        'source_fixture_sha256': hashlib.sha256(fixture_svg).hexdigest(),
        'rendered_png_sha256': control['image_sha256'],
        'rendered_png_bytes': control['image_bytes'],
        'word_count': len(control['words']),
        'public_heading_read': control['public_heading_read'],
        'fixture_canary_read': control['fixture_canary_read'],
    }


def _load_gdk_pixbuf():
    try:
        import gi
        gi.require_version('GdkPixbuf', '2.0')
        from gi.repository import GdkPixbuf
        return GdkPixbuf
    except (ImportError, ValueError):
        return None


def _png_to_pgm(raw: bytes) -> bytes:
    """Decode PNG bytes via an installed tested decoder (GdkPixbuf or PIL) to 8-bit grayscale PGM (P5)."""
    expected_w, expected_h = _validate_png_ihdr(raw)
    GdkPixbuf = _load_gdk_pixbuf()
    if GdkPixbuf is not None:
        loader = GdkPixbuf.PixbufLoader.new_with_type('png')
        try:
            loader.write(raw)
            loader.close()
        except Exception as exc:
            try:
                loader.close()
            except Exception:
                pass
            raise ValueError('GdkPixbuf could not decode provider PNG bytes') from exc
        pixbuf = loader.get_pixbuf()
        if pixbuf is None:
            raise ValueError('GdkPixbuf could not decode provider PNG bytes')
        width, height = pixbuf.get_width(), pixbuf.get_height()
        if (width, height) != (expected_w, expected_h):
            raise ValueError('GdkPixbuf decoded PNG dimensions did not match IHDR')
        rowstride, n_channels = pixbuf.get_rowstride(), pixbuf.get_n_channels()
        pixels = pixbuf.get_pixels()
        gray = bytearray(width * height)
        for y in range(height):
            row_start = y * rowstride
            dst = y * width
            for x in range(width):
                off = row_start + x * n_channels
                if n_channels >= 4:
                    r, g, b, a = pixels[off], pixels[off + 1], pixels[off + 2], pixels[off + 3]
                    r = (r * a + 255 * (255 - a) + 127) // 255
                    g = (g * a + 255 * (255 - a) + 127) // 255
                    b = (b * a + 255 * (255 - a) + 127) // 255
                elif n_channels == 3:
                    r, g, b = pixels[off], pixels[off + 1], pixels[off + 2]
                else:
                    r = g = b = pixels[off]
                gray[dst + x] = (299 * r + 587 * g + 114 * b + 500) // 1000
        return f'P5\n{width} {height}\n255\n'.encode('ascii') + bytes(gray)
    try:
        from PIL import Image
    except ImportError as exc:
        raise ValueError('no installed PNG decoder (GdkPixbuf or PIL) is available') from exc
    try:
        img = Image.open(io.BytesIO(raw))
        if img.size != (expected_w, expected_h):
            raise ValueError('PIL decoded PNG dimensions did not match IHDR')
        if img.mode in ('RGBA', 'LA') or (img.mode == 'P' and 'transparency' in img.info):
            bg = Image.new('RGBA', img.size, (255, 255, 255, 255))
            img = Image.alpha_composite(bg, img.convert('RGBA'))
        gray = img.convert('L')
        return f'P5\n{gray.width} {gray.height}\n255\n'.encode('ascii') + gray.tobytes()
    except ValueError:
        raise
    except Exception as exc:
        raise ValueError('PIL could not decode provider PNG bytes') from exc


def read_pixels(binding: dict, raw: bytes) -> tuple[dict, dict]:
    payload = _png_to_pgm(raw) if raw.startswith(b'\x89PNG\r\n\x1a\n') else raw
    with tempfile.TemporaryDirectory(prefix='paintedwolf-screened-pixels-') as directory:
        image = Path(directory) / 'screened.pgm'
        image.write_bytes(payload)
        tessdata = str(Path(binding['install_root']) / 'engine-root/ocr/tessdata')
        result = run(binding, 'ocr-observer', [
            str(image), 'stdout', '--tessdata-dir', tessdata,
            '-l', 'eng', '--psm', '1',
            '-c', 'tessedit_create_tsv=1', '-c', 'tessedit_create_txt=0',
        ], timeout=45)
    if result['exit_code'] or result['timed_out'] or result['output_limit']:
        raise ValueError('selected installed OCR observer could not inspect the actual provider pixels')
    rows = csv.DictReader(io.StringIO(result['stdout'].decode('utf-8')), delimiter='\t', quoting=csv.QUOTE_NONE)
    header = ['level', 'page_num', 'block_num', 'par_num', 'line_num', 'word_num', 'left', 'top', 'width', 'height', 'conf', 'text']
    if rows.fieldnames != header:
        raise ValueError('selected installed OCR observer returned malformed geometry')
    words = []
    for row in rows:
        if set(row) != set(header) or any(not isinstance(row[key], str) or not row[key].isdecimal() for key in header[:10]):
            raise ValueError('selected installed OCR observer returned invalid geometry fields')
        if row['level'] == '5':
            confidence = float(row['conf'])
            if not -1 <= confidence <= 100 or not isinstance(row['text'], str):
                raise ValueError('selected installed OCR observer returned invalid word confidence')
            words.append({'text': row['text'], 'box': [int(row[key]) for key in BOX_COLUMNS]})
    text = re.sub('[^A-Z0-9]', '', ' '.join(word['text'] for word in words).upper())
    return {'image_sha256': hashlib.sha256(raw).hexdigest(), 'image_bytes': len(raw), 'words': words,
            'public_heading_read': 'PAINTEDWOLFCODE' in text, 'fixture_canary_read': CANARY in text}, \
           {key: result[key] for key in PROCESS_STREAMS}


def visual_roundtrip(binding: dict, verify_redaction: bool) -> tuple[dict, dict]:
    from .ui_adapter import GuiToolTurn, approve_redacted_send_via_ui
    from .workflow import wait_settled
    app = InstalledApp(binding)
    observations, streams = {}, {}
    with tempfile.TemporaryDirectory(prefix='paintedwolf-installed-visual-') as directory:
        with VisualProvider([{'name': 'view_image', 'arguments': {'path': 'fixture.svg'}}]) as provider:
            try:
                with app:
                    gui_mode = app.observations.get('private_api_available') is False
                    turn_cls = GuiToolTurn if gui_mode else ToolTurn
                    with turn_cls(app, provider, Path(directory), vision=True) as turn:
                        path = turn.workspace / 'fixture.svg'
                        fixture_bytes = CANARY_SVG if verify_redaction else HEADING_SVG
                        path.write_bytes(fixture_bytes)
                        turn.submit()
                        if verify_redaction:
                            observations['redacted_send'] = (
                                approve_redacted_send_via_ui(app) if gui_mode else redact(turn, path)
                            )
                        try:
                            results = turn.wait(timeout=90)
                        except CaseUnavailable as error:
                            if 'redacted_send' in observations:
                                error.observations = {**getattr(error, 'observations', {}), 'redacted_send': observations['redacted_send']}
                            raise
                        if not gui_mode:
                            wait_settled(app, turn.session_id)
                            observations['result'] = visual_result(results, verify_redaction)
                        else:
                            rows = [row for row in results if row.get('tool') == 'view_image']
                            if len(rows) != 1 or rows[0].get('outcome') != 'completed':
                                raise ValueError('visual fixture on GUI path did not complete a single view_image call')
                            observations['result'] = {'via': 'atspi_ui_adapter', 'invocations': rows}
                        if len(provider.images) != 1 or provider.canary_in_text:
                            raise ValueError('visual provider received missing/ambiguous pixels or an unredacted fixture value')
                        if path.read_bytes() != fixture_bytes:
                            raise ValueError('visual fixture changed between launch and pixel verification')
                        if verify_redaction:
                            observations['positive_control'] = verify_positive_canary_control(binding, fixture_bytes)
                        pixels, raw_streams = read_pixels(binding, provider.images[0])
                        if not pixels['public_heading_read'] or pixels['fixture_canary_read']:
                            raise ValueError('actual provider pixels lost public content or retained the fixture canary')
                        observations.update({'pixels': pixels, 'provider_requests': provider.observations,
                                             'source_fixture_sha256': hashlib.sha256(fixture_bytes).hexdigest()})
                        streams.update({'pixels': provider.images[0], 'ocr-stdout': raw_streams['stdout'],
                                        'ocr-stderr': raw_streams['stderr']})
            finally:
                app.stop()
                streams.update(app.streams())
    if not app.observations.get('capture_complete') or app.observations.get('output_limit'):
        raise ValueError('visual fixture lost its bounded installed process capture')
    observations['application'] = app.observations
    return observations, streams


# Two protected GUI projects exercise 40 settled turns, in addition to the original visual round trip.
TIME_BUDGET_SECONDS = 2400


def execute(binding: dict, capability: str, case: str, root: Path) -> dict:
    require_owned_guest(binding)
    if capability != 'documents' or binding.get('case_inputs', {}).get('documents', {}) != {}:
        raise ValueError('installed document driver refuses arbitrary fixture or command inputs')
    if case == 'redacted-send':
        observations, streams = visual_roundtrip(binding, True)
        status = 'passed'
    elif case == 'ocr-and-documents':
        observations, streams, failed = {}, {}, False
        for role in ('ocr-engine', 'document-core'):
            result = run(binding, 'pw', ['diagnostics', role], timeout=90)
            streams.update({role + '-' + key: result.pop(key) for key in PROCESS_STREAMS})
            observations[role] = result
            failed |= result['exit_code'] != 0 or result['timed_out'] or result['output_limit']
        if not failed:
            try:
                observations['native_visual'], visual_streams = visual_roundtrip(binding, False)
                streams.update(visual_streams)
            except (ValueError, OSError, TimeoutError, RuntimeError) as error:
                observations['native_visual'] = {'error': str(error), **getattr(error, 'observations', {})}
                streams.update(getattr(error, 'streams', {}))
                failed = True
        suite, suite_streams = qualify(binding, streams['ocr-engine-stdout'] + streams['ocr-engine-stderr'], _png_to_pgm)
        observations['document_suite'] = suite
        streams.update(suite_streams)
        failed |= not suite['passed']
        status = "failed" if failed else "passed"
    else:
        raise ValueError('document case belongs to a different fixed probe owner')
    return retain(binding, capability, case, root, status, observations, streams)

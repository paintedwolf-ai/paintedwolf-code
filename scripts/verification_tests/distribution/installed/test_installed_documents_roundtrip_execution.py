"""Installed document cases run the visual round trip through the real app and fixed observers."""
import base64
import hashlib
from pathlib import Path
import struct
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import MagicMock, patch
import zlib

from linux_release.installed_cases import documents, workflow
from linux_release.installed_cases.records import CaseUnavailable

SESSION = '11111111-1111-4111-8111-111111111111'
CHECKPOINT = '22222222-2222-4222-8222-222222222222'
PATH = Path('/owned/workspace/fixture.svg')
CALLS = [{'id': 'fixture-call', 'name': 'view_image', 'args': {'path': PATH.name}}]


def png_header(width, height):
    """A signature and valid IHDR chunk, which is all the bounded header check reads."""
    ihdr = b'IHDR' + struct.pack('>IIBBBBB', width, height, 8, 2, 0, 0, 0)
    return b'\x89PNG\r\n\x1a\n' + struct.pack('>I', 13) + ihdr + struct.pack('>I', zlib.crc32(ihdr) & 0xFFFFFFFF)


PNG = png_header(1, 2)


def checkpoint():
    return {'id': CHECKPOINT, 'session_id': SESSION, 'kind': 'tool_approval', 'status': 'pending',
            'tool_approval': {'tool_call_id': 'fixture-call', 'plan': {'stage': 'pre_send',
                'subject': {'kind': 'secret'}, 'presentation': {'location': {
                    'origin_kind': 'file', 'destination_kind': 'model_provider', 'path': str(PATH)}},
                'options': [{'id': 'host-opaque-redacted', 'kind': 'redacted', 'rung': 'redacted',
                             'decision_action': 'redact'}]}}}


def approved():
    return {'id': CHECKPOINT, 'session_id': SESSION, 'kind': 'tool_approval', 'status': 'approved'}


def request(content):
    return {'model': 'installed-qualification', 'tools': [{'type': 'function', 'function': {'name': 'view_image'}}],
            'messages': [{'role': 'user', 'content': content}]}


def image(raw):
    return {'type': 'image_url', 'image_url': {'url': 'data:image/png;base64,' + base64.b64encode(raw).decode()}}


class GdkDecoderTests(unittest.TestCase):
    def loader(self, pixbuf):
        loader = MagicMock()
        loader.get_pixbuf.return_value = pixbuf
        factory = MagicMock()
        factory.PixbufLoader.new_with_type.return_value = loader
        modules = {'gi': MagicMock(), 'gi.repository': SimpleNamespace(GdkPixbuf=factory)}
        return patch.dict('sys.modules', modules), factory, loader

    def test_gdk_converts_alpha_and_skips_row_padding(self):
        for channels, pixels in [(3, [255, 0, 0, 99, 0, 0, 0, 99]),
                                 (4, [255, 0, 0, 255, 99, 5, 8, 9, 0, 99])]:
            with self.subTest(channels=channels):
                image = MagicMock()
                image.get_width.return_value, image.get_height.return_value = 1, 2
                image.get_n_channels.return_value, image.get_rowstride.return_value = channels, channels + 1
                image.get_pixels.return_value = bytes(pixels)
                modules, factory, loader = self.loader(image)
                with modules:
                    output = documents._png_to_pgm(PNG)
                self.assertEqual(output, b'P5\n1 2\n255\n' + bytes([76, 255 if channels == 4 else 0]))
                factory.PixbufLoader.new_with_type.assert_called_once_with('png')
                loader.write.assert_called_once_with(PNG)
                loader.close.assert_called_once()

    def test_svg_is_rendered_to_png_and_encoder_errors_fail_closed(self):
        image = MagicMock()
        image.get_width.return_value, image.get_height.return_value = 1, 2
        modules, factory, loader = self.loader(image)
        with modules:
            image.save_to_bufferv.return_value = True, PNG
            self.assertEqual(documents._svg_to_png(b'<svg/>'), PNG)
            factory.PixbufLoader.new_with_type.assert_called_once_with('svg')
            loader.write.assert_called_once_with(b'<svg/>')
            image.save_to_bufferv.return_value = True, b'wrong format'
            with self.assertRaisesRegex(ValueError, 'could not encode'):
                documents._svg_to_png(b'<svg/>')
            loader.get_pixbuf.return_value = None
            with self.assertRaisesRegex(ValueError, 'could not decode'):
                documents._svg_to_png(b'<svg/>')
            with self.assertRaisesRegex(ValueError, 'could not decode'):
                documents._png_to_pgm(PNG)


class RedactTests(unittest.TestCase):
    def redact(self, responses, clock=None):
        turn = SimpleNamespace(app=object(), session_id=SESSION)
        patches = [patch.object(documents, 'accepted', side_effect=responses), patch.object(documents.time, 'sleep')]
        if clock is not None:
            patches.append(patch.object(documents.time, 'monotonic', side_effect=clock))
        mocks = [item.start() for item in patches]
        try:
            return documents.redact(turn, PATH), mocks[0]
        finally:
            for item in patches:
                item.stop()

    def test_the_pending_redaction_checkpoint_is_approved_with_the_redacted_option(self):
        responses = [{'checkpoints': []}, {'checkpoints': [checkpoint()]},
                     {'messages': [{'tool_calls': CALLS}, {'role': 'user'}]}, approved()]
        result, accepted = self.redact(responses)
        self.assertEqual(result, {'checkpoint_id': CHECKPOINT, 'option_id': 'host-opaque-redacted', 'status': 'approved'})
        self.assertEqual(accepted.call_count, 4)
        self.assertEqual(accepted.call_args_list[0].args[1:], ('GET', f'/v1/sessions/{SESSION}/checkpoints?status=pending', None, {200}))
        self.assertEqual(accepted.call_args_list[2].args[1:3], ('GET', f'/v1/sessions/{SESSION}/messages?limit=500'))
        self.assertEqual(accepted.call_args_list[3].args[1:],
                         ('POST', f'/v1/sessions/{SESSION}/checkpoints/{CHECKPOINT}',
                          {'kind': 'tool_approval', 'action': 'approve', 'option_id': 'host-opaque-redacted'}, {200}))

    def test_malformed_or_ambiguous_checkpoints_and_transcripts_are_refused(self):
        for responses in [[{'checkpoints': 'x'}], [{'checkpoints': [1]}], [{'checkpoints': [checkpoint(), checkpoint()]}],
                          [{'checkpoints': [checkpoint()]}, {'messages': None}],
                          [{'checkpoints': [checkpoint()]}, {'messages': [{'tool_calls': 'x'}]}],
                          [{'checkpoints': [checkpoint()]}, {'messages': [{'tool_calls': CALLS}]}, dict(approved(), status='pending')],
                          [{'checkpoints': [checkpoint()]}, {'messages': [{'tool_calls': CALLS}]}, dict(approved(), session_id=CHECKPOINT)]]:
            with self.subTest(responses=responses), self.assertRaises(ValueError):
                self.redact(responses)

    def test_a_turn_without_a_redaction_checkpoint_is_unavailable(self):
        with self.assertRaises(CaseUnavailable):
            self.redact([{'checkpoints': []}, {'checkpoints': []}], clock=[0.0, 1.0, 100.0])


class Roundtrip:
    """Patch the app, provider, turn and observers around one visual round trip."""

    def __init__(self, images=(PNG,), canary=False, heading=True, canary_read=False, complete=True, positive_control_ok=True):
        self.images, self.canary, self.heading, self.canary_read, self.complete = list(images), canary, heading, canary_read, complete
        self.positive_control_ok = positive_control_ok

    def __enter__(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.app = MagicMock()
        self.app.observations = {'capture_complete': self.complete}
        self.app.streams.return_value = {'app-stdout': b'out'}
        self.app.__enter__.return_value = self.app
        self.provider = MagicMock()
        self.provider.images, self.provider.canary_in_text, self.provider.observations = self.images, self.canary, {'requests': 1}
        provider_manager = MagicMock()
        provider_manager.__enter__.return_value = self.provider
        self.turn = MagicMock()
        self.turn.workspace, self.turn.session_id = Path(self.temporary.name), SESSION
        self.turn.wait.return_value = [{'tool': 'view_image'}]
        turn_manager = MagicMock()
        turn_manager.__enter__.return_value = self.turn
        pixels = ({'public_heading_read': self.heading, 'fixture_canary_read': self.canary_read, 'words': []},
                  {'stdout': b'tsv', 'stderr': b''})
        positive_patch = (
            patch.object(documents, 'verify_positive_canary_control', return_value={
                'public_heading_read': True, 'fixture_canary_read': True, 'word_count': 6,
            }) if self.positive_control_ok else
            patch.object(documents, 'verify_positive_canary_control',
                         side_effect=ValueError('positive OCR control failed to detect public heading or fixture canary on unredacted image'))
        )
        self.patches = [patch.object(documents, 'InstalledApp', return_value=self.app),
                        patch.object(documents, 'VisualProvider', return_value=provider_manager),
                        patch.object(documents, 'ToolTurn', return_value=turn_manager),
                        patch.object(documents, 'redact', return_value={'status': 'approved'}),
                        patch.object(documents, 'visual_result', return_value={'screening': 'facts'}),
                        patch.object(documents, 'read_pixels', return_value=pixels),
                        patch.object(workflow, 'wait_settled'),
                        positive_patch]
        self.mocks = [item.start() for item in self.patches]
        return self

    def __exit__(self, *_):
        for item in self.patches:
            item.stop()
        self.temporary.cleanup()


class RoundtripTests(unittest.TestCase):
    def test_a_secret_fixture_is_redacted_before_the_provider_sees_its_pixels(self):
        with Roundtrip() as trip:
            facts, streams = documents.visual_roundtrip({'install_root': '/selected'}, True)
            written = (trip.turn.workspace / 'fixture.svg').read_text()
        self.assertIn(documents.CANARY, written)
        self.assertEqual(facts['redacted_send'], {'status': 'approved'})
        self.assertEqual(facts['result'], {'screening': 'facts'})
        self.assertEqual(facts['pixels']['words'], [])
        self.assertEqual(facts['positive_control'], {'public_heading_read': True, 'fixture_canary_read': True, 'word_count': 6})
        self.assertEqual(facts['provider_requests'], {'requests': 1})
        self.assertEqual(facts['source_fixture_sha256'], hashlib.sha256(written.encode()).hexdigest())
        self.assertEqual(facts['application'], {'capture_complete': True})
        self.assertEqual(streams, {'pixels': PNG, 'ocr-stdout': b'tsv', 'ocr-stderr': b'', 'app-stdout': b'out'})
        self.assertEqual(trip.mocks[1].call_args.args[0], [{'name': 'view_image', 'arguments': {'path': 'fixture.svg'}}])
        self.assertEqual(trip.mocks[2].call_args.args[:2], (trip.app, trip.provider))
        self.assertEqual(trip.mocks[2].call_args.kwargs, {'vision': True})
        trip.mocks[3].assert_called_once_with(trip.turn, trip.turn.workspace / 'fixture.svg')
        trip.mocks[4].assert_called_once_with([{'tool': 'view_image'}], True)
        trip.mocks[5].assert_called_once_with({'install_root': '/selected'}, PNG)
        trip.mocks[6].assert_called_once_with(trip.app, SESSION)
        trip.mocks[7].assert_called_once_with({'install_root': '/selected'}, written.encode())
        trip.turn.submit.assert_called_once_with()
        trip.turn.wait.assert_called_once_with(timeout=90)
        trip.app.stop.assert_called_once_with()

    def test_a_public_fixture_needs_no_redaction(self):
        with Roundtrip() as trip:
            facts, _ = documents.visual_roundtrip({}, False)
            written = (trip.turn.workspace / 'fixture.svg').read_text()
        self.assertNotIn(documents.CANARY, written)
        self.assertNotIn('redacted_send', facts)
        self.assertNotIn('positive_control', facts)
        trip.mocks[3].assert_not_called()
        trip.mocks[7].assert_not_called()
        trip.mocks[4].assert_called_once_with([{'tool': 'view_image'}], False)

    def test_missing_ambiguous_unredacted_or_uncaptured_pixels_are_refused(self):
        for trip in [Roundtrip(images=()), Roundtrip(images=(PNG + b'1', PNG + b'2')), Roundtrip(canary=True),
                     Roundtrip(heading=False), Roundtrip(canary_read=True), Roundtrip(complete=False),
                     Roundtrip(positive_control_ok=False)]:
            with trip, self.assertRaises(ValueError):
                documents.visual_roundtrip({}, True)
            trip.app.stop.assert_called_once_with()

        for verify_redaction in (True, False):
            with self.subTest(verify_redaction=verify_redaction), Roundtrip() as trip:
                def swap_source(*args, **kwargs):
                    (trip.turn.workspace / 'fixture.svg').write_bytes(b'<svg/>')
                    return [{'tool': 'view_image'}]

                trip.turn.wait.side_effect = swap_source
                with self.assertRaises(ValueError):
                    documents.visual_roundtrip({}, verify_redaction)
                trip.mocks[7].assert_not_called()

    def test_wait_timeout_preserves_redacted_send_observations(self):
        with Roundtrip() as trip:
            err = CaseUnavailable('timeout')
            err.observations = {'found_count': 0}
            trip.turn.wait.side_effect = err
            with self.assertRaises(CaseUnavailable) as raised:
                documents.visual_roundtrip({}, True)
            self.assertEqual(raised.exception.observations['redacted_send'], {'status': 'approved'})
            self.assertEqual(raised.exception.observations['found_count'], 0)


class ExecuteTests(unittest.TestCase):
    def execute(self, case, failing=(), capability='documents', binding=None, suite_passed=True, visual_error=None):
        binding = {'artifact': {}} if binding is None else binding

        def diagnostics(selected, program, arguments, timeout):
            role = arguments[1]
            return {'stdout': role.encode(), 'stderr': b'', 'exit_code': int(role in failing), 'timed_out': False, 'output_limit': False}
        with patch.object(documents, 'require_owned_guest') as guest, \
                patch.object(documents, 'visual_roundtrip', return_value=({'visual': 1}, {'pixels': b'p'}), side_effect=visual_error) as roundtrip, \
                patch.object(documents, 'qualify', return_value=({'passed': suite_passed}, {})), \
                patch.object(documents, 'run', side_effect=diagnostics) as run, \
                patch.object(documents, 'retain', side_effect=lambda *args: args):
            result = documents.execute(binding, capability, case, Path('/unused'))
        guest.assert_called_once_with(binding)
        return result, roundtrip, run

    def test_the_redacted_send_case_passes_on_a_complete_secret_round_trip(self):
        result, roundtrip, run = self.execute('redacted-send')
        self.assertEqual(result[4:], ('passed', {'visual': 1}, {'pixels': b'p'}))
        roundtrip.assert_called_once_with({'artifact': {}}, True)
        run.assert_not_called()

    def test_the_document_case_runs_both_diagnostics_then_the_public_round_trip(self):
        result, roundtrip, run = self.execute('ocr-and-documents')
        status, facts, streams = result[4:]
        self.assertEqual(status, 'passed')
        self.assertEqual([call.args[1:3] for call in run.call_args_list],
                         [('pw', ['diagnostics', 'ocr-engine']), ('pw', ['diagnostics', 'document-core'])])
        for role in ('ocr-engine', 'document-core'):
            self.assertEqual(facts[role], {'exit_code': 0, 'timed_out': False, 'output_limit': False})
            self.assertEqual(streams[role + '-stdout'], role.encode())
        self.assertEqual((facts['native_visual'], streams['pixels']), ({'visual': 1}, b'p'))
        self.assertTrue(facts['document_suite']['passed'])
        roundtrip.assert_called_once_with({'artifact': {}}, False)

    def test_incomplete_document_suite_fails_the_case(self):
        result, _, _ = self.execute('ocr-and-documents', suite_passed=False)
        self.assertEqual(result[4], 'failed')

    def test_visual_failure_keeps_diagnostics_and_independent_document_results(self):
        result, _, _ = self.execute('ocr-and-documents', visual_error=ValueError('pixels unavailable'))
        self.assertEqual(result[4], 'failed')
        self.assertEqual(result[5]['native_visual']['error'], 'pixels unavailable')
        self.assertTrue(result[5]['document_suite']['passed'])

    def test_a_failing_diagnostic_fails_the_case_without_the_round_trip(self):
        result, roundtrip, _ = self.execute('ocr-and-documents', failing=('document-core',))
        self.assertEqual(result[4], 'failed')
        self.assertNotIn('native_visual', result[5])
        roundtrip.assert_not_called()

    def test_foreign_cases_capabilities_and_inputs_are_refused(self):
        with self.assertRaises(ValueError):
            self.execute('other-case')
        with self.assertRaises(ValueError):
            self.execute('redacted-send', capability='browser')
        with self.assertRaises(ValueError):
            self.execute('redacted-send', binding={'case_inputs': {'documents': {'fixture': 'mine'}}})


class VisualProviderTests(unittest.TestCase):
    def fixture(self):
        return documents.VisualProvider([{'name': 'view_image', 'arguments': {'path': PATH.name}}])

    def test_malformed_requests_parts_and_images_are_refused(self):
        fixture = self.fixture()
        self.assertIs(fixture.supports_vision, True)
        for bad in ['not a request', {'messages': 'x'}, request(5), request([1]), request([{'type': 'text', 'text': 7}]),
                    request([image(b'GIF89a')]), request([image(PNG + b'x' * (2 << 20))])]:
            with self.subTest(bad=str(bad)[:40]), self.assertRaises(ValueError):
                fixture.completion(bad)
        self.assertEqual(fixture.images, [])
        self.assertFalse(fixture.canary_in_text)

    def test_at_most_four_distinct_images_are_retained(self):
        fixture = self.fixture()
        for index in range(4):
            fixture.completion(request([image(PNG + bytes([index]))]))
            fixture.completion(request([image(PNG + bytes([index]))]))
        self.assertEqual(len(fixture.images), 4)
        with self.assertRaises(ValueError):
            fixture.completion(request([image(PNG + b'5')]))
        fixture.completion(request('plain text'))
        self.assertFalse(fixture.canary_in_text)


class ReadPixelsTests(unittest.TestCase):
    def test_an_observer_failure_is_refused(self):
        for result in [{'exit_code': 1, 'timed_out': False, 'output_limit': False},
                       {'exit_code': 0, 'timed_out': True, 'output_limit': False},
                       {'exit_code': 0, 'timed_out': False, 'output_limit': True}]:
            result.update(stdout=b'', stderr=b'')
            with self.subTest(result=result), patch.object(documents, 'run', return_value=result), self.assertRaises(ValueError):
                documents.read_pixels({'install_root': '/selected'}, b'PNG')

    def test_png_converts_to_pgm_and_passes_inline_tsv_config(self):
        # Valid 1x1 white PNG decoded via installed GdkPixbuf or PIL (no bespoke PNG parser).
        import struct
        import zlib

        def _chunk(tag: bytes, data: bytes) -> bytes:
            return struct.pack('>I', len(data)) + tag + data + struct.pack('>I', zlib.crc32(tag + data) & 0xFFFFFFFF)

        white_png = (
            b'\x89PNG\r\n\x1a\n'
            + _chunk(b'IHDR', struct.pack('>IIBBBBB', 1, 1, 8, 2, 0, 0, 0))
            + _chunk(b'IDAT', zlib.compress(b'\x00\xff\xff\xff'))
            + _chunk(b'IEND', b'')
        )
        pgm = documents._png_to_pgm(white_png)
        self.assertEqual(pgm, b'P5\n1 1\n255\n\xff')

        header = 'level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n'
        captured: dict = {}

        def _fake_run(binding, role, args, timeout=45):
            captured['role'] = role
            captured['args'] = list(args)
            captured['bytes'] = Path(args[0]).read_bytes()
            return {'stdout': captured['stdout'], 'stderr': b'', 'exit_code': 0, 'timed_out': False, 'output_limit': False}

        for text, expect_canary in [
            ('Painted Wolf Code ' + documents.CANARY, True),
            ('Painted Wolf Code', False),
        ]:
            captured['stdout'] = (header + '5\t1\t1\t1\t1\t1\t24\t24\t900\t40\t99\t' + text + '\n').encode()
            with patch.object(documents, 'run', side_effect=_fake_run):
                facts, _ = documents.read_pixels({'install_root': '/selected'}, white_png)
            self.assertEqual(captured['role'], 'ocr-observer')
            self.assertTrue(captured['args'][0].endswith('.pgm'))
            self.assertEqual(captured['bytes'], b'P5\n1 1\n255\n\xff')
            self.assertIn('tessedit_create_tsv=1', captured['args'])
            self.assertIn('tessedit_create_txt=0', captured['args'])
            self.assertNotIn('tsv', captured['args'])
            self.assertTrue(facts['public_heading_read'])
            self.assertIs(facts['fixture_canary_read'], expect_canary)

    def test_png_to_pgm_negative_controls_and_decoder_paths(self):
        import builtins
        import struct
        import sys
        import types
        import zlib

        def _chunk(tag: bytes, data: bytes) -> bytes:
            return struct.pack('>I', len(data)) + tag + data + struct.pack('>I', zlib.crc32(tag + data) & 0xFFFFFFFF)

        def _make_png(w: int, h: int, color_type: int, scanline: bytes) -> bytes:
            return (
                b'\x89PNG\r\n\x1a\n'
                + _chunk(b'IHDR', struct.pack('>IIBBBBB', w, h, 8, color_type, 0, 0, 0))
                + _chunk(b'IDAT', zlib.compress(scanline))
                + _chunk(b'IEND', b'')
            )

        # Pre-decode IHDR bounds & corruption checks (no decoder invoked).
        good_1x1 = _make_png(1, 1, 2, b'\x00\xff\xff\xff')
        bad_crc = bytearray(good_1x1)
        bad_crc[32] ^= 0xFF
        bomb_dim = b'\x89PNG\r\n\x1a\n' + _chunk(b'IHDR', struct.pack('>IIBBBBB', 9000, 1, 8, 2, 0, 0, 0))
        bomb_pixels = b'\x89PNG\r\n\x1a\n' + _chunk(b'IHDR', struct.pack('>IIBBBBB', 5000, 5000, 8, 2, 0, 0, 0))
        zero_dim = b'\x89PNG\r\n\x1a\n' + _chunk(b'IHDR', struct.pack('>IIBBBBB', 0, 1, 8, 2, 0, 0, 0))
        for bad_raw in [
            b'',
            b'\x89PNG\r\n\x1a\n' + b'\x00' * 10,
            b'\x89PNG\r\n\x1a\n' + b'\x00' * (documents.MAX_PNG_BYTES + 1),
            b'NOTAPNG!' + b'\x00' * 40,
            bytes(bad_crc),
            bomb_dim,
            bomb_pixels,
            zero_dim,
        ]:
            with self.subTest(size=len(bad_raw)), self.assertRaises(ValueError):
                documents._png_to_pgm(bad_raw)

        # Corrupted zlib IDAT fails closed with ValueError under GdkPixbuf.
        corrupt_idat = (
            b'\x89PNG\r\n\x1a\n'
            + _chunk(b'IHDR', struct.pack('>IIBBBBB', 1, 1, 8, 2, 0, 0, 0))
            + _chunk(b'IDAT', b'not-valid-zlib')
            + _chunk(b'IEND', b'')
        )
        with self.assertRaises(ValueError):
            documents._png_to_pgm(corrupt_idat)

        # Real RGBA PNG (black at 0% alpha over white -> 255) exercises 4-channel alpha compositing.
        rgba_png = _make_png(1, 1, 6, b'\x00\x00\x00\x00\x00')
        self.assertEqual(documents._png_to_pgm(rgba_png), b'P5\n1 1\n255\n\xff')

        # Fake GdkPixbuf covers 1-channel grayscale, pixbuf=None, dimension mismatch, and double-error close.
        class _FakePixbuf:
            def __init__(self, w, h, ch, data):
                self._w, self._h, self._ch, self._data = w, h, ch, data

            def get_width(self):
                return self._w

            def get_height(self):
                return self._h

            def get_rowstride(self):
                return self._w * self._ch

            def get_n_channels(self):
                return self._ch

            def get_pixels(self):
                return self._data

        class _FakeLoader:
            def __init__(self, pixbuf=None, fail_write=False, fail_close=False):
                self._pixbuf, self._fail_write, self._fail_close = pixbuf, fail_write, fail_close

            def write(self, _raw):
                if self._fail_write:
                    raise RuntimeError('decode failed')

            def close(self):
                if self._fail_close:
                    raise RuntimeError('close failed')

            def get_pixbuf(self):
                return self._pixbuf

        fake_gdk = SimpleNamespace(PixbufLoader=SimpleNamespace(
            new_with_type=lambda _t: _FakeLoader(_FakePixbuf(1, 1, 1, b'\x80'))))
        with patch.object(documents, '_load_gdk_pixbuf', return_value=fake_gdk):
            self.assertEqual(documents._png_to_pgm(good_1x1), b'P5\n1 1\n255\n\x80')
        for loader in [
            _FakeLoader(None),
            _FakeLoader(_FakePixbuf(2, 1, 3, b'\x00' * 6)),
            _FakeLoader(None, fail_write=True, fail_close=True),
        ]:
            fake_gdk = SimpleNamespace(PixbufLoader=SimpleNamespace(new_with_type=lambda _t, l=loader: l))
            with patch.object(documents, '_load_gdk_pixbuf', return_value=fake_gdk), self.assertRaises(ValueError):
                documents._png_to_pgm(good_1x1)

        # _load_gdk_pixbuf returns None when gi is unavailable.
        real_import = builtins.__import__

        def _no_gi(name, *args, **kwargs):
            if name == 'gi':
                raise ImportError('no gi')
            return real_import(name, *args, **kwargs)

        with patch.object(builtins, '__import__', side_effect=_no_gi):
            self.assertIsNone(documents._load_gdk_pixbuf())

        # PIL fallback when GdkPixbuf is absent: missing PIL fails closed.
        def _no_pil(name, *args, **kwargs):
            if name == 'PIL' or name.startswith('PIL.'):
                raise ImportError('no PIL')
            return real_import(name, *args, **kwargs)

        with patch.object(documents, '_load_gdk_pixbuf', return_value=None), \
                patch.object(builtins, '__import__', side_effect=_no_pil), \
                self.assertRaises(ValueError):
            documents._png_to_pgm(good_1x1)

        # PIL fallback happy RGBA composite, dimension mismatch, and decode error.
        class _FakePilImage:
            def __init__(self, size=(1, 1), mode='RGBA', data=b'\xff'):
                self.size, self.mode, self.info = size, mode, {}
                self.width, self.height = size
                self._data = data

            def convert(self, mode):
                return _FakePilImage(self.size, mode, self._data)

            def tobytes(self):
                return self._data

        fake_image_mod = types.ModuleType('PIL.Image')
        fake_image_mod.open = lambda _bio: _FakePilImage((1, 1), 'RGBA', b'\xee')
        fake_image_mod.new = lambda mode, size, _color: _FakePilImage(size, mode, b'\xff')
        fake_image_mod.alpha_composite = lambda _bg, fg: fg
        fake_pil_pkg = types.ModuleType('PIL')
        fake_pil_pkg.Image = fake_image_mod
        with patch.object(documents, '_load_gdk_pixbuf', return_value=None), \
                patch.dict(sys.modules, {'PIL': fake_pil_pkg, 'PIL.Image': fake_image_mod}):
            self.assertEqual(documents._png_to_pgm(good_1x1), b'P5\n1 1\n255\n\xee')
            fake_image_mod.open = lambda _bio: _FakePilImage((2, 2), 'RGB', b'\x00' * 4)
            with self.assertRaises(ValueError):
                documents._png_to_pgm(good_1x1)
            fake_image_mod.open = lambda _bio: (_ for _ in ()).throw(OSError('corrupt'))
            with self.assertRaises(ValueError):
                documents._png_to_pgm(good_1x1)

    def test_positive_canary_control_fails_on_loss_of_ocr_sensitivity_and_never_logs_raw_canary(self):
        fixture_svg = documents.CANARY_SVG
        header = 'level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n'

        def _fake_tsv(text: str) -> dict:
            return {'stdout': (header + '5\t1\t1\t1\t1\t1\t24\t24\t900\t40\t99\t' + text + '\n').encode(),
                    'stderr': b'', 'exit_code': 0, 'timed_out': False, 'output_limit': False}

        with patch.object(documents, '_svg_to_png', return_value=b'PGM-bytes') as svg_render, \
                patch.object(documents, 'run', return_value=_fake_tsv('Painted Wolf Code ' + documents.CANARY)):
            report = documents.verify_positive_canary_control({'install_root': '/selected'}, fixture_svg)
        svg_render.assert_called_once_with(fixture_svg)
        self.assertTrue(report['public_heading_read'])
        self.assertTrue(report['fixture_canary_read'])
        self.assertEqual(report['source_fixture_sha256'], hashlib.sha256(fixture_svg).hexdigest())
        self.assertNotIn(documents.CANARY, repr(report))

        # Loss of OCR sensitivity (missing canary or missing heading) must fail the case.
        for insensitive_text in ('Painted Wolf Code', 'unrelated text', documents.CANARY):
            with self.subTest(text=insensitive_text), \
                    patch.object(documents, '_svg_to_png', return_value=b'PGM-bytes'), \
                    patch.object(documents, 'run', return_value=_fake_tsv(insensitive_text)), \
                    self.assertRaises(ValueError):
                documents.verify_positive_canary_control({'install_root': '/selected'}, fixture_svg)

        # Deterministic SVG -> PNG -> PGM pipeline via _svg_to_png + _png_to_pgm + inline TSV config
        # using a valid 1x1 RGB PNG and asserting raw inputs across both loader seams.
        import struct
        import zlib

        def _png_chunk(tag: bytes, data: bytes) -> bytes:
            body = tag + data
            return struct.pack('>I', len(data)) + body + struct.pack('>I', zlib.crc32(body) & 0xFFFFFFFF)

        controlled_png = (
            b'\x89PNG\r\n\x1a\n'
            + _png_chunk(b'IHDR', struct.pack('>IIBBBBB', 1, 1, 8, 2, 0, 0, 0))
            + _png_chunk(b'IDAT', zlib.compress(b'\x00\xee\xee\xee'))
            + _png_chunk(b'IEND', b'')
        )
        loader_inputs: list[tuple[str, bytes]] = []

        class _ControlledPixbuf:
            def __init__(self, png_bytes=b''):
                self._png_bytes = png_bytes

            def get_width(self):
                return 1

            def get_height(self):
                return 1

            def get_rowstride(self):
                return 3

            def get_n_channels(self):
                return 3

            def get_pixels(self):
                return b'\xee\xee\xee'

            def save_to_bufferv(self, *_args):
                return (True, self._png_bytes)

        class _ControlledLoader:
            def __init__(self, kind):
                self._kind = kind
                self._buf = bytearray()

            def write(self, raw):
                self._buf.extend(raw)

            def close(self):
                loader_inputs.append((self._kind, bytes(self._buf)))

            def get_pixbuf(self):
                return _ControlledPixbuf(controlled_png if self._kind == 'svg' else b'')

        controlled_gdk = SimpleNamespace(
            PixbufLoader=SimpleNamespace(new_with_type=lambda kind: _ControlledLoader(kind))
        )
        captured: dict = {}

        def _capture_ocr(binding, role, args, timeout=45):
            captured['role'] = role
            captured['args'] = list(args)
            captured['pgm_bytes'] = Path(args[0]).read_bytes()
            return _fake_tsv('Painted Wolf Code ' + documents.CANARY)

        with patch.object(documents, '_load_gdk_pixbuf', return_value=controlled_gdk), \
                patch.object(documents, 'run', side_effect=_capture_ocr):
            real_report = documents.verify_positive_canary_control({'install_root': '/selected'}, fixture_svg)
        self.assertEqual(loader_inputs, [('svg', fixture_svg), ('png', controlled_png)])
        self.assertEqual(captured['role'], 'ocr-observer')
        self.assertEqual(captured['pgm_bytes'], b'P5\n1 1\n255\n\xee')
        self.assertIn('tessedit_create_tsv=1', captured['args'])
        self.assertIn('tessedit_create_txt=0', captured['args'])
        self.assertEqual(real_report['rendered_png_sha256'], hashlib.sha256(controlled_png).hexdigest())
        self.assertTrue(real_report['public_heading_read'])
        self.assertTrue(real_report['fixture_canary_read'])
        self.assertNotIn(documents.CANARY, repr(real_report))

        # _svg_to_png negative controls: size bounds, missing GdkPixbuf, write/close failure,
        # None pixbuf, oversized dimensions, and failed PNG encoding.
        for bad_svg in (b'', b'x' * (documents.MAX_PNG_BYTES + 1)):
            with self.assertRaises(ValueError):
                documents._svg_to_png(bad_svg)
        with patch.object(documents, '_load_gdk_pixbuf', return_value=None), self.assertRaises(ValueError):
            documents._svg_to_png(fixture_svg)

        class _SvgPixbuf:
            def __init__(self, w, h, save_res=(True, b'')):
                self._w, self._h, self._save_res = w, h, save_res

            def get_width(self):
                return self._w

            def get_height(self):
                return self._h

            def save_to_bufferv(self, *_args):
                return self._save_res

        class _SvgLoader:
            def __init__(self, pixbuf=None, fail_write=False, fail_close=False):
                self._pixbuf, self._fail_write, self._fail_close = pixbuf, fail_write, fail_close

            def write(self, _raw):
                if self._fail_write:
                    raise RuntimeError('bad svg')

            def close(self):
                if self._fail_close:
                    raise RuntimeError('close failed')

            def get_pixbuf(self):
                return self._pixbuf

        for loader in [
            _SvgLoader(None, fail_write=True, fail_close=True),
            _SvgLoader(None),
            _SvgLoader(_SvgPixbuf(9000, 1)),
            _SvgLoader(_SvgPixbuf(1, 1, (False, b''))),
        ]:
            fake_gdk = SimpleNamespace(PixbufLoader=SimpleNamespace(new_with_type=lambda _t, l=loader: l))
            with patch.object(documents, '_load_gdk_pixbuf', return_value=fake_gdk), self.assertRaises(ValueError):
                documents._svg_to_png(fixture_svg)


if __name__ == '__main__':
    unittest.main()

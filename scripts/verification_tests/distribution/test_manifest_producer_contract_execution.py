"""Regeneration guards the same canonical corpus all languages consume."""
import base64
import json
from pathlib import Path
import tempfile
import unittest
from typing import get_type_hints

from linux_release.payload_inventory import PayloadEntry

from verification_tests.distribution.manifest_fixture import ARCHITECTURES, FIXTURE, ROOT, PRODUCER, generate, relocate
from verification_tests.distribution.test_nixos_apparmor_execution import APPARMOR
from artifact_paths import artifact_root


class ProducerReaderContractTests(unittest.TestCase):
    def test_real_producer_regenerates_every_shared_manifest_byte(self):
        for architecture in ARCHITECTURES:
            with self.subTest(architecture=architecture), tempfile.TemporaryDirectory() as temporary:
                actual = generate(Path(temporary), architecture)
                schema = json.loads((ROOT / 'packaging/linux/manifest/manifest.schema.json').read_bytes())
                document = json.loads(actual)
                self.assertEqual(schema['properties']['format_version']['const'], PRODUCER.FORMAT_VERSION)
                self.assertEqual(set(document), set(schema['required']))
                self.assertEqual(document['format_version'], schema['properties']['format_version']['const'])
                path = FIXTURE / (architecture + '.json')
                self.assertTrue(path.is_file(), 'Producer fixture to retain: ' + architecture + ':' + base64.b64encode(actual).decode())
                if path.read_bytes() != actual:
                    generated = artifact_root(ROOT) / 'manifest-fixtures' / path.name
                    generated.parent.mkdir(parents=True, exist_ok=True)
                    generated.write_bytes(actual)
                    self.fail('Regenerated shared corpus: ' + str(generated))

    def test_payload_field_types_and_required_values_follow_the_manifest(self):
        schema = json.loads((FIXTURE.parent / 'manifest.schema.json').read_bytes())
        item = schema['properties']['payload']['items']
        required = set(item['required'])
        hints = get_type_hints(PayloadEntry)
        self.assertFalse(item['additionalProperties'])
        self.assertEqual(set(item['properties']), required)
        self.assertEqual(set(hints), required)
        self.assertEqual(PayloadEntry.__required_keys__, required)
        for key, prop in item['properties'].items():
            if 'enum' in prop:
                self.assertTrue(prop['enum'] and all(type(token) is str for token in prop['enum']))
                expected = str
            else:
                types = prop['type']
                if isinstance(types, str):
                    types = [types]
                expected, = ({'integer': int, 'string': str}[kind] for kind in types if kind != 'null')
                if 'null' in types:
                    expected = expected | None
            self.assertEqual(hints[key], expected, key)

        for arch in ARCHITECTURES:
            document = json.loads((FIXTURE / (arch + '.json')).read_bytes())
            PRODUCER.validate(document)
            seen = set()
            for index, row in enumerate(document['payload']):
                self.assertEqual(set(row), required)
                if row['kind'] == 'file' and row['mode'] & 0o111:
                    continue  # Zero mode is legal only for non-executable files.
                if row['kind'] in seen:
                    continue
                seen.add(row['kind'])
                variants = [('unknown key', dict(row, extra=True))]
                if row['kind'] == 'file':
                    payload = document['payload'].copy()
                    payload[index] = dict(row, mode=0)
                    PRODUCER.validate({**document, 'payload': payload})
                    variants.extend((f'mode {invalid!r}', dict(row, mode=invalid))
                                    for invalid in (-1, 512, 0.5, '0'))
                for field, value in row.items():
                    variants.append(('missing ' + field, {k: v for k, v in row.items() if k != field}))
                    variants.append(('boolean ' + field, {**row, field: True}))
                    if value is not None:
                        variants.append(('null ' + field, {**row, field: None}))
                for label, bad in variants:
                    with self.subTest(arch=arch, kind=row['kind'], mutation=label):
                        payload = document['payload'].copy()
                        payload[index] = bad
                        with self.assertRaises(ValueError):
                            PRODUCER.validate({**document, 'payload': payload})
            self.assertEqual(seen, set(item['properties']['kind']['enum']))

    def test_apparmor_admits_the_producer_seal_and_refuses_changed_identity(self):
        for architecture in ARCHITECTURES:
            with self.subTest(architecture=architecture), tempfile.TemporaryDirectory() as temporary:
                package = Path(temporary).resolve() / 'generation'
                root = package / 'lib/painted-wolf-code'
                engine = root / 'bin/pw'
                engine.parent.mkdir(parents=True)
                data = (FIXTURE / (architecture + '.elf')).read_bytes()
                engine.write_bytes(data)
                engine.chmod(0o755)
                canonical = json.loads((FIXTURE / (architecture + '.json')).read_bytes())
                document = relocate(canonical, root)
                path = root / 'manifest.json'
                path.write_text(json.dumps(document))
                self.assertIn(str(engine), APPARMOR.profile(package))
                for mutation in ['unknown version', 'missing seal', 'changed bytes']:
                    with self.subTest(mutation=mutation):
                        bad = relocate(canonical, root)
                        engine.write_bytes(data)
                        if mutation == 'unknown version':
                            bad['format_version'] = 99
                        elif mutation == 'missing seal':
                            del bad['payload']
                        else:
                            changed = bytearray(data)
                            changed[32] ^= 1
                            engine.write_bytes(changed)
                        path.write_text(json.dumps(bad))
                        with self.assertRaises(ValueError):
                            APPARMOR.profile(package)

    def test_shared_manifest_size_boundaries_accept_over_one_mib_and_exact_limit_only(self):
        raw = (FIXTURE / 'x86_64.json').read_bytes()
        limit = PRODUCER.MAX_MANIFEST_BYTES
        self.assertEqual(limit, 16 << 20)

        def pad_to(size: int) -> bytes:
            return raw + b' ' * (size - len(raw))

        with tempfile.TemporaryDirectory() as temporary:
            temp = Path(temporary)
            for accepted_size in ((1 << 20) + 1, limit):
                with self.subTest(accepted_size=accepted_size):
                    manifest_path = temp / f'manifest-{accepted_size}.json'
                    manifest_path.write_bytes(pad_to(accepted_size))
                    loaded = json.loads(PRODUCER.read_manifest_bytes(manifest_path))
                    PRODUCER.validate(loaded)
                    self.assertEqual(loaded['architecture'], 'x86_64')

            oversized_path = temp / 'manifest-oversized.json'
            oversized_path.write_bytes(pad_to(limit + 1))
            with self.assertRaises(ValueError):
                PRODUCER.read_manifest_bytes(oversized_path)

            package = Path(temporary).resolve() / 'generation-size'
            root = package / 'lib/painted-wolf-code'
            engine = root / 'bin/pw'
            engine.parent.mkdir(parents=True)
            engine.write_bytes((FIXTURE / 'x86_64.elf').read_bytes())
            engine.chmod(0o755)
            relocated = json.dumps(relocate(json.loads(raw), root)).encode('utf-8')
            apparmor_manifest = root / 'manifest.json'
            for accepted_size in ((1 << 20) + 1, limit):
                apparmor_manifest.write_bytes(relocated + b' ' * (accepted_size - len(relocated)))
                self.assertIn(str(engine), APPARMOR.profile(package))
            apparmor_manifest.write_bytes(relocated + b' ' * (limit + 1 - len(relocated)))
            with self.assertRaises(ValueError):
                APPARMOR.profile(package)

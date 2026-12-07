"""Resilient macOS DMG creation retries transient hdiutil Resource busy races cleanly."""
from pathlib import Path
import plistlib
import subprocess
import tempfile
import unittest

import macos_dmg_bundle


def _proc(rc: int = 0, stdout: bytes = b'', stderr: bytes = b'') -> subprocess.CompletedProcess[bytes]:
    return subprocess.CompletedProcess(args=[], returncode=rc, stdout=stdout, stderr=stderr)


class MacOSDMGBundleTests(unittest.TestCase):
    def test_parse_competing_mounts_matches_only_target_volume_and_numbered_duplicates(self):
        payload = plistlib.dumps({
            'images': [
                {'system-entities': [{'mount-point': '/Volumes/Painted Wolf Code'}]},
                {'system-entities': [{'mount-point': '/Volumes/Painted Wolf Code 1'}]},
                {'system-entities': [{'mount-point': '/Volumes/Painted Wolf Code Other'}]},
                {'system-entities': [{'mount-point': '/Volumes/Macintosh HD'}]},
            ],
        })
        self.assertEqual(
            macos_dmg_bundle.parse_competing_mounts(payload, 'Painted Wolf Code'),
            ['/Volumes/Painted Wolf Code', '/Volumes/Painted Wolf Code 1'],
        )

    def test_transient_resource_busy_retries_with_hygiene_and_signs_final_dmg(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            app = root / 'Painted Wolf Code.app'
            app.mkdir()
            dmg_dir = root / 'dmg'
            dmg_dir.mkdir()
            stale_rw = dmg_dir / 'rw.999.Painted Wolf Code.dmg'
            stale_rw.write_bytes(b'stale')
            out_dmg = dmg_dir / 'Painted Wolf Code_1.0.3_aarch64.dmg'

            plist_with_mount = plistlib.dumps({
                'images': [{'system-entities': [{'mount-point': '/Volumes/Painted Wolf Code'}]}]
            })
            empty_plist = plistlib.dumps({'images': []})

            calls: list[list[str]] = []
            sleeps: list[float] = []
            create_attempts = 0
            staged_checks: dict[str, bool] = {}

            def fake_run(argv):
                nonlocal create_attempts
                cmd = list(argv)
                calls.append(cmd)
                if cmd[0] == 'ditto':
                    Path(cmd[2]).mkdir(parents=True, exist_ok=True)
                    return _proc(0)
                if cmd[:3] == ['hdiutil', 'info', '-plist']:
                    return _proc(0, stdout=plist_with_mount if create_attempts == 0 else empty_plist)
                if cmd[:2] == ['hdiutil', 'detach']:
                    return _proc(0)
                if cmd[:2] == ['hdiutil', 'create']:
                    create_attempts += 1
                    src_dir = Path(cmd[cmd.index('-srcfolder') + 1])
                    staged_checks['metadata_never_index'] = (src_dir / '.metadata_never_index').is_file()
                    staged_checks['applications_symlink'] = (src_dir / 'Applications').is_symlink()
                    self.assertFalse(stale_rw.exists(), 'stale rw.*.dmg must be cleaned before hdiutil create')
                    if create_attempts < 3:
                        out_dmg.write_bytes(b'partial')
                        return _proc(1, stderr=b'hdiutil: create failed - Resource busy\n')
                    out_dmg.write_bytes(b'udzo-dmg')
                    return _proc(0)
                if cmd[0] == 'codesign':
                    return _proc(0)
                raise AssertionError(f'unexpected command: {cmd}')

            result = macos_dmg_bundle.build_dmg(
                app,
                out_dmg,
                'Painted Wolf Code',
                signing_identity='Developer ID Application: Painted Wolf (TEAMID)',
                max_attempts=4,
                backoff_seconds=(2, 5, 10),
                run_fn=fake_run,
                sleep_fn=sleeps.append,
            )

            self.assertEqual(result, out_dmg)
            self.assertEqual(create_attempts, 3)
            self.assertEqual(sleeps, [2, 5])
            self.assertTrue(staged_checks['metadata_never_index'])
            self.assertTrue(staged_checks['applications_symlink'])
            self.assertIn(['hdiutil', 'detach', '/Volumes/Painted Wolf Code', '-quiet'], calls)
            self.assertIn([
                'codesign', '--force', '--timestamp', '-s',
                'Developer ID Application: Painted Wolf (TEAMID)', str(out_dmg),
            ], calls)

    def test_non_transient_hdiutil_error_fails_immediately_without_retry(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            app = root / 'Painted Wolf Code.app'
            app.mkdir()
            out_dmg = root / 'dmg' / 'out.dmg'
            sleeps: list[float] = []
            create_calls = 0

            def fake_run(argv):
                nonlocal create_calls
                if argv[0] == 'ditto':
                    Path(argv[2]).mkdir(parents=True, exist_ok=True)
                    return _proc(0)
                if argv[:3] == ['hdiutil', 'info', '-plist']:
                    return _proc(0, stdout=plistlib.dumps({'images': []}))
                if argv[:2] == ['hdiutil', 'create']:
                    create_calls += 1
                    return _proc(1, stderr=b'hdiutil: create failed - No space left on device\n')
                raise AssertionError(f'unexpected command: {argv}')

            with self.assertRaisesRegex(RuntimeError, 'attempt 1/4.*No space left on device'):
                macos_dmg_bundle.build_dmg(
                    app, out_dmg, 'Painted Wolf Code', run_fn=fake_run, sleep_fn=sleeps.append
                )
            self.assertEqual(create_calls, 1)
            self.assertEqual(sleeps, [])

    def test_exhausting_retries_on_persistent_resource_busy_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            app = root / 'Painted Wolf Code.app'
            app.mkdir()
            out_dmg = root / 'dmg' / 'out.dmg'
            sleeps: list[float] = []
            create_calls = 0

            def fake_run(argv):
                nonlocal create_calls
                if argv[0] == 'ditto':
                    Path(argv[2]).mkdir(parents=True, exist_ok=True)
                    return _proc(0)
                if argv[:3] == ['hdiutil', 'info', '-plist']:
                    return _proc(0, stdout=plistlib.dumps({'images': []}))
                if argv[:2] == ['hdiutil', 'create']:
                    create_calls += 1
                    return _proc(1, stderr=b'hdiutil: create failed - Resource busy\n')
                raise AssertionError(f'unexpected command: {argv}')

            with self.assertRaisesRegex(RuntimeError, 'attempt 3/3.*Resource busy'):
                macos_dmg_bundle.build_dmg(
                    app, out_dmg, 'Painted Wolf Code',
                    max_attempts=3, backoff_seconds=(1, 2), run_fn=fake_run, sleep_fn=sleeps.append,
                )
            self.assertEqual(create_calls, 3)
            self.assertEqual(sleeps, [1, 2])

    def test_unsigned_dash_identity_skips_codesign(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            app = root / 'Painted Wolf Code.app'
            app.mkdir()
            out_dmg = root / 'dmg' / 'out.dmg'
            calls: list[list[str]] = []

            def fake_run(argv):
                calls.append(list(argv))
                if argv[0] == 'ditto':
                    Path(argv[2]).mkdir(parents=True, exist_ok=True)
                    return _proc(0)
                if argv[:3] == ['hdiutil', 'info', '-plist']:
                    return _proc(0, stdout=plistlib.dumps({'images': []}))
                if argv[:2] == ['hdiutil', 'create']:
                    out_dmg.write_bytes(b'udzo-dmg')
                    return _proc(0)
                raise AssertionError(f'unexpected command: {argv}')

            macos_dmg_bundle.build_dmg(app, out_dmg, 'Painted Wolf Code', signing_identity='-', run_fn=fake_run)
            self.assertFalse(any(c[0] == 'codesign' for c in calls))


if __name__ == '__main__':
    unittest.main()

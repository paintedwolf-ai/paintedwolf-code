"""Resilient macOS DMG creation retries transient hdiutil Resource busy races without touching unrelated mounts or files."""
from pathlib import Path
import plistlib
import subprocess
import tempfile
import unittest

import macos_dmg_bundle


def _proc(rc: int = 0, stdout: bytes = b'', stderr: bytes = b'') -> subprocess.CompletedProcess[bytes]:
    return subprocess.CompletedProcess(args=[], returncode=rc, stdout=stdout, stderr=stderr)


class MacOSDMGBundleTests(unittest.TestCase):
    def test_parse_owned_image_mounts_ignores_unrelated_same_name_mount(self):
        with tempfile.TemporaryDirectory() as tmp:
            owned = Path(tmp) / 'attempt-1.dmg'
            unrelated = Path(tmp) / 'other-user-image.dmg'
            payload = plistlib.dumps({
                'images': [
                    {
                        'image-path': str(unrelated),
                        'system-entities': [{'mount-point': '/Volumes/Painted Wolf Code'}],
                    },
                    {
                        'image-path': str(owned),
                        'system-entities': [{'mount-point': '/Volumes/Painted Wolf Code 1'}],
                    },
                ],
            })
            self.assertEqual(
                macos_dmg_bundle.parse_owned_image_mounts(payload, owned),
                ['/Volumes/Painted Wolf Code 1'],
            )

    def test_transient_resource_busy_retries_while_preserving_unrelated_same_name_mount_and_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            app = root / 'Painted Wolf Code.app'
            app.mkdir()
            dmg_dir = root / 'dmg'
            dmg_dir.mkdir()
            unowned_rw = dmg_dir / 'rw.999.Painted Wolf Code.dmg'
            unowned_rw.write_bytes(b'unowned-keep-me')
            out_dmg = dmg_dir / 'Painted Wolf Code_1.0.3_aarch64.dmg'

            calls: list[list[str]] = []
            sleeps: list[float] = []
            create_attempts = 0
            staged_checks: dict[str, bool] = {}
            last_attempt_dmg: list[Path] = []

            def fake_run(argv):
                nonlocal create_attempts
                cmd = list(argv)
                calls.append(cmd)
                if cmd[0] == 'ditto':
                    Path(cmd[2]).mkdir(parents=True, exist_ok=True)
                    return _proc(0)
                if cmd[:3] == ['hdiutil', 'info', '-plist']:
                    # Unrelated mount shares the exact same volume display name "/Volumes/Painted Wolf Code",
                    # while only attempt-1.dmg (owned by this invocation) is mounted at "/Volumes/Painted Wolf Code 1".
                    images = [
                        {
                            'image-path': str(root / 'unrelated-other.dmg'),
                            'system-entities': [{'mount-point': '/Volumes/Painted Wolf Code'}],
                        },
                    ]
                    if create_attempts == 1 and last_attempt_dmg:
                        images.append({
                            'image-path': str(last_attempt_dmg[-1]),
                            'system-entities': [{'mount-point': '/Volumes/Painted Wolf Code 1'}],
                        })
                    return _proc(0, stdout=plistlib.dumps({'images': images}))
                if cmd[:2] == ['hdiutil', 'detach']:
                    return _proc(0)
                if cmd[:2] == ['hdiutil', 'create']:
                    create_attempts += 1
                    src_dir = Path(cmd[cmd.index('-srcfolder') + 1])
                    attempt_path = Path(cmd[-1])
                    last_attempt_dmg.append(attempt_path)
                    staged_checks['metadata_never_index'] = (src_dir / '.metadata_never_index').is_file()
                    staged_checks['applications_symlink'] = (src_dir / 'Applications').is_symlink()
                    if create_attempts < 3:
                        attempt_path.write_bytes(b'partial-owned')
                        return _proc(1, stderr=b'hdiutil: create failed - Resource busy\n')
                    attempt_path.write_bytes(b'udzo-dmg')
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
            self.assertEqual(out_dmg.read_bytes(), b'udzo-dmg')
            self.assertEqual(create_attempts, 3)
            self.assertEqual(sleeps, [2, 5])
            self.assertTrue(staged_checks['metadata_never_index'])
            self.assertTrue(staged_checks['applications_symlink'])
            # Unrelated same-name mount MUST survive untouched; only the owned attempt image mount may be detached.
            detached_targets = [c[2] for c in calls if c[:2] == ['hdiutil', 'detach']]
            self.assertEqual(detached_targets, ['/Volumes/Painted Wolf Code 1'])
            self.assertNotIn('/Volumes/Painted Wolf Code', detached_targets)
            # Unowned rw.*.dmg in the output directory MUST survive untouched.
            self.assertTrue(unowned_rw.exists())
            self.assertEqual(unowned_rw.read_bytes(), b'unowned-keep-me')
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
            self.assertFalse(out_dmg.exists())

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
            self.assertFalse(out_dmg.exists())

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
                    Path(argv[-1]).write_bytes(b'udzo-dmg')
                    return _proc(0)
                raise AssertionError(f'unexpected command: {argv}')

            macos_dmg_bundle.build_dmg(app, out_dmg, 'Painted Wolf Code', signing_identity='-', run_fn=fake_run)
            self.assertFalse(any(c[0] == 'codesign' for c in calls))
            self.assertEqual(out_dmg.read_bytes(), b'udzo-dmg')


if __name__ == '__main__':
    unittest.main()

"""Resilient macOS DMG wrapper retries transient hdiutil Resource busy errors while preserving Tauri layout and unrelated mounts/files."""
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
            owned = Path(tmp) / 'rw.123.Painted Wolf Code.dmg'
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

    def test_transient_resource_busy_retries_while_preserving_unrelated_same_name_mount_and_preexisting_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            dmg_dir = root / 'dmg'
            dmg_dir.mkdir()
            preexisting_rw = dmg_dir / 'rw.999.Painted Wolf Code.dmg'
            preexisting_rw.write_bytes(b'unowned-keep-me')
            created_rw = dmg_dir / 'rw.1001.Painted Wolf Code.dmg'
            out_dmg = dmg_dir / 'Painted Wolf Code_1.0.3_aarch64.dmg'

            calls: list[list[str]] = []
            sleeps: list[float] = []
            attempts = 0

            def fake_run(argv, cwd=None):
                nonlocal attempts
                cmd = list(argv)
                calls.append(cmd)
                if cmd[:3] == ['hdiutil', 'info', '-plist']:
                    # Unrelated mount shares the exact same display name "/Volumes/Painted Wolf Code",
                    # while only our newly created rw.1001 image is mounted at "/Volumes/Painted Wolf Code 1".
                    images = [
                        {
                            'image-path': str(root / 'unrelated-other.dmg'),
                            'system-entities': [{'mount-point': '/Volumes/Painted Wolf Code'}],
                        },
                    ]
                    if attempts == 1:
                        images.append({
                            'image-path': str(created_rw),
                            'system-entities': [{'mount-point': '/Volumes/Painted Wolf Code 1'}],
                        })
                    return _proc(0, stdout=plistlib.dumps({'images': images}))
                if cmd[:2] == ['hdiutil', 'detach']:
                    return _proc(0)
                if cmd[:3] == ['bun', 'run', 'tauri']:
                    attempts += 1
                    if attempts < 3:
                        created_rw.write_bytes(b'partial-owned')
                        return _proc(1, stderr=b'error running bundle_dmg.sh: hdiutil: create failed - Resource busy\n')
                    out_dmg.write_bytes(b'tauri-configured-dmg')
                    return _proc(0)
                raise AssertionError(f'unexpected command: {cmd}')

            res = macos_dmg_bundle.run_tauri_dmg_bundle(
                ['bun', 'run', 'tauri', 'bundle', '--bundles', 'dmg'],
                dmg_dir,
                cwd=root,
                max_attempts=4,
                backoff_seconds=(2, 5, 10),
                run_fn=fake_run,
                sleep_fn=sleeps.append,
            )

            self.assertEqual(res.returncode, 0)
            self.assertEqual(attempts, 3)
            self.assertEqual(sleeps, [2, 5])
            self.assertTrue(out_dmg.exists())
            # Newly created failed rw.1001 image was detached and removed; preexisting rw.999 survived untouched.
            self.assertFalse(created_rw.exists())
            self.assertTrue(preexisting_rw.exists())
            self.assertEqual(preexisting_rw.read_bytes(), b'unowned-keep-me')
            detached_targets = [c[2] for c in calls if c[:2] == ['hdiutil', 'detach']]
            self.assertEqual(detached_targets, ['/Volumes/Painted Wolf Code 1'])
            self.assertNotIn('/Volumes/Painted Wolf Code', detached_targets)

    def test_non_transient_error_fails_immediately_without_retry(self):
        with tempfile.TemporaryDirectory() as tmp:
            dmg_dir = Path(tmp) / 'dmg'
            dmg_dir.mkdir()
            sleeps: list[float] = []
            attempts = 0

            def fake_run(argv, cwd=None):
                nonlocal attempts
                if argv[:3] == ['bun', 'run', 'tauri']:
                    attempts += 1
                    return _proc(1, stderr=b'hdiutil: create failed - No space left on device\n')
                raise AssertionError(f'unexpected command: {argv}')

            with self.assertRaisesRegex(RuntimeError, 'attempt 1/4.*No space left on device'):
                macos_dmg_bundle.run_tauri_dmg_bundle(
                    ['bun', 'run', 'tauri', 'bundle', '--bundles', 'dmg'],
                    dmg_dir,
                    run_fn=fake_run,
                    sleep_fn=sleeps.append,
                )
            self.assertEqual(attempts, 1)
            self.assertEqual(sleeps, [])

    def test_exhausting_retries_on_persistent_resource_busy_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            dmg_dir = Path(tmp) / 'dmg'
            dmg_dir.mkdir()
            sleeps: list[float] = []
            attempts = 0

            def fake_run(argv, cwd=None):
                nonlocal attempts
                if argv[:3] == ['bun', 'run', 'tauri']:
                    attempts += 1
                    return _proc(1, stderr=b'hdiutil: create failed - Resource busy\n')
                raise AssertionError(f'unexpected command: {argv}')

            with self.assertRaisesRegex(RuntimeError, 'attempt 3/3.*Resource busy'):
                macos_dmg_bundle.run_tauri_dmg_bundle(
                    ['bun', 'run', 'tauri', 'bundle', '--bundles', 'dmg'],
                    dmg_dir,
                    max_attempts=3,
                    backoff_seconds=(1, 2),
                    run_fn=fake_run,
                    sleep_fn=sleeps.append,
                )
            self.assertEqual(attempts, 3)
            self.assertEqual(sleeps, [1, 2])


if __name__ == '__main__':
    unittest.main()

"""Actual application identity and platform-owner boundaries fail closed."""
import io
import os
import tempfile
from pathlib import Path
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from scripts.linux_release.installed_cases.app import engine_image, InstalledApp
from scripts.linux_release.installed_cases.records import CaseUnavailable, CaseFailed
from scripts.linux_release.campaign.environment import graphical_session, gnome_owner


class InstalledAppTests(unittest.TestCase):
    def test_nondumpable_engine_uses_only_fixed_read_only_image_observer(self):
        identity = {"pid": 321, "parent_pid": 123, "start_time_ticks": 456}
        result = SimpleNamespace(returncode=0, stdout=b"1:2:3\n", stderr=b"")
        with patch("scripts.linux_release.installed_cases.app.process_identity", return_value=identity), patch.object(
                Path, "stat", side_effect=PermissionError), patch(
                "scripts.linux_release.installed_cases.app.subprocess.run", return_value=result) as observer:
            self.assertEqual(engine_image(321), (1, 2, 3))
            self.assertEqual(observer.call_args.args[0], ["/usr/bin/sudo", "-n", "/usr/bin/stat", "-L", "-c", "%d:%i:%s", "/proc/321/exe"])
            result.stdout = b"unstructured image prose"
            with self.assertRaises(ValueError):
                engine_image(321)
            result.returncode = 1
            with self.assertRaises(CaseUnavailable):
                engine_image(321)

    def test_image_observer_rejects_pid_reuse(self):
        with patch("scripts.linux_release.installed_cases.app.process_identity", side_effect=[{"start_time_ticks": 1}, {"start_time_ticks": 2}]), patch.object(
                Path, "stat", return_value=SimpleNamespace(st_dev=1, st_ino=2, st_size=3)):
            with self.assertRaises(ValueError):
                engine_image(321)

    def test_empty_logind_desktop_requires_actual_typed_compositor_owner(self):
        listing = {"exit_code": 0, "stdout": "1 1000 tester seat0\n"}
        details = {"exit_code": 0, "stdout": "User=1000\nActive=yes\nRemote=no\nType=wayland\nDesktop=\n"}
        with patch("scripts.linux_release.campaign.environment.os.getuid", return_value=1000), patch(
                "scripts.linux_release.campaign.environment.query", side_effect=[listing, details]), patch(
                "scripts.linux_release.campaign.environment.gnome_owner", return_value={"pid": 2000}) as owner:
            value = graphical_session()
            self.assertEqual(value["Desktop"], "GNOME")
            self.assertEqual(value["DesktopOwner"], {"pid": 2000})
            owner.assert_called_once_with()
        with patch("scripts.linux_release.campaign.environment.query", return_value={"exit_code": 0, "stdout": '{"type":"s","data":["GNOME"]}'}):
            with self.assertRaises(ValueError):
                gnome_owner()

    def test_x11_display_comes_from_the_captured_desktop_when_logind_omits_it(self):
        from scripts.linux_release.installed_cases.app import desktop_display
        owner = {"pid": 321, "start_time_ticks": 42}
        identity = {"pid": 321, "parent_pid": 100, "start_time_ticks": 42}
        session = {"Display": "", "DesktopOwner": owner}
        with patch("scripts.linux_release.installed_cases.app.process_identity", return_value=identity), patch.object(
                Path, "open", return_value=io.BytesIO(b"IGNORED=not-retained\0DISPLAY=:2.0\0")):
            self.assertEqual(desktop_display(session), ":2.0")
        with patch("scripts.linux_release.installed_cases.app.process_identity", return_value=dict(identity, start_time_ticks=43)):
            with self.assertRaises(ValueError):
                desktop_display(session)
        for display in ("remote.example:0", ":0;bad", "", ":0\n"):
            with self.subTest(display=display), self.assertRaises((ValueError, CaseUnavailable)):
                desktop_display({"Display": display})


    def test_observed_product_exit_and_output_overflow_are_failures_not_missing_fixtures(self):
        for code in (-11, 1, 0):
            app = InstalledApp({'artifact': {}, 'source_commit': 'a' * 40})
            app.process = SimpleNamespace(poll=lambda: code)
            with self.subTest(code=code), self.assertRaises(CaseFailed) as captured:
                app.try_ready()
            self.assertNotIsInstance(captured.exception, CaseUnavailable)
            self.assertEqual(captured.exception.observations['exit_code'], code)
            self.assertEqual(captured.exception.streams, {'app-stdout': b'', 'app-stderr': b''})
        app = InstalledApp({'artifact': {}, 'source_commit': 'a' * 40})
        app.process = SimpleNamespace(poll=lambda: None)
        app._overflow.set()
        with self.assertRaises(CaseFailed):
            app.require_running()

    def test_readiness_deadline_rechecks_typed_exit_before_classification(self):
        for code, expected in [(-11, CaseFailed), (None, CaseUnavailable)]:
            app = InstalledApp({'artifact': {}, 'source_commit': 'a' * 40}, timeout=1)
            app.process = SimpleNamespace(poll=lambda: code)
            app.stop = Mock()
            with self.subTest(code=code), patch('scripts.linux_release.installed_cases.app.time.monotonic', side_effect=[0, 2]):
                with self.assertRaises(expected):
                    app.wait_ready()
            app.stop.assert_called_once_with()

    def test_gui_public_health_does_not_require_or_invent_private_token(self):
        identity = {"pid": 321, "parent_pid": 123, "start_time_ticks": 456}
        app = InstalledApp({'artifact': {}, 'source_commit': 'a' * 40})
        app.process = SimpleNamespace(pid=123)
        app.binding = {"install_root": "/opt/app", "images": {"/opt/app/bin/pw": {"device": 1, "inode": 2, "bytes": 3}}}
        api = Mock()
        api.request.return_value = {"status": 200, "body": {"ready": True}}
        with patch('scripts.linux_release.installed_cases.app.process_identity', return_value=identity), patch(
                'scripts.linux_release.installed_cases.app.engine_image', return_value=(1, 2, 3)), patch(
                'scripts.linux_release.installed_cases.app.EngineAPI', return_value=api) as constructor, patch(
                'scripts.linux_release.installed_cases.app.os.open', side_effect=FileNotFoundError):
            self.assertTrue(app._bind_engine({"pid": 321, "port": 12345, "host": "127.0.0.1"}, Path('/unused')))
        constructor.assert_called_once_with(12345)
        api.request.assert_called_once_with('GET', '/health')
        self.assertFalse(app.observations['private_api_available'])

    def test_public_client_refuses_all_private_calls_before_transport(self):
        from scripts.linux_release.installed_cases.app_api import EngineAPI
        api = EngineAPI(12345)
        with patch.object(api._opener, 'open') as transport:
            for method, path, payload in [('GET', '/v1/providers', None), ('POST', '/health', None),
                                           ('GET', '/health?probe=1', None), ('GET', '/health', {})]:
                with self.subTest(method=method, path=path), self.assertRaises(CaseUnavailable):
                    api.request(method, path, payload)
            transport.assert_not_called()

    def test_stale_private_token_cannot_claim_gui_authentication(self):
        identity = {"pid": 321, "parent_pid": 123, "start_time_ticks": 456}
        app = InstalledApp({'artifact': {}, 'source_commit': 'a' * 40})
        app.process = SimpleNamespace(pid=123)
        app.binding = {"install_root": "/opt/app", "images": {"/opt/app/bin/pw": {"device": 1, "inode": 2, "bytes": 3}}}
        token_stream = tempfile.TemporaryFile()
        self.addCleanup(token_stream.close)
        token_stream.write(b'stale-token')
        token_stream.seek(0)
        public, private = Mock(), Mock()
        public.request.return_value = {"status": 200, "body": {}}
        private.request.return_value = {"status": 401, "body": {}}
        with patch('scripts.linux_release.installed_cases.app.process_identity', return_value=identity), patch(
                'scripts.linux_release.installed_cases.app.engine_image', return_value=(1, 2, 3)), patch(
                'scripts.linux_release.installed_cases.app.EngineAPI', side_effect=[public, private]), patch(
                'scripts.linux_release.installed_cases.app.os.open', return_value=7), patch(
                'scripts.linux_release.installed_cases.app.os.fdopen', return_value=token_stream), patch(
                'scripts.linux_release.installed_cases.app.os.fstat', return_value=SimpleNamespace(
                    st_mode=0o100600, st_uid=os.getuid(), st_size=11)):
            self.assertTrue(app._bind_engine({"pid": 321, "port": 12345, "host": "127.0.0.1"}, Path('/unused')))
        private.request.assert_called_once_with('GET', '/v1/providers')
        self.assertIs(app.api, public)
        self.assertFalse(app.observations['private_api_available'])

    def test_captured_engine_exit_or_pid_reuse_is_a_product_failure(self):
        identity = {"pid": 321, "parent_pid": 123, "start_time_ticks": 456}
        for changed in (FileNotFoundError(), ProcessLookupError(), dict(identity, start_time_ticks=789)):
            app = InstalledApp({'artifact': {}, 'source_commit': 'a' * 40})
            app.process = SimpleNamespace(poll=lambda: None)
            app.observations['engine_identity'] = identity
            options = {'side_effect': changed} if isinstance(changed, Exception) else {'return_value': changed}
            with self.subTest(changed=type(changed).__name__), patch(
                    'scripts.linux_release.installed_cases.app.process_identity', **options):
                with self.assertRaises(CaseFailed) as failure:
                    app.try_ready()
                self.assertNotIsInstance(failure.exception, CaseUnavailable)
                self.assertEqual(failure.exception.observations['engine_identity'], identity)

    def test_engine_lineage_accepts_direct_1hop_and_sealed_pw_launch_chains_and_refuses_unsealed(self):
        with tempfile.TemporaryDirectory(prefix="pw-lineage-root-") as tmp:
            root = str(Path(tmp).resolve() / "opt" / "painted-wolf-code")
            images = {
                f"{root}/bin/pw": {"device": 1, "inode": 10, "bytes": 100},
                f"{root}/bin/painted-wolf-code": {"device": 1, "inode": 20, "bytes": 200},
                f"{root}/bin/pw-launch-entry": {"device": 1, "inode": 30, "bytes": 300},
            }
            api = Mock()
            api.request.return_value = {"status": 200, "body": {"ready": True}}

            def bind_with(launcher_path, procs, imgs):
                app = InstalledApp({'artifact': {}, 'source_commit': 'a' * 40})
                app.process = SimpleNamespace(pid=100)
                app.binding = {"install_root": root, "launcher": {"path": launcher_path}, "images": images}
                with patch('scripts.linux_release.installed_cases.app.LAUNCH_POLICY', Path(tmp) / 'nonexistent-launch.json'), patch(
                        'scripts.linux_release.installed_cases.app.process_identity', side_effect=lambda p: procs[p]), patch(
                        'scripts.linux_release.installed_cases.app.engine_image', side_effect=lambda p: imgs[p]), patch(
                        'scripts.linux_release.installed_cases.app.EngineAPI', return_value=api), patch(
                        'scripts.linux_release.installed_cases.app.os.open', side_effect=FileNotFoundError):
                    return app._bind_engine({"pid": 400, "port": 12345, "host": "127.0.0.1"}, Path('/unused')), app

            # 1. Valid direct 1-hop (Nix launcher -> engine)
            ok, _ = bind_with(
                "/nix/store/00000000000000000000000000000000-app/bin/painted-wolf-code",
                {400: {"pid": 400, "parent_pid": 100, "start_time_ticks": 4}},
                {400: (1, 10, 100)},
            )
            self.assertTrue(ok)

            # 2. Valid sealed 2-hop (pw-launch -> sealed painted-wolf-code -> engine)
            ok, app2 = bind_with(
                "/usr/libexec/painted-wolf-code/pw-launch",
                {300: {"pid": 300, "parent_pid": 100, "start_time_ticks": 3},
                 400: {"pid": 400, "parent_pid": 300, "start_time_ticks": 4}},
                {300: (1, 20, 200), 400: (1, 10, 100)},
            )
            self.assertTrue(ok)
            self.assertEqual(app2.observations["shell_identity"]["pid"], 300)

            # 3. Valid sealed 3-hop (pw-launch -> sealed pw-launch-entry -> sealed painted-wolf-code -> engine)
            ok, app3 = bind_with(
                "/usr/libexec/painted-wolf-code/pw-launch",
                {200: {"pid": 200, "parent_pid": 100, "start_time_ticks": 2},
                 300: {"pid": 300, "parent_pid": 200, "start_time_ticks": 3},
                 400: {"pid": 400, "parent_pid": 300, "start_time_ticks": 4}},
                {200: (1, 30, 300), 300: (1, 20, 200), 400: (1, 10, 100)},
            )
            self.assertTrue(ok)
            self.assertEqual(app3.observations["shell_identity"]["pid"], 300)
            self.assertEqual(app3.observations["guardian_identity"]["pid"], 200)

            # 4. Rejected: unsealed intermediate shell image under pw-launch
            with self.assertRaisesRegex(ValueError, "selected final application image"):
                bind_with(
                    "/usr/libexec/painted-wolf-code/pw-launch",
                    {300: {"pid": 300, "parent_pid": 100, "start_time_ticks": 3},
                     400: {"pid": 400, "parent_pid": 300, "start_time_ticks": 4}},
                    {300: (9, 99, 999), 400: (1, 10, 100)},
                )

            # 5. Rejected: unsealed guardian image under pw-launch
            with self.assertRaisesRegex(ValueError, "captured application's child"):
                bind_with(
                    "/usr/libexec/painted-wolf-code/pw-launch",
                    {200: {"pid": 200, "parent_pid": 100, "start_time_ticks": 2},
                     300: {"pid": 300, "parent_pid": 200, "start_time_ticks": 3},
                     400: {"pid": 400, "parent_pid": 300, "start_time_ticks": 4}},
                    {200: (9, 99, 999), 300: (1, 20, 200), 400: (1, 10, 100)},
                )

            # 6. Rejected: unrelated parent (neither 2-hop nor 3-hop from pw-launch)
            with self.assertRaisesRegex(ValueError, "captured application's child"):
                bind_with(
                    "/usr/libexec/painted-wolf-code/pw-launch",
                    {200: {"pid": 200, "parent_pid": 999, "start_time_ticks": 2},
                     300: {"pid": 300, "parent_pid": 200, "start_time_ticks": 3},
                     400: {"pid": 400, "parent_pid": 300, "start_time_ticks": 4}},
                    {200: (1, 30, 300), 300: (1, 20, 200), 400: (1, 10, 100)},
                )

            # 7. Rejected: direct Nix launcher does NOT allow 2-hop
            with self.assertRaisesRegex(ValueError, "captured application's child"):
                bind_with(
                    "/nix/store/00000000000000000000000000000000-app/bin/painted-wolf-code",
                    {300: {"pid": 300, "parent_pid": 100, "start_time_ticks": 3},
                     400: {"pid": 400, "parent_pid": 300, "start_time_ticks": 4}},
                    {300: (1, 20, 200), 400: (1, 10, 100)},
                )

            # 8. Regression witness: when generations dir exists without launch policy, fail closed
            (Path(root) / "generations").mkdir(parents=True)
            with self.assertRaisesRegex(ValueError, "installed generations exist without an administrator launch policy"):
                bind_with(
                    "/usr/libexec/painted-wolf-code/pw-launch",
                    {300: {"pid": 300, "parent_pid": 100, "start_time_ticks": 3},
                     400: {"pid": 400, "parent_pid": 300, "start_time_ticks": 4}},
                    {300: (1, 20, 200), 400: (1, 10, 100)},
                )

    def test_two_generation_fixture_refuses_older_generation_with_reused_executables_and_records_generation_id(self):
        import hashlib, json
        with tempfile.TemporaryDirectory() as directory:
            tmp = Path(directory).resolve()
            root = tmp / "opt" / "painted-wolf-code"
            (root / "bin").mkdir(parents=True)
            # Two generations share identical executable bytes, but differ in resources (manifest.json).
            old_manifest_bytes = json.dumps({"format_version": 2, "resources": "v1-old"}).encode()
            new_manifest_bytes = json.dumps({"format_version": 2, "resources": "v2-current"}).encode()
            old_gen_id = hashlib.sha256(old_manifest_bytes).hexdigest()
            new_gen_id = hashlib.sha256(new_manifest_bytes).hexdigest()
            self.assertNotEqual(old_gen_id, new_gen_id)

            (root / "manifest.json").write_bytes(new_manifest_bytes)
            gen_old_dir = root / "generations" / old_gen_id
            gen_new_dir = root / "generations" / new_gen_id
            (gen_old_dir / "bin").mkdir(parents=True)
            (gen_new_dir / "bin").mkdir(parents=True)
            (gen_old_dir / "manifest.json").write_bytes(old_manifest_bytes)
            (gen_new_dir / "manifest.json").write_bytes(new_manifest_bytes)

            policy_dir = tmp / "etc" / "paintedwolf"
            policy_dir.mkdir(parents=True)
            policy_file = policy_dir / "launch.json"
            policy_file.write_text(json.dumps({
                "version": 1,
                "generation_root": str(gen_new_dir),
                "manifest_sha256": new_gen_id,
                "logical_install_root": str(root),
            }))

            from scripts.linux_release.campaign.runtime import file_identity
            images, old_ids, new_ids = {}, {}, {}
            for name, payload in (("pw", b"engine-bytes"), ("painted-wolf-code", b"shell-bytes"), ("pw-launch-entry", b"guardian-bytes")):
                p = root / "bin" / name
                p.write_bytes(payload)
                p.chmod(0o755)
                ident = file_identity(p)
                ident.pop("header")
                images[str(p)] = ident
                for gen_dir, bucket in ((gen_old_dir, old_ids), (gen_new_dir, new_ids)):
                    copy = gen_dir / "bin" / name
                    copy.write_bytes(payload)  # Identical executable bytes in both generations!
                    copy.chmod(0o755)
                    cid = file_identity(copy)
                    bucket[name] = (cid["device"], cid["inode"], cid["bytes"])

            api = Mock()
            api.request.return_value = {"status": 200, "body": {"ready": True}}
            procs = {
                200: {"pid": 200, "parent_pid": 100, "start_time_ticks": 2},
                300: {"pid": 300, "parent_pid": 200, "start_time_ticks": 3},
                400: {"pid": 400, "parent_pid": 300, "start_time_ticks": 4},
            }
            orig_lstat = Path.lstat
            root_owned_paths = {policy_dir, policy_file, root / "generations", gen_old_dir, gen_new_dir}

            def root_owned_lstat(path):
                st = orig_lstat(path)
                if path in root_owned_paths:
                    return SimpleNamespace(st_mode=st.st_mode & ~0o022, st_uid=0, st_gid=0, st_dev=st.st_dev, st_ino=st.st_ino, st_size=st.st_size)
                return st

            def run_bind(img_map):
                app = InstalledApp({'artifact': {}, 'source_commit': 'a' * 40})
                app.process = SimpleNamespace(pid=100)
                app.binding = {"install_root": str(root), "launcher": {"path": "/usr/libexec/painted-wolf-code/pw-launch"}, "images": images}
                with patch('scripts.linux_release.installed_cases.app.LAUNCH_POLICY', policy_file), patch.object(
                        Path, "lstat", root_owned_lstat), patch(
                        'scripts.linux_release.installed_cases.app.process_identity', side_effect=lambda p: procs[p]), patch(
                        'scripts.linux_release.installed_cases.app.engine_image', side_effect=lambda p: img_map[p]), patch(
                        'scripts.linux_release.installed_cases.app.EngineAPI', return_value=api):
                    return app._bind_engine({"pid": 400, "port": 12345, "host": "127.0.0.1"}, tmp / "no-token-dir"), app

            # 1. All three hops from the single selected generation (new_gen_id) pass and record selected_generation_id.
            ok, app_ok = run_bind({200: new_ids["pw-launch-entry"], 300: new_ids["painted-wolf-code"], 400: new_ids["pw"]})
            self.assertTrue(ok)
            self.assertEqual(app_ok.observations["selected_generation_id"], new_gen_id)

            # 2. Any hop running from the older generation (same executable bytes, different resources) is refused!
            for label, bad_map, msg in (
                ("old-guardian", {200: old_ids["pw-launch-entry"], 300: new_ids["painted-wolf-code"], 400: new_ids["pw"]}, "captured application's child"),
                ("old-shell", {200: new_ids["pw-launch-entry"], 300: old_ids["painted-wolf-code"], 400: new_ids["pw"]}, "selected final application image"),
                ("old-engine", {200: new_ids["pw-launch-entry"], 300: new_ids["painted-wolf-code"], 400: old_ids["pw"]}, "selected final installed image"),
                ("all-old", {200: old_ids["pw-launch-entry"], 300: old_ids["painted-wolf-code"], 400: old_ids["pw"]}, "selected final application image"),
            ):
                with self.subTest(case=label), self.assertRaisesRegex(ValueError, msg):
                    run_bind(bad_map)

            # 3. Policy pointing to old_gen_id while candidate manifest.json is new_gen_id fails closed!
            policy_file.write_text(json.dumps({
                "version": 1,
                "generation_root": str(gen_old_dir),
                "manifest_sha256": old_gen_id,
                "logical_install_root": str(root),
            }))
            with self.assertRaisesRegex(ValueError, "current candidate manifest"):
                run_bind({200: old_ids["pw-launch-entry"], 300: old_ids["painted-wolf-code"], 400: old_ids["pw"]})

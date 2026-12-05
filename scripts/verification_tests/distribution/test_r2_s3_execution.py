"""Offline contracts for private credentials and bucket-scoped object operations."""
import hashlib
import io
import json
import os
from pathlib import Path
import subprocess
import shutil
import sys
import tempfile
import unittest
from unittest.mock import patch

from release_storage import rehearsal, s3, listing


class RehearsalCredentialsTests(unittest.TestCase):
    def setUp(self):
        self.config = dict(schema_version=1, endpoint_url="https://" + "a" * 32 + ".r2.cloudflarestorage.com",
                           bucket="test-bucket", access_key_id="access", secret_access_key="secret",
                           download_base_url="https://test-download.example.com")

    def test_private_json_and_literal_credentials_isolate_inherited_authority(self):
        self.config["secret_access_key"] = "$(touch${IFS}/tmp/never-execute)"
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps(self.config))
            path.chmod(0o600)
            env = rehearsal.environment(rehearsal.load_file(path), {
                "AWS_PROFILE": "production", "AWS_SESSION_TOKEN": "old", "CLOUDFLARE_API_TOKEN": "broad",
                "BASH_ENV": "/untrusted", "PATH": os.environ["PATH"]})
        self.assertEqual(env["AWS_SECRET_ACCESS_KEY"], self.config["secret_access_key"])
        for name in ["AWS_PROFILE", "AWS_SESSION_TOKEN", "CLOUDFLARE_API_TOKEN", "BASH_ENV"]:
            self.assertNotIn(name, env)
        self.assertEqual(env["AWS_SHARED_CREDENTIALS_FILE"], os.devnull)
        self.assertEqual(env["RELEASE_R2_TRANSPORT"], "s3")

    def test_refuses_public_files_symlinks_duplicate_fields_and_invalid_schema(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps(self.config))
            path.chmod(0o644)
            with self.assertRaises(ValueError):
                rehearsal.load_file(path)
            path.chmod(0o600)
            link = Path(directory) / "link"
            link.symlink_to(path)
            with self.assertRaises(OSError):
                rehearsal.load_file(link)
            path.write_text('{"secret_access_key":"private-value","secret_access_key":"other"}')
            with self.assertRaisesRegex(ValueError, "^duplicate configuration field$"):
                rehearsal.load_file(path)
        for change in [{"schema_version": True}, {"unexpected": "private"},
                       {"endpoint_url": "https://attacker.example"},
                       {"download_base_url": "https://user:secret@test.example"},
                       {"bucket": "paintedwolf"},
                       {"download_base_url": "https://downloads.paintedwolf.dev"}]:
            with self.subTest(change=change), self.assertRaises(ValueError):
                rehearsal.validate({**self.config, **change})

    def test_absent_environment_settings_are_reported_by_field_and_variable(self):
        inherited = {"RELEASE_TEST_R2_BUCKET": "test-bucket", "RELEASE_TEST_DOWNLOAD_BASE_URL": "https://test.example.com",
                     "RELEASE_TEST_R2_ENDPOINT_URL": "", "RELEASE_TEST_CONFIG": ""}
        with patch.object(rehearsal, "DEFAULT_CONFIG", Path(os.devnull) / "absent"):
            with self.assertRaises(rehearsal.MissingFields) as refusal:
                rehearsal.environment(rehearsal.configuration(inherited), inherited)
        self.assertEqual(refusal.exception.fields, ("access_key_id", "endpoint_url", "secret_access_key"))
        root = Path(__file__).resolve().parents[3]
        with tempfile.TemporaryDirectory() as home:
            result = subprocess.run([sys.executable, str(root / "scripts/release_storage/rehearsal.py"), os.devnull],
                                    env={**inherited, "HOME": home, "PATH": os.environ["PATH"]},
                                    capture_output=True, text=True)
        self.assertNotEqual(result.returncode, 0)
        for variable in ("RELEASE_TEST_R2_ACCESS_KEY_ID", "RELEASE_TEST_R2_ENDPOINT_URL", "RELEASE_TEST_R2_SECRET_ACCESS_KEY"):
            self.assertIn(variable, result.stderr)
        for variable in ("RELEASE_TEST_R2_BUCKET", "RELEASE_TEST_DOWNLOAD_BASE_URL"):
            self.assertNotIn(variable, result.stderr)

    def test_api_token_derives_s3_credentials_when_none_are_set(self):
        account, token = "b" * 32, "token-value"
        requests = []

        def fetch(request, timeout):
            requests.append(request.full_url)
            if "/accounts/" in request.full_url:
                raise OSError("user-owned token")
            return io.BytesIO(json.dumps({"success": True, "result": {"id": "token-id"}}).encode())

        inherited = {"RELEASE_TEST_R2_BUCKET": "test-bucket", "RELEASE_TEST_DOWNLOAD_BASE_URL": "https://test.example.com",
                     "RELEASE_TEST_R2_ACCOUNT_ID": account, "RELEASE_TEST_R2_API_TOKEN": token}
        with patch.object(rehearsal, "DEFAULT_CONFIG", Path(os.devnull) / "absent"):
            configured = rehearsal.environment(rehearsal.configuration(inherited, fetch), inherited)
        self.assertEqual((configured["R2_S3_ENDPOINT"], configured["AWS_ACCESS_KEY_ID"], configured["AWS_SECRET_ACCESS_KEY"]),
                         (f"https://{account}.r2.cloudflarestorage.com", "token-id",
                          hashlib.sha256(token.encode()).hexdigest()))
        self.assertEqual(len(requests), 2)
        self.assertNotIn("RELEASE_TEST_R2_API_TOKEN", configured)

    def test_explicit_s3_settings_win_and_unverified_tokens_refuse_without_echo(self):
        def unused(request, timeout):
            raise AssertionError("explicit S3 settings must not call Cloudflare")

        explicit = {f"RELEASE_TEST_R2_{name}": value for name, value in
                    (("ENDPOINT_URL", self.config["endpoint_url"]), ("ACCESS_KEY_ID", "access"),
                     ("SECRET_ACCESS_KEY", "secret"), ("ACCOUNT_ID", "b" * 32), ("API_TOKEN", "token-value"))}
        with patch.object(rehearsal, "DEFAULT_CONFIG", Path(os.devnull) / "absent"):
            self.assertEqual(rehearsal.configuration(explicit, unused)["access_key_id"], "access")

            def refused(request, timeout):
                return io.BytesIO(json.dumps({"success": False, "errors": [{"message": "Invalid"}]}).encode())

            with self.assertRaises(ValueError) as refusal:
                rehearsal.configuration({"RELEASE_TEST_R2_ACCOUNT_ID": "b" * 32,
                                         "RELEASE_TEST_R2_API_TOKEN": "token-value"}, refused)
        self.assertNotIn("token-value", str(refusal.exception))

    def test_failed_harness_preserves_private_config_and_cleans_empty_keys(self):
        root = Path(__file__).resolve().parents[3]
        with tempfile.TemporaryDirectory() as directory:
            work = Path(directory)
            scripts = work / "scripts"
            scripts.mkdir()
            (work / "packaging").mkdir()
            (work / "lycaon-den").mkdir()
            for name in ["release-r2-live-test.sh", "release-r2-rest.sh"]:
                shutil.copyfile(root / "scripts" / name, scripts / name)
            shutil.copytree(root / "scripts/release_storage", scripts / "release_storage")
            shutil.copyfile(root / "packaging/update-keys.json", work / "packaging/update-keys.json")
            commands = work / "commands"
            commands.mkdir()
            bun = commands / "bun"
            bun.write_text("#!" + sys.executable + "\nimport pathlib,sys\n"
                           "p=pathlib.Path(sys.argv[sys.argv.index('-w')+1])\n"
                           "p.write_text('fixture-private')\n"
                           "pathlib.Path(str(p)+'.pub').write_text('fixture-public')\n")
            aws = commands / "aws"
            aws.write_text("#!/bin/sh\nexit 37\n")
            for command in [bun, aws]:
                command.chmod(0o700)
            config = work / "private.json"
            raw = json.dumps(self.config).encode()
            config.write_bytes(raw)
            config.chmod(0o600)
            before = config.stat()
            env = {key: value for key, value in os.environ.items()
                   if not key.startswith(("AWS_", "CLOUDFLARE_", "RELEASE_TEST_", "PW_R2_REHEARSAL_"))}
            env.update(RELEASE_TEST_CONFIG=str(config), PATH=str(commands) + os.pathsep + os.environ["PATH"])
            result = subprocess.run(["/bin/bash", str(scripts / "release-r2-live-test.sh")],
                                    env=env, capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertIn("R2 credential probe failed", result.stderr)
            self.assertNotIn("unbound variable", result.stderr)
            self.assertNotIn("cleanup failed", result.stderr)
            self.assertEqual(config.read_bytes(), raw)
            after = config.stat()
            self.assertEqual((after.st_ino, after.st_mode, after.st_mtime_ns),
                             (before.st_ino, before.st_mode, before.st_mtime_ns))

    def test_explicit_config_and_optional_session_token(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "config.json"
            path.write_text(json.dumps({**self.config, "session_token": "temporary"}))
            path.chmod(0o400)
            configured = rehearsal.configuration({"RELEASE_TEST_CONFIG": str(path)})
            self.assertEqual(rehearsal.environment(configured, {})["AWS_SESSION_TOKEN"], "temporary")

    def test_write_config_delivers_both_input_routes_across_managed_task_environment(self):
        import stat
        from verification_plan import execution_environment

        root = Path(__file__).resolve().parents[3]
        with tempfile.TemporaryDirectory() as home:
            explicit_env = {
                "HOME": home, "PATH": os.environ["PATH"], "GITHUB_ACTIONS": "true",
                "RELEASE_TEST_R2_ENDPOINT_URL": self.config["endpoint_url"],
                "RELEASE_TEST_R2_BUCKET": self.config["bucket"],
                "RELEASE_TEST_R2_ACCESS_KEY_ID": "dummy-access",
                "RELEASE_TEST_R2_SECRET_ACCESS_KEY": "dummy-secret",
                "RELEASE_TEST_R2_SESSION_TOKEN": "dummy-session",
                "RELEASE_TEST_DOWNLOAD_BASE_URL": self.config["download_base_url"],
            }
            result = subprocess.run([sys.executable, str(root / "scripts/release_storage/rehearsal.py"), "--write-config"],
                                    env=explicit_env, capture_output=True, text=True, check=True)
            for secret in ("dummy-access", "dummy-secret", "dummy-session"):
                self.assertIn("::add-mask::" + secret, result.stdout)
            target = Path(home) / ".config/paintedwolf/release-rehearsal.json"
            self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o600)
            stripped = execution_environment(explicit_env)
            self.assertEqual(stripped["HOME"], home)
            self.assertFalse([key for key in stripped if key.startswith("RELEASE_TEST_")])
            with patch.object(rehearsal, "DEFAULT_CONFIG", target):
                configured = rehearsal.environment(rehearsal.configuration(stripped), stripped)
            self.assertEqual((configured["R2_BUCKET"], configured["AWS_ACCESS_KEY_ID"],
                              configured["AWS_SECRET_ACCESS_KEY"], configured["AWS_SESSION_TOKEN"]),
                             (self.config["bucket"], "dummy-access", "dummy-secret", "dummy-session"))

        account, token = "c" * 32, "derived-token-value"
        def fetch(request, timeout):
            return io.BytesIO(json.dumps({"success": True, "result": {"id": "derived-access"}}).encode())

        with tempfile.TemporaryDirectory() as home:
            token_env = {
                "HOME": home, "PATH": os.environ["PATH"],
                "RELEASE_TEST_R2_ACCOUNT_ID": account, "RELEASE_TEST_R2_API_TOKEN": token,
                "RELEASE_TEST_R2_BUCKET": self.config["bucket"],
                "RELEASE_TEST_DOWNLOAD_BASE_URL": self.config["download_base_url"],
            }
            target = Path(home) / ".config/paintedwolf/release-rehearsal.json"
            rehearsal.write_config(rehearsal.environment_configuration(token_env, fetch), target)
            self.assertEqual(stat.S_IMODE(target.stat().st_mode), 0o600)
            stripped = execution_environment(token_env)
            self.assertFalse([key for key in stripped if key.startswith("RELEASE_TEST_")])
            with patch.object(rehearsal, "DEFAULT_CONFIG", target):
                configured = rehearsal.environment(rehearsal.configuration(stripped), stripped)
            self.assertEqual((configured["R2_S3_ENDPOINT"], configured["AWS_ACCESS_KEY_ID"], configured["AWS_SECRET_ACCESS_KEY"]),
                             (f"https://{account}.r2.cloudflarestorage.com", "derived-access",
                              hashlib.sha256(token.encode()).hexdigest()))
            with patch.object(rehearsal.os, "replace", side_effect=OSError("replace failed")), \
                    self.assertRaises(OSError):
                rehearsal.write_config(self.config, Path(home) / ".config/paintedwolf/failed.json")
            self.assertEqual(list((Path(home) / ".config/paintedwolf").glob("*.tmp")), [])


class BucketTransportTests(unittest.TestCase):
    def test_absence_is_structured_and_authentication_failure_is_not_absence(self):
        with patch.object(s3, "request", return_value={"Contents": [{"Key": "prefix/other"}]}):
            self.assertIsNone(s3.object_stat("prefix/key"))
        with patch.object(s3, "request", side_effect=ValueError("authentication refused")):
            with self.assertRaises(ValueError):
                s3.get("prefix/key", Path("unused"))
        with patch.object(s3, "request", return_value={"Contents": ["invalid"]}):
            with self.assertRaises(ValueError):
                s3.object_stat("key")

    def test_signature_neighbor_cannot_hide_newer_pointer(self):
        from release_distribution import read_storage, validate_advance
        raw = b'{"version":"0.0.900002"}'
        key = "prefix/latest.json"
        def response(operation, *arguments):
            if operation == "list-objects-v2":
                return {"Contents": [{"Key": key + ".sig", "Size": 100, "ETag": '"signature"'},
                                     {"Key": key, "Size": len(raw), "ETag": '"pointer"'}],
                        "IsTruncated": False}
            self.assertEqual(operation, "get-object")
            Path(arguments[-1]).write_bytes(raw)
            return {"ETag": '"pointer"'}
        with patch.dict(os.environ, {"RELEASE_R2_TRANSPORT": "s3"}), \
                patch.object(s3, "request", side_effect=response):
            current = read_storage(key)
            self.assertFalse(validate_advance({"version": "0.0.900001"}, current, optional=True))

    def test_exact_key_lookup_follows_pages_and_refuses_incomplete_absence(self):
        key = "prefix/latest.json"
        first = {"Contents": [{"Key": key + ".sig"}], "IsTruncated": True,
                 "NextContinuationToken": "page-two"}
        last = {"Contents": [{"Key": key, "Size": 10, "ETag": '"identity"'}], "IsTruncated": False}
        with patch.object(s3, "request", side_effect=[first, last]) as request:
            self.assertEqual(s3.object_stat(key)["etag"], "identity")
            self.assertEqual(request.call_args.args[-2:], ("--continuation-token", "page-two"))
        for pages in [[{**first, "NextContinuationToken": ""}], [first, first]]:
            with self.subTest(pages=pages), patch.object(s3, "request", side_effect=pages):
                with self.assertRaisesRegex(ValueError, "continuation token"):
                    s3.object_stat(key)

    def test_authenticated_read_refuses_listing_get_race(self):
        def response(operation, *args):
            Path(args[-1]).write_bytes(b"payload")
            return {"ETag": '"changed"'}
        with patch.object(s3, "object_stat", return_value={"size": 7, "etag": "original"}), \
                patch.object(s3, "request", side_effect=response):
            with self.assertRaisesRegex(ValueError, "changed"):
                s3.read_bytes("key")

    def test_multipart_immutable_identity_and_changed_bytes(self):
        import hashlib
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "object"
            source.write_bytes(b"payload")
            metadata = {"ContentLength": 7, "Metadata": {"sha256": hashlib.sha256(b"payload").hexdigest()}}
            with patch.object(s3, "object_stat", return_value={"etag": "multipart-2"}), \
                    patch.object(s3, "request", return_value=metadata), patch.object(s3, "put") as upload:
                s3.immutable("key", source, "text/plain", "immutable")
                upload.assert_not_called()
                source.write_bytes(b"changed")
                with self.assertRaisesRegex(ValueError, "different bytes"):
                    s3.immutable("key", source, "text/plain", "immutable")

    def test_s3_command_keeps_keys_literal_and_redacts_cli_error(self):
        env = {"R2_S3_ENDPOINT": "https://test.invalid", "R2_BUCKET": "test-bucket",
               "AWS_ACCESS_KEY_ID": "access", "AWS_SECRET_ACCESS_KEY": "private-value"}
        with patch.dict(os.environ, env, clear=True), patch.object(subprocess, "run") as run:
            run.return_value = subprocess.CompletedProcess([], 0, b'{}', b'')
            s3.request("delete-object", "--key", "prefix/$(literal)")
            command = run.call_args.args[0]
            self.assertEqual(command[-1], "prefix/$(literal)")
            self.assertNotIn("private-value", command)
            run.return_value = subprocess.CompletedProcess([], 1, b'', b'private-value')
            with self.assertRaisesRegex(ValueError, "^S3 delete-object failed; check bucket credentials, endpoint and object permissions$"):
                s3.request("delete-object", "--key", "key")

    def test_r2_objects_current_resolves_release_distribution_without_scripts_on_sys_path(self):
        from scripts.linux_release import r2_objects
        from scripts.release_storage import s3 as release_s3

        scripts_dir = r2_objects.ROOT / "scripts"
        trimmed = [entry for entry in sys.path if Path(entry).resolve() != scripts_dir]
        with (
            patch.object(sys, "path", trimmed),
            patch.dict(sys.modules),
            patch.dict(os.environ, {"RELEASE_R2_TRANSPORT": "s3"}),
            patch.object(release_s3, "read_bytes", return_value=b'{"version":"0.0.1"}') as read,
        ):
            sys.modules.pop("release_distribution", None)
            self.assertEqual(r2_objects.current("prefix/current.json", Path(".")), {"version": "0.0.1"})
            read.assert_called_once_with("prefix/current.json")

    def test_cleanup_rehearsal_prefix_paginates_verifies_empty_and_refuses_production(self):
        from scripts.linux_release import r2_objects
        from scripts.release_storage import s3 as release_s3

        prefix = "release-system-tests/native-repositories-" + "a" * 32
        with patch.object(release_s3, "request") as request:
            for bad in ("linux", "updates/stable", "release-system-tests", prefix + "/subdir"):
                with self.subTest(bad=bad), self.assertRaises(ValueError):
                    r2_objects.cleanup_rehearsal_prefix(bad)
            with patch.dict(os.environ, {"RELEASE_R2_TRANSPORT": "wrangler"}), self.assertRaises(ValueError):
                r2_objects.cleanup_rehearsal_prefix(prefix)
            request.assert_not_called()

        pages = [
            {"Contents": [{"Key": prefix + "/a"}], "IsTruncated": True, "NextContinuationToken": "page-2"},
            {"Contents": [{"Key": prefix + "/b"}], "IsTruncated": False},
            {"Contents": [], "IsTruncated": False},
        ]
        deleted = []
        with patch.dict(os.environ, {"RELEASE_R2_TRANSPORT": "s3"}), \
                patch.object(release_s3, "request", side_effect=pages) as request, \
                patch.object(r2_objects, "delete_fixture_object", side_effect=deleted.append):
            self.assertEqual(r2_objects.cleanup_rehearsal_prefix(prefix), 2)
        self.assertEqual(deleted, [prefix + "/a", prefix + "/b"])
        self.assertTrue(all("--no-paginate" in call.args for call in request.call_args_list))

        for bad_pages in (
            [{"Contents": [{"Key": "linux/escaped"}], "IsTruncated": False}],
            [{"Contents": [], "IsTruncated": True, "NextContinuationToken": ""}],
            [{"Contents": [{"Key": prefix + "/a"}], "IsTruncated": False}, {"Contents": [{"Key": prefix + "/a"}]}],
        ):
            with self.subTest(bad_pages=bad_pages), patch.dict(os.environ, {"RELEASE_R2_TRANSPORT": "s3"}), \
                    patch.object(release_s3, "request", side_effect=bad_pages), \
                    patch.object(r2_objects, "delete_fixture_object"), self.assertRaises(ValueError):
                r2_objects.cleanup_rehearsal_prefix(prefix)

    def test_native_and_pacman_rehearsals_clean_up_r2_prefix_on_success_and_failure(self):
        from scripts.linux_release import pacman_rehearsal, repository_rehearsal

        for module, call in (
            (repository_rehearsal, lambda r2: repository_rehearsal.rehearse(Path("."), "https://127.0.0.1:1", Path("."), r2)),
            (pacman_rehearsal, lambda r2: pacman_rehearsal.rehearse(Path("."), r2)),
        ):
            with self.subTest(module=module.__name__, outcome="success"), \
                    patch.object(module, "_rehearse_with_prefix", return_value={"ok": True}), \
                    patch.object(module, "cleanup_rehearsal_prefix", return_value=5) as cleanup:
                self.assertEqual(call("https://rehearsal.example.invalid"), {"ok": True})
                cleanup.assert_called_once()
                self.assertTrue(cleanup.call_args.args[0].startswith("release-system-tests/"))
            with self.subTest(module=module.__name__, outcome="failure"), \
                    patch.object(module, "_rehearse_with_prefix", side_effect=ValueError("mid-run failure")), \
                    patch.object(module, "cleanup_rehearsal_prefix", return_value=2) as cleanup:
                with self.assertRaisesRegex(ValueError, "mid-run failure"):
                    call("https://rehearsal.example.invalid")
                cleanup.assert_called_once()
            with self.subTest(module=module.__name__, outcome="local-only"), \
                    patch.object(module, "_rehearse_with_prefix", return_value={"ok": True}), \
                    patch.object(module, "cleanup_rehearsal_prefix") as cleanup:
                call(None)
                cleanup.assert_not_called()


class RetainedPrefixListingTests(unittest.TestCase):
    def test_s3_and_cloudflare_pagination_cover_the_same_immediate_prefixes(self):
        parent = 'linux/generations/'
        children = [parent + name * 64 + '/' for name in ('a', 'b')]
        with patch.dict(os.environ, {'RELEASE_R2_TRANSPORT': 's3'}), patch.object(s3, 'request', side_effect=[
            {'CommonPrefixes': [{'Prefix': children[0]}], 'IsTruncated': True, 'NextContinuationToken': 'next'},
            {'CommonPrefixes': [{'Prefix': children[1]}], 'IsTruncated': False}]) as request:
            self.assertEqual(list(listing.prefixes(parent)), children)
        self.assertIn('--delimiter', request.call_args.args)
        self.assertEqual(request.call_args.args[-2:], ('--continuation-token', 'next'))
        import release_distribution
        environment = {'CLOUDFLARE_ACCOUNT_ID': 'account', 'R2_BUCKET': 'bucket', 'CLOUDFLARE_API_TOKEN': 'fixture'}
        with patch.dict(os.environ, environment, clear=True), patch.object(release_distribution, 'storage_json', side_effect=[
            (b'', {'success': True, 'result_info': {'delimited': [children[0]], 'is_truncated': True, 'cursor': 'next'}}),
            (b'', {'success': True, 'result_info': {'delimited': [children[1]], 'is_truncated': False}})]) as request:
            self.assertEqual(list(listing.prefixes(parent)), children)
        self.assertIn('cursor=next', request.call_args.args[0])
        self.assertIn('delimiter=%2F', request.call_args.args[0])

    def test_malformed_repeated_or_unbounded_listing_refuses(self):
        parent = 'linux/generations/'
        bad = [{'CommonPrefixes': [{'Prefix': '../outside/'}]}, {'CommonPrefixes': None}, {'IsTruncated': 1},
               {'IsTruncated': True}, []]
        for response in bad:
            with self.subTest(response=response), patch.dict(os.environ, {'RELEASE_R2_TRANSPORT': 's3'}), \
                 patch.object(s3, 'request', return_value=response), self.assertRaises(ValueError):
                list(listing.prefixes(parent))
        with patch.dict(os.environ, {'RELEASE_R2_TRANSPORT': 's3'}), patch.object(s3, 'request', return_value={
            'IsTruncated': True, 'NextContinuationToken': 'repeat'}) as request, self.assertRaisesRegex(ValueError, 'continuation'):
            list(listing.prefixes(parent))
        self.assertEqual(request.call_count, 2)
        calls = []
        def page(*args):
            calls.append(args)
            return {'IsTruncated': True, 'NextContinuationToken': str(len(calls))}
        with patch.dict(os.environ, {'RELEASE_R2_TRANSPORT': 's3'}), patch.object(s3, 'request', side_effect=page), \
             self.assertRaisesRegex(ValueError, 'page bound'):
            list(listing.prefixes(parent))
        self.assertEqual(len(calls), 64)

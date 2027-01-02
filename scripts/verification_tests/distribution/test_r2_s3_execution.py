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

    def test_public_optional_bytes_returns_bytes_none_on_404_and_raises_on_other_errors(self):
        import urllib.error
        from scripts.linux_release import r2_objects

        url = "https://downloads.example.invalid/mutable.json"
        with patch.object(r2_objects, "fetch_bytes", return_value=b'{"ok":true}') as fetch:
            self.assertEqual(r2_objects.public_optional_bytes(url, max_bytes=4096), b'{"ok":true}')
            fetch.assert_called_once()
            self.assertEqual(fetch.call_args.kwargs["max_bytes"], 4096)
            self.assertIn("no-store", fetch.call_args.kwargs["headers"]["Cache-Control"])

        not_found = urllib.error.HTTPError(url, 404, "Not Found", {}, None)
        with patch.object(r2_objects, "fetch_bytes", side_effect=not_found):
            self.assertIsNone(r2_objects.public_optional_bytes(url))

        server_error = urllib.error.HTTPError(url, 503, "Service Unavailable", {}, None)
        with patch.object(r2_objects, "fetch_bytes", side_effect=server_error):
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                r2_objects.public_optional_bytes(url)
            self.assertEqual(ctx.exception.code, 503)

        with patch.object(r2_objects, "fetch_bytes", side_effect=OSError("connection reset")):
            with self.assertRaises(OSError):
                r2_objects.public_optional_bytes(url)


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


class ImmutablePutFailClosedTests(unittest.TestCase):
    """Offline inert-stub contracts for release-r2-immutable-put.sh across transports."""

    _LARGE_BYTES = 300 * 1024 * 1024 + 1
    _LARGE_SHA256 = None

    @classmethod
    def _large_zero_sha256(cls):
        if cls._LARGE_SHA256 is None:
            digest = hashlib.sha256()
            chunk = b"\x00" * (1 << 20)
            remaining = cls._LARGE_BYTES
            while remaining > 0:
                step = min(remaining, len(chunk))
                digest.update(chunk if step == len(chunk) else chunk[:step])
                remaining -= step
            cls._LARGE_SHA256 = digest.hexdigest()
        return cls._LARGE_SHA256

    def _run_immutable_put(self, scenario, *, key="releases/v0.0.1/artifact.bin", payload=b"small-payload",
                           large=False, transport="", content_type=None, cache_control=None,
                           missing_file=False, cli_args=None):
        root = Path(__file__).resolve().parents[3]
        with tempfile.TemporaryDirectory(prefix="r2-immutable-stub-") as directory:
            work = Path(directory)
            source = work / "artifact.bin"
            if not missing_file:
                if large:
                    with source.open("wb") as handle:
                        handle.truncate(self._LARGE_BYTES)
                else:
                    source.write_bytes(payload)
            scenario_path = work / "scenario.json"
            calls_path = work / "calls.jsonl"
            state_path = work / "state.json"
            scenario_path.write_text(json.dumps(scenario), encoding="utf-8")
            state_path.write_text(json.dumps({"uploaded": False}), encoding="utf-8")

            stub_body = (
                f"#!{sys.executable}\n"
                "import json, os, pathlib, sys\n"
                "tool = pathlib.Path(sys.argv[0]).name\n"
                "args = sys.argv[1:]\n"
                "scenario = json.loads(pathlib.Path(os.environ['STUB_SCENARIO']).read_text(encoding='utf-8'))\n"
                "calls_file = pathlib.Path(os.environ['STUB_CALLS'])\n"
                "state_file = pathlib.Path(os.environ['STUB_STATE'])\n"
                "state = json.loads(state_file.read_text(encoding='utf-8'))\n"
                "with calls_file.open('a', encoding='utf-8') as out:\n"
                "    out.write(json.dumps({'tool': tool, 'args': args}) + '\\n')\n"
                "if tool == 'curl':\n"
                "    url = args[-1]\n"
                "    if '/tokens/verify' in url:\n"
                "        print(json.dumps({'success': True, 'result': {'id': 'stub-token-id'}}))\n"
                "        raise SystemExit(0)\n"
                "    if '--output' in args:\n"
                "        out_path = pathlib.Path(args[args.index('--output') + 1])\n"
                "        get_cfg = scenario.get('get', {'status': '200', 'body': ''})\n"
                "        if get_cfg.get('exit', 0):\n"
                "            sys.stderr.write(get_cfg.get('stderr', 'curl get failed\\n'))\n"
                "            raise SystemExit(get_cfg['exit'])\n"
                "        out_path.write_bytes(get_cfg.get('body', '').encode('utf-8'))\n"
                "        sys.stdout.write(str(get_cfg.get('status', '200')))\n"
                "        raise SystemExit(0)\n"
                "    list_cfg = scenario.get('post_list' if state['uploaded'] else 'list', {'exit': 0, 'body': '{}'})\n"
                "    if list_cfg.get('stderr'):\n"
                "        sys.stderr.write(list_cfg['stderr'])\n"
                "    if list_cfg.get('body') is not None:\n"
                "        sys.stdout.write(list_cfg['body'])\n"
                "    raise SystemExit(list_cfg.get('exit', 0))\n"
                "if tool == 'aws':\n"
                "    if args[:2] == ['s3', 'cp']:\n"
                "        cp_cfg = scenario.get('aws_cp', {'exit': 0})\n"
                "        if cp_cfg.get('exit', 0):\n"
                "            sys.stderr.write(cp_cfg.get('stderr', 'aws s3 cp failed\\n'))\n"
                "            raise SystemExit(cp_cfg['exit'])\n"
                "        state['uploaded'] = True\n"
                "        state_file.write_text(json.dumps(state), encoding='utf-8')\n"
                "        raise SystemExit(0)\n"
                "    if args[:2] == ['s3api', 'head-object']:\n"
                "        head_cfg = scenario.get('post_head' if state['uploaded'] else 'head', {'exit': 0, 'stdout': ''})\n"
                "        if head_cfg.get('stderr'):\n"
                "            sys.stderr.write(head_cfg['stderr'])\n"
                "        if head_cfg.get('stdout') is not None:\n"
                "            sys.stdout.write(head_cfg['stdout'])\n"
                "        raise SystemExit(head_cfg.get('exit', 0))\n"
                "    if args[:2] == ['s3api', 'list-objects-v2']:\n"
                "        s3_list = scenario.get('s3_list', {'exit': 0, 'stdout': '{}'} )\n"
                "        if s3_list.get('stderr'):\n"
                "            sys.stderr.write(s3_list['stderr'])\n"
                "        if s3_list.get('stdout') is not None:\n"
                "            sys.stdout.write(s3_list['stdout'])\n"
                "        raise SystemExit(s3_list.get('exit', 0))\n"
                "    sys.stderr.write(f'unexpected aws invocation: {args}\\n')\n"
                "    raise SystemExit(99)\n"
                "if tool == 'bunx':\n"
                "    w_cfg = scenario.get('wrangler', {'exit': 0})\n"
                "    if w_cfg.get('exit', 0):\n"
                "        sys.stderr.write(w_cfg.get('stderr', 'wrangler failed\\n'))\n"
                "        raise SystemExit(w_cfg['exit'])\n"
                "    state['uploaded'] = True\n"
                "    state_file.write_text(json.dumps(state), encoding='utf-8')\n"
                "    raise SystemExit(0)\n"
                "raise SystemExit(98)\n"
            )
            stub_bin = work / "bin"
            stub_bin.mkdir()
            for name in ("curl", "aws", "bunx"):
                path = stub_bin / name
                path.write_text(stub_body, encoding="utf-8")
                path.chmod(0o700)

            env = {
                "PATH": f"{stub_bin}{os.pathsep}{os.environ['PATH']}",
                "HOME": str(work),
                "TMPDIR": str(work),
                "R2_BUCKET": "stub-bucket",
                "CLOUDFLARE_ACCOUNT_ID": "stub-account",
                "CLOUDFLARE_API_TOKEN": "stub-token",
                "RELEASE_R2_TRANSPORT": transport,
                "STUB_SCENARIO": str(scenario_path),
                "STUB_CALLS": str(calls_path),
                "STUB_STATE": str(state_path),
            }
            if transport == "s3":
                env.update({
                    "R2_S3_ENDPOINT": "https://stub.example.invalid",
                    "AWS_ACCESS_KEY_ID": "stub-access",
                    "AWS_SECRET_ACCESS_KEY": "stub-secret",
                })
            cmd = ["bash", str(root / "scripts/release-r2-immutable-put.sh")]
            if cli_args is not None:
                cmd.extend(cli_args)
            else:
                cmd.extend(["--key", key, "--file", str(source)])
                if content_type is not None:
                    cmd.extend(["--content-type", content_type])
                if cache_control is not None:
                    cmd.extend(["--cache-control", cache_control])
            proc = subprocess.run(
                cmd,
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            calls = [json.loads(line) for line in calls_path.read_text(encoding="utf-8").splitlines()] if calls_path.exists() else []
            return proc, calls, str(source)

    def test_large_branch_distinguishes_absence_identical_mismatch_and_operational_errors(self):
        key = "releases/v0.0.1/large-artifact.bin"
        expected_sha = self._large_zero_sha256()
        other_sha = "f" * 64 if expected_sha != "f" * 64 else "0" * 64
        present_list = {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": key, "etag": "multipart-2"}]})}
        absent_list = {"exit": 0, "body": json.dumps({"success": True, "result": [], "result_info": {"is_truncated": False}})}

        # Valid absence: selects aws s3 cp (not bunx wrangler) and verifies metadata.
        proc, calls, _ = self._run_immutable_put(
            {"list": absent_list, "post_head": {"exit": 0, "stdout": f"{self._LARGE_BYTES}\t{expected_sha}\n"}},
            key=key,
            large=True,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        cp_calls = [c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]]
        self.assertEqual(len(cp_calls), 1)
        self.assertIn(f"sha256={expected_sha}", cp_calls[0]["args"])
        self.assertFalse([c for c in calls if c["tool"] == "bunx"])

        # Identical verified: exits 0 without uploading.
        proc, calls, _ = self._run_immutable_put(
            {"list": present_list, "head": {"exit": 0, "stdout": f"{self._LARGE_BYTES}\t{expected_sha}\n"}},
            key=key,
            large=True,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertFalse([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]])

        # Proven mismatch (different sha256 or different size): exits 65 with structured conflict JSON, zero upload.
        for label, head_out in (
            ("different_sha256", f"{self._LARGE_BYTES}\t{other_sha}\n"),
            ("different_size", f"{self._LARGE_BYTES - 1}\tNone\n"),
        ):
            with self.subTest(case=label):
                proc, calls, _ = self._run_immutable_put(
                    {"list": present_list, "head": {"exit": 0, "stdout": head_out}},
                    key=key,
                    large=True,
                )
                self.assertEqual(proc.returncode, getattr(os, "EX_DATAERR", 65), proc.stderr)
                self.assertEqual(json.loads(proc.stderr.strip()), {"code": "immutable_object_conflict", "key": key})
                self.assertFalse([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]])

        # Unknown / operational failures: fail closed with exit 1, zero upload, NEVER classified as conflict (65).
        operational_cases = (
            ("list_curl_failed", {"list": {"exit": 22, "body": "", "stderr": "curl: (22) 500\n"}}),
            ("list_api_error", {"list": {"exit": 0, "body": json.dumps({"success": False, "errors": [{"message": "denied"}]})}}),
            ("list_truncated", {"list": {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": key + ".sig"}], "result_info": {"is_truncated": True}})}}),
            ("head_failed", {"list": present_list, "head": {"exit": 255, "stdout": "", "stderr": "An error occurred (503)\n"}}),
            ("head_missing_sha256", {"list": present_list, "head": {"exit": 0, "stdout": f"{self._LARGE_BYTES}\tNone\n"}}),
            ("head_missing_size", {"list": present_list, "head": {"exit": 0, "stdout": "None\tNone\n"}}),
        )
        for label, scenario in operational_cases:
            with self.subTest(case=label):
                proc, calls, _ = self._run_immutable_put(scenario, key=key, large=True)
                self.assertEqual(proc.returncode, 1, f"{label}: stderr={proc.stderr!r}")
                self.assertNotIn("immutable_object_conflict", proc.stderr)
                self.assertFalse([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]])
                self.assertFalse([c for c in calls if c["tool"] == "bunx"])

    def test_small_branch_distinguishes_absence_identical_mismatch_and_operational_errors(self):
        key = "releases/v0.0.1/small-artifact.txt"
        payload = b"small-immutable-payload"
        local_md5 = hashlib.md5(payload).hexdigest()
        other_md5 = "a" * 32 if local_md5 != "a" * 32 else "b" * 32
        absent_list = {"exit": 0, "body": json.dumps({"success": True, "result": [], "result_info": {"is_truncated": False}})}
        present_matching = {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": key, "etag": local_md5}]})}
        present_mismatch = {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": key, "etag": other_md5}]})}

        # Valid absence: selects bunx wrangler (not aws) and verifies.
        proc, calls, _ = self._run_immutable_put(
            {"list": absent_list, "post_list": present_matching, "get": {"status": "200", "body": payload.decode("utf-8")}},
            key=key,
            payload=payload,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(len([c for c in calls if c["tool"] == "bunx"]), 1)
        self.assertFalse([c for c in calls if c["tool"] == "aws"])

        # Identical verified (including uppercase hex ETag compared case-insensitively): exits 0 without uploading.
        for label, etag in (("lowercase_md5", local_md5), ("uppercase_md5", local_md5.upper())):
            with self.subTest(case=label):
                present = {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": key, "etag": etag}]})}
                proc, calls, _ = self._run_immutable_put({"list": present}, key=key, payload=payload)
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertFalse([c for c in calls if c["tool"] == "bunx"])

        # Provider-supported empty REST shapes (list, {"objects": []}, {"keys": []}): valid absence uploads.
        for label, empty_result in (
            ("empty_list", []),
            ("empty_objects_dict", {"objects": []}),
            ("empty_keys_dict", {"keys": []}),
        ):
            with self.subTest(case=label):
                proc, calls, _ = self._run_immutable_put(
                    {
                        "list": {"exit": 0, "body": json.dumps({"success": True, "result": empty_result, "result_info": {"is_truncated": False}})},
                        "post_list": present_matching,
                        "get": {"status": "200", "body": payload.decode("utf-8")},
                    },
                    key=key,
                    payload=payload,
                )
                self.assertEqual(proc.returncode, 0, proc.stderr)
                self.assertEqual(len([c for c in calls if c["tool"] == "bunx"]), 1)

        # Proven mismatch: exits 65 with structured conflict JSON, zero upload.
        proc, calls, _ = self._run_immutable_put({"list": present_mismatch}, key=key, payload=payload)
        self.assertEqual(proc.returncode, getattr(os, "EX_DATAERR", 65), proc.stderr)
        self.assertEqual(json.loads(proc.stderr.strip()), {"code": "immutable_object_conflict", "key": key})
        self.assertFalse([c for c in calls if c["tool"] == "bunx"])

        # Operational / malformed / unknown identity failures: exit 1, zero upload, never classified as conflict (65).
        for label, list_cfg in (
            ("list_failed", {"exit": 22, "body": "", "stderr": "curl: (22) 500\n"}),
            ("list_string_false_success", {"exit": 0, "body": json.dumps({"success": "false", "result": []})}),
            ("list_int_success", {"exit": 0, "body": json.dumps({"success": 1, "result": []})}),
            ("list_missing_result", {"exit": 0, "body": json.dumps({"success": True})}),
            ("list_null_result", {"exit": 0, "body": json.dumps({"success": True, "result": None})}),
            ("list_empty_dict_result", {"exit": 0, "body": json.dumps({"success": True, "result": {}})}),
            ("list_row_missing_key", {"exit": 0, "body": json.dumps({"success": True, "result": [{}]})}),
            ("list_row_empty_key", {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": ""}]})}),
            ("list_truncated", {"exit": 0, "body": json.dumps({"success": True, "result": [], "result_info": {"is_truncated": True}})}),
            ("list_nonbool_truncated", {"exit": 0, "body": json.dumps({"success": True, "result": [], "result_info": {"is_truncated": "false"}})}),
            ("list_ambiguous_cursor", {"exit": 0, "body": json.dumps({"success": True, "result": [], "result_info": {"cursor": "next-page"}})}),
            ("list_null_result_info", {"exit": 0, "body": json.dumps({"success": True, "result": [], "result_info": None})}),
            ("missing_etag", {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": key}]})}),
            ("multipart_etag", {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": key, "etag": f"{local_md5}-2"}]})}),
            ("non_hex_etag", {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": key, "etag": "not-a-valid-32-hex-etag"}]})}),
        ):
            with self.subTest(case=label):
                proc, calls, _ = self._run_immutable_put({"list": list_cfg}, key=key, payload=payload)
                self.assertEqual(proc.returncode, 1, f"{label}: stderr={proc.stderr!r}")
                self.assertNotIn("immutable_object_conflict", proc.stderr)
                self.assertFalse([c for c in calls if c["tool"] == "bunx"])

    def test_s3_transport_requires_verified_identity_before_conflict(self):
        key = "releases/v0.0.1/s3-artifact.bin"
        payload = b"s3-immutable-payload"
        with tempfile.TemporaryDirectory() as directory:
            source = Path(directory) / "artifact.bin"
            source.write_bytes(payload)
            # Operational head-object failure or incomplete metadata must raise plain ValueError, NOT ImmutableConflict.
            for label, head_result, existing in (
                ("head_missing_length", {"Metadata": {"sha256": hashlib.sha256(payload).hexdigest()}}, {"etag": "multipart-2"}),
                ("head_invalid_sha256", {"ContentLength": len(payload), "Metadata": {"sha256": "not-hex"}}, {"etag": "multipart-2"}),
                ("multipart_etag_without_sha256", {"ContentLength": len(payload), "Metadata": {}}, {"etag": f"{hashlib.md5(payload).hexdigest()}-2"}),
            ):
                with self.subTest(case=label), \
                        patch.object(s3, "object_stat", return_value=existing), \
                        patch.object(s3, "request", return_value=head_result), \
                        patch.object(s3, "put") as upload:
                    with self.assertRaises(ValueError) as ctx:
                        s3.immutable(key, source, "application/octet-stream", "immutable")
                    self.assertNotIsInstance(ctx.exception, s3.ImmutableConflict)
                    upload.assert_not_called()

        # Provider-supported empty S3 responses establish valid absence; malformed/ambiguous responses fail closed.
        for label, empty_doc in (
            ("s3_is_truncated_false_only", {"IsTruncated": False}),
            ("s3_empty_contents", {"Contents": [], "IsTruncated": False}),
            ("s3_zero_key_count", {"KeyCount": 0, "IsTruncated": False}),
        ):
            with self.subTest(case=label), patch.object(s3, "request", return_value=empty_doc):
                self.assertIsNone(s3.object_stat(key))

        for label, bad_doc in (
            ("s3_empty_dict", {}),
            ("s3_null_contents", {"Contents": None, "IsTruncated": False}),
            ("s3_row_missing_key", {"Contents": [{}], "IsTruncated": False}),
            ("s3_row_empty_key", {"Contents": [{"Key": ""}], "IsTruncated": False}),
            ("s3_nonbool_truncated", {"Contents": [], "IsTruncated": "false"}),
            ("s3_ambiguous_next_token", {"Contents": [], "IsTruncated": False, "NextContinuationToken": "tok"}),
            ("s3_mismatched_key_count", {"Contents": [], "IsTruncated": False, "KeyCount": 1}),
        ):
            with self.subTest(case=label), patch.object(s3, "request", return_value=bad_doc):
                with self.assertRaises(ValueError) as ctx:
                    s3.object_stat(key)
                self.assertNotIsInstance(ctx.exception, s3.ImmutableConflict)

        # End-to-end via release-r2-immutable-put.sh with RELEASE_R2_TRANSPORT=s3: malformed listing exits 1, zero upload.
        proc, calls, _ = self._run_immutable_put(
            {"s3_list": {"exit": 0, "stdout": json.dumps({"Contents": [{}], "IsTruncated": False})}},
            key=key,
            payload=payload,
            transport="s3",
        )
        self.assertEqual(proc.returncode, 1, proc.stderr)
        self.assertNotIn("immutable_object_conflict", proc.stderr)
        self.assertFalse([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]])

        # End-to-end via release-r2-immutable-put.sh with RELEASE_R2_TRANSPORT=s3: failed head-object exits 1, not 65.
        proc, calls, _ = self._run_immutable_put(
            {
                "s3_list": {"exit": 0, "stdout": json.dumps({"Contents": [{"Key": key, "Size": len(payload), "ETag": '"multipart-2"'}], "IsTruncated": False})},
                "head": {"exit": 255, "stdout": "", "stderr": "head-object timeout\n"},
            },
            key=key,
            payload=payload,
            transport="s3",
        )
        self.assertEqual(proc.returncode, 1, proc.stderr)
        self.assertNotIn("immutable_object_conflict", proc.stderr)
        self.assertFalse([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]])
        self.assertFalse([c for c in calls if c["tool"] == "bunx"])

    def test_dispatch_operation_key_file_and_header_controls(self):
        # Missing arguments, missing source file, and unnormalized keys must fail closed before any stub call.
        proc, calls, _ = self._run_immutable_put({}, cli_args=[])
        self.assertEqual(proc.returncode, 2)
        self.assertEqual(calls, [])

        proc, calls, _ = self._run_immutable_put({}, missing_file=True)
        self.assertEqual(proc.returncode, 1)
        self.assertIn("immutable source not found", proc.stderr)
        self.assertEqual(calls, [])

        for bad_key in ("/leading/slash", "trailing/slash/", "a/../b", "a//b"):
            with self.subTest(bad_key=bad_key):
                proc, calls, _ = self._run_immutable_put({}, key=bad_key)
                self.assertEqual(proc.returncode, 1)
                self.assertIn("normalized relative path", proc.stderr)
                self.assertEqual(calls, [])

        # Small-file default dispatch: exact wrangler operation, bucket/key, file, content-type, cache-control.
        small_key = "releases/v0.0.1/notes.txt"
        small_payload = b"release-notes"
        small_md5 = hashlib.md5(small_payload).hexdigest()
        absent_rest = {"exit": 0, "body": json.dumps({"success": True, "result": [], "result_info": {"is_truncated": False}})}
        present_rest = {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": small_key, "etag": small_md5}]})}
        proc, calls, source_path = self._run_immutable_put(
            {"list": absent_rest, "post_list": present_rest, "get": {"status": "200", "body": small_payload.decode("utf-8")}},
            key=small_key,
            payload=small_payload,
            content_type="text/plain",
            cache_control="public, max-age=60",
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        wrangler_calls = [c for c in calls if c["tool"] == "bunx"]
        self.assertEqual(len(wrangler_calls), 1)
        self.assertEqual(
            wrangler_calls[0]["args"],
            ["wrangler@4.115.0", "r2", "object", "put", f"stub-bucket/{small_key}",
             "--file", source_path, "--content-type", "text/plain",
             "--cache-control", "public, max-age=60", "--remote"],
        )
        self.assertFalse([c for c in calls if c["tool"] == "aws"])

        # Large-file default dispatch: exact aws s3 cp operation, source file, s3://bucket/key, headers, sha256 metadata.
        large_key = "releases/v0.0.1/large-bundle.tar"
        large_sha = self._large_zero_sha256()
        proc, calls, source_path = self._run_immutable_put(
            {"list": absent_rest, "post_head": {"exit": 0, "stdout": f"{self._LARGE_BYTES}\t{large_sha}\n"}},
            key=large_key,
            large=True,
            content_type="application/x-tar",
            cache_control="public, max-age=120, immutable",
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        cp_calls = [c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]]
        self.assertEqual(len(cp_calls), 1)
        self.assertEqual(
            cp_calls[0]["args"],
            ["s3", "cp", source_path, f"s3://stub-bucket/{large_key}",
             "--endpoint-url", "https://stub-account.r2.cloudflarestorage.com",
             "--content-type", "application/x-tar",
             "--cache-control", "public, max-age=120, immutable",
             "--metadata", f"sha256={large_sha}", "--only-show-errors"],
        )
        self.assertFalse([c for c in calls if c["tool"] == "bunx"])

        # Explicit S3 transport dispatch: delegates to s3.py immutable with exact key, file, headers, zero curl/bunx.
        s3_key = "releases/v0.0.1/manifest.json"
        s3_payload = b'{"ok":true}'
        s3_sha = hashlib.sha256(s3_payload).hexdigest()
        proc, calls, source_path = self._run_immutable_put(
            {
                "s3_list": {"exit": 0, "stdout": json.dumps({"Contents": [], "IsTruncated": False})},
                "post_head": {"exit": 0, "stdout": json.dumps({"ContentLength": len(s3_payload), "Metadata": {"sha256": s3_sha}})},
            },
            key=s3_key,
            payload=s3_payload,
            transport="s3",
            content_type="application/json",
            cache_control="no-store",
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertFalse([c for c in calls if c["tool"] in ("curl", "bunx")])
        s3_cp_calls = [c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]]
        self.assertEqual(len(s3_cp_calls), 1)
        self.assertEqual(
            s3_cp_calls[0]["args"],
            ["s3", "cp", source_path, f"s3://stub-bucket/{s3_key}",
             "--endpoint-url", "https://stub.example.invalid",
             "--content-type", "application/json",
             "--cache-control", "no-store",
             "--metadata", f"sha256={s3_sha}", "--only-show-errors", "--no-cli-pager"],
        )

    def test_conflicting_objects_and_keys_refuses_upload_while_single_empty_wrapper_allows_it(self):
        key = "releases/v0.0.1/wrapper-check.txt"
        payload = b"wrapper-body"
        md5 = hashlib.md5(payload).hexdigest()
        present_rest = {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": key, "etag": md5}]})}

        # Contradictory wrapper: empty objects alongside populated keys must fail closed with zero upload.
        conflicting_list = {
            "exit": 0,
            "body": json.dumps({
                "success": True,
                "result": {"objects": [], "keys": [{"key": key, "etag": md5}]},
            }),
        }
        proc, calls, _ = self._run_immutable_put({"list": conflicting_list}, key=key, payload=payload)
        self.assertEqual(proc.returncode, 1, proc.stderr)
        self.assertNotEqual(proc.returncode, getattr(os, "EX_DATAERR", 65))
        self.assertIn("conflicting objects and keys", proc.stderr)
        self.assertFalse([c for c in calls if c["tool"] in ("bunx", "aws")])

        # Single empty supported wrapper legitimately establishes absence and uploads once.
        single_empty = {"exit": 0, "body": json.dumps({"success": True, "result": {"objects": []}})}
        proc, calls, _ = self._run_immutable_put(
            {"list": single_empty, "post_list": present_rest, "get": {"status": "200", "body": payload.decode("utf-8")}},
            key=key,
            payload=payload,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(len([c for c in calls if c["tool"] == "bunx"]), 1)

    def test_post_upload_verification_rejects_bad_identity_after_exactly_one_put(self):
        # 1. Small REST/wrangler path: failed post-list, differing GET bytes, and cached-404 control.
        small_key = "releases/v0.0.1/small-post.txt"
        small_payload = b"small-exact"
        small_md5 = hashlib.md5(small_payload).hexdigest()
        absent_rest = {"exit": 0, "body": json.dumps({"success": True, "result": [], "result_info": {"is_truncated": False}})}
        present_rest = {"exit": 0, "body": json.dumps({"success": True, "result": [{"key": small_key, "etag": small_md5}]})}

        proc, calls, _ = self._run_immutable_put(
            {"list": absent_rest, "post_list": {"exit": 22, "body": "", "stderr": "curl: (22) 500\n"}},
            key=small_key,
            payload=small_payload,
        )
        self.assertEqual(proc.returncode, 1, proc.stderr)
        self.assertEqual(len([c for c in calls if c["tool"] == "bunx"]), 1)

        proc, calls, _ = self._run_immutable_put(
            {"list": absent_rest, "post_list": present_rest, "get": {"status": "200", "body": "different-bytes"}},
            key=small_key,
            payload=small_payload,
        )
        self.assertEqual(proc.returncode, 1, proc.stderr)
        self.assertEqual(len([c for c in calls if c["tool"] == "bunx"]), 1)
        get_calls = [c for c in calls if c["tool"] == "curl" and "--output" in c["args"]]
        self.assertEqual(len(get_calls), 1)
        self.assertTrue(get_calls[0]["args"][-1].endswith(f"/objects/{small_key}"))

        # Cached 404 on GET after matching post_list still succeeds after one put.
        proc, calls, _ = self._run_immutable_put(
            {"list": absent_rest, "post_list": present_rest, "get": {"status": "404", "body": ""}},
            key=small_key,
            payload=small_payload,
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(len([c for c in calls if c["tool"] == "bunx"]), 1)

        # 2. Large REST/AWS path: post-upload HEAD failure and wrong identity fail closed after exactly one put.
        large_key = "releases/v0.0.1/large-post.bin"
        large_sha = self._large_zero_sha256()
        other_sha = "f" * 64 if large_sha != "f" * 64 else "0" * 64
        for label, post_head in (
            ("large_post_head_failed", {"exit": 255, "stdout": "", "stderr": "503\n"}),
            ("large_post_head_wrong_size", {"exit": 0, "stdout": f"{self._LARGE_BYTES - 1}\t{large_sha}\n"}),
            ("large_post_head_wrong_sha", {"exit": 0, "stdout": f"{self._LARGE_BYTES}\t{other_sha}\n"}),
        ):
            with self.subTest(case=label):
                proc, calls, _ = self._run_immutable_put(
                    {"list": absent_rest, "post_head": post_head},
                    key=large_key,
                    large=True,
                )
                self.assertEqual(proc.returncode, 1, proc.stderr)
                self.assertEqual(len([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]]), 1)
                head_calls = [c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3api", "head-object"]]
                self.assertEqual(len(head_calls), 1)
                self.assertEqual(head_calls[0]["args"][head_calls[0]["args"].index("--key") + 1], large_key)

        # 3. S3 transport path: failed post-upload HEAD, wrong identity, and non-int lengths (bool/float)
        #    both before and after upload fail closed with exit 1 (never 65).
        s3_key = "releases/v0.0.1/s3-post.bin"
        s3_absent = {"exit": 0, "stdout": json.dumps({"Contents": [], "IsTruncated": False})}
        for label, payload, post_head in (
            ("s3_post_head_failed", b"x", {"exit": 255, "stdout": "", "stderr": "503\n"}),
            ("s3_post_head_bool_true_for_1_byte", b"x", {"exit": 0, "stdout": json.dumps({"ContentLength": True, "Metadata": {"sha256": hashlib.sha256(b"x").hexdigest()}})}),
            ("s3_post_head_bool_false_for_empty", b"", {"exit": 0, "stdout": json.dumps({"ContentLength": False, "Metadata": {"sha256": hashlib.sha256(b"").hexdigest()}})}),
            ("s3_post_head_float_for_1_byte", b"x", {"exit": 0, "stdout": json.dumps({"ContentLength": 1.0, "Metadata": {"sha256": hashlib.sha256(b"x").hexdigest()}})}),
            ("s3_post_head_wrong_sha", b"x", {"exit": 0, "stdout": json.dumps({"ContentLength": 1, "Metadata": {"sha256": "0" * 64}})}),
        ):
            with self.subTest(case=label):
                proc, calls, _ = self._run_immutable_put(
                    {"s3_list": s3_absent, "post_head": post_head},
                    key=s3_key,
                    payload=payload,
                    transport="s3",
                )
                self.assertEqual(proc.returncode, 1, proc.stderr)
                self.assertEqual(len([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]]), 1)
                head_calls = [c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3api", "head-object"]]
                self.assertEqual(len(head_calls), 1)
                self.assertEqual(head_calls[0]["args"][head_calls[0]["args"].index("--key") + 1], s3_key)

        # Pre-existing S3 HEAD non-int lengths also fail closed with zero upload.
        for label, payload, bad_len in (
            ("s3_existing_bool_true", b"x", True),
            ("s3_existing_bool_false", b"", False),
            ("s3_existing_float", b"x", 1.0),
        ):
            with self.subTest(case=label):
                existing_list = {
                    "exit": 0,
                    "stdout": json.dumps({
                        "Contents": [{"Key": s3_key, "Size": len(payload), "ETag": f'"{hashlib.md5(payload).hexdigest()}"'}],
                        "IsTruncated": False,
                    }),
                }
                proc, calls, _ = self._run_immutable_put(
                    {
                        "s3_list": existing_list,
                        "head": {"exit": 0, "stdout": json.dumps({"ContentLength": bad_len, "Metadata": {"sha256": hashlib.sha256(payload).hexdigest()}})},
                    },
                    key=s3_key,
                    payload=payload,
                    transport="s3",
                )
                self.assertEqual(proc.returncode, 1, proc.stderr)
                self.assertFalse([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]])

    def test_s3_existing_object_uses_head_etag_authoritatively(self):
        key = "releases/v0.0.1/head-etag.bin"
        payload = b"authoritative-head-payload"
        local_md5 = hashlib.md5(payload).hexdigest()
        other_md5 = hashlib.md5(b"other-bytes-same-length-xx").hexdigest()

        # 1. Stale listing ETag matches local file while HEAD ETag differs -> conflict (exit 65), no upload.
        proc, calls, _ = self._run_immutable_put(
            {
                "s3_list": {
                    "exit": 0,
                    "stdout": json.dumps({
                        "Contents": [{"Key": key, "Size": len(payload), "ETag": f'"{local_md5}"'}],
                        "IsTruncated": False,
                    }),
                },
                "head": {
                    "exit": 0,
                    "stdout": json.dumps({"ContentLength": len(payload), "ETag": f'"{other_md5}"', "Metadata": {}}),
                },
            },
            key=key,
            payload=payload,
            transport="s3",
        )
        self.assertEqual(proc.returncode, getattr(os, "EX_DATAERR", 65), proc.stderr)
        self.assertIn("immutable_object_conflict", proc.stderr)
        self.assertFalse([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]])

        # 2. Stale listing ETag differs while HEAD ETag matches -> accept (exit 0), no upload.
        proc, calls, _ = self._run_immutable_put(
            {
                "s3_list": {
                    "exit": 0,
                    "stdout": json.dumps({
                        "Contents": [{"Key": key, "Size": len(payload), "ETag": f'"{other_md5}"'}],
                        "IsTruncated": False,
                    }),
                },
                "head": {
                    "exit": 0,
                    "stdout": json.dumps({"ContentLength": len(payload), "ETag": f'"{local_md5}"', "Metadata": {}}),
                },
            },
            key=key,
            payload=payload,
            transport="s3",
        )
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertFalse([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]])

        # 3. Missing or non-MD5 HEAD ETag without sha256 metadata -> operational failure (exit 1, not 65), no upload.
        for label, head_doc in (
            ("missing_head_etag", {"ContentLength": len(payload), "Metadata": {}}),
            ("multipart_head_etag", {"ContentLength": len(payload), "ETag": f'"{local_md5}-2"', "Metadata": {}}),
        ):
            with self.subTest(case=label):
                proc, calls, _ = self._run_immutable_put(
                    {
                        "s3_list": {
                            "exit": 0,
                            "stdout": json.dumps({
                                "Contents": [{"Key": key, "Size": len(payload), "ETag": f'"{local_md5}"'}],
                                "IsTruncated": False,
                            }),
                        },
                        "head": {"exit": 0, "stdout": json.dumps(head_doc)},
                    },
                    key=key,
                    payload=payload,
                    transport="s3",
                )
                self.assertEqual(proc.returncode, 1, proc.stderr)
                self.assertNotIn("immutable_object_conflict", proc.stderr)
                self.assertFalse([c for c in calls if c["tool"] == "aws" and c["args"][:2] == ["s3", "cp"]])

"""Pacman rehearsal, installation, remote VM, and assembly CLI contracts."""

from contextlib import ExitStack, contextmanager
from io import BytesIO, StringIO
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest.mock import Mock, patch

from scripts.linux_release import (
    pacman_rehearsal,
    pacman_repository,
    r2_objects,
    repository_remote,
    repository_remote as pacman_installation,
)
from scripts.linux_release.native_package_records import PACMAN_FIXTURE_CASES
from scripts.linux_release.r2_objects import ImmutableObjectConflict
from scripts.linux_release.repository_remote import PacmanCommandFailure
from scripts.release_storage import s3 as release_s3
from scripts.linux_release.signing import digest
from scripts.verification_tests.distribution.pacman_repository_fixtures import (
    PACKAGE,
    inputs,
    manifest,
    package_name,
    trust,
)


@contextmanager
def fake_keyring(root: Path):
    home = root / "gnupg"
    home.mkdir(parents=True, exist_ok=True)
    yield home


class PacmanRepositoryCliAndSignatureTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.work = Path(temporary.name)
        self.inputs = inputs(self.work)
        self.catalog = trust(self.work / "trust")

    def test_binary_signature_and_assemble_build_signed_generation(self):
        subject = self.inputs / package_name("0.0.1")
        sig_out = self.work / "out.sig"
        with patch.object(pacman_repository, "selection", return_value=({"fingerprint": "F" * 40, "generation": 1}, self.work / "pub.asc")), \
             patch.object(pacman_repository, "sign"), \
             patch.object(pacman_repository, "keyring", side_effect=lambda *_a: fake_keyring(self.work)), \
             patch.object(pacman_repository, "run", side_effect=lambda cmd, _h: Path(cmd[cmd.index("--output") + 1]).write_bytes(b"sig")), \
             patch.object(pacman_repository, "verify") as verify_mock:
            pacman_repository.binary_signature(subject, sig_out, self.catalog, self.work / "priv.asc", True)
        verify_mock.assert_called_once()
        self.assertEqual(sig_out.read_bytes(), b"sig")

        dest = self.work / "assembled"
        selected = manifest(self.inputs)

        def fake_repo_add(cmd, **_kwargs):
            db = Path(cmd[3])
            db.write_bytes(b"db")
            db.with_name(db.name.replace(".db.", ".files.")).write_bytes(b"files")

        with patch.object(pacman_repository, "selection", return_value=({"fingerprint": "F" * 40, "generation": 1}, self.work / "pub.asc")), \
             patch.object(pacman_repository, "package_info", return_value={"pkgname": PACKAGE, "pkgver": "0.0.1-1", "arch": "x86_64"}), \
             patch.object(pacman_repository, "binary_signature", side_effect=lambda _s, d, *_a: d.write_bytes(b"sig")), \
             patch.object(pacman_repository.subprocess, "run", side_effect=fake_repo_add):
            receipt = pacman_repository.assemble(selected, self.inputs, dest, "preview", self.catalog,
                                                 self.work / "priv.asc", True, PACKAGE)
        self.assertEqual(receipt["family"], "pacman")
        self.assertTrue((dest / "painted-wolf-code-preview.db.sig").is_symlink())

        manifest_file = self.work / "manifest.json"
        manifest_file.write_text(json.dumps(selected))
        cli_dest = self.work / "cli-dest"
        argv = ["pacman_repository", "--manifest", str(manifest_file), "--inputs", str(self.inputs),
                "--destination", str(cli_dest), "--catalog", str(self.catalog),
                "--private-key", str(self.work / "priv.asc"), "--channel", "preview", "--rehearsal"]
        with patch.object(sys, "argv", argv), \
             patch.object(pacman_repository, "assemble", side_effect= lambda *_a: (cli_dest.mkdir(), {"ok": True})[1]):
            pacman_repository.main()
        self.assertTrue((cli_dest / "generation.json").is_file())
        with patch.object(sys, "argv", argv), \
             patch.object(pacman_repository, "assemble", side_effect=ValueError("bad input")), \
             patch.object(sys, "stderr", new_callable=StringIO):
            with self.assertRaises(SystemExit):
                pacman_repository.main()


class PacmanInstallationContractTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.work = Path(temporary.name)

    def test_pacman_installation_local_and_repository_modes(self):
        pkg = self.work / "pkg.pkg.tar.zst"
        pkg.write_bytes(b"pkg")
        root = self.work / "root"
        with patch.object(pacman_installation, "selection", return_value=({"fingerprint": "F" * 40}, self.work / "pub.asc")), \
             patch.object(pacman_installation, "keyring", side_effect=lambda *_a: fake_keyring(self.work)), \
             patch.object(pacman_installation, "run"), \
             patch.object(pacman_installation.subprocess, "run"), \
             patch.object(pacman_installation.subprocess, "check_output", return_value=PACKAGE + "\n"):
            pacman_installation.install(pkg, root, self.work / "cat", PACKAGE)
            local_conf = (root / "pacman.conf").read_text()
            self.assertIn("SigLevel = Required DatabaseRequired", local_conf)
            self.assertIn("LocalFileSigLevel = Required", local_conf)
            pacman_installation.install(pkg, root, self.work / "cat", PACKAGE, self.work / "repo")
            repo_conf = (root / "pacman.conf").read_text()
            self.assertIn("SigLevel = Required DatabaseRequired", repo_conf)
        with patch.object(pacman_installation, "selection", return_value=({"fingerprint": "F" * 40}, self.work / "pub.asc")), \
             patch.object(pacman_installation, "keyring", side_effect=lambda *_a: fake_keyring(self.work)), \
             patch.object(pacman_installation, "run"), \
             patch.object(pacman_installation.subprocess, "run"), \
             patch.object(pacman_installation.subprocess, "check_output", return_value="other\n"):
            with self.assertRaisesRegex(ValueError, "wrong package owner"):
                pacman_installation.install(pkg, root, self.work / "cat", PACKAGE)



class PacmanRehearsalContractTests(unittest.TestCase):
    def setUp(self):
        temporary = tempfile.TemporaryDirectory()
        self.addCleanup(temporary.cleanup)
        self.work = Path(temporary.name)


    def test_repository_remote_transfers_bundle_and_validates_receipt(self):
        receipt = self.work / "remote-receipt.json"
        remote_dir = "/tmp/paintedwolf-repository-check.AbCd1234"
        remote_json = json.dumps({
            "format_version": 1,
            "rehearsal": True,
            "application_qualified": False,
            "cases": [*PACMAN_FIXTURE_CASES],
            "generations": [{"version": "0.0.1"}],
        }).encode()

        known_hosts = self.work / "kh"
        remote_commands: list[str] = []
        rehearsal_error: list[Exception] = []

        def record_ssh(cmd):
            self.assertEqual(cmd[0], "ssh")
            self.assertEqual(cmd[-2], "host.example")
            options: dict[str, str] = {}
            for flag, value in zip(cmd, cmd[1:]):
                if flag == "-o":
                    # OpenSSH uses the first value given for an option.
                    options.setdefault(*value.split("=", 1))
            self.assertEqual(options.get("StrictHostKeyChecking"), "yes")
            self.assertEqual(options.get("UserKnownHostsFile"), str(known_hosts))
            remote_commands.append(cmd[-1])

        def check_out(cmd, **_kwargs):
            if cmd[0] == "ssh":
                record_ssh(cmd)
                return remote_dir + "\n" if "mktemp" in cmd[-1] else remote_json
            if cmd[:2] == ["git", "status"]:
                return ""
            return "f" * 40 + "\n"

        transferred: list[bytes] = []

        def fake_run(cmd, **kwargs):
            record_ssh(cmd)
            if "tar -xzf -" in cmd[-1] and kwargs.get("stdin") is not None:
                transferred.append(kwargs["stdin"].read())
            if "pacman_rehearsal" in cmd[-1] and rehearsal_error:
                raise rehearsal_error[0]

        argv = ["repository_remote", "--receipt", str(receipt), "--ssh-host", "host.example",
                "--ssh-port", "22", "--ssh-identity", str(self.work / "id"), "--ssh-known-hosts", str(known_hosts)]
        with patch.object(sys, "argv", argv), \
             patch.object(repository_remote.subprocess, "check_output", side_effect=check_out), \
             patch.object(repository_remote.subprocess, "run", side_effect=fake_run), \
             patch.object(sys, "stdout", new_callable=StringIO):
            repository_remote.main()
        self.assertTrue(json.loads(receipt.read_text())["rehearsal"])
        self.assertEqual(len(transferred), 1)
        rehearsal = (f"cd {remote_dir} && python3 -m scripts.linux_release.pacman_rehearsal"
                     " fixtures --receipt result.json")
        cleanup = f"rm -rf -- {remote_dir}"
        self.assertEqual(remote_commands[2:], [rehearsal, f"cat {remote_dir}/result.json", cleanup])

        # A failed remote rehearsal fails the caller and still removes the remote directory.
        remote_commands.clear()
        rehearsal_error.append(subprocess.CalledProcessError(1, "ssh"))
        with patch.object(sys, "argv", argv), \
             patch.object(repository_remote.subprocess, "check_output", side_effect=check_out), \
             patch.object(repository_remote.subprocess, "run", side_effect=fake_run), \
             patch.object(sys, "stderr", new_callable=StringIO):
            with self.assertRaises(SystemExit):
                repository_remote.main()
        self.assertEqual(remote_commands[2:], [rehearsal, cleanup])

        extracted = self.work / "relocated-remote-bundle"
        extracted.mkdir()
        with tarfile.open(fileobj=BytesIO(transferred[0]), mode="r:gz") as archive:
            archive.extractall(extracted)
        clean_env = {k: v for k, v in os.environ.items() if k != "PYTHONPATH"}
        subprocess.run(
            [sys.executable, "-B", "-m", "scripts.linux_release.pacman_rehearsal", "--help"],
            cwd=extracted,
            env=clean_env,
            check=True,
            stdout=subprocess.DEVNULL,
        )
        resolved_download = subprocess.check_output(
            [
                sys.executable,
                "-B",
                "-c",
                "import importlib, sys; "
                "importlib.import_module('scripts.linux_release.pacman_rehearsal'); "
                "print(sys.modules['ci_policy.download'].__file__)",
            ],
            cwd=extracted,
            env=clean_env,
            text=True,
        ).strip()
        self.assertEqual(
            Path(resolved_download).resolve(),
            (extracted / "scripts/ci_policy/download.py").resolve(),
        )
        with patch.object(sys, "argv", [*argv[:4], "-bad-host", *argv[5:]]), \
             patch.object(sys, "stderr", new_callable=StringIO):
            with self.assertRaises(SystemExit):
                repository_remote.main()

    def test_rehearsal_preserves_caller_signing_key_env(self):
        seen_during = []

        def fake_ephemeral(_path):
            seen_during.append("LINUX_PACKAGE_SIGNING_KEY" in os.environ)
            raise RuntimeError("stop after env check")

        with patch.dict(os.environ, {"LINUX_PACKAGE_SIGNING_KEY": "caller-key-value"}), \
             patch.object(pacman_rehearsal, "ephemeral", side_effect=fake_ephemeral):
            with self.assertRaisesRegex(RuntimeError, "stop after env check"):
                pacman_rehearsal._rehearse_with_prefix(self.work, None, "release-system-tests/env-check")
            self.assertEqual(seen_during, [False])
            self.assertEqual(os.environ.get("LINUX_PACKAGE_SIGNING_KEY"), "caller-key-value")

    def test_r2_objects_put_s3_passes_operation_key_and_source_file(self):
        src = self.work / "payload.txt"
        src.write_text("fixture", encoding="utf-8")
        commands = []

        def fake_run(cmd, **_kwargs):
            commands.append(cmd)
            return subprocess.CompletedProcess(cmd, 0, b"", b"")

        with patch.dict(os.environ, {"RELEASE_R2_TRANSPORT": "s3"}), \
             patch.object(r2_objects.subprocess, "run", side_effect=fake_run):
            r2_objects.put("prefix/immutable.pkg", src, mutable=False)
            r2_objects.put("prefix/current.json", src, mutable=True)
        self.assertEqual(len(commands), 2)
        self.assertEqual(commands[0][2:5], ["immutable", "prefix/immutable.pkg", str(src)])
        self.assertEqual(commands[1][2:5], ["put", "prefix/current.json", str(src)])

    def test_pacman_rehearsal_runs_local_and_r2_lifecycle(self):
        with self.assertRaisesRegex(ValueError, "invalid pacman generation"):
            pacman_rehearsal.rejected(lambda: None)

        ok_work = self.work / "run"
        ok_work.mkdir()
        result, cleaned = self._run_rehearsal_scenario(ok_work, return_cleanup_mock=True)
        cleaned.assert_called_once_with(result["storage_prefix"])
        self.assertTrue(result["isolated_r2_published"])
        # Successful control: the installed-effect observer detects a genuinely installed root.
        with self.assertRaises(ValueError):
            pacman_rehearsal._assert_no_installed_effect(ok_work / "native-root", PACKAGE)
        with self.assertRaises(ValueError):
            pacman_rehearsal._assert_no_installed_effect(ok_work / "r2-root", PACKAGE)
        receipt_out = self.work / "rehearsal-receipt.json"
        with patch.object(sys, "argv", ["pacman_rehearsal", "r2", "--receipt", str(receipt_out)]), \
             patch.object(pacman_rehearsal, "rehearsal_environment", return_value="https://r2.example.invalid"), \
             patch.object(pacman_rehearsal, "rehearse", return_value={"cases": []}), \
             patch.object(sys, "stdout", new_callable=StringIO):
            pacman_rehearsal.main()
        self.assertTrue(receipt_out.is_file())

    def test_pacman_install_boundary_adapter_distinguishes_started_pacman_from_same_exit_and_cleanup_errors(self):
        pkg = self.work / "pkg.pkg.tar.zst"
        pkg.write_bytes(b"pkg")

        def run_install(label: str, subprocess_side_effect, *, check_output_side_effect=None, gpg_side_effect=None):
            root = self.work / f"root-{label}"
            with patch.object(pacman_installation, "selection", return_value=({"fingerprint": "F" * 40}, self.work / "pub.asc")), \
                 patch.object(pacman_installation, "keyring", side_effect=lambda *_a: fake_keyring(self.work)), \
                 patch.object(pacman_installation, "run", side_effect=gpg_side_effect), \
                 patch.object(pacman_installation.subprocess, "run", side_effect=subprocess_side_effect), \
                 patch.object(pacman_installation.subprocess, "check_output", side_effect=check_output_side_effect or (lambda *_a, **_kw: PACKAGE + "\n")):
                pacman_installation.install(pkg, root, self.work / "cat", PACKAGE, self.work / "repo")
            return root

        # 1. Pacman starts (writes --logfile), exits 1, and chown succeeds -> PacmanCommandFailure bound to root.
        calls: list[list[str]] = []

        def pacman_started_and_exited_1(cmd, **_kw):
            calls.append(list(cmd))
            if "pacman" in cmd:
                logfile = Path(cmd[cmd.index("--logfile") + 1])
                logfile.write_text("[PACMAN] Running 'pacman -Syu'\n")
                raise subprocess.CalledProcessError(1, cmd, stderr=b"")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(PacmanCommandFailure) as ctx:
            run_install("started-exit1", pacman_started_and_exited_1)
        self.assertEqual(ctx.exception.root, self.work / "root-started-exit1")
        self.assertTrue(any("chown" in c for c in calls))

        # 2. Same-exit (exit 1) sudo failure before pacman starts (no pacman.log growth) -> NOT PacmanCommandFailure.
        def sudo_denied_exit_1(cmd, **_kw):
            if "pacman" in cmd:
                raise subprocess.CalledProcessError(1, cmd, stderr=b"sudo: a password is required\n")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install("sudo-exit1", sudo_denied_exit_1)
        self.assertNotIsInstance(ctx.exception, PacmanCommandFailure)

        # 2b. Empty 0-byte pacman.log created + exit 1 -> does NOT count as log growth -> NOT PacmanCommandFailure.
        def empty_log_exit_1(cmd, **_kw):
            if "pacman" in cmd:
                logfile = Path(cmd[cmd.index("--logfile") + 1])
                logfile.write_bytes(b"")
                raise subprocess.CalledProcessError(1, cmd, stderr=b"")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install("empty-log-exit1", empty_log_exit_1)
        self.assertNotIsInstance(ctx.exception, PacmanCommandFailure)

        # 3. Missing tooling (exit 127) -> plain CalledProcessError, NOT PacmanCommandFailure.
        def missing_pacman_127(cmd, **_kw):
            if "pacman" in cmd:
                raise subprocess.CalledProcessError(127, cmd, stderr=b"")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install("missing-127", missing_pacman_127)
        self.assertNotIsInstance(ctx.exception, PacmanCommandFailure)

        # 4. Cleanup chown failure (exit 1) after pacman succeeds -> visible CalledProcessError, NOT PacmanCommandFailure.
        def chown_failed_after_install(cmd, **_kw):
            if "chown" in cmd:
                raise subprocess.CalledProcessError(1, cmd, stderr=b"")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install("chown-after-ok", chown_failed_after_install)
        self.assertNotIsInstance(ctx.exception, PacmanCommandFailure)

        # 5. Cleanup chown failure (exit 1) after pacman started and exited 1 -> cleanup error stays visible!
        def chown_failed_after_pacman_fail(cmd, **_kw):
            if "pacman" in cmd:
                logfile = Path(cmd[cmd.index("--logfile") + 1])
                logfile.write_text("[PACMAN] Running 'pacman -Syu'\n")
                raise subprocess.CalledProcessError(1, cmd, stderr=b"")
            if "chown" in cmd:
                raise subprocess.CalledProcessError(1, cmd, stderr=b"")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install("chown-after-fail", chown_failed_after_pacman_fail)
        self.assertNotIsInstance(ctx.exception, PacmanCommandFailure)

        # 6. Post-install -Qoq failure (exit 1) -> plain CalledProcessError, NOT PacmanCommandFailure.
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install("qoq-exit1", lambda cmd, **_kw: subprocess.CompletedProcess(cmd, 0),
                        check_output_side_effect=subprocess.CalledProcessError(1, ["pacman", "-Qoq"]))
        self.assertNotIsInstance(ctx.exception, PacmanCommandFailure)

        # 7. Pre-install gpg failure (exit 1) -> plain CalledProcessError, NOT PacmanCommandFailure.
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install("gpg-exit1", lambda cmd, **_kw: subprocess.CompletedProcess(cmd, 0),
                        gpg_side_effect=subprocess.CalledProcessError(1, ["gpg", "--check-trustdb"]))
        self.assertNotIsInstance(ctx.exception, PacmanCommandFailure)

    def test_r2_put_and_s3_boundary_adapters_require_structured_conflict_signal(self):
        # Include a key with quotes and backslashes to prove JSON escaping round-trips cleanly across both writers.
        keys = (
            "release-system-tests/pacman-repositories-abc/generations/g1/pkg.pkg.tar.zst",
            'release-system-tests/quote"and\\slash/pkg.pkg.tar.zst',
        )
        payload = self.work / "payload"
        payload.write_bytes(b"pkg")

        # 1a. Exercise real s3.main() -> EX_DATAERR + structured JSON stderr -> fed into real r2_objects.put().
        for key in keys:
            with self.subTest(writer="s3.py", key=key):
                s3_stderr = StringIO()
                with patch.object(sys, "argv", ["s3.py", "immutable", key, str(payload)]), \
                     patch.object(release_s3, "immutable", side_effect=release_s3.ImmutableConflict("conflict", key=key)), \
                     patch.object(sys, "stderr", s3_stderr):
                    with self.assertRaises(SystemExit) as exit_ctx:
                        release_s3.main()
                self.assertEqual(exit_ctx.exception.code, getattr(os, "EX_DATAERR", 65))
                structured_err = s3_stderr.getvalue().encode("utf-8")
                self.assertEqual(json.loads(structured_err.decode("utf-8").strip()),
                                 {"code": "immutable_object_conflict", "key": key})

                with patch.dict(os.environ, {"RELEASE_R2_TRANSPORT": "s3"}, clear=False):
                    with patch.object(
                        r2_objects.subprocess,
                        "run",
                        side_effect=subprocess.CalledProcessError(
                            exit_ctx.exception.code,
                            ["python3", "s3.py", "immutable", key],
                            stderr=structured_err,
                        ),
                    ):
                        with self.assertRaises(ImmutableObjectConflict) as ctx:
                            r2_objects.put(key, payload, False)
                    self.assertEqual(ctx.exception.key, key)

        # 1b. Exercise real bash release-r2-immutable-put.sh with offline stubbed release-r2-rest.sh -> r2_objects.put().
        script_dir = self.work / "sh-writer"
        script_dir.mkdir()
        src_script = Path(__file__).resolve().parents[3] / "release-r2-immutable-put.sh"
        (script_dir / "release-r2-immutable-put.sh").write_text(src_script.read_text(encoding="utf-8"), encoding="utf-8")
        (script_dir / "release-r2-rest.sh").write_text(
            "r2_rest_require_env() { :; }\n"
            "r2_rest_file_md5() { echo '00000000000000000000000000000001'; }\n"
            "r2_rest_object_stat() { echo 'present'; }\n"
            "r2_rest_etag() { echo '00000000000000000000000000000002'; }\n",
            encoding="utf-8",
        )
        for key in keys:
            with self.subTest(writer="release-r2-immutable-put.sh", key=key):
                proc = subprocess.run(
                    ["bash", str(script_dir / "release-r2-immutable-put.sh"), "--key", key, "--file", str(payload)],
                    env={**os.environ, "RELEASE_R2_TRANSPORT": ""},
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    check=False,
                )
                self.assertEqual(proc.returncode, getattr(os, "EX_DATAERR", 65))
                self.assertEqual(json.loads(proc.stderr.decode("utf-8").strip()),
                                 {"code": "immutable_object_conflict", "key": key})
                with patch.dict(os.environ, {"RELEASE_R2_TRANSPORT": ""}, clear=False):
                    with patch.object(
                        r2_objects.subprocess,
                        "run",
                        side_effect=subprocess.CalledProcessError(
                            proc.returncode,
                            ["bash", str(script_dir / "release-r2-immutable-put.sh"), "--key", key, "--file", str(payload)],
                            stderr=proc.stderr,
                        ),
                    ):
                        with self.assertRaises(ImmutableObjectConflict) as ctx:
                            r2_objects.put(key, payload, False)
                    self.assertEqual(ctx.exception.key, key)

        key = keys[0]
        with patch.dict(os.environ, {"RELEASE_R2_TRANSPORT": "s3"}, clear=False):

            # 2. Same-exit (EX_DATAERR / 65) raw shell propagation WITHOUT structured JSON -> NOT ImmutableObjectConflict.
            with patch.object(
                r2_objects.subprocess,
                "run",
                side_effect=subprocess.CalledProcessError(
                    getattr(os, "EX_DATAERR", 65),
                    ["bash", "release-r2-immutable-put.sh"],
                    stderr=b"immutable R2 object already exists with different bytes\n",
                ),
            ):
                with self.assertRaises(subprocess.CalledProcessError) as ctx:
                    r2_objects.put(key, payload, False)
            self.assertNotIsInstance(ctx.exception, ImmutableObjectConflict)

            # 3. Structured JSON at exit 65 for a DIFFERENT key -> NOT ImmutableObjectConflict.
            wrong_key_err = json.dumps({"code": "immutable_object_conflict", "key": "release-system-tests/other/key"}).encode()
            with patch.object(
                r2_objects.subprocess,
                "run",
                side_effect=subprocess.CalledProcessError(
                    getattr(os, "EX_DATAERR", 65),
                    ["python3", "s3.py", "immutable", key],
                    stderr=wrong_key_err,
                ),
            ):
                with self.assertRaises(subprocess.CalledProcessError) as ctx:
                    r2_objects.put(key, payload, False)
            self.assertNotIsInstance(ctx.exception, ImmutableObjectConflict)

            # 4. Missing tooling (exit 127) and service error (exit 1) -> plain CalledProcessError.
            for code in (127, 1):
                with self.subTest(returncode=code), patch.object(
                    r2_objects.subprocess,
                    "run",
                    side_effect=subprocess.CalledProcessError(code, ["python3", "s3.py"], stderr=b""),
                ):
                    with self.assertRaises(subprocess.CalledProcessError) as ctx:
                        r2_objects.put(key, payload, False)
                    self.assertNotIsInstance(ctx.exception, ImmutableObjectConflict)

    def _run_rehearsal_scenario(self, work: Path, *, fault_site: str | None = None, fault_kind: str = "exit_127",
                                observed_child_keys: list[str | None] | None = None,
                                return_cleanup_mock: bool = False):
        # Distinct fingerprints per generated trust catalog (key, wrong, rotation).
        fingerprints = {"key": "1" * 40, "wrong": "9" * 40, "rotation": "2" * 40}

        def catalog_fingerprint(cat: Path) -> str:
            doc = json.loads(cat.read_text(encoding="utf-8"))
            return doc["generations"][0]["fingerprint"]

        def fake_ephemeral(path: Path):
            path.mkdir(parents=True, exist_ok=True)
            fp = fingerprints.get(path.name, "5" * 40)
            cat = path / "keys.json"
            cat.write_text(json.dumps({
                "signing_generation": 1,
                "generations": [{"generation": 1, "fingerprint": fp}],
            }))
            (path / "pub.asc").write_text(f"pub:{fp}\n")
            return cat

        def fake_selection(cat: Path, _rehearsal: bool = False):
            doc = json.loads(cat.read_text(encoding="utf-8"))
            row = doc["generations"][0]
            return row, cat.parent / "pub.asc"

        def fake_makepkg(_cmd, cwd=None, **_kwargs):
            if observed_child_keys is not None:
                observed_child_keys.append(os.environ.get("LINUX_PACKAGE_SIGNING_KEY"))
            ver = Path(cwd).name
            (Path(cwd) / f"{PACKAGE}-{ver}-1-x86_64.pkg.tar.zst").write_bytes(ver.encode())

        def fake_assemble(manifest_doc, _src, dest, _channel, cat, *_a):
            dest.mkdir(parents=True, exist_ok=True)
            fp = catalog_fingerprint(cat)
            ver = manifest_doc["version"]
            pkg_file = manifest_doc["packages"][0]["file"]
            (dest / pkg_file).write_bytes(ver.encode())
            db_payload = json.dumps({"version": ver, "signer": fp}, sort_keys=True).encode("utf-8")
            sig_payload = f"sig:{ver}:{fp}".encode("utf-8")
            (dest / "painted-wolf-code-preview.db").write_bytes(db_payload)
            (dest / "painted-wolf-code-preview.db.sig").write_bytes(sig_payload)
            return {**manifest_doc, "repository": "painted-wolf-code-preview",
                    "objects": [{"path": pkg_file}], "signer": fp}

        def fake_admit(rec, dest, cat, rehearsal=False):
            pkg_path = dest / rec["packages"][0]["file"]
            if (not rehearsal or rec.get("channel") == "stable" or catalog_fingerprint(cat) != rec["signer"]
                    or not pkg_path.is_file() or pkg_path.read_bytes() != rec["version"].encode()):
                raise ValueError("refused")

        state: dict = {
            "active": None,
            "active_signer": None,
            "r2_active": None,
            "withdrawn": False,
            "r2_withdrawn": False,
            "tampered_key": None,
            "r2_objects": {},
            "gpg_trust": {},
        }

        def fake_gpg_run(cmd, home, data=None):
            if "--import-ownertrust" in cmd and data:
                fp = data.decode("utf-8").split(":", 1)[0].strip()
                state["gpg_trust"][str(home)] = fp

        def fake_publish(rec, dest, origin, _url, cat, prev, _reh, op="publish"):
            fp = catalog_fingerprint(cat)
            if prev != state["active"] or (op == "publish" and (state["withdrawn"] or (state["active_signer"] and fp != state["active_signer"]))):
                raise ValueError("publish refused")
            if op == "withdraw":
                state["withdrawn"] = True
            ch = origin / "channels/pacman/preview/x86_64"
            ch.mkdir(parents=True, exist_ok=True)
            (ch / "painted-wolf-code-preview.db").write_bytes((dest / "painted-wolf-code-preview.db").read_bytes())
            (ch / "painted-wolf-code-preview.db.sig").write_bytes((dest / "painted-wolf-code-preview.db.sig").read_bytes())
            state["active"] = "gen-" + rec["version"] + "-" + op
            state["active_signer"] = fp
            return {"generation": state["active"], "version": rec["version"]}

        def fake_put(key: str, source: Path, _mutable: bool = False):
            state["r2_objects"][key] = source.read_bytes()

        def fake_public_bytes(url: str, expected: Path, _mutable: bool = False):
            key = url.split("https://r2.example.invalid/", 1)[1]
            if state["r2_objects"].get(key) != expected.read_bytes():
                raise ValueError(f"public R2 bytes mismatch for {key}")

        def fake_publish_r2(rec, dest, cat, pref, _orig, prev, _reh, op="publish", phase="all"):
            if state["tampered_key"] is not None:
                tkey = state["tampered_key"]

                def _adapter_run(cmd, **_kw):
                    if fault_site == "r2-tampered":
                        if fault_kind == "exit_127":
                            raise subprocess.CalledProcessError(127, cmd, stderr=b"")
                        if fault_kind == "service_error":
                            raise subprocess.CalledProcessError(1, cmd, stderr=b"")
                        if fault_kind == "shell_exit_65_no_json":
                            raise subprocess.CalledProcessError(getattr(os, "EX_DATAERR", 65), cmd, stderr=b"plain prose\n")
                        if fault_kind == "wrong_key_conflict":
                            bad = json.dumps({"code": "immutable_object_conflict", "key": "release-system-tests/other/key"}).encode()
                            raise subprocess.CalledProcessError(getattr(os, "EX_DATAERR", 65), cmd, stderr=bad)
                    good = json.dumps({"code": "immutable_object_conflict", "key": tkey}).encode()
                    raise subprocess.CalledProcessError(getattr(os, "EX_DATAERR", 65), cmd, stderr=good)

                with patch.object(r2_objects.subprocess, "run", side_effect=_adapter_run):
                    r2_objects._run_immutable_put(tkey, ["python3", "s3.py", "immutable", tkey])
            if phase == "stage":
                return {"generation": "staged-" + rec["version"]}
            if prev != state["r2_active"] or (op == "publish" and state["r2_withdrawn"]):
                raise ValueError("r2 refused")
            if op == "withdraw":
                state["r2_withdrawn"] = True
            channel_prefix = f"{pref}/channels/pacman/preview/x86_64"
            state["r2_objects"][f"{channel_prefix}/painted-wolf-code-preview.db"] = (dest / "painted-wolf-code-preview.db").read_bytes()
            state["r2_objects"][f"{channel_prefix}/painted-wolf-code-preview.db.sig"] = (dest / "painted-wolf-code-preview.db.sig").read_bytes()
            state["r2_active"] = "r2-" + rec["version"] + "-" + op
            return {"generation": state["r2_active"]}

        def read_channel_pair(config_path: Path) -> tuple[dict, bytes]:
            server = None
            for line in config_path.read_text(encoding="utf-8").splitlines():
                if line.startswith("Server = "):
                    server = line.split("Server = ", 1)[1].strip()
                    break
            if server is None:
                raise ValueError("pacman.conf missing Server")
            if server.startswith("file://"):
                ch_dir = Path(server[len("file://"):])
                db_doc = json.loads((ch_dir / "painted-wolf-code-preview.db").read_text(encoding="utf-8"))
                sig_bytes = (ch_dir / "painted-wolf-code-preview.db.sig").read_bytes()
                return db_doc, sig_bytes
            prefix = server.split("https://r2.example.invalid/", 1)[1]
            db_doc = json.loads(state["r2_objects"][f"{prefix}/painted-wolf-code-preview.db"].decode("utf-8"))
            sig_bytes = state["r2_objects"][f"{prefix}/painted-wolf-code-preview.db.sig"]
            return db_doc, sig_bytes

        # Outcomes are driven strictly by paired (db, db.sig, trusted_fp) inputs and recovery,
        # never by root directory names or attempt-order counters.
        def fake_subprocess_run(cmd, cwd=None, **_kw):
            if cmd and cmd[0] == "makepkg":
                return fake_makepkg(cmd, cwd=cwd, **_kw)
            if "pacman" in cmd:
                root = Path(cmd[cmd.index("--root") + 1])
                config_path = Path(cmd[cmd.index("--config") + 1])
                gpgdir = cmd[cmd.index("--gpgdir") + 1]
                logfile = Path(cmd[cmd.index("--logfile") + 1])
                trusted_fp = state["gpg_trust"].get(gpgdir)
                db_doc, sig_bytes = read_channel_pair(config_path)
                expected_sig = f"sig:{db_doc['version']}:{db_doc['signer']}".encode("utf-8")
                signature_valid = sig_bytes == expected_sig
                key_trusted = trusted_fp == db_doc["signer"]
                if not signature_valid or not key_trusted:
                    if fault_site == root.name:
                        if fault_kind == "exit_127":
                            raise subprocess.CalledProcessError(127, cmd, stderr=b"")
                        if fault_kind == "sudo_exit_1_no_log":
                            raise subprocess.CalledProcessError(1, cmd, stderr=b"sudo: a password is required\n")
                        if fault_kind == "installed_payload":
                            logfile.write_text("[PACMAN] Running 'pacman -Syu'\n")
                            val = root / "usr/share" / PACKAGE / "value"
                            val.parent.mkdir(parents=True, exist_ok=True)
                            val.write_text("leaked\n")
                            raise subprocess.CalledProcessError(1, cmd, stderr=b"")
                        if fault_kind == "installed_local_db":
                            logfile.write_text("[PACMAN] Running 'pacman -Syu'\n")
                            (root / "db/local" / f"{PACKAGE}-0.0.2-1").mkdir(parents=True, exist_ok=True)
                            raise subprocess.CalledProcessError(1, cmd, stderr=b"")
                    logfile.write_text("[PACMAN] Running 'pacman -Syu'\n")
                    raise subprocess.CalledProcessError(1, cmd, stderr=b"")
                if fault_site == root.name and fault_kind == "persistent_unrelated_exit_1":
                    with logfile.open("a", encoding="utf-8") as stream:
                        stream.write("[PACMAN] Running 'pacman -Syu' (persistent unrelated failure)\n")
                    raise subprocess.CalledProcessError(1, cmd, stderr=b"")
                val = root / "usr/share" / PACKAGE / "value"
                val.parent.mkdir(parents=True, exist_ok=True)
                ver = db_doc["version"]
                if not val.exists() or val.read_text().strip() < ver:
                    val.write_text(ver + "\n")
                return subprocess.CompletedProcess(cmd, 0)
            if "chown" in cmd:
                root = Path(cmd[-1])
                if fault_site == root.name and fault_kind == "chown_cleanup":
                    raise subprocess.CalledProcessError(1, cmd, stderr=b"")
                return subprocess.CompletedProcess(cmd, 0)
            return subprocess.CompletedProcess(cmd, 0)

        with ExitStack() as stack:
            stack.enter_context(patch.object(pacman_rehearsal.platform, "machine", return_value="x86_64"))
            stack.enter_context(patch.object(pacman_rehearsal, "ephemeral", side_effect=fake_ephemeral))
            stack.enter_context(patch.object(pacman_rehearsal, "assemble", side_effect=fake_assemble))
            stack.enter_context(patch.object(pacman_rehearsal, "admit", side_effect=fake_admit))
            stack.enter_context(patch.object(pacman_rehearsal, "publish", side_effect=fake_publish))
            stack.enter_context(patch.object(pacman_rehearsal, "publish_r2", side_effect=fake_publish_r2))
            stack.enter_context(patch.object(pacman_installation, "selection", side_effect=fake_selection))
            stack.enter_context(patch.object(pacman_installation, "keyring", side_effect=lambda *_a: fake_keyring(work)))
            stack.enter_context(patch.object(pacman_installation, "run", side_effect=fake_gpg_run))
            stack.enter_context(patch.object(subprocess, "run", side_effect=fake_subprocess_run))
            stack.enter_context(patch.object(pacman_installation.subprocess, "check_output", return_value=PACKAGE + "\n"))
            stack.enter_context(patch.object(pacman_rehearsal, "warm_absence"))
            stack.enter_context(patch.object(pacman_rehearsal, "put", side_effect=fake_put))
            stack.enter_context(patch.object(pacman_rehearsal, "public_bytes", side_effect=fake_public_bytes))
            stack.enter_context(patch.object(pacman_rehearsal, "tamper_fixture_object", side_effect=lambda key, *_a: state.__setitem__("tampered_key", key)))
            stack.enter_context(patch.object(pacman_rehearsal, "delete_fixture_object", side_effect=lambda *_a: state.__setitem__("tampered_key", None)))
            cleaned = stack.enter_context(patch.object(pacman_rehearsal, "cleanup_rehearsal_prefix", return_value=0))
            result = pacman_rehearsal.rehearse(work, "https://r2.example.invalid")
            return (result, cleaned) if return_cleanup_mock else result

    def test_pacman_rehearsal_rejects_unrelated_failures_and_installed_effects_at_all_four_sites(self):
        with patch.dict(os.environ, {}, clear=False):
            # Positive control through real install + r2_objects boundary adapters succeeds cleanly.
            ok_work = self.work / "positive-control"
            ok_work.mkdir()
            result = self._run_rehearsal_scenario(ok_work)
            self.assertTrue(result["isolated_r2_published"])
            with self.assertRaises(ValueError):
                pacman_rehearsal._assert_no_installed_effect(ok_work / "native-root", PACKAGE)
            with self.assertRaises(ValueError):
                pacman_rehearsal._assert_no_installed_effect(ok_work / "r2-root", PACKAGE)

            # All 3 install-refusal sites must reject missing tooling, same-exit sudo failure, cleanup errors,
            # persistent unrelated exit-1 failures (caught by matched positive control on same root/repo), and installed effects.
            for site in ("mismatched-root", "wrong-successor-root", "r2-mismatched-root"):
                for fault_kind, expected_exc in (
                    ("exit_127", subprocess.CalledProcessError),
                    ("sudo_exit_1_no_log", subprocess.CalledProcessError),
                    ("chown_cleanup", subprocess.CalledProcessError),
                    ("persistent_unrelated_exit_1", PacmanCommandFailure),
                    ("installed_payload", ValueError),
                    ("installed_local_db", ValueError),
                ):
                    with self.subTest(site=site, fault_kind=fault_kind):
                        case_work = self.work / f"{site}-{fault_kind}"
                        case_work.mkdir()
                        with self.assertRaises(expected_exc):
                            self._run_rehearsal_scenario(case_work, fault_site=site, fault_kind=fault_kind)

            # Site 4 (R2 tampered object) must reject missing tooling, service errors, raw shell exit 65, and wrong-key conflicts.
            for fault_kind, expected_exc in (
                ("exit_127", subprocess.CalledProcessError),
                ("service_error", subprocess.CalledProcessError),
                ("shell_exit_65_no_json", subprocess.CalledProcessError),
                ("wrong_key_conflict", subprocess.CalledProcessError),
            ):
                with self.subTest(site="r2-tampered", fault_kind=fault_kind):
                    case_work = self.work / f"r2-tampered-{fault_kind}"
                    case_work.mkdir()
                    with self.assertRaises(expected_exc):
                        self._run_rehearsal_scenario(case_work, fault_site="r2-tampered", fault_kind=fault_kind)

    def test_pacman_rehearsal_removes_signing_key_for_children_and_test_restores_environment(self):
        # 1. Originally absent LINUX_PACKAGE_SIGNING_KEY remains absent after normal and failing runs.
        with patch.dict(os.environ, {}, clear=False):
            os.environ.pop("LINUX_PACKAGE_SIGNING_KEY", None)
            with patch.dict(os.environ, {}, clear=False):
                child_keys: list[str | None] = []
                w1 = self.work / "env-absent-ok"
                w1.mkdir()
                self._run_rehearsal_scenario(w1, observed_child_keys=child_keys)
                self.assertTrue(child_keys and all(v is None for v in child_keys))
            self.assertNotIn("LINUX_PACKAGE_SIGNING_KEY", os.environ)

            with patch.dict(os.environ, {}, clear=False):
                w2 = self.work / "env-absent-fail"
                w2.mkdir()
                with self.assertRaises(subprocess.CalledProcessError):
                    self._run_rehearsal_scenario(w2, fault_site="mismatched-root", fault_kind="exit_127")
            self.assertNotIn("LINUX_PACKAGE_SIGNING_KEY", os.environ)

        # 2. Synthetic-present LINUX_PACKAGE_SIGNING_KEY is stripped before child processes and restored on exit/exception.
        sentinel = "SYNTHETIC-REHEARSAL-SIGNING-KEY"
        with patch.dict(os.environ, {"LINUX_PACKAGE_SIGNING_KEY": sentinel}, clear=False):
            with patch.dict(os.environ, {}, clear=False):
                child_keys = []
                w3 = self.work / "env-present-ok"
                w3.mkdir()
                self._run_rehearsal_scenario(w3, observed_child_keys=child_keys)
                self.assertTrue(child_keys and all(v is None for v in child_keys))
            self.assertEqual(os.environ.get("LINUX_PACKAGE_SIGNING_KEY"), sentinel)

            with patch.dict(os.environ, {}, clear=False):
                w4 = self.work / "env-present-fail"
                w4.mkdir()
                with self.assertRaises(subprocess.CalledProcessError):
                    self._run_rehearsal_scenario(w4, fault_site="r2-tampered", fault_kind="exit_127")
            self.assertEqual(os.environ.get("LINUX_PACKAGE_SIGNING_KEY"), sentinel)

    def test_child_to_host_error_classification_allowed_outcomes_and_unexpected_controls(self):
        pkg = self.work / "pkg.pkg.tar.zst"
        pkg.write_bytes(b"pkg")

        def run_install_with_root(root: Path, run_side_effect):
            with patch.object(pacman_installation, "selection", return_value=({"fingerprint": "F" * 40}, self.work / "pub.asc")), \
                 patch.object(pacman_installation, "keyring", side_effect=lambda *_a: fake_keyring(self.work)), \
                 patch.object(pacman_installation, "run"), \
                 patch.object(pacman_installation.subprocess, "run", side_effect=run_side_effect), \
                 patch.object(pacman_installation.subprocess, "check_output", return_value=PACKAGE + "\n"):
                pacman_installation.install(pkg, root, self.work / "cat", PACKAGE, self.work / "repo")

        # 1. Pre-existing non-empty pacman.log with NO new bytes on exit 1 -> unexpected control.
        stale_root = self.work / "stale-log-no-growth"
        stale_root.mkdir()
        (stale_root / "pacman.log").write_text("[PACMAN] prior run\n")

        def stale_no_growth(cmd, **_kw):
            if "pacman" in cmd:
                raise subprocess.CalledProcessError(1, cmd, stderr=b"sudo: pre-start denial\n")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install_with_root(stale_root, stale_no_growth)
        self.assertNotIsInstance(ctx.exception, PacmanCommandFailure)

        # 2. Pre-existing non-empty pacman.log WITH new bytes appended on exit 1 -> allowed PacmanCommandFailure bound to root.
        grow_root = self.work / "stale-log-with-growth"
        grow_root.mkdir()
        (grow_root / "pacman.log").write_text("[PACMAN] prior run\n")

        def append_on_exit_1(cmd, **_kw):
            if "pacman" in cmd:
                logfile = Path(cmd[cmd.index("--logfile") + 1])
                with logfile.open("a", encoding="utf-8") as handle:
                    handle.write("[PACMAN] Running 'pacman -Syu'\n")
                raise subprocess.CalledProcessError(1, cmd, stderr=b"")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(PacmanCommandFailure) as ctx:
            run_install_with_root(grow_root, append_on_exit_1)
        self.assertEqual(ctx.exception.root, grow_root)

        # 3. Non-1 exit codes (e.g. exit 2, exit 143) even with log growth -> unexpected control (plain CalledProcessError).
        for code in (2, 143):
            with self.subTest(exit_code=code):
                code_root = self.work / f"non1-exit-{code}"
                code_root.mkdir()

                def non1_with_log(cmd, _code=code, **_kw):
                    if "pacman" in cmd:
                        Path(cmd[cmd.index("--logfile") + 1]).write_text("[PACMAN] Running 'pacman -Syu'\n")
                        raise subprocess.CalledProcessError(_code, cmd, stderr=b"")
                    return subprocess.CompletedProcess(cmd, 0)

                with self.assertRaises(subprocess.CalledProcessError) as ctx:
                    run_install_with_root(code_root, non1_with_log)
                self.assertNotIsInstance(ctx.exception, PacmanCommandFailure)

        # 4. rejected() allows ValueError/OSError/KeyError and propagates unexpected controls (RuntimeError/TypeError).
        for allowed in (ValueError("v"), OSError("o"), KeyError("k")):
            with self.subTest(allowed=type(allowed).__name__):
                pacman_rehearsal.rejected(lambda exc=allowed: (_ for _ in ()).throw(exc))
        for unexpected in (RuntimeError("r"), TypeError("t")):
            with self.subTest(unexpected=type(unexpected).__name__):
                with self.assertRaises(type(unexpected)):
                    pacman_rehearsal.rejected(lambda exc=unexpected: (_ for _ in ()).throw(exc))

        # 5. r2_objects._run_immutable_put classification: multi-line JSON at exit 65 vs unexpected controls.
        key = "release-system-tests/classification/pkg.pkg.tar.zst"
        noisy_valid = b"warning: transient retry\n" + json.dumps({"code": "immutable_object_conflict", "key": key}).encode() + b"\n"
        with patch.object(
            r2_objects.subprocess,
            "run",
            side_effect=subprocess.CalledProcessError(getattr(os, "EX_DATAERR", 65), ["s3.py"], stderr=noisy_valid),
        ):
            with self.assertRaises(ImmutableObjectConflict) as ctx:
                r2_objects._run_immutable_put(key, ["s3.py"])
        self.assertEqual(ctx.exception.key, key)

        for label, rc, stderr in (
            ("malformed_json_65", getattr(os, "EX_DATAERR", 65), b"{not-json\n"),
            ("wrong_code_65", getattr(os, "EX_DATAERR", 65), json.dumps({"code": "other_error", "key": key}).encode()),
            ("non_dict_json_65", getattr(os, "EX_DATAERR", 65), b'["immutable_object_conflict"]\n'),
            ("valid_json_exit_1", 1, json.dumps({"code": "immutable_object_conflict", "key": key}).encode()),
        ):
            with self.subTest(r2_case=label), patch.object(
                r2_objects.subprocess,
                "run",
                side_effect=subprocess.CalledProcessError(rc, ["s3.py"], stderr=stderr),
            ):
                with self.assertRaises(subprocess.CalledProcessError) as ctx:
                    r2_objects._run_immutable_put(key, ["s3.py"])
                self.assertNotIsInstance(ctx.exception, ImmutableObjectConflict)


if __name__ == "__main__":
    unittest.main()

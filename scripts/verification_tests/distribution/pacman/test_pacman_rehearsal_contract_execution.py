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
from scripts.linux_release.r2_objects import ImmutableObjectConflict
from scripts.linux_release.repository_remote import PacmanInstallRefusal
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
             patch.object(pacman_repository, "verify"):
            pacman_repository.binary_signature(subject, sig_out, self.catalog, self.work / "priv.asc", True)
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
            pacman_installation.install(pkg, root, self.work / "cat", PACKAGE, self.work / "repo")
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
        remote_json = json.dumps({"rehearsal": True, "application_qualified": False}).encode()

        def check_out(cmd, **_kwargs):
            if "mktemp" in cmd[-1]:
                return remote_dir + "\n"
            if cmd[-1].startswith("cat "):
                return remote_json
            if cmd[:2] == ["git", "status"]:
                return ""
            return "f" * 40 + "\n"

        transferred: list[bytes] = []

        def fake_run(cmd, **kwargs):
            if "tar -xzf -" in cmd[-1] and kwargs.get("stdin") is not None:
                transferred.append(kwargs["stdin"].read())

        argv = ["repository_remote", "--receipt", str(receipt), "--ssh-host", "host.example",
                "--ssh-port", "22", "--ssh-identity", str(self.work / "id"), "--ssh-known-hosts", str(self.work / "kh")]
        with patch.object(sys, "argv", argv), \
             patch.object(repository_remote.subprocess, "check_output", side_effect=check_out), \
             patch.object(repository_remote.subprocess, "run", side_effect=fake_run), \
             patch.object(sys, "stdout", new_callable=StringIO):
            repository_remote.main()
        self.assertTrue(json.loads(receipt.read_text())["rehearsal"])
        self.assertEqual(len(transferred), 1)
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

    def test_pacman_rehearsal_runs_local_and_r2_lifecycle(self):
        with self.assertRaisesRegex(ValueError, "invalid pacman generation"):
            pacman_rehearsal.rejected(lambda: None)

        def fake_ephemeral(path: Path):
            path.mkdir(parents=True, exist_ok=True)
            cat = path / "keys.json"
            cat.write_text(json.dumps({"signing_generation": 1, "generations": [{"generation": 1}]}))
            return cat

        def fake_makepkg(_cmd, cwd=None, **_kwargs):
            ver = Path(cwd).name
            (Path(cwd) / f"{PACKAGE}-{ver}-1-x86_64.pkg.tar.zst").write_bytes(ver.encode())

        def fake_assemble(manifest_doc, _src, dest, *_a):
            dest.mkdir(parents=True, exist_ok=True)
            pkg_file = manifest_doc["packages"][0]["file"]
            (dest / pkg_file).write_bytes(manifest_doc["version"].encode())
            (dest / "painted-wolf-code-preview.db.sig").write_bytes(b"sig")
            return {**manifest_doc, "repository": "painted-wolf-code-preview",
                    "objects": [{"path": pkg_file}], "signer": str(_a[1])}

        def fake_admit(rec, dest, cat, rehearsal=False):
            pkg_path = dest / rec["packages"][0]["file"]
            if (not rehearsal or rec.get("channel") == "stable" or str(cat) != rec["signer"]
                    or not pkg_path.is_file() or pkg_path.read_bytes() != rec["version"].encode()):
                raise ValueError("refused")

        state = {
            "active": None,
            "r2_active": None,
            "withdrawn": False,
            "r2_withdrawn": False,
            "tampered_key": None,
        }

        def fake_publish(rec, _dest, origin, _url, cat, prev, _reh, op="publish"):
            if prev != state["active"] or (op == "publish" and (state["withdrawn"] or "rotation" in str(cat))):
                raise ValueError("publish refused")
            if op == "withdraw":
                state["withdrawn"] = True
            ch = origin / "channels/pacman/preview/x86_64"
            ch.mkdir(parents=True, exist_ok=True)
            (ch / "painted-wolf-code-preview.db.sig").write_bytes(b"sig")
            state["active"] = "gen-" + rec["version"] + "-" + op
            return {"generation": state["active"], "version": rec["version"]}

        def fake_publish_r2(rec, _dest, cat, _pref, _orig, prev, _reh, op="publish", phase="all"):
            if state["tampered_key"] is not None:
                raise ImmutableObjectConflict(
                    state["tampered_key"],
                    getattr(os, "EX_DATAERR", 65),
                    ["s3.py", "immutable", state["tampered_key"]],
                    stderr=b"immutable R2 object already exists with different bytes\n",
                )
            if phase == "stage":
                return {"generation": "staged-" + rec["version"]}
            if prev != state["r2_active"] or (op == "publish" and state["r2_withdrawn"]):
                raise ValueError("r2 refused")
            if op == "withdraw":
                state["r2_withdrawn"] = True
            state["r2_active"] = "r2-" + rec["version"] + "-" + op
            return {"generation": state["r2_active"]}

        def fake_install(pkg_path, root, *_a):
            if any(k in root.name for k in ("mismatched", "wrong-successor")):
                raise PacmanInstallRefusal(
                    1,
                    ["sudo", "-n", "pacman", "-Syu"],
                    stderr=b"error: painted-wolf-code-preview: signature from \"Fixture\" is unknown trust\n",
                )
            ver = "0.0.3" if ("0.0.3" in pkg_path.name) else ("0.0.2" if "0.0.2" in pkg_path.name else "0.0.1")
            val = root / "usr/share" / PACKAGE / "value"
            val.parent.mkdir(parents=True, exist_ok=True)
            val.write_text(ver + "\n")

        with ExitStack() as stack:
            stack.enter_context(patch.dict(os.environ, {}, clear=False))
            stack.enter_context(patch.object(pacman_rehearsal.platform, "machine", return_value="x86_64"))
            stack.enter_context(patch.object(pacman_rehearsal, "ephemeral", side_effect=fake_ephemeral))
            stack.enter_context(patch.object(pacman_rehearsal.subprocess, "run", side_effect=fake_makepkg))
            stack.enter_context(patch.object(pacman_rehearsal, "assemble", side_effect=fake_assemble))
            stack.enter_context(patch.object(pacman_rehearsal, "admit", side_effect=fake_admit))
            stack.enter_context(patch.object(pacman_rehearsal, "publish", side_effect=fake_publish))
            stack.enter_context(patch.object(pacman_rehearsal, "publish_r2", side_effect=fake_publish_r2))
            stack.enter_context(patch.object(pacman_rehearsal, "install", side_effect=fake_install))
            stack.enter_context(patch.object(pacman_rehearsal, "warm_absence"))
            stack.enter_context(patch.object(pacman_rehearsal, "put"))
            stack.enter_context(patch.object(pacman_rehearsal, "public_bytes"))
            stack.enter_context(patch.object(pacman_rehearsal, "tamper_fixture_object", side_effect=lambda key, *_a: state.__setitem__("tampered_key", key)))
            stack.enter_context(patch.object(pacman_rehearsal, "delete_fixture_object", side_effect=lambda *_a: state.__setitem__("tampered_key", None)))
            cleaned = stack.enter_context(patch.object(pacman_rehearsal, "cleanup_rehearsal_prefix", return_value=0))
            result = pacman_rehearsal.rehearse(self.work / "run", "https://r2.example.invalid")
        cleaned.assert_called_once_with(result["storage_prefix"])
        self.assertTrue(result["isolated_r2_published"])
        # Successful control: the installed-effect observer detects a genuinely installed root.
        with self.assertRaises(ValueError):
            pacman_rehearsal._assert_no_installed_effect(self.work / "run" / "native-root", PACKAGE)
        with self.assertRaises(ValueError):
            pacman_rehearsal._assert_no_installed_effect(self.work / "run" / "r2-root", PACKAGE)
        receipt_out = self.work / "rehearsal-receipt.json"
        with patch.object(sys, "argv", ["pacman_rehearsal", "r2", "--receipt", str(receipt_out)]), \
             patch.object(pacman_rehearsal, "rehearsal_environment", return_value="https://r2.example.invalid"), \
             patch.object(pacman_rehearsal, "rehearse", return_value={"cases": []}), \
             patch.object(sys, "stdout", new_callable=StringIO):
            pacman_rehearsal.main()
        self.assertTrue(receipt_out.is_file())

    def test_pacman_install_distinguishes_signature_refusal_from_tooling_and_cleanup_errors(self):
        pkg = self.work / "pkg.pkg.tar.zst"
        pkg.write_bytes(b"pkg")

        def run_install(subprocess_side_effect, *, check_output_side_effect=None, gpg_side_effect=None):
            root = self.work / f"root-{abs(hash((str(subprocess_side_effect), str(check_output_side_effect), str(gpg_side_effect))))}"
            with patch.object(pacman_installation, "selection", return_value=({"fingerprint": "F" * 40}, self.work / "pub.asc")), \
                 patch.object(pacman_installation, "keyring", side_effect=lambda *_a: fake_keyring(self.work)), \
                 patch.object(pacman_installation, "run", side_effect=gpg_side_effect), \
                 patch.object(pacman_installation.subprocess, "run", side_effect=subprocess_side_effect), \
                 patch.object(pacman_installation.subprocess, "check_output", side_effect=check_output_side_effect or (lambda *_a, **_kw: PACKAGE + "\n")):
                pacman_installation.install(pkg, root, self.work / "cat", PACKAGE, self.work / "repo")

        # 1. Genuine pacman signature refusal + clean chown -> PacmanInstallRefusal.
        calls: list[list[str]] = []

        def genuine_refusal(cmd, **_kw):
            calls.append(list(cmd))
            if "pacman" in cmd:
                raise subprocess.CalledProcessError(1, cmd, stderr=b"error: invalid or corrupted database (PGP signature)\n")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(PacmanInstallRefusal):
            run_install(genuine_refusal)
        self.assertTrue(any("chown" in c for c in calls))

        # 2. Missing tooling (exit 127) -> plain CalledProcessError, NOT PacmanInstallRefusal.
        def missing_pacman(cmd, **_kw):
            if "pacman" in cmd:
                raise subprocess.CalledProcessError(127, cmd, stderr=b"pacman: command not found\n")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install(missing_pacman)
        self.assertNotIsInstance(ctx.exception, PacmanInstallRefusal)

        # 3. Unrelated sudo/service failure (exit 1 without signature diagnostic) -> NOT PacmanInstallRefusal.
        def sudo_denied(cmd, **_kw):
            if "pacman" in cmd:
                raise subprocess.CalledProcessError(1, cmd, stderr=b"sudo: a password is required\n")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install(sudo_denied)
        self.assertNotIsInstance(ctx.exception, PacmanInstallRefusal)

        # 4. Cleanup chown failure after pacman succeeds -> visible CalledProcessError, NOT PacmanInstallRefusal.
        def chown_failed_after_install(cmd, **_kw):
            if "chown" in cmd:
                raise subprocess.CalledProcessError(1, cmd, stderr=b"chown: operation not permitted\n")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install(chown_failed_after_install)
        self.assertNotIsInstance(ctx.exception, PacmanInstallRefusal)

        # 5. Cleanup chown failure after pacman refuses -> cleanup error stays visible (NOT PacmanInstallRefusal).
        def chown_failed_after_refusal(cmd, **_kw):
            if "pacman" in cmd:
                raise subprocess.CalledProcessError(1, cmd, stderr=b"error: invalid or corrupted database (PGP signature)\n")
            if "chown" in cmd:
                raise subprocess.CalledProcessError(1, cmd, stderr=b"chown: failed\n")
            return subprocess.CompletedProcess(cmd, 0)

        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install(chown_failed_after_refusal)
        self.assertNotIsInstance(ctx.exception, PacmanInstallRefusal)

        # 6. Post-install -Qoq failure -> plain CalledProcessError, NOT PacmanInstallRefusal.
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install(lambda cmd, **_kw: subprocess.CompletedProcess(cmd, 0),
                        check_output_side_effect=subprocess.CalledProcessError(1, ["pacman", "-Qoq"]))
        self.assertNotIsInstance(ctx.exception, PacmanInstallRefusal)

        # 7. Pre-install gpg failure -> plain CalledProcessError, NOT PacmanInstallRefusal.
        with self.assertRaises(subprocess.CalledProcessError) as ctx:
            run_install(lambda cmd, **_kw: subprocess.CompletedProcess(cmd, 0),
                        gpg_side_effect=subprocess.CalledProcessError(2, ["gpg", "--check-trustdb"]))
        self.assertNotIsInstance(ctx.exception, PacmanInstallRefusal)

    def test_r2_put_distinguishes_immutable_conflict_from_tooling_and_service_errors(self):
        key = "release-system-tests/pacman-repositories-abc/generations/g1/pkg.pkg.tar.zst"
        payload = self.work / "payload"
        payload.write_bytes(b"pkg")

        with patch.dict(os.environ, {"RELEASE_R2_TRANSPORT": "s3"}, clear=False):
            # Genuine EX_DATAERR (65) immutable conflict -> ImmutableObjectConflict bound to key.
            with patch.object(
                r2_objects.subprocess,
                "run",
                side_effect=subprocess.CalledProcessError(
                    getattr(os, "EX_DATAERR", 65),
                    ["python3", "s3.py", "immutable", key],
                    stderr=b"immutable R2 object already exists with different bytes\n",
                ),
            ):
                with self.assertRaises(ImmutableObjectConflict) as ctx:
                    r2_objects.put(key, payload, False)
            self.assertEqual(ctx.exception.key, key)

            # Missing tooling (exit 127) -> plain CalledProcessError, NOT ImmutableObjectConflict.
            with patch.object(
                r2_objects.subprocess,
                "run",
                side_effect=subprocess.CalledProcessError(127, ["python3", "s3.py"], stderr=b"python3: not found\n"),
            ):
                with self.assertRaises(subprocess.CalledProcessError) as ctx:
                    r2_objects.put(key, payload, False)
            self.assertNotIsInstance(ctx.exception, ImmutableObjectConflict)

            # Generic service/auth failure (exit 1) -> plain CalledProcessError, NOT ImmutableObjectConflict.
            with patch.object(
                r2_objects.subprocess,
                "run",
                side_effect=subprocess.CalledProcessError(1, ["python3", "s3.py"], stderr=b"S3 head-object failed\n"),
            ):
                with self.assertRaises(subprocess.CalledProcessError) as ctx:
                    r2_objects.put(key, payload, False)
            self.assertNotIsInstance(ctx.exception, ImmutableObjectConflict)

    def _run_rehearsal_scenario(self, work: Path, *, fault_site: str | None = None, fault_kind: str = "exit_127",
                                observed_child_keys: list[str | None] | None = None):
        def fake_ephemeral(path: Path):
            path.mkdir(parents=True, exist_ok=True)
            cat = path / "keys.json"
            cat.write_text(json.dumps({"signing_generation": 1, "generations": [{"generation": 1}]}))
            return cat

        def fake_makepkg(_cmd, cwd=None, **_kwargs):
            if observed_child_keys is not None:
                observed_child_keys.append(os.environ.get("LINUX_PACKAGE_SIGNING_KEY"))
            ver = Path(cwd).name
            (Path(cwd) / f"{PACKAGE}-{ver}-1-x86_64.pkg.tar.zst").write_bytes(ver.encode())

        def fake_assemble(manifest_doc, _src, dest, *_a):
            dest.mkdir(parents=True, exist_ok=True)
            pkg_file = manifest_doc["packages"][0]["file"]
            (dest / pkg_file).write_bytes(manifest_doc["version"].encode())
            (dest / "painted-wolf-code-preview.db.sig").write_bytes(b"sig")
            return {**manifest_doc, "repository": "painted-wolf-code-preview",
                    "objects": [{"path": pkg_file}], "signer": str(_a[1])}

        def fake_admit(rec, dest, cat, rehearsal=False):
            pkg_path = dest / rec["packages"][0]["file"]
            if (not rehearsal or rec.get("channel") == "stable" or str(cat) != rec["signer"]
                    or not pkg_path.is_file() or pkg_path.read_bytes() != rec["version"].encode()):
                raise ValueError("refused")

        state = {"active": None, "r2_active": None, "withdrawn": False, "r2_withdrawn": False, "tampered_key": None}

        def fake_publish(rec, _dest, origin, _url, cat, prev, _reh, op="publish"):
            if prev != state["active"] or (op == "publish" and (state["withdrawn"] or "rotation" in str(cat))):
                raise ValueError("publish refused")
            if op == "withdraw":
                state["withdrawn"] = True
            ch = origin / "channels/pacman/preview/x86_64"
            ch.mkdir(parents=True, exist_ok=True)
            (ch / "painted-wolf-code-preview.db.sig").write_bytes(b"sig")
            state["active"] = "gen-" + rec["version"] + "-" + op
            return {"generation": state["active"], "version": rec["version"]}

        def fake_publish_r2(rec, _dest, cat, _pref, _orig, prev, _reh, op="publish", phase="all"):
            if state["tampered_key"] is not None:
                if fault_site == "r2-tampered":
                    if fault_kind == "exit_127":
                        raise subprocess.CalledProcessError(127, ["aws", "s3api"], stderr=b"aws: command not found\n")
                    if fault_kind == "service_error":
                        raise subprocess.CalledProcessError(1, ["python3", "s3.py"], stderr=b"S3 upload failed\n")
                    if fault_kind == "wrong_key_conflict":
                        raise ImmutableObjectConflict("release-system-tests/other/key", 65, ["s3.py"], stderr=b"already exists with different bytes\n")
                raise ImmutableObjectConflict(
                    state["tampered_key"],
                    getattr(os, "EX_DATAERR", 65),
                    ["s3.py", "immutable", state["tampered_key"]],
                    stderr=b"immutable R2 object already exists with different bytes\n",
                )
            if phase == "stage":
                return {"generation": "staged-" + rec["version"]}
            if prev != state["r2_active"] or (op == "publish" and state["r2_withdrawn"]):
                raise ValueError("r2 refused")
            if op == "withdraw":
                state["r2_withdrawn"] = True
            state["r2_active"] = "r2-" + rec["version"] + "-" + op
            return {"generation": state["r2_active"]}

        def fake_install(pkg_path, root, *_a):
            if root.name in ("mismatched-root", "wrong-successor-root", "r2-mismatched-root"):
                if fault_site == root.name:
                    if fault_kind == "exit_127":
                        raise subprocess.CalledProcessError(127, ["sudo", "-n", "pacman"], stderr=b"pacman: command not found\n")
                    if fault_kind == "chown_cleanup":
                        raise subprocess.CalledProcessError(1, ["sudo", "-n", "chown"], stderr=b"chown: failed\n")
                    if fault_kind == "installed_payload":
                        val = root / "usr/share" / PACKAGE / "value"
                        val.parent.mkdir(parents=True, exist_ok=True)
                        val.write_text("leaked\n")
                        raise PacmanInstallRefusal(1, ["sudo", "-n", "pacman"], stderr=b"invalid or corrupted database\n")
                    if fault_kind == "installed_local_db":
                        entry = root / "db/local" / f"{PACKAGE}-0.0.2-1"
                        entry.mkdir(parents=True, exist_ok=True)
                        raise PacmanInstallRefusal(1, ["sudo", "-n", "pacman"], stderr=b"invalid or corrupted database\n")
                raise PacmanInstallRefusal(1, ["sudo", "-n", "pacman"], stderr=b"invalid or corrupted database (PGP signature)\n")
            ver = "0.0.3" if ("0.0.3" in pkg_path.name) else ("0.0.2" if "0.0.2" in pkg_path.name else "0.0.1")
            val = root / "usr/share" / PACKAGE / "value"
            val.parent.mkdir(parents=True, exist_ok=True)
            val.write_text(ver + "\n")

        with ExitStack() as stack:
            stack.enter_context(patch.object(pacman_rehearsal.platform, "machine", return_value="x86_64"))
            stack.enter_context(patch.object(pacman_rehearsal, "ephemeral", side_effect=fake_ephemeral))
            stack.enter_context(patch.object(pacman_rehearsal.subprocess, "run", side_effect=fake_makepkg))
            stack.enter_context(patch.object(pacman_rehearsal, "assemble", side_effect=fake_assemble))
            stack.enter_context(patch.object(pacman_rehearsal, "admit", side_effect=fake_admit))
            stack.enter_context(patch.object(pacman_rehearsal, "publish", side_effect=fake_publish))
            stack.enter_context(patch.object(pacman_rehearsal, "publish_r2", side_effect=fake_publish_r2))
            stack.enter_context(patch.object(pacman_rehearsal, "install", side_effect=fake_install))
            stack.enter_context(patch.object(pacman_rehearsal, "warm_absence"))
            stack.enter_context(patch.object(pacman_rehearsal, "put"))
            stack.enter_context(patch.object(pacman_rehearsal, "public_bytes"))
            stack.enter_context(patch.object(pacman_rehearsal, "tamper_fixture_object", side_effect=lambda key, *_a: state.__setitem__("tampered_key", key)))
            stack.enter_context(patch.object(pacman_rehearsal, "delete_fixture_object", side_effect=lambda *_a: state.__setitem__("tampered_key", None)))
            stack.enter_context(patch.object(pacman_rehearsal, "cleanup_rehearsal_prefix", return_value=0))
            return pacman_rehearsal.rehearse(work, "https://r2.example.invalid")

    def test_pacman_rehearsal_rejects_unrelated_failures_and_installed_effects_at_all_four_sites(self):
        with patch.dict(os.environ, {}, clear=False):
            # All 3 install-refusal sites must reject missing tooling, cleanup failures, and installed effects.
            for site in ("mismatched-root", "wrong-successor-root", "r2-mismatched-root"):
                for fault_kind, expected_exc in (
                    ("exit_127", subprocess.CalledProcessError),
                    ("chown_cleanup", subprocess.CalledProcessError),
                    ("installed_payload", ValueError),
                    ("installed_local_db", ValueError),
                ):
                    with self.subTest(site=site, fault_kind=fault_kind):
                        with self.assertRaises(expected_exc):
                            self._run_rehearsal_scenario(self.work / f"{site}-{fault_kind}", fault_site=site, fault_kind=fault_kind)

            # Site 4 (R2 tampered object) must reject missing tooling, service errors, and wrong-key conflicts.
            for fault_kind, expected_exc in (
                ("exit_127", subprocess.CalledProcessError),
                ("service_error", subprocess.CalledProcessError),
                ("wrong_key_conflict", ValueError),
            ):
                with self.subTest(site="r2-tampered", fault_kind=fault_kind):
                    with self.assertRaises(expected_exc):
                        self._run_rehearsal_scenario(self.work / f"r2-tampered-{fault_kind}", fault_site="r2-tampered", fault_kind=fault_kind)

    def test_pacman_rehearsal_removes_signing_key_for_children_and_test_restores_environment(self):
        # 1. Originally absent LINUX_PACKAGE_SIGNING_KEY remains absent after normal and failing runs.
        with patch.dict(os.environ, {}, clear=False):
            os.environ.pop("LINUX_PACKAGE_SIGNING_KEY", None)
            with patch.dict(os.environ, {}, clear=False):
                child_keys: list[str | None] = []
                self._run_rehearsal_scenario(self.work / "env-absent-ok", observed_child_keys=child_keys)
                self.assertTrue(child_keys and all(v is None for v in child_keys))
            self.assertNotIn("LINUX_PACKAGE_SIGNING_KEY", os.environ)

            with patch.dict(os.environ, {}, clear=False):
                with self.assertRaises(subprocess.CalledProcessError):
                    self._run_rehearsal_scenario(self.work / "env-absent-fail", fault_site="mismatched-root", fault_kind="exit_127")
            self.assertNotIn("LINUX_PACKAGE_SIGNING_KEY", os.environ)

        # 2. Synthetic-present LINUX_PACKAGE_SIGNING_KEY is stripped before child processes and restored on exit/exception.
        sentinel = "SYNTHETIC-REHEARSAL-SIGNING-KEY"
        with patch.dict(os.environ, {"LINUX_PACKAGE_SIGNING_KEY": sentinel}, clear=False):
            with patch.dict(os.environ, {}, clear=False):
                child_keys = []
                self._run_rehearsal_scenario(self.work / "env-present-ok", observed_child_keys=child_keys)
                self.assertTrue(child_keys and all(v is None for v in child_keys))
            self.assertEqual(os.environ.get("LINUX_PACKAGE_SIGNING_KEY"), sentinel)

            with patch.dict(os.environ, {}, clear=False):
                with self.assertRaises(subprocess.CalledProcessError):
                    self._run_rehearsal_scenario(self.work / "env-present-fail", fault_site="r2-tampered", fault_kind="exit_127")
            self.assertEqual(os.environ.get("LINUX_PACKAGE_SIGNING_KEY"), sentinel)


if __name__ == "__main__":
    unittest.main()

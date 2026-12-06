"""Unit and broken-app negative-control tests for git/credential-cancel and git/ssh-and-https."""
from __future__ import annotations

import json
from pathlib import Path
import subprocess
import tempfile
from types import SimpleNamespace
import unittest
from unittest import mock
import urllib.error
import urllib.request

from linux_release.installed_cases import desktop, desktop_git_transport as gt
from linux_release.installed_cases.records import CaseFailed, CaseUnavailable

BINDING = {
    "source_commit": "0" * 40,
    "artifact": {"id": "deb-amd64", "kind": "deb", "arch": "x86_64", "version": "1.1.0"},
}


class GitTransportHelperTests(unittest.TestCase):
    def test_installed_git_binary_enforces_install_root_containment(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            root = base / "opt"
            sealed = root / "engine-root" / "gitengine" / "bin" / "git"
            sealed.parent.mkdir(parents=True)
            sealed.write_text("#!/bin/sh\n", encoding="utf-8")
            outside = base / "outside-git"
            outside.write_text("#!/bin/sh\n", encoding="utf-8")

            git_bin, inst = gt._installed_git_binary({"install_root": str(root)})
            self.assertEqual(git_bin, sealed.resolve())
            self.assertEqual(inst, root.resolve())

            # Arbitrary binding["git_bin"] override is ignored; sealed path is always used.
            git_bin2, _ = gt._installed_git_binary({"install_root": str(root), "git_bin": str(outside)})
            self.assertEqual(git_bin2, sealed.resolve())

            # Symlink at default sealed path escaping install_root -> CaseFailed
            sealed.unlink()
            sealed.symlink_to(outside)
            with self.assertRaises(CaseFailed):
                gt._installed_git_binary({"install_root": str(root)})

            # Dangling symlink escaping install_root -> CaseFailed
            sealed.unlink()
            sealed.symlink_to(base / "nonexistent-outside-git")
            with self.assertRaises(CaseFailed):
                gt._installed_git_binary({"install_root": str(root)})

            # Missing sealed binary -> CaseUnavailable
            with self.assertRaises(CaseUnavailable):
                gt._installed_git_binary({"install_root": str(base / "missing")})

    def test_run_sealed_git_and_verify_exec_path_containment(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            inside = root / "engine-root" / "gitengine" / "libexec" / "git-core"
            inside.mkdir(parents=True)
            env = gt._thin_git_env(root)

            with mock.patch.object(
                gt.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=0, stdout=f"{inside}\n".encode(), stderr=b""),
            ):
                self.assertEqual(gt._verify_sealed_exec_path(root / "git", root, env), str(inside))

            # Escaped --exec-path -> CaseFailed
            with mock.patch.object(
                gt.subprocess,
                "run",
                return_value=SimpleNamespace(returncode=0, stdout=b"/usr/lib/git-core\n", stderr=b""),
            ):
                with self.assertRaises(CaseFailed):
                    gt._verify_sealed_exec_path(root / "git", root, env)

            # Timeout -> timed_out=True
            with mock.patch.object(gt.subprocess, "run", side_effect=subprocess.TimeoutExpired(["git"], 1)):
                res = gt._run_sealed_git(root / "git", ["clone"], env)
                self.assertTrue(res["timed_out"])

            # OSError executing an existing sealed binary -> CaseFailed (not CaseUnavailable)
            with mock.patch.object(gt.subprocess, "run", side_effect=OSError("bad elf")):
                with self.assertRaises(CaseFailed):
                    gt._run_sealed_git(root / "git", ["clone"], env)

    def test_loopback_http_fixtures_and_unwired_hooks(self):
        with gt._UnauthorizedServer() as srv:
            self.assertTrue(srv._server.daemon_threads)
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                urllib.request.urlopen(f"http://127.0.0.1:{srv.port}/repo.git/info/refs")
            self.assertEqual(ctx.exception.code, 401)
            self.assertEqual(srv.requests, 1)

        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp)
            (p / "hello.txt").write_text("ok", encoding="utf-8")
            with gt._StaticHttpServer(p) as srv:
                self.assertTrue(srv._server.daemon_threads)
                with urllib.request.urlopen(f"http://127.0.0.1:{srv.port}/hello.txt") as r:
                    self.assertEqual(r.read(), b"ok")

        with self.assertRaises(CaseUnavailable):
            gt._verify_app_credential_cancel(BINDING, Path("/opt/git"), Path("/opt"))
        with mock.patch.object(gt.shutil, "which", return_value=None):
            with self.assertRaises(CaseUnavailable):
                gt._verify_https_transport(Path("/opt/git"), Path("/tmp/repo.git"), {})
        with mock.patch.object(gt, "_find_sshd_binary", return_value=None):
            with self.assertRaises(CaseUnavailable):
                gt._verify_ssh_transport(Path("/opt/git"), Path("/tmp/repo.git"), {})

    def test_verify_https_and_ssh_transport_fixtures_pass_and_fail_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp)
            bare = base / "repo.git"
            bare.mkdir()
            bin_dir = base / "gitengine" / "bin"
            bin_dir.mkdir(parents=True)
            fake_git = bin_dir / "git"
            fake_git.write_text("#!/bin/sh\n", encoding="utf-8")
            fake_upload_pack = bin_dir / "git-upload-pack"
            fake_upload_pack.write_text("#!/bin/sh\n", encoding="utf-8")
            canary = "pw-canary-123\n"

            # _StaticHttpServer closes socket cleanly if TLS wrap fails during startup.
            bad_ctx = mock.MagicMock()
            bad_ctx.wrap_socket.side_effect = OSError("tls wrap failed")
            with self.assertRaises(OSError):
                with gt._StaticHttpServer(bare, ssl_context=bad_ctx):
                    pass

            # _expected_canary_from_bare fails closed on non-zero git show.
            with mock.patch.object(
                gt, "_run_sealed_git", return_value={"exit_code": 128, "timed_out": False, "stdout": "", "stderr": "bad"}
            ):
                with self.assertRaises(CaseFailed):
                    gt._expected_canary_from_bare(fake_git, bare, {})

            def make_https_git(untrusted_stderr: str):
                def _fake(git_bin, args, env, *, cwd=None, timeout=15.0):
                    if "show" in args:
                        return {"exit_code": 0, "timed_out": False, "stdout": canary, "stderr": ""}
                    if args[0] == "clone" and args[2].startswith("https://"):
                        if "GIT_SSL_CAINFO" not in env:
                            return {"exit_code": 128, "timed_out": False, "stdout": "", "stderr": untrusted_stderr}
                        dest = Path(args[3])
                        dest.mkdir(parents=True, exist_ok=True)
                        (dest / "canary.txt").write_text(canary, encoding="utf-8")
                        return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}
                    return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}
                return _fake

            def fake_openssl(cmd, **_kwargs):
                Path(cmd[cmd.index("-keyout") + 1]).write_text("k", encoding="utf-8")
                Path(cmd[cmd.index("-out") + 1]).write_text("c", encoding="utf-8")
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

            fake_ctx = mock.MagicMock()
            fake_ctx.wrap_socket.side_effect = lambda s, server_side=True: s
            for tls_err in (
                "fatal: unable to access: SSL certificate problem: self-signed certificate",
                "fatal: unable to access: SSL certificate verification failed: certificate signer not trusted.",
            ):
                with self.subTest(tls_err=tls_err):
                    with (
                        mock.patch.object(gt.shutil, "which", return_value="/usr/bin/openssl"),
                        mock.patch.object(gt.subprocess, "run", side_effect=fake_openssl),
                        mock.patch.object(gt.ssl, "SSLContext", return_value=fake_ctx),
                        mock.patch.object(gt, "_run_sealed_git", side_effect=make_https_git(tls_err)),
                    ):
                        res = gt._verify_https_transport(fake_git, bare, {})
                    self.assertTrue(res["passed"])
                    self.assertTrue(res["untrusted_refused"])
                    self.assertTrue(res["trusted_clone_ok"])

            # Negative control: unrelated non-zero exit (connection refused / auth error) is NOT TLS refusal.
            for unrelated_err in (
                "fatal: unable to access: Failed to connect to 127.0.0.1: Connection refused",
                "fatal: Authentication failed for 'https://127.0.0.1/repo.git'",
            ):
                with self.subTest(unrelated_err=unrelated_err):
                    with (
                        mock.patch.object(gt.shutil, "which", return_value="/usr/bin/openssl"),
                        mock.patch.object(gt.subprocess, "run", side_effect=fake_openssl),
                        mock.patch.object(gt.ssl, "SSLContext", return_value=fake_ctx),
                        mock.patch.object(gt, "_run_sealed_git", side_effect=make_https_git(unrelated_err)),
                    ):
                        bad_tls = gt._verify_https_transport(fake_git, bare, {})
                    self.assertFalse(bad_tls["untrusted_refused"])
                    self.assertFalse(bad_tls["passed"])

            # OpenSSL keygen failure -> CaseUnavailable.
            with (
                mock.patch.object(gt.shutil, "which", return_value="/usr/bin/openssl"),
                mock.patch.object(
                    gt, "_run_sealed_git", return_value={"exit_code": 0, "timed_out": False, "stdout": canary, "stderr": ""}
                ),
                mock.patch.object(
                    gt.subprocess, "run", return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"err")
                ),
            ):
                with self.assertRaises(CaseUnavailable):
                    gt._verify_https_transport(fake_git, bare, {})

            # _find_sshd_binary fallback and miss paths.
            with mock.patch.object(gt.shutil, "which", return_value="/usr/sbin/sshd"):
                self.assertEqual(gt._find_sshd_binary(), "/usr/sbin/sshd")
            with (
                mock.patch.object(gt.shutil, "which", return_value=None),
                mock.patch.object(gt.os.path, "isfile", side_effect=lambda p: p == "/usr/sbin/sshd"),
                mock.patch.object(gt.os, "access", return_value=True),
            ):
                self.assertEqual(gt._find_sshd_binary(), "/usr/sbin/sshd")
            with (
                mock.patch.object(gt.shutil, "which", return_value=None),
                mock.patch.object(gt.os.path, "isfile", return_value=False),
            ):
                self.assertIsNone(gt._find_sshd_binary())

            # _wait_tcp_ready: exited proc, ready socket, and expired deadline.
            dead_proc = mock.MagicMock()
            dead_proc.poll.return_value = 1
            self.assertFalse(gt._wait_tcp_ready(12345, dead_proc))
            live_proc = mock.MagicMock()
            live_proc.poll.return_value = None
            with mock.patch.object(gt.socket, "create_connection", return_value=mock.MagicMock()):
                self.assertTrue(gt._wait_tcp_ready(12345, live_proc))
            with (
                mock.patch.object(gt.socket, "create_connection", side_effect=OSError("refused")),
                mock.patch.object(gt.time, "monotonic", side_effect=[0.0, 0.1, 6.0]),
                mock.patch.object(gt.time, "sleep", return_value=None),
            ):
                self.assertFalse(gt._wait_tcp_ready(12345, live_proc))

            # Sealed upload-pack command resolution: sibling, multicall git upload-pack, and missing fail-closed.
            self.assertEqual(gt._sealed_upload_pack_command(fake_git), str(fake_upload_pack))
            multicall_dir = base / "multicall-git"
            multicall_dir.mkdir()
            multicall_git = multicall_dir / "git"
            multicall_git.write_text("#!/bin/sh\n", encoding="utf-8")
            self.assertEqual(gt._sealed_upload_pack_command(multicall_git), f"{multicall_git} upload-pack")
            with (
                mock.patch.object(gt, "_find_sshd_binary", return_value="/usr/sbin/sshd"),
                mock.patch.object(gt.shutil, "which", return_value="/usr/bin/ssh"),
            ):
                with self.assertRaises(CaseUnavailable):
                    gt._verify_ssh_transport(base / "absent-git", bare, {})

            # SSH transport positive control + wrong-host-key negative + strict loopback & perms.
            def fake_keygen(cmd, **_kwargs):
                key_p = Path(cmd[cmd.index("-f") + 1])
                key_p.write_text("priv", encoding="utf-8")
                tag = "WRONGKEY" if "wrong" in key_p.name else "RIGHTKEY"
                key_p.with_suffix(".pub").write_text(f"ssh-ed25519 AAAAC3Nza{tag} pwtest@host\n", encoding="utf-8")
                return SimpleNamespace(returncode=0, stdout=b"", stderr=b"")

            def make_ssh_git(wrong_host_stderr: str):
                def _fake(git_bin, args, env, *, cwd=None, timeout=15.0):
                    if "show" in args:
                        return {"exit_code": 0, "timed_out": False, "stdout": canary, "stderr": ""}
                    if args[0] == "clone":
                        self.assertIn("--upload-pack", args)
                        self.assertEqual(args[args.index("--upload-pack") + 1], str(fake_upload_pack))
                        ssh_cmd = env.get("GIT_SSH_COMMAND", "")
                        self.assertIn("StrictHostKeyChecking=yes", ssh_cmd)
                        self.assertIn("GlobalKnownHostsFile=/dev/null", ssh_cmd)
                        self.assertIn("-F /dev/null", ssh_cmd)
                        if "known_hosts_wrong" in ssh_cmd:
                            return {"exit_code": 128, "timed_out": False, "stdout": "", "stderr": wrong_host_stderr}
                        dest = Path(args[-1])
                        dest.mkdir(parents=True, exist_ok=True)
                        (dest / "canary.txt").write_text(canary, encoding="utf-8")
                        return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}
                    return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}
                return _fake

            captured_sshd_cfg: dict[str, str] = {}

            def capture_popen(cmd, **_kwargs):
                cfg_path = Path(cmd[cmd.index("-f") + 1])
                captured_sshd_cfg["text"] = cfg_path.read_text(encoding="utf-8")
                captured_sshd_cfg["dir_mode"] = oct(cfg_path.parent.stat().st_mode & 0o777)
                captured_sshd_cfg["cfg_mode"] = oct(cfg_path.stat().st_mode & 0o777)
                return fake_proc

            fake_proc = mock.MagicMock()
            fake_proc.poll.return_value = None
            with (
                mock.patch.object(gt, "_find_sshd_binary", return_value="/usr/sbin/sshd"),
                mock.patch.object(gt.shutil, "which", return_value="/usr/bin/ssh"),
                mock.patch.object(gt.subprocess, "run", side_effect=fake_keygen),
                mock.patch.object(gt.subprocess, "Popen", side_effect=capture_popen),
                mock.patch.object(gt, "_wait_tcp_ready", return_value=True),
                mock.patch.object(
                    gt,
                    "_run_sealed_git",
                    side_effect=make_ssh_git("REMOTE HOST IDENTIFICATION HAS CHANGED!\nHost key verification failed."),
                ),
            ):
                ssh_res = gt._verify_ssh_transport(fake_git, bare, {})
            self.assertTrue(ssh_res["passed"])
            self.assertTrue(ssh_res["wrong_host_key_refused"])
            self.assertTrue(ssh_res["trusted_clone_ok"])
            self.assertIn("ListenAddress 127.0.0.1", captured_sshd_cfg["text"])
            self.assertIn("AddressFamily inet", captured_sshd_cfg["text"])
            self.assertEqual(captured_sshd_cfg["dir_mode"], "0o700")
            self.assertEqual(captured_sshd_cfg["cfg_mode"], "0o600")
            fake_proc.terminate.assert_called_once()
            fake_proc.wait.assert_called_once()

            # Negative control: wrong-host-key attempt failing with unrelated error is NOT credited.
            fake_proc2 = mock.MagicMock()
            fake_proc2.poll.return_value = None
            with (
                mock.patch.object(gt, "_find_sshd_binary", return_value="/usr/sbin/sshd"),
                mock.patch.object(gt.shutil, "which", return_value="/usr/bin/ssh"),
                mock.patch.object(gt.subprocess, "run", side_effect=fake_keygen),
                mock.patch.object(gt.subprocess, "Popen", return_value=fake_proc2),
                mock.patch.object(gt, "_wait_tcp_ready", return_value=True),
                mock.patch.object(
                    gt, "_run_sealed_git", side_effect=make_ssh_git("Permission denied (publickey).")
                ),
            ):
                bad_ssh = gt._verify_ssh_transport(fake_git, bare, {})
            self.assertFalse(bad_ssh["wrong_host_key_refused"])
            self.assertFalse(bad_ssh["passed"])

            # ssh-keygen failure -> CaseUnavailable.
            with (
                mock.patch.object(gt, "_find_sshd_binary", return_value="/usr/sbin/sshd"),
                mock.patch.object(gt.shutil, "which", return_value="/usr/bin/ssh"),
                mock.patch.object(
                    gt, "_run_sealed_git", return_value={"exit_code": 0, "timed_out": False, "stdout": canary, "stderr": ""}
                ),
                mock.patch.object(
                    gt.subprocess, "run", return_value=SimpleNamespace(returncode=1, stdout=b"", stderr=b"kg fail")
                ),
            ):
                with self.assertRaises(CaseUnavailable):
                    gt._verify_ssh_transport(fake_git, bare, {})

            # Deterministic sshd cleanup on readiness failure (already exited) and clone failure (kill fallback).
            exited_proc = mock.MagicMock()
            exited_proc.poll.return_value = 255
            with (
                mock.patch.object(gt, "_find_sshd_binary", return_value="/usr/sbin/sshd"),
                mock.patch.object(gt.shutil, "which", return_value="/usr/bin/ssh"),
                mock.patch.object(gt.subprocess, "run", side_effect=fake_keygen),
                mock.patch.object(gt.subprocess, "Popen", return_value=exited_proc),
                mock.patch.object(gt, "_wait_tcp_ready", return_value=False),
                mock.patch.object(
                    gt, "_run_sealed_git", return_value={"exit_code": 0, "timed_out": False, "stdout": canary, "stderr": ""}
                ),
            ):
                with self.assertRaises(CaseUnavailable):
                    gt._verify_ssh_transport(fake_git, bare, {})
            exited_proc.terminate.assert_not_called()
            exited_proc.wait.assert_called_once()

            stuck_proc = mock.MagicMock()
            stuck_proc.poll.return_value = None
            stuck_proc.wait.side_effect = [subprocess.TimeoutExpired(["sshd"], 3), 0]

            def boom_on_clone(git_bin, args, env, *, cwd=None, timeout=15.0):
                if "show" in args:
                    return {"exit_code": 0, "timed_out": False, "stdout": canary, "stderr": ""}
                raise RuntimeError("clone exploded")

            with (
                mock.patch.object(gt, "_find_sshd_binary", return_value="/usr/sbin/sshd"),
                mock.patch.object(gt.shutil, "which", return_value="/usr/bin/ssh"),
                mock.patch.object(gt.subprocess, "run", side_effect=fake_keygen),
                mock.patch.object(gt.subprocess, "Popen", return_value=stuck_proc),
                mock.patch.object(gt, "_wait_tcp_ready", return_value=True),
                mock.patch.object(gt, "_run_sealed_git", side_effect=boom_on_clone),
            ):
                with self.assertRaises(RuntimeError):
                    gt._verify_ssh_transport(fake_git, bare, {})
            stuck_proc.terminate.assert_called_once()
            stuck_proc.kill.assert_called_once()
            self.assertEqual(stuck_proc.wait.call_count, 2)


class GitTransportExecutionTests(unittest.TestCase):
    def test_credential_cancel_honest_partial_full_pass_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            inst = root / "opt"
            exec_dir = inst / "engine-root" / "gitengine" / "libexec" / "git-core"
            exec_dir.mkdir(parents=True)
            fake_git = inst / "engine-root" / "gitengine" / "bin" / "git"
            fake_git.parent.mkdir(parents=True)
            fake_git.write_text("#!/bin/sh\n", encoding="utf-8")
            binding = {**BINDING, "install_root": str(inst)}

            def run_case(mode: str, app_hook=None) -> dict:
                ev = root / f"ev-{mode}"
                saved_canary = {"text": ""}

                def fake_run(git_bin, args, env, *, cwd=None, timeout=15.0):
                    if args == ["--exec-path"]:
                        out = "/usr/lib/git-core" if mode == "escape_exec_path" else str(exec_dir)
                        return {"exit_code": 0, "timed_out": False, "stdout": out, "stderr": ""}
                    if args[:2] == ["add", "canary.txt"] and cwd is not None:
                        saved_canary["text"] = (cwd / "canary.txt").read_text(encoding="utf-8")
                        return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}
                    if args[0] == "clone" and args[2].startswith("http://"):
                        url = args[2]
                        dest = Path(args[3])
                        if env.get("GIT_ASKPASS"):
                            if mode != "no_http_request":
                                try:
                                    urllib.request.urlopen(url)
                                except urllib.error.HTTPError:
                                    pass
                            askpass = env["GIT_ASKPASS"]
                            count = 0 if mode == "zero_askpass" else (6 if mode == "prompt_loop" else 1)
                            for _ in range(count):
                                subprocess.run([askpass], check=False)
                            if mode == "leftover_dot_git":
                                (dest / ".git").mkdir(parents=True, exist_ok=True)
                            if mode == "saved_credentials":
                                (Path(env["HOME"]) / ".git-credentials").write_text(
                                    "http://user:pass@127.0.0.1\n", encoding="utf-8"
                                )
                            if mode == "hang":
                                return {"exit_code": -1, "timed_out": True, "stdout": "", "stderr": "timeout"}
                            if mode == "rc0":
                                return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}
                            return {
                                "exit_code": 128,
                                "timed_out": False,
                                "stdout": "",
                                "stderr": "Authentication failed",
                            }
                        # Subsequent loopback HTTP clone after cancel
                        if mode == "followup_fail":
                            return {"exit_code": 128, "timed_out": False, "stdout": "", "stderr": "clone failed"}
                        dest.mkdir(parents=True, exist_ok=True)
                        (dest / "canary.txt").write_text(
                            "corrupted" if mode == "followup_canary_mismatch" else saved_canary["text"],
                            encoding="utf-8",
                        )
                        return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}
                    return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}

                with mock.patch.object(gt, "_run_sealed_git", side_effect=fake_run):
                    if app_hook is not None:
                        with mock.patch.object(gt, "_verify_app_credential_cancel", side_effect=app_hook):
                            res = desktop.execute(binding, "git", "credential-cancel", ev)
                    else:
                        res = desktop.execute(binding, "git", "credential-cancel", ev)
                doc = json.loads((ev / "git" / "credential-cancel" / "execution.json").read_text())
                return {**res, "observations": doc["observations"]}

            # Default (CLI proof + no saved creds + followup pass, app witness unwired) -> honest unverified
            partial = run_case("partial")
            self.assertEqual(partial["status"], "unverified")
            self.assertEqual(partial["observations"]["http_requests"], 1)
            self.assertEqual(partial["observations"]["askpass_calls"], 1)
            subs = partial["observations"]["sub_assertions"]
            self.assertEqual(subs["sealed_exec_path"], "passed")
            self.assertEqual(subs["bundled_git_cli_askpass_cancel"], "passed")
            self.assertEqual(subs["no_saved_credentials"], "passed")
            self.assertEqual(subs["subsequent_operation_succeeded"], "passed")
            self.assertIn("unverified", subs["installed_app_credential_cancel"])

            # Full pass only when installed-app witness also passes
            full = run_case("full", app_hook=lambda *a: {"passed": True})
            self.assertEqual(full["status"], "passed")
            self.assertEqual(full["observations"]["sub_assertions"]["installed_app_credential_cancel"], "passed")

            # Broken-app negative controls must all fail closed
            for bad_mode in (
                "hang",
                "rc0",
                "no_http_request",
                "zero_askpass",
                "prompt_loop",
                "leftover_dot_git",
                "saved_credentials",
                "followup_fail",
                "followup_canary_mismatch",
                "escape_exec_path",
            ):
                with self.subTest(mode=bad_mode):
                    self.assertEqual(run_case(bad_mode)["status"], "failed")

            self.assertEqual(run_case("app_fail", app_hook=lambda *a: {"passed": False})["status"], "failed")

    def test_ssh_and_https_honest_partial_full_pass_and_negative_controls(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            inst = root / "opt"
            exec_dir = inst / "engine-root" / "gitengine" / "libexec" / "git-core"
            exec_dir.mkdir(parents=True)
            fake_git = inst / "engine-root" / "gitengine" / "bin" / "git"
            fake_git.parent.mkdir(parents=True)
            fake_git.write_text("#!/bin/sh\n", encoding="utf-8")
            binding = {**BINDING, "install_root": str(inst)}

            def run_transport(mode: str, https_hook=None, ssh_hook=None) -> dict:
                ev = root / f"ev-tr-{mode}"
                saved_canary = {"text": ""}

                def fake_run(git_bin, args, env, *, cwd=None, timeout=15.0):
                    if args == ["--exec-path"]:
                        return {"exit_code": 0, "timed_out": False, "stdout": str(exec_dir), "stderr": ""}
                    if args[:2] == ["add", "canary.txt"] and cwd is not None:
                        saved_canary["text"] = (cwd / "canary.txt").read_text(encoding="utf-8")
                    if args[0] == "clone" and args[2].startswith("http://"):
                        if mode == "http_fail":
                            return {"exit_code": 128, "timed_out": False, "stdout": "", "stderr": "http error"}
                        dest = Path(args[3])
                        dest.mkdir(parents=True, exist_ok=True)
                        (dest / "canary.txt").write_text(
                            "corrupted" if mode == "canary_mismatch" else saved_canary["text"],
                            encoding="utf-8",
                        )
                    return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}

                with mock.patch.object(gt, "_run_sealed_git", side_effect=fake_run):
                    p_https = (
                        mock.patch.object(gt, "_verify_https_transport", side_effect=https_hook)
                        if https_hook is not None
                        else mock.patch.object(
                            gt,
                            "_verify_https_transport",
                            side_effect=CaseUnavailable("local-https-tls-fixture-unavailable"),
                        )
                    )
                    p_ssh = (
                        mock.patch.object(gt, "_verify_ssh_transport", side_effect=ssh_hook)
                        if ssh_hook is not None
                        else mock.patch.object(
                            gt,
                            "_verify_ssh_transport",
                            side_effect=CaseUnavailable("local-sshd-fixture-unavailable"),
                        )
                    )
                    with p_https, p_ssh:
                        res = desktop.execute(binding, "git", "ssh-and-https", ev)
                doc = json.loads((ev / "git" / "ssh-and-https" / "execution.json").read_text())
                return {**res, "observations": doc["observations"]}

            # Partial (neither HTTPS/TLS nor sshd fixture) -> honest unverified
            partial = run_transport("partial")
            self.assertEqual(partial["status"], "unverified")
            subs = partial["observations"]["sub_assertions"]
            self.assertEqual(subs["http_loopback_clone"], "passed")
            self.assertIn("unverified", subs["https_tls_transport_probe"])
            self.assertIn("unverified", subs["ssh_transport_probe"])

            # SSH passes while HTTPS/TLS is still unavailable -> MUST stay unverified
            ssh_only = run_transport("ssh_only", ssh_hook=lambda *a: {"passed": True})
            self.assertEqual(ssh_only["status"], "unverified")
            self.assertEqual(ssh_only["observations"]["sub_assertions"]["ssh_transport_probe"], "passed")
            self.assertIn("unverified", ssh_only["observations"]["sub_assertions"]["https_tls_transport_probe"])

            # HTTPS/TLS passes while SSH is still unavailable -> MUST stay unverified
            https_only = run_transport("https_only", https_hook=lambda *a: {"passed": True})
            self.assertEqual(https_only["status"], "unverified")
            self.assertEqual(https_only["observations"]["sub_assertions"]["https_tls_transport_probe"], "passed")
            self.assertIn("unverified", https_only["observations"]["sub_assertions"]["ssh_transport_probe"])

            # Full pass ONLY when all four sub-assertions pass
            full = run_transport(
                "full",
                https_hook=lambda *a: {"passed": True},
                ssh_hook=lambda *a: {"passed": True},
            )
            self.assertEqual(full["status"], "passed")

            # Broken HTTP clone / canary mismatch / broken HTTPS / broken SSH -> failed
            self.assertEqual(run_transport("http_fail")["status"], "failed")
            self.assertEqual(run_transport("canary_mismatch")["status"], "failed")
            self.assertEqual(run_transport("https_fail", https_hook=lambda *a: {"passed": False})["status"], "failed")
            self.assertEqual(run_transport("ssh_fail", ssh_hook=lambda *a: {"passed": False})["status"], "failed")

    def test_unknown_case_and_missing_git_return_unverified(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.assertEqual(
                gt.execute_git_transport_case(BINDING, "git", "unknown", root)["status"], "unverified"
            )
            res = gt.execute_git_transport_case(
                {**BINDING, "install_root": str(root / "absent")}, "git", "credential-cancel", root
            )
            self.assertEqual(res["status"], "unverified")

    def test_verify_app_credential_cancel_requires_interactive_cancel_not_bare_401(self):
        fake_app = mock.MagicMock()
        fake_app.__enter__.return_value = fake_app
        fake_app.request.return_value = {"status": 200}
        fake_ui = mock.MagicMock()
        fake_ui.__enter__.return_value = fake_ui
        seen_url = {"url": ""}

        def fake_git(git_bin, args, env, *, cwd=None, timeout=15.0):
            if args[:3] == ["remote", "add", "origin"]:
                seen_url["url"] = args[3]
            return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}

        def make_click(include_cancel: bool):
            def _click(label):
                if label == "Pull":
                    try:
                        urllib.request.urlopen(seen_url["url"] + "/info/refs")
                    except urllib.error.HTTPError:
                        pass
                    return
                if include_cancel and label == "Cancel":
                    return
                raise CaseUnavailable("absent")
            return _click

        with tempfile.TemporaryDirectory() as tmp:
            # 1. Bare 401 without an interactive cancel control must stay CaseUnavailable (never pass).
            fake_ui.click.side_effect = make_click(include_cancel=False)
            with (
                mock.patch.object(gt, "InstalledApp", return_value=fake_app),
                mock.patch.object(gt, "interactive_window", return_value={"visible": True}),
                mock.patch.object(gt, "DesktopUI", return_value=fake_ui),
                mock.patch.object(gt, "dismiss_first_run_gate", return_value=[]),
                mock.patch.object(
                    gt,
                    "run",
                    return_value={"exit_code": 0, "timed_out": False, "output_limit": False},
                ),
                mock.patch.object(gt, "_run_sealed_git", side_effect=fake_git),
                mock.patch.object(gt.Path, "home", return_value=Path(tmp)),
            ):
                with self.assertRaises(CaseUnavailable) as ctx:
                    gt._verify_app_credential_cancel(
                        {**BINDING, "launcher": {"path": "/usr/libexec/pw-launch"}},
                        Path("/opt/git"),
                        Path("/opt"),
                    )
            self.assertIn("interactive-credential-cancel-prompt-unavailable", str(ctx.exception))

            # 2. Interactive Cancel + operation termination + no leak + clean followup -> passed.
            fake_ui.click.side_effect = make_click(include_cancel=True)
            with (
                mock.patch.object(gt, "InstalledApp", return_value=fake_app),
                mock.patch.object(gt, "interactive_window", return_value={"visible": True}),
                mock.patch.object(gt, "DesktopUI", return_value=fake_ui),
                mock.patch.object(gt, "dismiss_first_run_gate", return_value=[]),
                mock.patch.object(
                    gt,
                    "run",
                    return_value={"exit_code": 0, "timed_out": False, "output_limit": False},
                ),
                mock.patch.object(gt, "_run_sealed_git", side_effect=fake_git),
                mock.patch.object(gt, "_seed_bare_repo", return_value=(Path(tmp) / "b.git", "ok")),
                mock.patch.object(
                    gt,
                    "_clone_http_loopback",
                    return_value=({"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}, True),
                ),
                mock.patch.object(gt.Path, "home", return_value=Path(tmp)),
            ):
                obs = gt._verify_app_credential_cancel(
                    {**BINDING, "launcher": {"path": "/usr/libexec/pw-launch"}},
                    Path("/opt/git"),
                    Path("/opt"),
                )
        self.assertTrue(obs["passed"])
        self.assertTrue(obs["user_cancellation_observed"])
        self.assertEqual(obs["cancel_button"], "Cancel")
        self.assertTrue(obs["matching_operation_terminated"])
        self.assertTrue(obs["followup_succeeded"])
        self.assertEqual(obs["leaked_credential_files"], [])

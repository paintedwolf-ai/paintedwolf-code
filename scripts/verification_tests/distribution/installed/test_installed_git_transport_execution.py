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
            root = Path(tmp) / "opt"
            sealed = root / "engine-root" / "gitengine" / "bin" / "git"
            sealed.parent.mkdir(parents=True)
            sealed.write_text("#!/bin/sh\n", encoding="utf-8")
            outside = Path(tmp) / "outside-git"
            outside.write_text("#!/bin/sh\n", encoding="utf-8")

            git_bin, inst = gt._installed_git_binary({"install_root": str(root)})
            self.assertEqual(git_bin, sealed.resolve())
            self.assertEqual(inst, root.resolve())

            git_bin2, _ = gt._installed_git_binary({"install_root": str(root), "git_bin": str(sealed)})
            self.assertEqual(git_bin2, sealed.resolve())

            with self.assertRaises(CaseFailed):
                gt._installed_git_binary({"install_root": str(root), "git_bin": str(outside)})

            with self.assertRaises(CaseUnavailable):
                gt._installed_git_binary({"install_root": str(Path(tmp) / "missing")})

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

            # OSError -> CaseUnavailable
            with mock.patch.object(gt.subprocess, "run", side_effect=OSError("no exec")):
                with self.assertRaises(CaseUnavailable):
                    gt._run_sealed_git(root / "git", ["clone"], env)

    def test_loopback_http_fixtures_and_ssh_hook(self):
        with gt._UnauthorizedServer() as srv:
            with self.assertRaises(urllib.error.HTTPError) as ctx:
                urllib.request.urlopen(f"http://127.0.0.1:{srv.port}/repo.git/info/refs", timeout=3)
            self.assertEqual(ctx.exception.code, 401)
            self.assertEqual(srv.requests, 1)

        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp)
            (p / "hello.txt").write_text("ok", encoding="utf-8")
            with gt._StaticHttpServer(p) as srv:
                with urllib.request.urlopen(f"http://127.0.0.1:{srv.port}/hello.txt", timeout=3) as r:
                    self.assertEqual(r.read(), b"ok")

        with self.assertRaises(CaseUnavailable):
            gt._verify_ssh_transport(Path("/opt/git"), Path("/tmp/repo.git"), {})


class GitTransportExecutionTests(unittest.TestCase):
    def test_credential_cancel_passes_and_negative_controls_fail_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            inst = root / "opt"
            exec_dir = inst / "engine-root" / "gitengine" / "libexec" / "git-core"
            exec_dir.mkdir(parents=True)
            fake_git = inst / "engine-root" / "gitengine" / "bin" / "git"
            fake_git.parent.mkdir(parents=True)
            fake_git.write_text("#!/bin/sh\n", encoding="utf-8")
            binding = {**BINDING, "install_root": str(inst)}

            def run_case(mode: str) -> dict:
                ev = root / f"ev-{mode}"

                def fake_run(git_bin, args, env, *, cwd=None, timeout=15.0):
                    if args == ["--exec-path"]:
                        out = "/usr/lib/git-core" if mode == "escape_exec_path" else str(exec_dir)
                        return {"exit_code": 0, "timed_out": False, "stdout": out, "stderr": ""}
                    if args[0] == "clone":
                        url = args[2]
                        # Hit the live 401 server and invoke GIT_ASKPASS
                        try:
                            urllib.request.urlopen(url, timeout=2)
                        except urllib.error.HTTPError:
                            pass
                        askpass = env.get("GIT_ASKPASS")
                        if askpass:
                            count = 6 if mode == "prompt_loop" else 1
                            for _ in range(count):
                                subprocess.run([askpass], check=False)
                        if mode == "hang":
                            return {"exit_code": -1, "timed_out": True, "stdout": "", "stderr": "timeout"}
                        if mode == "rc0":
                            return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}
                        return {"exit_code": 128, "timed_out": False, "stdout": "", "stderr": "Authentication failed"}
                    return {"exit_code": 0, "timed_out": False, "stdout": "", "stderr": ""}

                with mock.patch.object(gt, "_run_sealed_git", side_effect=fake_run):
                    res = desktop.execute(binding, "git", "credential-cancel", ev)
                doc = json.loads((ev / "git" / "credential-cancel" / "execution.json").read_text())
                return {**res, "observations": doc["observations"]}

            passed = run_case("ok")
            self.assertEqual(passed["status"], "passed")
            self.assertEqual(passed["observations"]["http_requests"], 1)
            self.assertEqual(passed["observations"]["askpass_calls"], 1)

            for bad_mode in ("hang", "rc0", "prompt_loop", "escape_exec_path"):
                with self.subTest(mode=bad_mode):
                    self.assertEqual(run_case(bad_mode)["status"], "failed")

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

            def run_transport(mode: str, ssh_hook=None) -> dict:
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

                patches = [mock.patch.object(gt, "_run_sealed_git", side_effect=fake_run)]
                if ssh_hook is not None:
                    patches.append(mock.patch.object(gt, "_verify_ssh_transport", side_effect=ssh_hook))
                with patches[0]:
                    if len(patches) > 1:
                        with patches[1]:
                            res = desktop.execute(binding, "git", "ssh-and-https", ev)
                    else:
                        res = desktop.execute(binding, "git", "ssh-and-https", ev)
                doc = json.loads((ev / "git" / "ssh-and-https" / "execution.json").read_text())
                return {**res, "observations": doc["observations"]}

            # Partial (no sshd fixture) -> honest unverified
            partial = run_transport("partial")
            self.assertEqual(partial["status"], "unverified")
            self.assertEqual(partial["observations"]["sub_assertions"]["http_loopback_clone"], "passed")
            self.assertIn("unverified", partial["observations"]["sub_assertions"]["ssh_transport_probe"])

            # Full pass when SSH fixture also passes
            full = run_transport("full", ssh_hook=lambda *a: {"passed": True})
            self.assertEqual(full["status"], "passed")

            # Broken HTTP clone / canary mismatch / broken SSH -> failed
            self.assertEqual(run_transport("http_fail")["status"], "failed")
            self.assertEqual(run_transport("canary_mismatch")["status"], "failed")
            self.assertEqual(run_transport("ssh_fail", ssh_hook=lambda *a: {"passed": False})["status"], "failed")

    def test_unknown_case_and_missing_git_return_unverified(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            self.assertEqual(gt.execute_git_transport_case(BINDING, "git", "unknown", root)["status"], "unverified")
            res = gt.execute_git_transport_case({**BINDING, "install_root": str(root / "absent")}, "git", "credential-cancel", root)
            self.assertEqual(res["status"], "unverified")

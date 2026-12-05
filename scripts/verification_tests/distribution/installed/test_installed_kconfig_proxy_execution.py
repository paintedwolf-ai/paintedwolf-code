"""Unit and broken-app negative-control tests for networking/inherited-and-immutable-kconfig."""
from __future__ import annotations

import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest import mock

from scripts.linux_release.installed_cases import desktop, desktop_kconfig_proxy
from scripts.linux_release.installed_cases.records import CaseUnavailable


def _binding(pw_bin: str | None = None) -> dict:
    b = {
        "source_commit": "0" * 40,
        "artifact": {"id": "deb-amd64", "path": "/tmp/painted-wolf-code.deb", "sha256": "a" * 64},
        "case_inputs": {"desktop": {"format_version": 1}},
    }
    if pw_bin is not None:
        b["pw_bin"] = pw_bin
    return b


def _simulate_kconfig_pw(_pw_bin: str, url: str, env: dict[str, str], *,
                         break_immutable_key: bool = False,
                         break_malformed: bool = False,
                         break_env_precedence: bool = False) -> dict:
    """Reference KConfig + env simulator that reads the actual written kioslaverc layers."""
    if not break_env_precedence and env.get("HTTPS_PROXY") and url.startswith("https://"):
        return {"exit_code": 0, "stdout": env["HTTPS_PROXY"], "stderr": ""}

    dirs = list(reversed(env["XDG_CONFIG_DIRS"].split(":"))) + [env["XDG_CONFIG_HOME"]]
    values: dict[str, str] = {}
    locked_keys: set[str] = set()
    group_locked = False
    file_locked = False

    for d in dirs:
        cfg = Path(d) / "kioslaverc"
        if not cfg.is_file():
            continue
        if file_locked:
            continue
        in_proxy = False
        for raw_line in cfg.read_text(encoding="utf-8").splitlines():
            line = raw_line.strip()
            if not line:
                continue
            if line == "[$i]":
                file_locked = True
                continue
            if line.startswith("["):
                if line == "[Proxy Settings][$i]":
                    in_proxy = True
                    group_locked = True
                elif line == "[Proxy Settings]":
                    in_proxy = True
                else:
                    in_proxy = False
                continue
            if not in_proxy or "=" not in line:
                continue
            key, val = line.split("=", 1)
            is_imm = key.endswith("[$i]")
            clean_key = key[:-4] if is_imm else key
            if group_locked and clean_key not in values and d != dirs[0]:
                continue
            if group_locked and d != dirs[0]:
                continue
            if clean_key in locked_keys and not break_immutable_key:
                continue
            values[clean_key] = val
            if is_imm:
                locked_keys.add(clean_key)

    ptype = values.get("ProxyType", "0")
    if ptype == "invalid":
        if break_malformed:
            return {"exit_code": 0, "stdout": "direct", "stderr": ""}
        return {"exit_code": 1, "stdout": "", "stderr": 'KDE proxy type "invalid" is not a number'}
    if ptype == "0":
        return {"exit_code": 0, "stdout": "direct", "stderr": ""}
    want_key = "httpsProxy" if url.startswith("https://") else "httpProxy"
    hostport = values.get(want_key, "")
    if not hostport:
        return {"exit_code": 0, "stdout": "direct", "stderr": ""}
    return {"exit_code": 0, "stdout": f"http://{hostport}", "stderr": ""}


class KConfigProxyHelperTests(unittest.TestCase):
    def test_installed_pw_binary_strict_provenance(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            fake_pw = Path(tmp) / "pw"
            fake_pw.write_text("#!/bin/sh\n", encoding="utf-8")
            self.assertEqual(desktop_kconfig_proxy._installed_pw_binary(_binding(str(fake_pw))), str(fake_pw))

            with mock.patch.object(desktop_kconfig_proxy, "_INSTALLED_PW_CANDIDATES", (str(fake_pw),)):
                self.assertEqual(desktop_kconfig_proxy._installed_pw_binary(_binding()), str(fake_pw))

            with mock.patch.object(desktop_kconfig_proxy, "_INSTALLED_PW_CANDIDATES", (str(Path(tmp) / "missing"),)):
                with self.assertRaises(CaseUnavailable):
                    desktop_kconfig_proxy._installed_pw_binary(_binding())

    def test_run_pw_system_proxy_success_and_exec_error(self) -> None:
        env = desktop_kconfig_proxy._isolated_kconfig_env(Path("/tmp/h"), Path("/tmp/u"), [Path("/tmp/l")])
        self.assertEqual(env["XDG_CURRENT_DESKTOP"], "KDE")
        self.assertNotIn("HTTPS_PROXY", env)

        with mock.patch("subprocess.run", return_value=subprocess.CompletedProcess([], 0, b"direct\n", b"")):
            res = desktop_kconfig_proxy._run_pw_system_proxy("/opt/painted-wolf-code/bin/pw", "https://a.example/", env)
        self.assertEqual(res, {"exit_code": 0, "stdout": "direct", "stderr": ""})

        with mock.patch("subprocess.run", side_effect=OSError("no such file")):
            with self.assertRaises(CaseUnavailable):
                desktop_kconfig_proxy._run_pw_system_proxy("/opt/painted-wolf-code/bin/pw", "https://a.example/", env)


class KConfigProxyExecutionTests(unittest.TestCase):
    def _run(self, **sim_kwargs) -> tuple[dict, dict]:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "evidence"
            with mock.patch.object(desktop_kconfig_proxy, "_installed_pw_binary", return_value="/opt/painted-wolf-code/bin/pw"), \
                 mock.patch.object(desktop_kconfig_proxy, "_run_pw_system_proxy",
                                   side_effect=lambda pw, url, env: _simulate_kconfig_pw(pw, url, env, **sim_kwargs)):
                result = desktop.execute(_binding(), "networking", "inherited-and-immutable-kconfig", root)
            doc = json.loads((root / "networking/inherited-and-immutable-kconfig/execution.json").read_text())
            return result, doc

    def test_all_six_kconfig_sub_assertions_pass(self) -> None:
        result, doc = self._run()
        self.assertEqual(result["status"], "passed")
        subs = doc["observations"]["sub_assertions"]
        self.assertEqual(
            subs,
            {
                "layered_inheritance": "passed",
                "immutable_key": "passed",
                "immutable_group": "passed",
                "immutable_file": "passed",
                "malformed_inherited_refusal": "passed",
                "inherited_env_precedence": "passed",
            },
        )

    def test_negative_control_fails_when_immutable_key_overridden(self) -> None:
        result, doc = self._run(break_immutable_key=True)
        self.assertEqual(result["status"], "failed")
        self.assertIn("immutable_key.http", doc["observations"]["reason"])

    def test_negative_control_fails_when_malformed_policy_falls_back_direct(self) -> None:
        result, doc = self._run(break_malformed=True)
        self.assertEqual(result["status"], "failed")
        self.assertIn("malformed inherited kconfig", doc["observations"]["reason"])

    def test_negative_control_fails_when_inherited_env_ignored(self) -> None:
        result, doc = self._run(break_env_precedence=True)
        self.assertEqual(result["status"], "failed")
        self.assertIn("inherited_env_precedence.https", doc["observations"]["reason"])

    def test_unverified_when_installed_pw_binary_absent(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp) / "evidence"
            with mock.patch.object(desktop_kconfig_proxy, "_installed_pw_binary",
                                   side_effect=CaseUnavailable("installed-pw-binary-unavailable")):
                result = desktop.execute(_binding(), "networking", "inherited-and-immutable-kconfig", root)
        self.assertEqual(result["status"], "unverified")


if __name__ == "__main__":
    unittest.main()

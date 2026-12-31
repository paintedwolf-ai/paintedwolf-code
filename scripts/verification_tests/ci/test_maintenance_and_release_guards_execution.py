"""Behavioral guards for maintenance, confinement, coverage, and release-halt scripts."""

from __future__ import annotations

import contextlib
import http.server
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import socketserver
import stat
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[3]
SCRIPTS = ROOT / "scripts"


def _load_module(name: str, path: Path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


class ListenPortTests(unittest.TestCase):
    def _run_is_den_vite_pid(
        self, base: str, args: str, cwd: str, *, shell_cwd: str | None = None
    ) -> subprocess.CompletedProcess[str]:
        script = f"""
set -euo pipefail
source "{SCRIPTS / 'listen-port.sh'}"
_listen_pid_base() {{ printf '%s\\n' {json.dumps(base)}; }}
_listen_pid_cwd() {{ printf '%s\\n' {json.dumps(cwd)}; }}
ps() {{ printf '%s\\n' {json.dumps(args)}; }}
if is_den_vite_pid 12345; then exit 0; else exit 1; fi
"""
        return subprocess.run(
            ["bash", "-c", script],
            cwd=shell_cwd,
            capture_output=True,
            text=True,
        )

    def test_sibling_path_and_non_vite_processes_are_not_matched(self):
        den = str(ROOT / "lycaon-den")
        sibling = den + "-other"
        self.assertNotEqual(
            self._run_is_den_vite_pid("node", f"node {sibling}/node_modules/.bin/vite", sibling).returncode,
            0,
            "sibling checkout lycaon-den-other must not match",
        )
        self.assertNotEqual(
            self._run_is_den_vite_pid("node", f"node {den}/scripts/other-tool.js", den).returncode,
            0,
            "non-vite node process inside lycaon-den must not match",
        )
        with tempfile.TemporaryDirectory() as tmp:
            (Path(tmp) / "vite").write_text("", encoding="utf-8")
            glob_proc = self._run_is_den_vite_pid("node", "node * --flag", den, shell_cwd=tmp)
            self.assertNotEqual(
                glob_proc.returncode,
                0,
                "glob metacharacters in foreign args must not expand against cwd",
            )
        empty_args = self._run_is_den_vite_pid("node", "", den)
        self.assertEqual(
            empty_args.returncode,
            1,
            f"empty ps args must return non-match cleanly without unbound-variable failure: {empty_args.stderr}",
        )
        self.assertEqual(
            empty_args.stderr,
            "",
            f"empty ps args must produce empty stderr without unbound-variable failure: {empty_args.stderr}",
        )
        self.assertEqual(
            self._run_is_den_vite_pid("node", f"node {den}/node_modules/.bin/vite --port 1420", den).returncode,
            0,
            "actual Den vite dev server must match",
        )
        self.assertEqual(
            self._run_is_den_vite_pid("vite", "vite --port 1420", den).returncode,
            0,
            "vite binary with Den cwd must match",
        )
        self.assertNotEqual(
            self._run_is_den_vite_pid("node", "node /other/server.js --mode vite", den).returncode,
            0,
            "non-vite script passing --mode vite inside Den cwd must not match",
        )
        self.assertNotEqual(
            self._run_is_den_vite_pid(
                "node", f"node /other/node_modules/.bin/vite --config {den}/vite.config.ts", "/other"
            ).returncode,
            0,
            "foreign vite binary referencing a Den path as a flag must not match",
        )
        self.assertEqual(
            self._run_is_den_vite_pid("node", "node node_modules/.bin/vite --port 1420", den).returncode,
            0,
            "relative vite path inside Den cwd must match",
        )
        self.assertNotEqual(
            self._run_is_den_vite_pid("node", "node node_modules/.bin/vite --port 1420", sibling).returncode,
            0,
            "relative vite path inside another folder must not match",
        )
        self.assertNotEqual(
            self._run_is_den_vite_pid(
                "node", "node ../lycaon-den-other/node_modules/.bin/vite --port 1420", den
            ).returncode,
            0,
            "relative vite path escaping Den via .. must not match",
        )

    def test_reclaim_listen_port_signals_only_verified_den_vite_listener(self):
        den = str(ROOT / "lycaon-den")
        with tempfile.TemporaryDirectory() as tmp:
            killed = Path(tmp) / "killed.log"
            # Foreign node process with --mode vite in Den cwd must be refused without signaling.
            script_foreign = f"""
set -euo pipefail
source "{SCRIPTS / 'listen-port.sh'}"
_listen_pids() {{ printf '%s\\n' 22222; }}
_listen_pid_base() {{ printf '%s\\n' node; }}
_listen_pid_cwd() {{ printf '%s\\n' {json.dumps(den)}; }}
ps() {{ printf '%s\\n' 'node /other/server.js --mode vite'; }}
kill() {{ printf '%s\\n' "$*" >> {json.dumps(str(killed))}; }}
reclaim_listen_port 1420 is_den_vite_pid "Den dev server"
"""
            res_foreign = subprocess.run(["bash", "-c", script_foreign], capture_output=True, text=True)
            self.assertNotEqual(res_foreign.returncode, 0)
            self.assertFalse(killed.exists(), "foreign process must not be signaled")

            # Real Den Vite launch shape is signaled and reclaimed.
            script_den = f"""
set -euo pipefail
source "{SCRIPTS / 'listen-port.sh'}"
KILLED=0
_listen_pids() {{ (( KILLED == 0 )) && printf '%s\\n' 33333 || true; }}
_listen_pid_base() {{ printf '%s\\n' node; }}
_listen_pid_cwd() {{ printf '%s\\n' {json.dumps(den)}; }}
ps() {{ printf '%s\\n' {json.dumps(f'node {den}/node_modules/.bin/vite --port 1420')}; }}
kill() {{ KILLED=1; printf '%s\\n' "$*" >> {json.dumps(str(killed))}; }}
reclaim_listen_port 1420 is_den_vite_pid "Den dev server"
"""
            res_den = subprocess.run(["bash", "-c", script_den], capture_output=True, text=True)
            self.assertEqual(res_den.returncode, 0, res_den.stderr)
            self.assertEqual(killed.read_text(encoding="utf-8").strip(), "33333")


class ReleaseHaltGuardTests(unittest.TestCase):
    def test_release_halt_plan_rejects_omitted_feed_bad_version_and_bad_replacement(self):
        halt_plan_mod = _load_module("release_halt_plan_mod", SCRIPTS / "release-halt-plan.py")
        registry = {"generations": [{"number": 1}, {"number": 2}]}

        def fake_read_storage(key):
            if key == halt_plan_mod.feed_key("stable", 1):
                return {"version": "1.2.0"}
            if key == halt_plan_mod.feed_key("stable", 2):
                return {"version": "1.2.0"}
            return None

        plan_missing_bad = {
            "source_generation": 1,
            "feeds": [
                {"generation": 1, "channel": "stable", "action": "withdraw", "bad": "1.2.0", "last_good": "1.1.0"},
                {"generation": 2, "channel": "stable", "action": "withdraw", "bad": "1.2.0", "last_good": "1.1.0"},
            ],
            "distribution": {"bad_versions": [], "channels": []},
        }
        plan_bad_replacement = {
            "source_generation": 1,
            "feeds": [
                {"generation": 1, "channel": "stable", "action": "withdraw", "bad": "1.2.0", "last_good": "1.1.0"},
                {"generation": 2, "channel": "stable", "action": "withdraw", "bad": "1.2.0", "last_good": "1.1.0"},
            ],
            "distribution": {"bad_versions": ["1.2.0", "1.1.0"], "channels": []},
        }
        with (
            patch.object(halt_plan_mod, "read_storage", side_effect=fake_read_storage),
            patch.object(halt_plan_mod, "validate_binding", return_value=None),
            patch.object(halt_plan_mod, "generation", return_value={"number": 1}),
            patch("release_distribution_contract.halt_plan.classify", side_effect=lambda d: d),
        ):
            with self.assertRaises(ValueError):
                halt_plan_mod.validate_selection(plan_missing_bad, registry)
            with self.assertRaises(ValueError):
                halt_plan_mod.validate_selection(plan_bad_replacement, registry)

            # Control: distribution-only plan with kept feeds remains valid.
            dist_only = {
                "source_generation": 1,
                "feeds": [
                    {"generation": 1, "channel": "stable", "action": "keep", "keep_version": "1.2.0"},
                    {"generation": 2, "channel": "stable", "action": "keep", "keep_version": "1.2.0"},
                ],
                "distribution": {"bad_versions": ["1.1.0"], "channels": []},
            }
            _, dist = halt_plan_mod.validate_selection(dist_only, registry)
            self.assertEqual(dist["bad_versions"], ["1.1.0"])

            # Live kept feeds cannot retain a version listed in distribution bad_versions.
            dist_conflict = {
                **dist_only,
                "distribution": {"bad_versions": ["1.2.0"], "channels": []},
            }
            with self.assertRaises(ValueError):
                halt_plan_mod.validate_selection(dist_conflict, registry)

            # Cross-generation conflict: gen 1 withdraws 1.2.0 while gen 2 keeps live 1.2.0.
            cross_gen_conflict = {
                "source_generation": 1,
                "feeds": [
                    {"generation": 1, "channel": "stable", "action": "withdraw", "bad": "1.2.0", "last_good": "1.1.0"},
                    {"generation": 2, "channel": "stable", "action": "keep", "keep_version": "1.2.0"},
                ],
                "distribution": {"bad_versions": ["1.2.0"], "channels": []},
            }
            with self.assertRaises(ValueError):
                halt_plan_mod.validate_selection(cross_gen_conflict, registry)

        # Already-withdrawn feed markers may remain kept when their version is in bad_versions.
        def fake_read_storage_withdrawn(key):
            if key == halt_plan_mod.feed_key("stable", 1):
                return {"version": "1.2.0", "withdrawn": True}
            if key == halt_plan_mod.feed_key("stable", 2):
                return {"version": "1.2.0", "withdrawn": True}
            return None

        with (
            patch.object(halt_plan_mod, "read_storage", side_effect=fake_read_storage_withdrawn),
            patch.object(halt_plan_mod, "validate_binding", return_value=None),
            patch.object(halt_plan_mod, "generation", return_value={"number": 1}),
            patch("release_distribution_contract.halt_plan.classify", side_effect=lambda d: d),
        ):
            already_withdrawn = {
                "source_generation": 1,
                "feeds": [
                    {"generation": 1, "channel": "stable", "action": "keep", "keep_version": "1.2.0"},
                    {"generation": 2, "channel": "stable", "action": "keep", "keep_version": "1.2.0"},
                ],
                "distribution": {"bad_versions": ["1.2.0"], "channels": []},
            }
            _, dist_w = halt_plan_mod.validate_selection(already_withdrawn, registry)
            self.assertEqual(dist_w["bad_versions"], ["1.2.0"])

    def test_halt_effects_requires_complete_mirrors_native_families_and_nix_systems(self):
        from release_distribution_contract import halt_effects
        from scripts.linux_release.repository_withdrawal import CHANNELS as NATIVE_CHANNELS
        from scripts.linux_release.support_matrix import nix_systems

        selected = {
            "bad_versions": ["1.2.0", "1.1.0"],
            "channels": [{"channel": "stable", "bad": "1.2.0", "last_good": "1.0.0"}],
        }
        # Missing mirror for 1.1.0 must fail.
        incomplete_dist = {
            "bad_versions": ["1.2.0", "1.1.0"],
            "channels": [{"channel": "stable", "bad": "1.2.0", "last_good": "1.0.0", "tap_action": "withdraw", "website_action": "withdraw"}],
            "mirrors": [{"version": "1.2.0", "action": "withdraw"}],
        }
        with self.assertRaises(ValueError):
            halt_effects.distribution(incomplete_dist, selected, None)

        complete_dist = {
            **incomplete_dist,
            "mirrors": [
                {"version": "1.2.0", "action": "withdraw"},
                {"version": "1.1.0", "action": "keep"},
            ],
        }
        self.assertEqual(len(halt_effects.distribution(complete_dist, selected, None)), 4)

        # Duplicate channel row, wrong bad version, or wrong replacement must fail.
        with self.assertRaises(ValueError):
            halt_effects.distribution(
                {**complete_dist, "channels": [complete_dist["channels"][0], dict(complete_dist["channels"][0])]},
                selected,
                None,
            )
        with self.assertRaises(ValueError):
            halt_effects.distribution(
                {**complete_dist, "channels": [{**complete_dist["channels"][0], "bad": "1.1.0"}]},
                selected,
                None,
            )
        with self.assertRaises(ValueError):
            halt_effects.distribution(
                {**complete_dist, "channels": [{**complete_dist["channels"][0], "last_good": "0.9.0"}]},
                selected,
                None,
            )

        # Missing native package family or mismatched bad version for stable must fail.
        stable_native = [
            {"family": fam, "channel": ch, "architecture": arch, "bad": "1.2.0", "action": "keep"}
            for fam, ch, arch in NATIVE_CHANNELS
            if ch == "stable"
        ]
        self.assertGreater(len(stable_native), 1)
        with self.assertRaises(ValueError):
            halt_effects.native(stable_native[:-1], selected, None)
        with self.assertRaises(ValueError):
            halt_effects.native([{**stable_native[0], "bad": "1.1.0"}, *stable_native[1:]], selected, None)
        self.assertEqual(len(halt_effects.native(stable_native, selected, None)), len(stable_native))

        # Missing Nix system row must fail.
        all_nix = [
            {"version": bad, "system": system, "action": "keep"}
            for bad in selected["bad_versions"]
            for system in nix_systems().values()
        ]
        self.assertGreater(len(all_nix), 1)
        with self.assertRaises(ValueError):
            halt_effects.nix({"bad_versions": selected["bad_versions"], "rows": all_nix[:-1]}, selected, None)
        self.assertEqual(
            len(halt_effects.nix({"bad_versions": selected["bad_versions"], "rows": all_nix}, selected, None)),
            len(all_nix),
        )

    def test_confirmation_converts_non_dict_json_to_value_error_and_withdrawal_continues(self):
        from release_distribution_contract import confirmation
        import release_withdrawal

        with self.assertRaises(ValueError):
            confirmation.validate_website_receipt([], {"channel": "stable"})

        expected = {
            "channel": "stable",
            "version": None,
            "manifest_sha256": None,
            "distribution_sha256": None,
            "withdrawn_version": "1.2.0",
        }

        class FakeResponse:
            def __init__(self, body: bytes):
                self._body = body
                self.headers = {"Cache-Control": "no-store"}

            def read(self, _n: int = -1) -> bytes:
                return self._body

            def __enter__(self):
                return self

            def __exit__(self, *_exc):
                return False

        responses = [
            FakeResponse(b"[]"),
            FakeResponse(json.dumps({"schema_version": 2, **expected}).encode()),
            FakeResponse(b"<html><body></body></html>"),
        ]
        with (
            patch("urllib.request.urlopen", side_effect=responses),
            patch("time.sleep", return_value=None),
        ):
            confirmation.wait_for_website("https://paintedwolf.ai", expected, seconds=10)

        # In release_withdrawal.apply, a non-dict JSON response on channel 1 must be caught as ValueError
        # so channel 2 and mirrors still run.
        prepared = {
            "channels": [
                {
                    "channel": "stable",
                    "bad": "1.2.0",
                    "last_good": None,
                    "tap_action": "keep",
                    "website_action": "withdraw",
                    "sha": None,
                    "path": "repos/o/t/contents/Casks/c.rb",
                    "content": None,
                    "manifest_sha256": None,
                    "distribution_sha256": None,
                    "bad_distribution_sha256": None,
                    "last_good_legacy": False,
                    "bad_legacy": False,
                    "last_good_manifest_sha256": None,
                    "last_good_dmg_sha256": None,
                    "advertised": {"version": "1.2.0"},
                },
            ],
            "mirrors": [
                {
                    "version": "1.2.0",
                    "action": "withdraw",
                    "release": {"id": 42, "tag_name": "v1.2.0", "draft": False, "body": "notes", "immutable": False},
                }
            ],
        }
        mirror_patched = []

        def fake_api(token, endpoint, method="GET", body=None):
            if method == "GET" and endpoint.endswith("/releases/tags/v1.2.0"):
                return {"id": 42, "tag_name": "v1.2.0", "draft": False, "body": "notes", "immutable": False}
            if method == "PATCH" and endpoint.endswith("/releases/42"):
                mirror_patched.append(body)
                return {}
            return {}

        def fake_wait(_row):
            confirmation.validate_website_receipt([], {"channel": "stable"})

        env = {
            "GH_TOKEN": "t",
            "GITHUB_REPOSITORY": "o/r",
            "HOMEBREW_TAP_TOKEN": "t",
            "WWW_DISPATCH_TOKEN": "t",
        }
        with (
            patch.dict(os.environ, env),
            patch.object(release_withdrawal, "api", side_effect=fake_api),
            patch.object(release_withdrawal, "identities", return_value={}),
            patch.object(release_withdrawal, "wait_for_withdrawal", side_effect=fake_wait),
        ):
            with self.assertRaises(ValueError):
                release_withdrawal.apply(prepared)
        self.assertEqual(len(mirror_patched), 1, "mirror withdrawal must still run after website JSON shape error")

    def test_release_halt_sh_refuses_apply_prepared_with_bad(self):
        result = subprocess.run(
            ["bash", str(SCRIPTS / "release-halt.sh"), "--apply-prepared", "/tmp/nonexistent-dir", "--bad", "1.2.0"],
            capture_output=True,
            text=True,
        )
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("--apply-prepared", result.stderr)


class DigestRunLockTests(unittest.TestCase):
    def test_two_waiters_after_dead_owner_cannot_both_hold_lock(self):
        with tempfile.TemporaryDirectory() as tmp:
            lockdir = Path(tmp) / "digest.lockdir"
            dead = subprocess.Popen([sys.executable, "-c", "pass"])
            dead.wait()
            lockdir.mkdir()
            (lockdir / "pid").write_text(f"{dead.pid}\n")

            overlap_log = Path(tmp) / "overlap.log"
            seen_dir = Path(tmp) / "seen"
            seen_dir.mkdir()
            go_file = Path(tmp) / "go"
            holder_ready = Path(tmp) / "holder-ready"
            release_holder = Path(tmp) / "release-holder"

            # If digest_lock_holder_alive exists (old racy mkdir lock), pause both waiters
            # right after both observe the dead owner so they race on reclaim deterministically.
            worker = f"""
set -euo pipefail
source "{SCRIPTS / 'digest-run-lock.sh'}"
if declare -F digest_lock_holder_alive >/dev/null 2>&1; then
  orig_alive="$(declare -f digest_lock_holder_alive)"
  eval "${{orig_alive/digest_lock_holder_alive/orig_digest_lock_holder_alive}}"
  digest_lock_holder_alive() {{
    if orig_digest_lock_holder_alive "$@"; then
      return 0
    fi
    touch "{seen_dir}/$$"
    while [[ ! -f "{go_file}" ]]; do
      sleep 0.01
    done
    return 1
  }}
fi
digest_acquire_lock "{lockdir}" 10
echo "ENTER $$" >> "{overlap_log}"
if [[ ! -f "{holder_ready}" ]]; then
  touch "{holder_ready}"
  while [[ ! -f "{release_holder}" ]]; do
    sleep 0.01
  done
fi
echo "EXIT $$" >> "{overlap_log}"
digest_release_lock
"""
            p1 = subprocess.Popen(["bash", "-c", worker], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            p2 = subprocess.Popen(["bash", "-c", worker], stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            try:
                # Wait until either both waiters saw the dead owner (old impl) or one acquired the lock (new impl).
                deadline = os.times().elapsed + 5.0
                while os.times().elapsed < deadline:
                    if len(list(seen_dir.iterdir())) >= 2:
                        go_file.touch()
                        break
                    if holder_ready.exists():
                        break
                    if p1.poll() is not None and p2.poll() is not None:
                        break
                go_file.touch()
                while not holder_ready.exists() and os.times().elapsed < deadline:
                    if p1.poll() is not None and p2.poll() is not None:
                        break
                self.assertTrue(holder_ready.exists(), "first waiter never acquired lock")
                # Let the second waiter settle and verify contention (both waiters still alive while lock held).
                probe = subprocess.Popen(["bash", "-c", "sleep 0.15"])
                probe.wait()
                self.assertIsNone(p1.poll(), "first waiter exited before release_holder")
                self.assertIsNone(p2.poll(), "second waiter exited instead of contending for held lock")
                lines_while_held = overlap_log.read_text().splitlines()
                self.assertEqual(
                    len(lines_while_held),
                    1,
                    f"both waiters entered critical section concurrently: {lines_while_held}",
                )
                release_holder.touch()
                out1, err1 = p1.communicate()
                out2, err2 = p2.communicate()
                self.assertEqual(p1.returncode, 0, err1)
                self.assertEqual(p2.returncode, 0, err2)
                events = overlap_log.read_text().splitlines()
                self.assertEqual(len(events), 4, events)
                self.assertTrue(events[0].startswith("ENTER "))
                self.assertTrue(events[1].startswith("EXIT "))
                self.assertTrue(events[2].startswith("ENTER "))
                self.assertTrue(events[3].startswith("EXIT "))
            finally:
                go_file.touch()
                release_holder.touch()
                for proc in (p1, p2):
                    if proc.poll() is None:
                        proc.kill()
                        proc.wait()

    def test_release_unlocks_immediately_even_when_background_child_survives(self):
        with tempfile.TemporaryDirectory() as tmp:
            lockdir = Path(tmp) / "digest.lockdir"
            child_pid_file = Path(tmp) / "child.pid"
            holder_done = Path(tmp) / "holder.done"

            holder = f"""
set -euo pipefail
source "{SCRIPTS / 'digest-run-lock.sh'}"
digest_acquire_lock "{lockdir}" 5
python3 -c 'import time; time.sleep(60)' >/dev/null 2>&1 &
echo $! > "{child_pid_file}"
digest_release_lock
touch "{holder_done}"
"""
            res1 = subprocess.run(["bash", "-c", holder], capture_output=True, text=True)
            self.assertEqual(res1.returncode, 0, res1.stderr)
            self.assertTrue(holder_done.exists())
            child_pid = int(child_pid_file.read_text().strip())
            try:
                # Verify the detached background child actually survived before and after second lock acquire.
                os.kill(child_pid, 0)
                second = f"""
set -euo pipefail
source "{SCRIPTS / 'digest-run-lock.sh'}"
digest_acquire_lock "{lockdir}" 1
digest_release_lock
"""
                res2 = subprocess.run(["bash", "-c", second], capture_output=True, text=True)
                self.assertEqual(
                    res2.returncode,
                    0,
                    f"second process must acquire lock immediately after digest_release_lock: {res2.stderr}",
                )
                os.kill(child_pid, 0)
            finally:
                with contextlib.suppress(ProcessLookupError):
                    os.kill(child_pid, 9)

    def test_stderr_survives_after_release_and_after_refused_lock(self):
        with tempfile.TemporaryDirectory() as tmp:
            lockdir = Path(tmp) / "stderr.lockdir"
            after_release = f"""
set -euo pipefail
source "{SCRIPTS / 'digest-run-lock.sh'}"
digest_acquire_lock "{lockdir}" 5
digest_release_lock
echo "stderr-after-release" >&2
"""
            res_rel = subprocess.run(["bash", "-c", after_release], capture_output=True, text=True)
            self.assertEqual(res_rel.returncode, 0, res_rel.stderr)
            self.assertIn("stderr-after-release", res_rel.stderr)

            # Hold lock in a background process and verify stderr still arrives after a refused acquire.
            with subprocess.Popen(
                [
                    "bash",
                    "-c",
                    f'set -euo pipefail; source "{SCRIPTS / "digest-run-lock.sh"}"; digest_acquire_lock "{lockdir}" 5; echo LOCK_HELD; cat',
                ],
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            ) as holder_proc:
                assert holder_proc.stdout is not None
                ready_line = holder_proc.stdout.readline().strip()
                if ready_line != "LOCK_HELD":
                    holder_err = holder_proc.stderr.read() if holder_proc.stderr is not None else ""
                    self.fail(f"holder failed to acquire lock (got {ready_line!r}): {holder_err}")
                after_refused = f"""
set -uo pipefail
source "{SCRIPTS / 'digest-run-lock.sh'}"
digest_acquire_lock "{lockdir}" 0.1
rc=$?
echo "stderr-after-refused rc=$rc" >&2
exit 0
"""
                res_ref = subprocess.run(["bash", "-c", after_refused], capture_output=True, text=True)
                self.assertEqual(res_ref.returncode, 0, res_ref.stderr)
                self.assertIn("stderr-after-refused rc=1", res_ref.stderr)
                self.assertIsNone(holder_proc.poll(), "lock holder exited before refused acquire finished")


class UpgradeRehearseAndPrepareTests(unittest.TestCase):
    def test_boot_engine_stops_child_when_semantics_check_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            fake_engine = work / "fake-engine.sh"
            pid_file = work / "engine.pid"
            fake_engine.write_text(
                f"""#!/usr/bin/env python3
import http.server, json, os, signal, sys, socketserver
from pathlib import Path
if sys.argv[1:] != ["serve"]:
    sys.exit(0)
addr = os.environ["LYCAON_ADDR"]
host, port = addr.rsplit(":", 1)
Path({str(pid_file)!r}).write_text(str(os.getpid()))
class Handler(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        body = json.dumps({{"status": "ok", "version": "1.0.0", "schema_version": 1}}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self, *_args):
        pass
server = socketserver.TCPServer((host, int(port)), Handler)
signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
server.serve_forever()
"""
            )
            fake_engine.chmod(0o755)
            # Extract boot_engine from upgrade-rehearse.sh by sourcing only functions (stop before main check).
            script_text = (SCRIPTS / "upgrade-rehearse.sh").read_text()
            body_before_main = script_text.split('if (( SELF_TEST == 1 )); then', 1)[0]
            body_before_main = body_before_main.replace(
                'ROOT="$(cd "$(dirname "$0")/.." && pwd)"',
                f'ROOT="{ROOT}"',
                1,
            )
            harness = work / "harness.sh"
            harness.write_text(body_before_main + f"""
cfg="{work}/cfg"
mkdir -p "${{cfg}}"
fixture="{work}/missing-fixture"
mkdir -p "${{fixture}}"
set +e
boot_engine "{fake_engine}" "${{cfg}}" "{work}/engine.log" "{work}/health.json" verify "${{fixture}}"
rc=$?
set -e
echo "BOOT_RC=${{rc}}"
if [[ -f "{pid_file}" ]]; then
  pid="$(cat "{pid_file}")"
  if kill -0 "${{pid}}" 2>/dev/null; then
    echo "ENGINE_STILL_RUNNING=1"
    kill -9 "${{pid}}" 2>/dev/null || true
    exit 99
  fi
fi
echo "ENGINE_STILL_RUNNING=0"
""")
            result = subprocess.run(["bash", str(harness)], capture_output=True, text=True)
            self.assertTrue(pid_file.exists(), f"fake engine never booted before semantics check: {result.stdout + result.stderr}")
            self.assertRegex(result.stdout, r"BOOT_RC=[1-9]\d*", result.stdout + result.stderr)
            self.assertNotIn("ENGINE_STILL_RUNNING=1", result.stdout, result.stdout + result.stderr)
            self.assertIn("ENGINE_STILL_RUNNING=0", result.stdout, result.stdout + result.stderr)

    def test_upgrade_corpus_prepare_is_retryable_after_ledger_write_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp) / "repo"
            (repo / "scripts").mkdir(parents=True)
            (repo / "lycaon" / "testdata" / "upgrade-corpus").mkdir(parents=True)
            (repo / "lycaon" / "internal" / "db").mkdir(parents=True)
            (repo / "VERSION").write_text("9.9.9\n")
            shutil.copy(SCRIPTS / "upgrade-corpus-prepare.sh", repo / "scripts" / "upgrade-corpus-prepare.sh")
            (repo / "scripts" / "artifact-paths.sh").write_text(f'PW_BUILD_DIR="{repo / "bin"}"\n')
            (repo / "bin").mkdir()
            sidecar = repo / "bin" / "lycaon-dev"
            sidecar.write_text('#!/usr/bin/env bash\necho \'{"revision": 99, "shape": "sha256:abc"}\'\n')
            sidecar.chmod(0o755)
            seed = repo / "scripts" / "upgrade-corpus-seed.sh"
            seed.write_text(
                """#!/usr/bin/env bash
set -euo pipefail
out=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --out) out="$2"; shift 2 ;;
    --sidecar) shift 2 ;;
    *) shift ;;
  esac
done
mkdir -p "$out"
echo '{"app_version": "9.9.9", "schema_identity": {"revision": 99, "shape": "sha256:abc"}}' > "$out/MANIFEST.json"
"""
            )
            seed.chmod(0o755)
            ledger_dir = repo / "lycaon" / "internal" / "db"
            ledger = ledger_dir / "released-baselines.json"
            ledger.write_text("[]\n")

            # Make ledger directory read-only so staging the ledger write fails.
            ledger_dir.chmod(0o555)
            try:
                first = subprocess.run(
                    ["bash", str(repo / "scripts" / "upgrade-corpus-prepare.sh")],
                    capture_output=True,
                    text=True,
                )
                self.assertNotEqual(first.returncode, 0, "expected ledger write failure")
                self.assertRegex(
                    first.stderr.lower(),
                    r"permission denied|read-only|released-baselines|cannot create",
                    f"failed before ledger write stage: {first.stderr}",
                )
            finally:
                ledger_dir.chmod(0o755)

            # Retry must succeed cleanly once the ledger directory is writable again.
            second = subprocess.run(
                ["bash", str(repo / "scripts" / "upgrade-corpus-prepare.sh")],
                capture_output=True,
                text=True,
            )
            self.assertEqual(second.returncode, 0, second.stderr)
            self.assertTrue((repo / "lycaon" / "testdata" / "upgrade-corpus" / "9.9.9" / "MANIFEST.json").is_file())


class LicensesNpmNoticesTests(unittest.TestCase):
    def test_resolves_nested_versions_and_deduplicates_shared_copy(self):
        if shutil.which("bun") is None:
            self.skipTest("bun not installed")
        with tempfile.TemporaryDirectory() as tmp:
            fixture_root = Path(tmp) / "repo"
            scripts_dir = fixture_root / "scripts"
            scripts_dir.mkdir(parents=True)
            copied_script = scripts_dir / "licenses-npm-notices.ts"
            shutil.copy(SCRIPTS / "licenses-npm-notices.ts", copied_script)

            den = fixture_root / "lycaon-den"
            den.mkdir(parents=True)
            nm = den / "node_modules"
            (den / "package.json").write_text(json.dumps({
                "name": "fixture-den",
                "dependencies": {"pkg-a": "1.0.0", "pkg-b": "1.0.0", "shared-lib": "1.0.0"},
            }))
            # Top-level shared-lib@1.0.0 (used by root and pkg-b)
            (nm / "shared-lib").mkdir(parents=True)
            (nm / "shared-lib" / "package.json").write_text(json.dumps({
                "name": "shared-lib", "version": "1.0.0", "license": "MIT",
            }))
            (nm / "shared-lib" / "LICENSE").write_text("licence text of 1.0.0\n")
            # pkg-b depends on top-level shared-lib@1.0.0
            (nm / "pkg-b").mkdir(parents=True)
            (nm / "pkg-b" / "package.json").write_text(json.dumps({
                "name": "pkg-b", "version": "1.0.0", "license": "MIT",
                "dependencies": {"shared-lib": "1.0.0"},
            }))
            # pkg-a has nested shared-lib@2.0.0
            (nm / "pkg-a" / "node_modules" / "shared-lib").mkdir(parents=True)
            (nm / "pkg-a" / "package.json").write_text(json.dumps({
                "name": "pkg-a", "version": "1.0.0", "license": "MIT",
                "dependencies": {"shared-lib": "2.0.0"},
            }))
            (nm / "pkg-a" / "node_modules" / "shared-lib" / "package.json").write_text(json.dumps({
                "name": "shared-lib", "version": "2.0.0", "license": "Apache-2.0",
            }))
            (nm / "pkg-a" / "node_modules" / "shared-lib" / "LICENSE").write_text("licence text of 2.0.0\n")

            result = subprocess.run(
                ["bun", str(copied_script)],
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            for version, license_id in (("1.0.0", "MIT"), ("2.0.0", "Apache-2.0")):
                heading = f"### shared-lib@{version}\n"
                self.assertEqual(result.stdout.count(heading), 1)
                section = result.stdout.split(heading, 1)[1].split("\n### ", 1)[0]
                self.assertIn(f"- License: {license_id}", section)
                self.assertIn(f"licence text of {version}", section)

    def test_resolves_nested_versions_through_symlinked_node_modules_bun_layout(self):
        if shutil.which("bun") is None:
            self.skipTest("bun not installed")
        with tempfile.TemporaryDirectory() as tmp:
            store_nm = Path(tmp) / "store" / "node_modules"
            bun_dir = store_nm / ".bun"
            shared_v1 = bun_dir / "shared-lib@1.0.0" / "node_modules" / "shared-lib"
            shared_v2 = bun_dir / "shared-lib@2.0.0" / "node_modules" / "shared-lib"
            pkg_a = bun_dir / "pkg-a@1.0.0" / "node_modules" / "pkg-a"
            for d in (shared_v1, shared_v2, pkg_a):
                d.mkdir(parents=True)
            (shared_v1 / "package.json").write_text(json.dumps({
                "name": "shared-lib", "version": "1.0.0", "license": "MIT",
            }))
            (shared_v2 / "package.json").write_text(json.dumps({
                "name": "shared-lib", "version": "2.0.0", "license": "Apache-2.0",
            }))
            (shared_v1 / "LICENSE").write_text("licence text of 1.0.0\n")
            (shared_v2 / "LICENSE").write_text("licence text of 2.0.0\n")
            (pkg_a / "package.json").write_text(json.dumps({
                "name": "pkg-a", "version": "1.0.0", "license": "MIT",
                "dependencies": {"shared-lib": "2.0.0"},
            }))
            # Bun sibling dependency inside .bun/pkg-a@1.0.0/node_modules/shared-lib -> shared-lib@2.0.0
            (bun_dir / "pkg-a@1.0.0" / "node_modules" / "shared-lib").symlink_to(shared_v2)
            # Top-level hoisted entries inside store/node_modules
            (store_nm / "shared-lib").symlink_to(shared_v1)
            (store_nm / "pkg-a").symlink_to(pkg_a)

            fixture_root = Path(tmp) / "repo"
            scripts_dir = fixture_root / "scripts"
            scripts_dir.mkdir(parents=True)
            copied_script = scripts_dir / "licenses-npm-notices.ts"
            shutil.copy(SCRIPTS / "licenses-npm-notices.ts", copied_script)

            den = fixture_root / "lycaon-den"
            den.mkdir(parents=True)
            (den / "package.json").write_text(json.dumps({
                "name": "fixture-den",
                "dependencies": {"pkg-a": "1.0.0", "shared-lib": "1.0.0"},
            }))
            # Symlinked node_modules (as created by test-source-snapshot.sh / arch_lint_changes.py)
            (den / "node_modules").symlink_to(store_nm)

            result = subprocess.run(
                ["bun", str(copied_script)],
                capture_output=True,
                text=True,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            for version, license_id in (("1.0.0", "MIT"), ("2.0.0", "Apache-2.0")):
                heading = f"### shared-lib@{version}\n"
                self.assertEqual(result.stdout.count(heading), 1)
                section = result.stdout.split(heading, 1)[1].split("\n### ", 1)[0]
                self.assertIn(f"- License: {license_id}", section)
                self.assertIn(f"licence text of {version}", section)


class TestRunManifestBrowserTests(unittest.TestCase):
    def test_records_browser_env_without_recording_privileges(self):
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            manifest = work / "manifest.json"
            runner_argv = work / "runner.argv"
            go_argv = work / "go.argv"
            runner_argv.write_bytes(b"run\0")
            go_argv.write_bytes(b"./internal/browser\0")
            env = {
                **os.environ,
                "LYCAON_BROWSER_BIN": "/opt/browsers/chrome-headless-shell",
                "LYCAON_BROWSER_REQUIRED": "1",
                "PW_NATIVE_PRIVILEGE_QUALIFICATION": "ci",
            }
            res = subprocess.run(
                [
                    sys.executable,
                    str(SCRIPTS / "test-run-manifest.py"),
                    "create",
                    "--output", str(manifest),
                    "--id", "id-1",
                    "--name", "test:confine:linux-browser",
                    "--source-commit", "abc123",
                    "--source-ref", "refs/heads/main",
                    "--source-root", str(work),
                    "--runner-argv", str(runner_argv),
                    "--go-argv", str(go_argv),
                ],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(res.returncode, 0, res.stderr)
            data = json.loads(manifest.read_text())
            recorded = data["environment"]
            self.assertEqual(recorded.get("LYCAON_BROWSER_BIN"), "/opt/browsers/chrome-headless-shell")
            self.assertEqual(recorded.get("LYCAON_BROWSER_REQUIRED"), "1")
            self.assertNotIn("PW_NATIVE_PRIVILEGE_QUALIFICATION", recorded)


class DbSqlcStaleFileTests(unittest.TestCase):
    def test_check_fails_when_stale_generated_sql_go_exists_for_deleted_query(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp) / "repo"
            db_dir = repo / "lycaon" / "internal" / "db"
            (repo / "scripts").mkdir(parents=True)
            (db_dir / "queries").mkdir(parents=True)
            (repo / "bin").mkdir()

            shutil.copy(SCRIPTS / "db-sqlc.sh", repo / "scripts" / "db-sqlc.sh")
            shutil.copy(SCRIPTS / "sha256.sh", repo / "scripts" / "sha256.sh")
            shutil.copy(SCRIPTS / "snapshot-publish.sh", repo / "scripts" / "snapshot-publish.sh")
            (repo / "scripts" / "artifact-paths.sh").write_text(f'PW_BIN_DIR="{repo / "bin"}"\n')
            (repo / "scripts" / "analysis_tools.py").write_text("import sys; sys.exit(0)\n")
            (repo / "scripts" / "sqlc-version.sh").write_text("# stub\n")
            (db_dir / "schema.sql").write_text("CREATE TABLE t(id INTEGER);\n")
            (db_dir / "sqlc.yaml").write_text("version: '2'\n")
            (db_dir / "queries" / "active.sql").write_text("-- name: List :many\nSELECT id FROM t;\n")
            (db_dir / "handwritten.go").write_text("package db\n")
            (db_dir / "db.go").write_text("// generated db\n")
            (db_dir / "models.go").write_text("// generated models\n")
            (db_dir / "active.sql.go").write_text("// generated active\n")
            # Stale generated file whose query was deleted:
            (db_dir / "deleted.sql.go").write_text("// stale generated file\n")

            fake_sqlc = repo / "bin" / "sqlc"
            fake_sqlc.write_text(
                """#!/usr/bin/env bash
set -euo pipefail
# Fake sqlc generate writes only current generated files (never deletes stale ones).
echo '// generated db' > db.go
echo '// generated models' > models.go
echo '// generated active' > active.sql.go
"""
            )
            fake_sqlc.chmod(0o755)

            check = subprocess.run(
                ["bash", str(repo / "scripts" / "db-sqlc.sh"), "check"],
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(check.returncode, 0, "check must fail when stale deleted.sql.go exists")
            self.assertIn("deleted.sql.go", check.stderr)
            self.assertTrue((db_dir / "handwritten.go").is_file(), "handwritten file must be kept")

            (db_dir / "deleted.sql.go").unlink()
            clean = subprocess.run(
                ["bash", str(repo / "scripts" / "db-sqlc.sh"), "check"],
                capture_output=True,
                text=True,
            )
            self.assertEqual(clean.returncode, 0, clean.stdout + clean.stderr)


class LowGuardScriptTests(unittest.TestCase):
    def test_test_confine_linux_rejects_space_joined_leg_names(self):
        result = subprocess.run(
            ["bash", str(SCRIPTS / "test-confine-linux.sh"), "sandbox supervisor"],
            capture_output=True,
            text=True,
        )
        self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
        self.assertIn("unknown leg", result.stderr)

    def test_stage_engine_assert_static_fails_when_readelf_fails(self):
        script_text = (SCRIPTS / "stage-engine.sh").read_text()
        start = script_text.index("assert_static()")
        end = script_text.index("\nVERSION_PKG=", start)
        fn_text = script_text[start:end]
        with tempfile.TemporaryDirectory() as tmp:
            fake_bin = Path(tmp) / "bin"
            fake_bin.mkdir()
            fake_readelf = fake_bin / "readelf"
            fake_readelf.write_text("#!/usr/bin/env bash\necho 'readelf: Not an ELF file' >&2\nexit 1\n")
            fake_readelf.chmod(0o755)
            target = Path(tmp) / "corrupt"
            target.write_text("not elf")
            harness = f"""
set -euo pipefail
HOST_KIND=linux
PATH="{fake_bin}:$PATH"
{fn_text}
assert_static "{target}"
"""
            # Positive control: static binary (readelf exits 0 with no dynamic section) passes.
            fake_readelf.write_text("#!/usr/bin/env bash\necho 'There is no dynamic section in this file.'\nexit 0\n")
            fake_readelf.chmod(0o755)
            ok = subprocess.run(["bash", "-c", harness], capture_output=True, text=True)
            self.assertEqual(ok.returncode, 0, f"static binary should pass assert_static: {ok.stdout + ok.stderr}")

            # A program interpreter means the engine is dynamically linked.
            fake_readelf.write_text(
                "#!/usr/bin/env bash\necho '  INTERP         0x000318 0x0000000000400318 0x0000000000400318'\nexit 0\n")
            fake_readelf.chmod(0o755)
            dynamic = subprocess.run(["bash", "-c", harness], capture_output=True, text=True)
            self.assertNotEqual(dynamic.returncode, 0, "assert_static must refuse a dynamically linked program")
            self.assertIn("is dynamically linked", dynamic.stderr)

            # Failure stage: non-zero readelf exit must fail assert_static.
            fake_readelf.write_text("#!/usr/bin/env bash\necho 'readelf: Not an ELF file' >&2\nexit 1\n")
            fake_readelf.chmod(0o755)
            result = subprocess.run(["bash", "-c", harness], capture_output=True, text=True)
            self.assertNotEqual(result.returncode, 0, "assert_static must fail when readelf exits non-zero")
            self.assertIn("Not an ELF file", result.stderr)

    def test_coverage_check_does_not_round_up_below_minimum(self):
        # 6196 covered out of 10000 statements = 61.96% (< 62%), which `go tool cover -func` rounds to 62.0%.
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp) / "repo"
            (repo / "scripts").mkdir(parents=True)
            (repo / "lycaon").mkdir(parents=True)
            (repo / "bin").mkdir()

            shutil.copy(SCRIPTS / "coverage-check.sh", repo / "scripts" / "coverage-check.sh")
            shutil.copy(SCRIPTS / "coverage_policy.py", repo / "scripts" / "coverage_policy.py")
            shutil.copy(SCRIPTS / "coverage-policy.json", repo / "scripts" / "coverage-policy.json")
            (repo / "scripts" / "verification_lifecycle").mkdir(parents=True)
            (repo / "scripts" / "verification_lifecycle" / "snib_coverage.py").write_text(
                "import shutil, sys\n"
                "args = sys.argv[1:]\n"
                "base = args[args.index('--baseline') + 1]\n"
                "out = args[args.index('--output') + 1]\n"
                "shutil.copyfile(base, out)\n"
            )
            (repo / "scripts" / "test-execution.py").write_text("import sys; sys.exit(0)\n")
            (repo / "scripts" / "coverage-packages.sh").write_text("#!/usr/bin/env bash\nexit 0\n")
            (repo / "scripts" / "go-test-digest.sh").write_text(
                """#!/usr/bin/env bash
set -euo pipefail
profile=""
for arg in "$@"; do
  case "$arg" in
    -coverprofile=*) profile="${arg#-coverprofile=}" ;;
  esac
done
cat > "$profile" <<PROF
mode: set
github.com/lycaon/lycaon/internal/a/a.go:1.1,2.1 ${COVERED_STMTS:-6196} 1
github.com/lycaon/lycaon/internal/a/a.go:3.1,4.1 ${UNCOVERED_STMTS:-3804} 0
PROF
"""
            )
            fake_go = repo / "bin" / "go"
            fake_go.write_text(
                """#!/usr/bin/env bash
echo 'github.com/lycaon/lycaon/internal/a/a.go:1:\tfn\t62.0%'
echo 'total:\t\t\t\t(statements)\t\t62.0%'
"""
            )
            fake_go.chmod(0o755)
            env = {
                **os.environ,
                "PATH": f"{repo / 'bin'}:{os.environ.get('PATH', '')}",
                "COVERAGE_MIN": "62",
            }
            # Positive control: exact 62.00% meets the 62% floor.
            ok_env = {**env, "COVERED_STMTS": "6200", "UNCOVERED_STMTS": "3800"}
            ok = subprocess.run(
                ["bash", str(repo / "scripts" / "coverage-check.sh")],
                env=ok_env,
                capture_output=True,
                text=True,
            )
            self.assertEqual(ok.returncode, 0, f"62.00% coverage must pass a 62% floor: {ok.stdout + ok.stderr}")

            # 61.96% must fail specifically at the coverage floor check, not an earlier script stage.
            result = subprocess.run(
                ["bash", str(repo / "scripts" / "coverage-check.sh")],
                env=env,
                capture_output=True,
                text=True,
            )
            self.assertNotEqual(result.returncode, 0, "61.96% coverage must fail a 62% floor")
            self.assertIn("61.96", result.stdout + result.stderr)

    def test_release_preflight_validates_recovery_signing_generation(self):
        with tempfile.TemporaryDirectory() as tmp:
            repo = Path(tmp) / "repo"
            shutil.copytree(ROOT / "packaging", repo / "packaging")
            shutil.copytree(ROOT / "scripts", repo / "scripts")
            (repo / "lycaon-den" / "src-tauri").mkdir(parents=True)
            (repo / "lycaon-den" / "shared").mkdir(parents=True)
            shutil.copy(ROOT / "VERSION", repo / "VERSION")
            shutil.copy(ROOT / "RELEASE_BUILD", repo / "RELEASE_BUILD")
            shutil.copy(ROOT / "CHANGELOG.md", repo / "CHANGELOG.md")
            shutil.copy(ROOT / "lycaon-den" / "package.json", repo / "lycaon-den" / "package.json")
            shutil.copy(ROOT / "lycaon-den" / "shared" / "brand.ts", repo / "lycaon-den" / "shared" / "brand.ts")
            shutil.copy(ROOT / "lycaon-den" / "src-tauri" / "tauri.conf.json", repo / "lycaon-den" / "src-tauri" / "tauri.conf.json")
            shutil.copy(ROOT / "lycaon-den" / "src-tauri" / "Cargo.toml", repo / "lycaon-den" / "src-tauri" / "Cargo.toml")
            shutil.copy(ROOT / "lycaon-den" / "src-tauri" / "Cargo.lock", repo / "lycaon-den" / "src-tauri" / "Cargo.lock")

            version = (repo / "VERSION").read_text().strip()
            recovery = repo / ".release" / "recovery.json"
            recovery.parent.mkdir(parents=True)
            valid_gen = json.loads((repo / "packaging" / "update-keys.json").read_text())["signing_generation"]

            # Positive control: matching signing_generation passes static preflight.
            recovery.write_text(json.dumps({
                "signing_generation": valid_gen,
                "version": version,
                "withdraws": "0.9.0",
                "restores_from": "0.8.0",
            }))
            ok = subprocess.run(
                ["bash", str(repo / "scripts" / "release-preflight.sh"), "--static"],
                capture_output=True,
                text=True,
            )
            self.assertEqual(ok.returncode, 0, ok.stdout + ok.stderr)

            # Wrong signing_generation (string or mismatched number) must fail static preflight.
            for bad_gen in ("not-a-number", 999):
                recovery.write_text(json.dumps({
                    "signing_generation": bad_gen,
                    "version": version,
                    "withdraws": "0.9.0",
                    "restores_from": "0.8.0",
                }))
                res = subprocess.run(
                    ["bash", str(repo / "scripts" / "release-preflight.sh"), "--static"],
                    capture_output=True,
                    text=True,
                )
                self.assertNotEqual(res.returncode, 0, f"signing_generation={bad_gen!r} must fail preflight")
                self.assertIn("recovery", res.stderr)


if __name__ == "__main__":
    unittest.main()

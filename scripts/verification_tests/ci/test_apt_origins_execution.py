"""CI package installs move off an unreachable Ubuntu origin without hiding other failures."""
import importlib.util
import io
import socket
import threading
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

ROOT = Path(__file__).resolve().parents[3]
SPEC = importlib.util.spec_from_file_location("apt_origins", ROOT / "scripts/ci_policy/apt_origins.py")
APT = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(APT)

DEB822 = """Types: deb
URIs: http://azure.archive.ubuntu.com/ubuntu/
Suites: noble noble-updates noble-backports
Components: main universe restricted multiverse
Signed-By: /usr/share/keyrings/ubuntu-archive-keyring.gpg

Types: deb
URIs: http://security.ubuntu.com/ubuntu/
Suites: noble-security
Components: main universe restricted multiverse
"""
THIRD_PARTY = "deb [arch=amd64] https://packages.microsoft.com/ubuntu/24.04/prod noble main\n"
AZURE_DOWN = ("Ign:2 http://azure.archive.ubuntu.com/ubuntu noble InRelease\n"
              "Err:2 http://azure.archive.ubuntu.com/ubuntu noble InRelease\n  Connection timed out\n")


class AptOriginsTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        (self.root / "sources.list.d").mkdir()
        (self.root / "sources.list.d/ubuntu.sources").write_text(DEB822)
        (self.root / "sources.list.d/microsoft-prod.list").write_text(THIRD_PARTY)
        (self.root / "sources.list").write_text("# Ubuntu sources have moved to sources.list.d\n")
        self.unresolvable = set()

        def resolve(host, *_arguments, **_options):
            self.lookups.append(host)
            if host in self.unresolvable:
                raise socket.gaierror(socket.EAI_AGAIN, "Temporary failure in name resolution")
            return []
        for target, name, value in ((APT, "APT_ROOT", self.root), (APT, "next_stage", 0),
                                    (APT.socket, "getaddrinfo", resolve)):
            patcher = patch.object(target, name, value)
            patcher.start()
            self.addCleanup(patcher.stop)
        self.calls = []
        self.lookups = []

    def apt(self, *results):
        """Replay apt-get results in order, recording each argument list."""
        queue = list(results)

        def run(command, **_options):
            self.calls.append(command)
            code, output = queue.pop(0)
            return subprocess.CompletedProcess(command, code, stdout=output)
        return patch.object(APT.subprocess, "run", side_effect=run)

    def sources(self):
        return (self.root / "sources.list.d/ubuntu.sources").read_text()

    def test_reachable_origin_is_kept(self):
        with self.apt((0, "Hit:1 http://azure.archive.ubuntu.com/ubuntu noble InRelease\n")), \
                patch("sys.stdout", io.StringIO()):
            APT.update()
        self.assertEqual(len(self.calls), 1)
        self.assertEqual(self.calls[0][:4], ["sudo", "timeout", "--kill-after=10s", f"{APT.ATTEMPT_SECONDS}s"])
        self.assertEqual(self.calls[0][-1], "update")
        self.assertEqual(self.sources(), DEB822)

    def test_unreachable_ubuntu_origin_moves_to_canonical_archive(self):
        for code in (0, 100, 124):
            with self.subTest(code=code):
                (self.root / "sources.list.d/ubuntu.sources").write_text(DEB822)
                APT.next_stage = 0
                self.calls.clear()
                with self.apt((code, AZURE_DOWN if code != 124 else ""), (0, "")), patch("sys.stdout", io.StringIO()):
                    APT.update()
                self.assertEqual(len(self.calls), 2)
                self.assertIn("URIs: https://archive.ubuntu.com/ubuntu/", self.sources())
                self.assertIn("URIs: https://security.ubuntu.com/ubuntu/", self.sources())
                self.assertNotIn("azure", self.sources())
                self.assertEqual((self.root / "sources.list.d/microsoft-prod.list").read_text(), THIRD_PARTY)

    def test_unreachable_ubuntu_hosts_move_to_a_mirror_outside_ubuntu_com(self):
        (self.root / "sources.list").write_text("deb http://ports.ubuntu.com/ubuntu-ports noble main\n")
        canonical_down = "Err:5 https://archive.ubuntu.com/ubuntu noble InRelease\n"
        with self.apt((100, AZURE_DOWN), (100, canonical_down), (0, "")), patch("sys.stdout", io.StringIO()):
            APT.update()
        self.assertEqual(len(self.calls), 3)
        self.assertIn("URIs: https://mirrors.edge.kernel.org/ubuntu/\nSuites: noble noble-updates", self.sources())
        self.assertIn("URIs: https://mirrors.edge.kernel.org/ubuntu/\nSuites: noble-security", self.sources())
        self.assertEqual((self.root / "sources.list").read_text(),
                         "deb https://mirrors.ocf.berkeley.edu/ubuntu-ports noble main\n")
        self.assertEqual((self.root / "sources.list.d/microsoft-prod.list").read_text(), THIRD_PARTY)

    def test_unresolvable_origins_are_skipped_without_an_apt_attempt(self):
        self.unresolvable = {"azure.archive.ubuntu.com", "archive.ubuntu.com", "security.ubuntu.com"}
        with self.apt((0, "")), patch("sys.stdout", io.StringIO()):
            APT.update()
        self.assertEqual(len(self.calls), 1)
        self.assertIn("mirrors.edge.kernel.org", self.sources())
        self.unresolvable |= {"mirrors.edge.kernel.org", "mirrors.ocf.berkeley.edu"}
        APT.next_stage = 0
        with self.apt(), patch("sys.stdout", io.StringIO()), \
                self.assertRaisesRegex(RuntimeError, "attempt 4: cannot resolve mirrors.ocf.berkeley.edu"):
            APT.update()
        self.assertEqual(len(self.calls), 1)

    def test_mirror_list_resolves_when_any_mirror_does(self):
        (self.root / "sources.list.d/ubuntu.sources").write_text(
            "Types: deb\nURIs: mirror+file:/etc/apt/apt-mirrors.txt\nSuites: noble\n")
        (self.root / "apt-mirrors.txt").write_text("# runner mirrors\nhttp://azure.archive.ubuntu.com/ubuntu/\tpriority:1\n"
                                                   "\nhttp://archive.ubuntu.com/ubuntu/\tpriority:2\n")
        self.unresolvable = {"azure.archive.ubuntu.com"}
        self.assertEqual(APT.unresolved(), [])
        self.unresolvable.add("archive.ubuntu.com")
        self.assertEqual(APT.unresolved(), ["archive.ubuntu.com or azure.archive.ubuntu.com"])
        (self.root / "apt-mirrors.txt").unlink()
        self.assertEqual(APT.unresolved(), [""])

    def test_slow_resolution_counts_as_unresolved(self):
        unanswered = threading.Event()
        self.addCleanup(unanswered.set)

        def slow(host, *_arguments, **_options):
            unanswered.wait()
            return []
        with patch.object(APT.socket, "getaddrinfo", slow), patch.object(APT, "RESOLVE_SECONDS", 0.05):
            self.assertEqual(APT.unresolved(), ["azure.archive.ubuntu.com", "security.ubuntu.com"])
        (self.root / "sources.list.d/ubuntu.sources").unlink()
        self.assertEqual(APT.unresolved(), [])

    def test_package_downloads_follow_the_same_fallbacks(self):
        self.assertEqual(APT.fallback_uris("http://azure.archive.ubuntu.com/ubuntu/pool/main/a/a.deb"), [
            "http://azure.archive.ubuntu.com/ubuntu/pool/main/a/a.deb",
            "https://archive.ubuntu.com/ubuntu/pool/main/a/a.deb",
            "https://mirrors.edge.kernel.org/ubuntu/pool/main/a/a.deb",
            "https://mirrors.ocf.berkeley.edu/ubuntu/pool/main/a/a.deb"])
        self.assertEqual(APT.fallback_uris("mirror+file:/etc/apt/apt-mirrors.txt/pool/a.deb")[0],
                         "https://archive.ubuntu.com/ubuntu/pool/a.deb")
        self.assertEqual(APT.fallback_uris("http://ports.ubuntu.com/ubuntu-ports/pool/a.deb")[1:], [
            "https://ports.ubuntu.com/ubuntu-ports/pool/a.deb",
            "https://mirrors.ocf.berkeley.edu/ubuntu-ports/pool/a.deb",
            "https://mirror.us.leaseweb.net/ubuntu-ports/pool/a.deb"])
        self.assertEqual(APT.fallback_uris("https://archive.ubuntu.com/ubuntu/pool/a.deb")[:2], [
            "https://archive.ubuntu.com/ubuntu/pool/a.deb", "https://mirrors.edge.kernel.org/ubuntu/pool/a.deb"])

    def test_other_repository_failures_stay_warnings(self):
        output = ("Err:3 https://packages.microsoft.com/ubuntu/24.04/prod noble InRelease\n"
                  "W: Failed to fetch https://packages.microsoft.com/ubuntu/24.04/prod/dists/noble/InRelease\n")
        with self.apt((0, output)), patch("sys.stdout", io.StringIO()):
            APT.update()
        self.assertEqual(len(self.calls), 1)
        self.assertEqual(self.sources(), DEB822)

    def test_update_scopes_to_active_ubuntu_entries_across_mixed_files_and_comments(self):
        # Mixed sources.list: commented Ubuntu URL, active Ubuntu entry with options, and active third-party entry.
        (self.root / "sources.list").write_text(
            "# deb http://archive.ubuntu.com/ubuntu noble main\n"
            "deb [arch=amd64 signed-by=/usr/share/keyrings/ubuntu.gpg] http://azure.archive.ubuntu.com/ubuntu noble main # keep\n"
            "deb [arch=amd64] https://packages.microsoft.com/ubuntu/24.04/prod noble main\n")
        # Mixed .sources: active Ubuntu stanza with inline PGP Signed-By,
        # mixed-URI stanza, disabled Ubuntu stanza, and third-party stanza.
        mixed_sources = (
            "# Comment mentioning https://archive.ubuntu.com/ubuntu/\n"
            "Types: deb\n"
            "URIs: http://azure.archive.ubuntu.com/ubuntu/ https://packages.microsoft.com/ubuntu/24.04/prod/\n"
            "Suites: noble noble-updates\n"
            "Components: main universe\n"
            "Architectures: amd64\n"
            "Signed-By:\n"
            " -----BEGIN PGP PUBLIC KEY BLOCK-----\n"
            " .\n"
            " mQENBFexample\n"
            " -----END PGP PUBLIC KEY BLOCK-----\n"
            "\n"
            "Types: deb\n"
            "Enabled: no\n"
            "URIs: http://security.ubuntu.com/ubuntu/\n"
            "Suites: noble-security\n"
            "Components: main\n"
            "\n"
            "Types: deb\n"
            "URIs: https://packages.example.test/ubuntu/\n"
            "Suites: noble\n"
            "Components: main\n"
        )
        (self.root / "sources.list.d/ubuntu.sources").write_text(mixed_sources)
        # Third-party file containing only a commented Ubuntu URL must NOT be selected.
        (self.root / "sources.list.d/microsoft-prod.list").write_text(
            "# mirror of http://archive.ubuntu.com/ubuntu\n" + THIRD_PARTY)
        (self.root / "sources.list.d/extra-vendor.sources").write_text(
            "# see https://archive.ubuntu.com/ubuntu/\n"
            "Types: deb\nURIs: https://packages.example.test/ubuntu/\nSuites: noble\nComponents: main\n")
        observed = []

        def run(command, **_options):
            self.calls.append(command)
            sourcelist = Path(next(arg.split("=", 1)[1] for arg in command if arg.startswith("Dir::Etc::sourcelist=")))
            sourceparts = Path(next(arg.split("=", 1)[1] for arg in command if arg.startswith("Dir::Etc::sourceparts=")))
            entries = sorted(path.name for path in sourceparts.iterdir())
            list_text = sourcelist.read_text()
            deb822_text = (sourceparts / "ubuntu.sources").read_text()
            observed.append((list_text, entries, deb822_text))
            if "microsoft" in list_text or "microsoft" in deb822_text or "microsoft-prod.list" in entries:
                return subprocess.CompletedProcess(
                    command, 100,
                    stdout="E: Failed to fetch https://packages.microsoft.com/ubuntu/24.04/prod/dists/noble/InRelease  403  Forbidden\n")
            return subprocess.CompletedProcess(command, 0, stdout="")

        with patch.object(APT.subprocess, "run", side_effect=run), patch("sys.stdout", io.StringIO()):
            APT.update()
        self.assertEqual(len(self.calls), 1)
        self.assertIn("APT::Get::List-Cleanup=0", self.calls[0])
        self.assertEqual(len(observed), 1)
        list_text, entries, deb822_text = observed[0]
        self.assertEqual(list_text,
                         "deb [arch=amd64 signed-by=/usr/share/keyrings/ubuntu.gpg] http://azure.archive.ubuntu.com/ubuntu noble main\n")
        self.assertEqual(entries, ["ubuntu.sources"])
        self.assertIn("URIs: http://azure.archive.ubuntu.com/ubuntu/\n", deb822_text)
        self.assertIn("Architectures: amd64\n", deb822_text)
        self.assertIn("-----BEGIN PGP PUBLIC KEY BLOCK-----\n .\n mQENBFexample\n -----END PGP PUBLIC KEY BLOCK-----", deb822_text)
        self.assertNotIn("packages.microsoft.com", deb822_text)
        self.assertNotIn("packages.example.test", deb822_text)
        self.assertNotIn("noble-security", deb822_text)
        self.assertNotIn("# Comment", deb822_text)
        scoped_parts = Path(next(arg.split("=", 1)[1] for arg in self.calls[0] if arg.startswith("Dir::Etc::sourceparts=")))
        self.assertFalse(scoped_parts.exists())

    def test_ubuntu_403_triggers_fallback_and_fails_closed_across_all_stages(self):
        ubuntu_403 = ("E: Failed to fetch https://archive.ubuntu.com/ubuntu/dists/noble/InRelease  403  Forbidden\n"
                      "E: The repository 'https://archive.ubuntu.com/ubuntu noble InRelease' is no longer signed.\n")
        seen_uris = []

        def run(command, **_options):
            self.calls.append(command)
            sourceparts = Path(next(arg.split("=", 1)[1] for arg in command if arg.startswith("Dir::Etc::sourceparts=")))
            self.assertEqual([path.name for path in sourceparts.iterdir()], ["ubuntu.sources"])
            seen_uris.append((sourceparts / "ubuntu.sources").read_text())
            return subprocess.CompletedProcess(command, 100, stdout=ubuntu_403)

        attempts = len(APT.STAGES) + 1
        with patch.object(APT.subprocess, "run", side_effect=run), patch("sys.stdout", io.StringIO()), \
                self.assertRaisesRegex(RuntimeError, f"attempt {attempts}: exit 100, failed https://archive.ubuntu.com"):
            APT.update()
        self.assertEqual(len(self.calls), attempts)
        self.assertIn("azure.archive.ubuntu.com", seen_uris[0])
        self.assertIn("archive.ubuntu.com", seen_uris[1])
        self.assertIn("mirrors.edge.kernel.org", seen_uris[2])
        self.assertIn("mirrors.ocf.berkeley.edu", seen_uris[3])

    def test_update_omits_scope_overrides_when_no_active_ubuntu_sources_exist(self):
        (self.root / "sources.list.d/ubuntu.sources").unlink()
        (self.root / "sources.list").write_text("# deb http://archive.ubuntu.com/ubuntu noble main\n")
        (self.root / "sources.list.d/disabled.sources").write_text(
            "Types: deb\nEnabled: no\nURIs: http://archive.ubuntu.com/ubuntu/\nSuites: noble\nComponents: main\n")
        with self.apt((0, "")), patch("sys.stdout", io.StringIO()):
            APT.update()
        self.assertEqual(len(self.calls), 1)
        self.assertFalse(any(arg.startswith("Dir::Etc::source") for arg in self.calls[0]))

    def test_unresolvable_inactive_ubuntu_source_does_not_block_active_update(self):
        # Active source uses mirrors.edge.kernel.org; dead commented/disabled sources reference unresolvable hosts.
        (self.root / "sources.list.d/ubuntu.sources").write_text(
            "# Old origin: http://azure.archive.ubuntu.com/ubuntu/\n"
            "Types: deb\n"
            "URIs: https://mirrors.edge.kernel.org/ubuntu/\n"
            "Suites: noble\n"
            "Components: main\n"
            "\n"
            "Types: deb\n"
            "Enabled: no\n"
            "URIs: http://ports.ubuntu.com/ubuntu-ports/\n"
            "Suites: noble\n"
            "Components: main\n")
        (self.root / "sources.list").write_text("# deb http://security.ubuntu.com/ubuntu noble-security main\n")
        self.unresolvable = {"azure.archive.ubuntu.com", "ports.ubuntu.com", "security.ubuntu.com"}
        self.assertEqual(APT.unresolved(), [])
        with self.apt((0, "")), patch("sys.stdout", io.StringIO()):
            APT.update()
        self.assertEqual(len(self.calls), 1)
        self.assertIn("https://mirrors.edge.kernel.org/ubuntu/", self.sources())

    def test_failover_rewrites_only_active_ubuntu_entries_and_preserves_inactive_and_third_party(self):
        list_before = (
            "# deb http://azure.archive.ubuntu.com/ubuntu noble main\n"
            "deb [arch=amd64] http://azure.archive.ubuntu.com/ubuntu noble main # keep comment\n"
            "deb [arch=amd64] https://packages.microsoft.com/ubuntu/24.04/prod noble main\n"
        )
        deb822_before = (
            "# comment http://azure.archive.ubuntu.com/ubuntu/\n"
            "Types: deb\n"
            "URIs:\n"
            " http://azure.archive.ubuntu.com/ubuntu/\n"
            " https://packages.microsoft.com/ubuntu/24.04/prod/\n"
            "Suites: noble\n"
            "Components: main\n"
            "\n"
            "Types: deb\n"
            "Enabled:\n"
            " no\n"
            "URIs: http://azure.archive.ubuntu.com/ubuntu/\n"
            "Suites: noble-proposed\n"
            "Components: main\n"
            "\n"
            "Types: deb\n"
            "URIs: https://packages.example.test/ubuntu/\n"
            "Suites: noble\n"
            "Components: main\n"
        )
        (self.root / "sources.list").write_text(list_before)
        (self.root / "sources.list.d/ubuntu.sources").write_text(deb822_before)
        with patch("sys.stdout", io.StringIO()):
            changed = APT.use_stage(0)
        self.assertEqual(changed, [self.root / "sources.list", self.root / "sources.list.d/ubuntu.sources"])
        self.assertEqual(
            (self.root / "sources.list").read_text(),
            "# deb http://azure.archive.ubuntu.com/ubuntu noble main\n"
            "deb [arch=amd64] https://archive.ubuntu.com/ubuntu noble main # keep comment\n"
            "deb [arch=amd64] https://packages.microsoft.com/ubuntu/24.04/prod noble main\n",
        )
        self.assertEqual(
            self.sources(),
            "# comment http://azure.archive.ubuntu.com/ubuntu/\n"
            "Types: deb\n"
            "URIs:\n"
            " https://archive.ubuntu.com/ubuntu/\n"
            " https://packages.microsoft.com/ubuntu/24.04/prod/\n"
            "Suites: noble\n"
            "Components: main\n"
            "\n"
            "Types: deb\n"
            "Enabled:\n"
            " no\n"
            "URIs: http://azure.archive.ubuntu.com/ubuntu/\n"
            "Suites: noble-proposed\n"
            "Components: main\n"
            "\n"
            "Types: deb\n"
            "URIs: https://packages.example.test/ubuntu/\n"
            "Suites: noble\n"
            "Components: main\n",
        )
        self.assertEqual((self.root / "sources.list.d/microsoft-prod.list").read_text(), THIRD_PARTY)

    def test_third_party_uri_with_embedded_managed_url_survives_failover_and_preflight(self):
        embedded = "https://proxy.example.test/cache/http://azure.archive.ubuntu.com/ubuntu/"
        deb822_before = (
            "Types: deb\n"
            "URIs:\n"
            f" {embedded}\n"
            " http://azure.archive.ubuntu.com/ubuntu/\n"
            "Suites: noble\n"
            "Components: main\n"
            "X-Note: mirror of http://ports.ubuntu.com/ubuntu-ports\n"
            "\n"
            "Types: deb\n"
            f"URIs: {embedded}\n"
            "Suites: noble\n"
            "Components: main\n"
        )
        (self.root / "sources.list.d/ubuntu.sources").write_text(deb822_before)
        (self.root / "sources.list").write_text(f"deb {embedded} noble main\n")
        # Neither proxy.example.test nor ports.ubuntu.com (in X-Note) may enter origin_hosts.
        self.assertEqual(APT.origin_hosts(), {frozenset(["azure.archive.ubuntu.com"])})
        with patch("sys.stdout", io.StringIO()):
            changed = APT.use_stage(0)
        self.assertEqual(changed, [self.root / "sources.list.d/ubuntu.sources"])
        self.assertEqual((self.root / "sources.list").read_text(), f"deb {embedded} noble main\n")
        self.assertEqual(
            self.sources(),
            "Types: deb\n"
            "URIs:\n"
            f" {embedded}\n"
            " https://archive.ubuntu.com/ubuntu/\n"
            "Suites: noble\n"
            "Components: main\n"
            "X-Note: mirror of http://ports.ubuntu.com/ubuntu-ports\n"
            "\n"
            "Types: deb\n"
            f"URIs: {embedded}\n"
            "Suites: noble\n"
            "Components: main\n",
        )

    def test_failure_detection_covers_runner_origin_forms(self):
        output = ("Err:1 mirror+file:/etc/apt/apt-mirrors.txt noble InRelease\n"
                  "Err:2 http://ports.ubuntu.com/ubuntu-ports noble InRelease\n"
                  "E: Failed to fetch https://security.ubuntu.com/ubuntu/dists/noble-security/InRelease\n"
                  "Err:4 https://example.test/archive.ubuntu.com noble InRelease\n"
                  "Err:5 https://mirrors.edge.kernel.org/ubuntu noble InRelease\n")
        self.assertEqual(APT.ubuntu_failures(output), [
            "mirror+file:/etc/apt/apt-mirrors.txt", "http://ports.ubuntu.com/ubuntu-ports",
            "https://security.ubuntu.com/ubuntu/dists/noble-security/InRelease",
            "https://mirrors.edge.kernel.org/ubuntu"])

    def test_mirror_list_and_ports_origins_are_rewritten(self):
        (self.root / "sources.list").write_text("deb mirror+file:/etc/apt/apt-mirrors.txt noble main\n"
                                                "deb http://ports.ubuntu.com/ubuntu-ports noble main\n"
                                                "deb http://archive.ubuntu.com/ubuntu-extra noble main\n")
        with patch("sys.stdout", io.StringIO()):
            changed = APT.use_stage(0)
        self.assertEqual(changed, [self.root / "sources.list", self.root / "sources.list.d/ubuntu.sources"])
        self.assertEqual((self.root / "sources.list").read_text(),
                         "deb https://archive.ubuntu.com/ubuntu noble main\n"
                         "deb https://ports.ubuntu.com/ubuntu-ports noble main\n"
                         "deb http://archive.ubuntu.com/ubuntu-extra noble main\n")
        with patch("sys.stdout", io.StringIO()):
            self.assertEqual(APT.use_stage(0), [])

    def test_root_owned_sources_are_written_through_sudo(self):
        path = self.root / "sources.list.d/ubuntu.sources"
        with patch.object(APT.os, "access", return_value=False), self.apt((0, "")):
            APT.write(path, "replacement\n")
        self.assertEqual(self.calls, [["sudo", "tee", str(path)]])
        self.assertEqual(path.read_text(), DEB822)

    def test_persistent_failure_is_bounded_and_reported(self):
        attempts = len(APT.STAGES) + 1
        with self.apt(*[(100, AZURE_DOWN)] * attempts), patch("sys.stdout", io.StringIO()), \
                self.assertRaisesRegex(RuntimeError, f"attempt {attempts}: exit 100, failed http://azure"):
            APT.update()
        self.assertEqual(len(self.calls), attempts)

    def test_archive_failover_precedes_a_single_offline_install(self):
        for failure in ((100, AZURE_DOWN), (124, "")):
            with self.subTest(failure=failure), patch("sys.stdout", io.StringIO()):
                self.calls.clear()
                APT.next_stage = 0
                (self.root / "sources.list.d/ubuntu.sources").write_text(DEB822)
                with self.apt((0, ""), failure, (0, ""), (0, ""), (0, "")):
                    APT.main(["install", "--no-recommends", "--", "minisign", "gnupg"])
                first, download, refresh, retry, install = self.calls
                self.assertEqual([first[-1], refresh[-1]], ["update", "update"])
                self.assertNotIn("azure", self.sources())
                self.assertEqual(download, retry)
                self.assertIn("timeout", download)
                self.assertIn(f"{APT.ATTEMPT_SECONDS}s", download)
                selection = ["--yes", "--no-install-recommends", "install", "--", "minisign", "gnupg"]
                self.assertEqual(download[download.index("--download-only"):], ["--download-only", *selection])
                self.assertEqual(install, ["sudo", "env", "DEBIAN_FRONTEND=noninteractive",
                                           "apt-get", "--no-download", *selection])

    def test_failed_fetch_never_configures_partial_downloads(self):
        for stage, results, switched in (
            (0, [(100, AZURE_DOWN), (0, ""), (100, AZURE_DOWN)], True),
            (len(APT.STAGES), [(124, "")], False),
            (0, [(100, "E: unmet dependencies")], False),
        ):
            with self.subTest(stage=stage, results=results), patch("sys.stdout", io.StringIO()):
                self.calls.clear()
                APT.next_stage = stage
                (self.root / "sources.list.d/ubuntu.sources").write_text(DEB822)
                with self.apt((0, ""), *results), self.assertRaisesRegex(RuntimeError, "download failed"):
                    APT.install(["minisign"])
                self.assertEqual(len(self.calls), len(results) + 1)
                for call in self.calls:
                    if "install" in call:
                        self.assertIn("--download-only", call)
                        self.assertNotIn("--no-install-recommends", call)
                self.assertEqual(self.sources() != DEB822, switched)

    def test_package_configuration_failure_never_switches_origins_or_retries(self):
        with self.apt((0, ""), (0, ""), (100, AZURE_DOWN)), patch("sys.stdout", io.StringIO()), \
                self.assertRaisesRegex(RuntimeError, "install failed with exit 100"):
            APT.install(["minisign"])
        _, download, install = self.calls
        self.assertIn("--download-only", download)
        self.assertIn("--no-download", install)
        self.assertNotIn("timeout", install)
        self.assertNotIn("--no-install-recommends", install)
        self.assertEqual(self.sources(), DEB822)

    def test_stages_that_change_nothing_are_skipped(self):
        with patch("sys.stdout", io.StringIO()):
            APT.main(["canonical"])
        with self.apt((100, AZURE_DOWN), (0, "")), patch("sys.stdout", io.StringIO()):
            APT.update()
        self.assertEqual(APT.next_stage, 2)
        self.assertIn("mirrors.edge.kernel.org", self.sources())
        for path in (self.root / "sources.list.d/ubuntu.sources", self.root / "sources.list.d/microsoft-prod.list"):
            path.unlink()
        APT.next_stage = 0
        self.assertFalse(APT.fail_over())
        self.assertEqual(APT.next_stage, len(APT.STAGES))

    def test_commands_refresh_rewrite_and_refuse_option_injection(self):
        with self.apt((0, "")), patch("sys.stdout", io.StringIO()):
            APT.main(["install"])
            APT.main(["canonical"])
        self.assertEqual([call[-1] for call in self.calls], ["update"])
        self.assertNotIn("azure", self.sources())
        with self.apt((0, "")), patch("sys.stdout", io.StringIO()):
            APT.main(["update"])
        for names in (["--allow-unauthenticated"], ["minisign;true"], ["Minisign"]):
            with self.subTest(names=names), self.assertRaises(ValueError):
                APT.install(names)


if __name__ == "__main__":
    unittest.main()

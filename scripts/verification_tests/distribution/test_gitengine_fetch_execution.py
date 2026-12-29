"""Tests for scripts/gitengine-fetch.sh global fallback and per-platform version overrides."""
from __future__ import annotations

import hashlib
import os
from pathlib import Path
import subprocess
import tarfile
import tempfile
import unittest

REPO_ROOT = Path(__file__).resolve().parents[3]
FETCH_SCRIPT = REPO_ROOT / "scripts" / "gitengine-fetch.sh"


def _build_gitengine_tarball(archive_path: Path, *, git_version: str, lfs_version: str) -> str:
    """Create a minimal valid unix gitengine tarball with stub git/git-lfs/git-remote-http executables."""
    with tempfile.TemporaryDirectory(prefix="pw-gitengine-src-") as src_tmp:
        src = Path(src_tmp)
        core = src / "libexec" / "git-core"
        bin_dir = src / "bin"
        core.mkdir(parents=True, exist_ok=True)
        bin_dir.mkdir(parents=True, exist_ok=True)

        git_bin = core / "git"
        git_bin.write_text(f"#!/bin/sh\necho 'git version {git_version}'\n", encoding="utf-8")
        git_bin.chmod(0o755)

        remote_http = core / "git-remote-http"
        remote_http.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
        remote_http.chmod(0o755)

        lfs_bin = bin_dir / "git-lfs"
        lfs_bin.write_text(
            f"#!/bin/sh\necho 'git-lfs/{lfs_version} (GitHub; linux amd64)'\n",
            encoding="utf-8",
        )
        lfs_bin.chmod(0o755)

        os.symlink("../libexec/git-core/git", bin_dir / "git")

        with tarfile.open(archive_path, "w:gz") as tar:
            for item in sorted(src.iterdir()):
                tar.add(item, arcname=item.name)

    return hashlib.sha256(archive_path.read_bytes()).hexdigest()


def _run_fetch(pin_path: Path, dest: Path, *, target: str, args: tuple[str, ...] = ()) -> subprocess.CompletedProcess[str]:
    env = dict(os.environ)
    env["GITENGINE_PIN"] = str(pin_path)
    env["GITENGINE_DEST"] = str(dest)
    env["GITENGINE_TARGET"] = target
    return subprocess.run(
        ["bash", str(FETCH_SCRIPT), *args],
        cwd=str(REPO_ROOT),
        env=env,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        check=False,
    )


class GitEngineFetchVersionOverrideTests(unittest.TestCase):
    def test_global_fallback_and_per_platform_override(self):
        with tempfile.TemporaryDirectory(prefix="pw-gitengine-test-") as tmp:
            root = Path(tmp)
            linux_tar = root / "paintedwolf-git-2.56.1+paintedwolf.1-linux-amd64.tar.gz"
            darwin_tar = root / "dugite-native-v2.53.0-f49d009-macOS-arm64.tar.gz"
            linux_sha = _build_gitengine_tarball(linux_tar, git_version="2.56.1", lfs_version="3.8.1")
            darwin_sha = _build_gitengine_tarball(darwin_tar, git_version="2.53.0", lfs_version="3.7.1")

            pin = root / "pin.yaml"
            pin.write_text(
                f"""git_version: "2.53.0"
lfs_version: "3.7.1"
platforms:
  darwin-arm64:
    url: "{root.as_uri()}/dugite-native-v{{git_version}}-{{build}}-macOS-arm64.tar.gz"
    build: "f49d009"
    reported_version: "2.53.0"
    sha256: "{darwin_sha}"
    git: "bin/git"
    lfs: "bin/git-lfs"
  linux-amd64:
    git_version: "2.56.1"
    lfs_version: "3.8.1"
    url: "{root.as_uri()}/paintedwolf-git-{{git_version}}+{{build}}-linux-amd64.tar.gz"
    build: "paintedwolf.1"
    reported_version: "2.56.1"
    sha256: "{linux_sha}"
    git: "bin/git"
    lfs: "bin/git-lfs"
""",
                encoding="utf-8",
            )

            # 1. Per-platform override: linux-amd64 resolves 2.56.1 / 3.8.1 via {git_version} interpolation.
            linux_dest = root / "staged-linux"
            res_linux = _run_fetch(pin, linux_dest, target="x86_64-unknown-linux-gnu")
            self.assertEqual(res_linux.returncode, 0, msg=res_linux.stderr)
            self.assertEqual((linux_dest / "VERSION").read_text(encoding="utf-8").strip(), "2.56.1")
            self.assertEqual((linux_dest / "ARCHIVE_SHA256").read_text(encoding="utf-8").strip(), linux_sha)

            # 2. Global fallback: darwin-arm64 inherits top-level 2.53.0 / 3.7.1 unchanged.
            darwin_dest = root / "staged-darwin"
            res_darwin = _run_fetch(pin, darwin_dest, target="aarch64-apple-darwin")
            self.assertEqual(res_darwin.returncode, 0, msg=res_darwin.stderr)
            self.assertEqual((darwin_dest / "VERSION").read_text(encoding="utf-8").strip(), "2.53.0")
            self.assertEqual((darwin_dest / "ARCHIVE_SHA256").read_text(encoding="utf-8").strip(), darwin_sha)

    def test_version_mismatch_and_malformed_override_fail_closed(self):
        with tempfile.TemporaryDirectory(prefix="pw-gitengine-neg-") as tmp:
            root = Path(tmp)
            # Negative control 1: archive reports lfs 3.7.1 when platform override demands 3.8.1 -> fails closed.
            bad_lfs_tar = root / "paintedwolf-git-2.56.1+paintedwolf.1-linux-amd64.tar.gz"
            bad_lfs_sha = _build_gitengine_tarball(bad_lfs_tar, git_version="2.56.1", lfs_version="3.7.1")
            pin_bad_lfs = root / "pin-bad-lfs.yaml"
            pin_bad_lfs.write_text(
                f"""git_version: "2.53.0"
lfs_version: "3.7.1"
platforms:
  linux-amd64:
    git_version: "2.56.1"
    lfs_version: "3.8.1"
    url: "{root.as_uri()}/paintedwolf-git-{{git_version}}+{{build}}-linux-amd64.tar.gz"
    build: "paintedwolf.1"
    reported_version: "2.56.1"
    sha256: "{bad_lfs_sha}"
    git: "bin/git"
    lfs: "bin/git-lfs"
""",
                encoding="utf-8",
            )
            res = _run_fetch(pin_bad_lfs, root / "dest-bad-lfs", target="x86_64-unknown-linux-gnu")
            self.assertNotEqual(res.returncode, 0)
            self.assertIn("expected 3.8.1", res.stderr)

            # Negative control 2: archive reports git 2.53.0 when platform override demands 2.56.1 -> fails closed.
            bad_git_tar = root / "paintedwolf-git-2.56.1+paintedwolf.2-linux-amd64.tar.gz"
            bad_git_sha = _build_gitengine_tarball(bad_git_tar, git_version="2.53.0", lfs_version="3.8.1")
            pin_bad_git = root / "pin-bad-git.yaml"
            pin_bad_git.write_text(
                f"""git_version: "2.53.0"
lfs_version: "3.7.1"
platforms:
  linux-amd64:
    git_version: "2.56.1"
    lfs_version: "3.8.1"
    url: "{root.as_uri()}/paintedwolf-git-{{git_version}}+{{build}}-linux-amd64.tar.gz"
    build: "paintedwolf.2"
    reported_version: "2.56.1"
    sha256: "{bad_git_sha}"
    git: "bin/git"
    lfs: "bin/git-lfs"
""",
                encoding="utf-8",
            )
            res_git = _run_fetch(pin_bad_git, root / "dest-bad-git", target="x86_64-unknown-linux-gnu")
            self.assertNotEqual(res_git.returncode, 0)
            self.assertIn("expected 2.56.1", res_git.stderr)

            # Negative control 3: malformed per-platform version token fails closed before download.
            pin_malformed = root / "pin-malformed.yaml"
            pin_malformed.write_text(
                f"""git_version: "2.53.0"
lfs_version: "3.7.1"
platforms:
  linux-amd64:
    git_version: "../evil"
    lfs_version: "3.8.1"
    url: "{root.as_uri()}/paintedwolf-git-{{git_version}}+{{build}}-linux-amd64.tar.gz"
    build: "paintedwolf.1"
    reported_version: "2.56.1"
    sha256: "{bad_lfs_sha}"
    git: "bin/git"
    lfs: "bin/git-lfs"
""",
                encoding="utf-8",
            )
            res_mal = _run_fetch(pin_malformed, root / "dest-malformed", target="x86_64-unknown-linux-gnu")
            self.assertNotEqual(res_mal.returncode, 0)
            self.assertIn("invalid linux-amd64 version pin", res_mal.stderr)


def _linux_pin(path: Path, url: str, sha: str) -> Path:
    path.write_text(
        f"""git_version: "2.56.1"
lfs_version: "3.8.1"
platforms:
  linux-amd64:
    url: "{url}"
    build: "paintedwolf.1"
    reported_version: "2.56.1"
    sha256: "{sha}"
    git: "bin/git"
    lfs: "bin/git-lfs"
""",
        encoding="utf-8",
    )
    return path


class GitEngineFetchLocalArchiveTests(unittest.TestCase):
    def test_local_archive_stages_only_when_it_matches_the_pin(self):
        with tempfile.TemporaryDirectory(prefix="pw-gitengine-archive-") as tmp:
            root = Path(tmp)
            archive = root / "local.tar.gz"
            sha = _build_gitengine_tarball(archive, git_version="2.56.1", lfs_version="3.8.1")
            unreachable = (root / "absent" / "archive.tar.gz").as_uri()

            matching = _linux_pin(root / "pin.yaml", unreachable, sha)
            dest = root / "staged"
            res = _run_fetch(matching, dest, target="x86_64-unknown-linux-gnu", args=("--archive", str(archive)))
            self.assertEqual(res.returncode, 0, msg=res.stderr)
            self.assertEqual((dest / "ARCHIVE_SHA256").read_text(encoding="utf-8").strip(), sha)

            other = _linux_pin(root / "pin-other.yaml", unreachable, "0" * 64)
            res_other = _run_fetch(other, root / "refused", target="x86_64-unknown-linux-gnu", args=("--archive", str(archive)))
            self.assertNotEqual(res_other.returncode, 0)
            self.assertFalse((root / "refused").exists())

    def test_deferred_run_checks_apply_when_the_staged_tree_is_rerun(self):
        with tempfile.TemporaryDirectory(prefix="pw-gitengine-defer-") as tmp:
            root = Path(tmp)
            probe_log = root / "git-probe.log"
            archive = root / "local.tar.gz"
            sha = _build_gitengine_tarball(archive, git_version="2.53.0", lfs_version="3.8.1")
            pin = _linux_pin(root / "pin.yaml", (root / "absent.tar.gz").as_uri(), sha)
            dest = root / "staged"

            deferred = _run_fetch(pin, dest, target="x86_64-unknown-linux-gnu",
                                  args=("--archive", str(archive), "--defer-run-checks"))
            self.assertEqual(deferred.returncode, 0, msg=deferred.stderr)
            # Wrap staged git so we prove rerun actually invokes the staged binary before failing.
            staged_git = dest / "bin/git"
            original = staged_git.read_text(encoding="utf-8")
            staged_git.write_text(f"#!/bin/sh\necho invoked >> {probe_log}\n" + original.split("\n", 1)[1], encoding="utf-8")
            staged_git.chmod(0o755)
            self.assertFalse(probe_log.exists())

            rerun = _run_fetch(pin, dest, target="x86_64-unknown-linux-gnu")
            self.assertNotEqual(rerun.returncode, 0)
            self.assertTrue(probe_log.exists() and "invoked" in probe_log.read_text(encoding="utf-8"))

            # Matching deferred tree succeeds offline on rerun when its version matches.
            good_archive = root / "good.tar.gz"
            good_sha = _build_gitengine_tarball(good_archive, git_version="2.56.1", lfs_version="3.8.1")
            good_pin = _linux_pin(root / "good-pin.yaml", (root / "absent.tar.gz").as_uri(), good_sha)
            good_dest = root / "good-staged"
            good_deferred = _run_fetch(good_pin, good_dest, target="x86_64-unknown-linux-gnu",
                                       args=("--archive", str(good_archive), "--defer-run-checks"))
            self.assertEqual(good_deferred.returncode, 0, msg=good_deferred.stderr)
            good_rerun = _run_fetch(good_pin, good_dest, target="x86_64-unknown-linux-gnu")
            self.assertEqual(good_rerun.returncode, 0, msg=good_rerun.stderr)


if __name__ == "__main__":
    unittest.main()

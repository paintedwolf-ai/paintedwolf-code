"""Real installed-product driver for git/lfs-and-signing (Decisions 080/081/083).

Exercises the actual installed bundled `git` and `git-lfs` binaries strictly
inside `install_root` (never host `$PATH` `git`/`git-lfs`):
  1. Verifies `git --exec-path` resolves strictly inside `install_root`.
  2. Executes a real Git LFS track + commit + pointer SHA-256 verification +
     `git lfs ls-files` + smudge/clean checkout roundtrip.
  3. Executes an ephemeral Ed25519 SSH-signed commit (`git commit -S`) and
     verifies it with `git verify-commit HEAD` against `allowed_signers`.
  4. Honestly reports `status: "unverified"` while the installed GUI
     commit-signing interaction flow is not yet wired, and fails closed
     (`CaseFailed`) if `--exec-path` escapes `install_root`, LFS pointer or
     smudge fails, or signature verification fails.
"""
from __future__ import annotations

import hashlib
from pathlib import Path
import subprocess
import tempfile

from .records import CaseFailed, CaseUnavailable, retain

CAPABILITY = "git"
CASE = "lfs-and-signing"

DEFAULT_INSTALL_ROOT = "/opt/painted-wolf-code"
SSH_KEYGEN_BIN = "/usr/bin/ssh-keygen"
SIGNER_IDENTITY = "pw-release-test@paintedwolf.local"

_GIT_REL_CANDIDATES = (
    "engine-root/gitengine/bin/git",
    "gitengine/bin/git",
    "libexec/gitengine/bin/git",
    "bin/gitengine/bin/git",
    "bin/git",
)
_GIT_LFS_REL_CANDIDATES = (
    "engine-root/gitengine/bin/git-lfs",
    "gitengine/bin/git-lfs",
    "libexec/gitengine/bin/git-lfs",
    "bin/gitengine/bin/git-lfs",
    "bin/git-lfs",
)


def _ensure_within_root(path: Path, install_root: Path, label: str) -> Path:
    resolved = path.resolve()
    try:
        resolved.relative_to(install_root)
    except ValueError as exc:
        raise CaseFailed(f"{label}-escaped-install-root: {resolved} not inside {install_root}") from exc
    return resolved


def _resolve_bundled_git_tools(binding: dict) -> tuple[Path, Path, Path]:
    """Locate bundled git & git-lfs strictly inside install_root (never PATH)."""
    install_root = Path(binding.get("install_root") or DEFAULT_INSTALL_ROOT).resolve()
    if not install_root.is_dir():
        raise CaseUnavailable(f"install-root-unavailable: {install_root}")

    git_bin: Path | None = None
    git_lfs_bin: Path | None = None

    installed_paths = binding.get("installed_paths")
    if isinstance(installed_paths, dict):
        g = installed_paths.get("git-observer")
        gl = installed_paths.get("git-lfs-observer")
        if isinstance(g, str) and Path(g).is_file():
            git_bin = Path(g)
        if isinstance(gl, str) and Path(gl).is_file():
            git_lfs_bin = Path(gl)

    if git_bin is None:
        for rel in _GIT_REL_CANDIDATES:
            cand = install_root / rel
            if cand.is_file():
                git_bin = cand
                break
    if git_lfs_bin is None:
        for rel in _GIT_LFS_REL_CANDIDATES:
            cand = install_root / rel
            if cand.is_file():
                git_lfs_bin = cand
                break

    if git_bin is None or git_lfs_bin is None:
        raise CaseUnavailable(
            f"bundled-git-or-lfs-unavailable under {install_root} "
            f"(git={git_bin}, git-lfs={git_lfs_bin})"
        )

    git_bin = _ensure_within_root(git_bin, install_root, "bundled-git")
    git_lfs_bin = _ensure_within_root(git_lfs_bin, install_root, "bundled-git-lfs")
    return install_root, git_bin, git_lfs_bin


def _thin_git_env(git_lfs_dir: Path, home: Path) -> dict[str, str]:
    """Construct a stripped environment that exposes ONLY bundled git-lfs + /usr/bin:/bin."""
    return {
        "HOME": str(home),
        "PATH": f"{git_lfs_dir}:/usr/bin:/bin",
        "LC_ALL": "C",
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_TERMINAL_PROMPT": "0",
    }


def _run_cmd(argv: list[str], *, cwd: Path | None = None, env: dict[str, str], timeout: int = 30) -> dict:
    try:
        proc = subprocess.run(
            argv,
            cwd=str(cwd) if cwd is not None else None,
            stdin=subprocess.DEVNULL,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            env=env,
            timeout=timeout,
            check=False,
        )
    except (OSError, subprocess.SubprocessError) as exc:
        raise CaseUnavailable(f"command-exec-failed ({argv[0]}): {type(exc).__name__}: {exc}") from exc
    return {
        "exit_code": proc.returncode,
        "stdout": proc.stdout.decode("utf-8", "replace").strip(),
        "stderr": proc.stderr.decode("utf-8", "replace").strip(),
    }


def _require_ok(result: dict, label: str) -> str:
    if result["exit_code"] != 0:
        raise CaseFailed(f"{label}-failed (rc={result['exit_code']}): {result['stderr'] or result['stdout']}")
    return result["stdout"]


def execute_git_lfs_and_signing(binding: dict, root: Path) -> dict:
    """Execute git/lfs-and-signing against the installed bundled git & git-lfs."""
    observations: dict = {"case": f"{CAPABILITY}/{CASE}", "sub_assertions": {}}
    status = "failed"

    try:
        install_root, git_bin, git_lfs_bin = _resolve_bundled_git_tools(binding)
        observations["install_root"] = str(install_root)
        observations["git_bin"] = str(git_bin)
        observations["git_lfs_bin"] = str(git_lfs_bin)

        with tempfile.TemporaryDirectory(prefix="pw-git-lfs-signing-") as tmp:
            base = Path(tmp)
            home = base / "home"
            repo = base / "repo"
            home.mkdir(mode=0o700)
            repo.mkdir(mode=0o700)
            env = _thin_git_env(git_lfs_bin.parent, home)

            # 1. Verify bundled git --exec-path stays strictly inside install_root.
            exec_res = _run_cmd([str(git_bin), "--exec-path"], env=env)
            exec_path_raw = _require_ok(exec_res, "bundled-git-exec-path")
            exec_path_resolved = _ensure_within_root(Path(exec_path_raw), install_root, "bundled-git-exec-path")
            observations["git_exec_path"] = str(exec_path_resolved)
            observations["sub_assertions"]["bundled_git_exec_path"] = "passed"

            # 2. Real Git LFS track + commit + pointer SHA-256 + smudge/clean roundtrip.
            _require_ok(_run_cmd([str(git_bin), "init"], cwd=repo, env=env), "git-init")
            _require_ok(_run_cmd([str(git_bin), "config", "user.name", "PW Test"], cwd=repo, env=env), "git-config-name")
            _require_ok(_run_cmd([str(git_bin), "config", "user.email", SIGNER_IDENTITY], cwd=repo, env=env), "git-config-email")
            _require_ok(_run_cmd([str(git_bin), "lfs", "install", "--local"], cwd=repo, env=env), "git-lfs-install")
            _require_ok(_run_cmd([str(git_bin), "lfs", "track", "*.bin"], cwd=repo, env=env), "git-lfs-track")

            payload = b"painted-wolf-lfs-binary-fixture-" * 128
            payload_sha = hashlib.sha256(payload).hexdigest()
            sample = repo / "sample.bin"
            sample.write_bytes(payload)
            _require_ok(_run_cmd([str(git_bin), "add", ".gitattributes", "sample.bin"], cwd=repo, env=env), "git-add-lfs")
            _require_ok(_run_cmd([str(git_bin), "commit", "-m", "Add LFS binary fixture"], cwd=repo, env=env), "git-commit-lfs")

            pointer = _require_ok(_run_cmd([str(git_bin), "show", "HEAD:sample.bin"], cwd=repo, env=env), "git-show-lfs-pointer")
            ls_files = _require_ok(_run_cmd([str(git_bin), "lfs", "ls-files", "--long"], cwd=repo, env=env), "git-lfs-ls-files")
            observations["lfs_pointer"] = pointer
            observations["lfs_ls_files"] = ls_files
            if (
                "version https://git-lfs.github.com/spec/v1" not in pointer
                or f"oid sha256:{payload_sha}" not in pointer
                or f"size {len(payload)}" not in pointer
            ):
                raise CaseFailed(f"git-lfs-pointer-mismatch: expected oid={payload_sha} size={len(payload)}")
            if payload_sha not in ls_files or "sample.bin" not in ls_files:
                raise CaseFailed(f"git-lfs-ls-files-mismatch: {ls_files!r}")

            # Smudge roundtrip: delete working file and checkout via LFS smudge filter.
            sample.unlink()
            _require_ok(_run_cmd([str(git_bin), "checkout", "--", "sample.bin"], cwd=repo, env=env), "git-lfs-smudge-checkout")
            smudged_sha = hashlib.sha256(sample.read_bytes()).hexdigest()
            observations["lfs_smudged_sha256"] = smudged_sha
            if smudged_sha != payload_sha:
                raise CaseFailed(f"git-lfs-smudge-sha-mismatch: got={smudged_sha} want={payload_sha}")
            observations["sub_assertions"]["lfs_track_commit_smudge_clean"] = "passed"

            # 3. Ephemeral SSH-signed commit + git verify-commit HEAD.
            if not Path(SSH_KEYGEN_BIN).is_file():
                observations["sub_assertions"]["ssh_commit_signing_and_verify"] = "unverified: ssh-keygen-unavailable"
                raise CaseUnavailable("ssh-keygen-unavailable")

            key_path = base / "pw_signing_ed25519"
            _require_ok(
                _run_cmd([SSH_KEYGEN_BIN, "-q", "-t", "ed25519", "-N", "", "-f", str(key_path)], env=env),
                "ssh-keygen",
            )
            pub_text = Path(f"{key_path}.pub").read_text(encoding="utf-8").strip()
            allowed_signers = base / "allowed_signers"
            allowed_signers.write_text(f"{SIGNER_IDENTITY} {pub_text}\n", encoding="utf-8")

            _require_ok(_run_cmd([str(git_bin), "config", "gpg.format", "ssh"], cwd=repo, env=env), "git-config-gpg-format")
            _require_ok(_run_cmd([str(git_bin), "config", "user.signingkey", str(key_path)], cwd=repo, env=env), "git-config-signingkey")
            _require_ok(
                _run_cmd([str(git_bin), "config", "gpg.ssh.allowedSignersFile", str(allowed_signers)], cwd=repo, env=env),
                "git-config-allowed-signers",
            )
            (repo / "signed.txt").write_text("signed-commit-fixture\n", encoding="utf-8")
            _require_ok(_run_cmd([str(git_bin), "add", "signed.txt"], cwd=repo, env=env), "git-add-signed")
            _require_ok(_run_cmd([str(git_bin), "commit", "-S", "-m", "Signed commit fixture"], cwd=repo, env=env), "git-commit-signed")

            verify_res = _run_cmd([str(git_bin), "verify-commit", "HEAD"], cwd=repo, env=env)
            observations["verify_commit"] = verify_res
            verify_combined = f"{verify_res['stdout']}\n{verify_res['stderr']}"
            if verify_res["exit_code"] != 0 or 'Good "git" signature' not in verify_combined:
                raise CaseFailed(f"git-verify-commit-failed: {verify_res!r}")
            observations["sub_assertions"]["ssh_commit_signing_and_verify"] = "passed"

        # 4. Decision 080/083 honesty: bundled git+LFS+SSH signing succeeded, while
        # installed GUI commit-signing interaction remains unverified until wired.
        observations["sub_assertions"]["installed_app_gui_signing_flow"] = (
            "unverified: installed-app-gui-commit-signing-interaction-not-wired"
        )
        raise CaseUnavailable("installed-app-gui-commit-signing-interaction-not-wired")
    except CaseUnavailable as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        status = "failed"

    return retain(binding, CAPABILITY, CASE, root, status, observations)

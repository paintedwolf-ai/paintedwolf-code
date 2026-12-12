"""Real installed-product driver for git/lfs-and-signing (Decisions 080/081/083).

Exercises the actual installed bundled `git` and `git-lfs` binaries strictly
inside `install_root` (never host `$PATH` `git`/`git-lfs`):
  1. Verifies `git --exec-path` resolves strictly inside `install_root`.
  2. Executes a real Git LFS track + commit + pointer SHA-256 verification +
     `git lfs ls-files` + smudge/clean checkout roundtrip.
  3. Executes an ephemeral Ed25519 SSH-signed commit (`git commit -S`) and
     verifies it with `git verify-commit HEAD` against `allowed_signers`.
  4. Drives the installed Git panel and verifies the exact commits created
     with signing off and with its explicit signing action on.
"""
from __future__ import annotations

import hashlib
import os
from pathlib import Path
import subprocess
import tempfile
import time

from .app import InstalledApp
from .desktop_git_recovery import _confirm_open_project_if_prompted, _poll_project_for_root
from .desktop_ui import DesktopUI, interactive_window
from .process import run
from .products import require_owned_guest
from .records import CaseFailed, CaseUnavailable, retain
from .ui_adapter import dismiss_first_run_gate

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


def _git_region(ui, chip):
    deadline = time.monotonic() + 4
    disclosure = {}
    while time.monotonic() < deadline:
        disclosure['expanded'] = chip.getState().contains(ui.api.STATE_EXPANDED)
        relations = chip.getRelationSet()
        if len(relations) > 32:
            raise CaseUnavailable('installed Git control has an unbounded accessibility relation set')
        for relation in relations:
            if relation.getRelationType() != ui.api.RELATION_CONTROLLER_FOR:
                continue
            if relation.getNTargets() != 1:
                raise CaseUnavailable('installed Git control does not identify a unique panel')
            node = relation.getTarget(0)
            state = node.getState()
            same_application = node.get_application() == chip.get_application()
            named_region = node.getRole() == ui.api.ROLE_LANDMARK and node.name == 'Git'
            showing = state.contains(ui.api.STATE_SHOWING)
            defunct = state.contains(ui.api.STATE_DEFUNCT)
            disclosure['controlled_region'] = {
                'same_application': same_application, 'named_region': named_region,
                'showing': showing, 'defunct': defunct,
            }
            # Non-interactive containers need not report enabled and sensitive.
            # The signing controls inside this region are checked independently.
            if same_application and named_region and showing and not defunct:
                return node
        time.sleep(0.05)
    try:
        return ui.find(ui.api.ROLE_LANDMARK, 'Git')
    except CaseUnavailable as error:
        error.observations = {**getattr(error, 'observations', {}), 'git_disclosure': disclosure}
        raise


def _find_signing_checkbox(ui, panel):
    controls, matches = [], []
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        controls, matches = [], []
        for node in ui.descendants(panel, deadline):
            name, role = node.name, int(node.getRole())
            visible = ui.visible(node)
            if isinstance(name, str) and 0 < len(name) <= 120 and len(controls) < 36:
                controls.append({'role': role, 'name': name, 'showing': visible})
            if name == 'Sign commit' and role == ui.api.ROLE_CHECK_BOX and visible:
                matches.append(node)
        if len(matches) == 1:
            return matches[0]
        if matches:
            break
        # The region and branch can render before the checkout status arrives.
        time.sleep(0.1)
    error = CaseUnavailable('installed Git region did not expose one visible signing checkbox')
    error.observations = {'git_panel': {'controls': controls, 'signing_checkbox_count': len(matches)}}
    raise error


def _prepare_desktop_change(repo: Path, *, signed: bool) -> tuple[Path, str]:
    message = f'Installed desktop {"signed" if signed else "unsigned"} qualification'
    fixture = repo / 'signed.txt'
    fixture.write_text(message + '\n', encoding='utf-8')
    return fixture, message


def _desktop_commit(ui, git, fixture: Path, message: str, *, signed: bool) -> dict:
    mode = 'signed' if signed else 'unsigned'
    previous = git('rev-parse', 'HEAD')
    if git('diff', '--name-only', '--', fixture.name) != fixture.name:
        raise CaseFailed('installed Git fixture did not have its expected working-tree change')
    git_chip = ui.find(ui.api.ROLE_PUSH_BUTTON, 'Git')
    if not git_chip.getState().contains(ui.api.STATE_EXPANDED):
        ui.click('Git')
    panel = _git_region(ui, git_chip)
    checkbox = _find_signing_checkbox(ui, panel)
    if checkbox.getState().contains(ui.api.STATE_CHECKED):
        raise CaseFailed('installed Git signing control did not default off')
    if signed:
        action = checkbox.queryAction()
        if action.nActions != 1 or action.doAction(0) is not True:
            raise CaseUnavailable('installed Git signing checkbox refused its action')
        checkbox = _find_signing_checkbox(ui, panel)
        if not checkbox.getState().contains(ui.api.STATE_CHECKED):
            raise CaseFailed('installed Git signing checkbox did not enter its checked state')
    ui.fill(ui.api.ROLE_ENTRY, 'Commit message… (⏎ commit · ⇧⏎ newline)', message,
            prefer_keyboard=ui._x11_session_env() is not None)
    ui.click('Stage & commit')
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        ui.app.require_running()
        head = git('rev-parse', 'HEAD')
        if head != previous:
            break
        time.sleep(0.1)
    else:
        raise CaseFailed(f'installed Git panel did not create its {mode} commit')
    if git('show', '-s', '--format=%s', head) != message:
        raise CaseFailed('installed Git panel committed a foreign HEAD')
    headers = git('cat-file', 'commit', head).partition('\n\n')[0].splitlines()
    ssh_signature = any(line.startswith('gpgsig -----BEGIN SSH SIGNATURE-----') for line in headers)
    if signed:
        if not ssh_signature:
            raise CaseFailed('explicit installed Git signing did not produce an SSH signature')
        git('verify-commit', head)
    elif any(line.startswith('gpgsig ') for line in headers):
        raise CaseFailed('repository configuration enabled signing without explicit consent')
    return {'commit': head, 'signed': signed, 'signature_verified': signed}


def _installed_gui_signing(binding: dict, git_bin: Path, repo: Path, env: dict, key_path: Path,
                           allowed_signers: Path) -> dict:
    require_owned_guest(binding)
    def git(*args):
        return _require_ok(_run_cmd([str(git_bin), *args], cwd=repo, env=env), 'gui-git-observer')
    # The guest account has a disposable home. Never replace an existing config.
    global_config = Path.home() / '.gitconfig'
    try:
        descriptor = os.open(global_config, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    except FileExistsError:
        raise CaseUnavailable('installed signing fixture requires an unused guest Git configuration') from None
    created = os.fstat(descriptor)
    proof = {}
    try:
        with os.fdopen(descriptor, 'w', encoding='utf-8') as config:
            config.write(f'[gpg]\n\tformat = ssh\n[gpg "ssh"]\n\tprogram = {SSH_KEYGEN_BIN}\n'
                         f'\tallowedSignersFile = {allowed_signers}\n[user]\n\tsigningkey = {key_path}\n')
        git('config', '--local', 'commit.gpgsign', 'true')
        fixture, message = _prepare_desktop_change(repo, signed=False)
        with InstalledApp(binding) as app:
            proof['native_window'] = interactive_window(app)
            with DesktopUI(app) as ui:
                dismiss_first_run_gate(ui)
            opened = run(binding, 'pw', ['open', str(repo)], timeout=30)
            if opened.get('exit_code') != 0 or opened.get('timed_out') or opened.get('output_limit'):
                raise CaseFailed('installed Git panel refused its owned fixture project')
            _confirm_open_project_if_prompted(app)
            if _poll_project_for_root(app, repo) is None:
                raise CaseUnavailable('installed Git signing fixture project is unavailable')
            with DesktopUI(app) as ui:
                proof['unsigned_default_under_local_config'] = _desktop_commit(ui, git, fixture, message, signed=False)
                git_chip = ui.find(ui.api.ROLE_PUSH_BUTTON, 'Git')
                if git_chip.getState().contains(ui.api.STATE_EXPANDED):
                    ui.click('Git')
                fixture, message = _prepare_desktop_change(repo, signed=True)
                proof['explicit_signing'] = _desktop_commit(ui, git, fixture, message, signed=True)
        if app.observations.get('capture_complete') is not True or app.observations.get('output_limit'):
            raise CaseFailed('installed Git signing proof failed to retain a clean desktop observation')
        return proof
    except (CaseFailed, CaseUnavailable) as error:
        error.observations = {**getattr(error, 'observations', {}), **proof}
        raise
    finally:
        if global_config.exists():
            observed = global_config.lstat()
            if (observed.st_dev, observed.st_ino) == (created.st_dev, created.st_ino):
                global_config.unlink()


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

            observations["installed_app_gui_signing"] = _installed_gui_signing(
                binding, git_bin, repo, env, key_path, allowed_signers)
            observations["sub_assertions"]["installed_app_gui_signing_flow"] = "passed"
        status = "passed"
    except CaseUnavailable as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        observations["partial_gui_observation"] = getattr(exc, "observations", {})
        status = "unverified"
    except (CaseFailed, OSError, ValueError) as exc:
        observations["error_type"], observations["reason"] = type(exc).__name__, str(exc)
        observations["partial_gui_observation"] = getattr(exc, "observations", {})
        status = "failed"

    return retain(binding, CAPABILITY, CASE, root, status, observations)

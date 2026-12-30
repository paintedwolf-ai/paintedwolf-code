"""Actual installed desktop interactions; missing drivers remain unverified."""
from __future__ import annotations

import base64
from datetime import datetime, timezone
import getpass
from pathlib import Path
import json
import os
import re

from ..native_package_records import CandidateSelection
from ..support_matrix import package_extensions
from .. import installed_evidence as evidence

from . import desktop_a11y
from .app import InstalledApp
from .desktop_ops import OPS_CASES, execute_ops_case
from .desktop_clipboard import execute_text_and_image_clipboard
from .desktop_flatpak import execute_flatpak_file_forwarding
from .desktop_menu_notifications import MENU_AND_NOTIFICATION_CASES, execute_menu_or_notification_case
from .desktop_primary_selection import execute_primary_selection
from .desktop_networking import NETWORKING_CASES, execute_networking_case
from .desktop_kconfig_proxy import execute_inherited_and_immutable_kconfig
from .desktop_low_disk import execute_low_and_full_disk
from .desktop_git_lfs_signing import execute_git_lfs_and_signing
from .desktop_git_transport import GIT_TRANSPORT_CASES, execute_git_transport_case
from .desktop_notifications_extended import EXTENDED_NOTIFICATION_CASES, execute_extended_notification_case
from .desktop_clipboard_lifetime import CLIPBOARD_LIFETIME_CASES, execute_clipboard_lifetime_case
from .desktop_portal_files import PORTAL_FILE_CASES, execute_portal_file_case
from .desktop_pointer_dnd import execute_pointer_and_drag_drop
from .desktop_reflink_storage import execute_ext4_and_reflink_storage
from .desktop_ime_dead_keys import IME_DEAD_KEY_CASES, execute_ime_dead_keys_case
from .desktop_ui import interactive_window
from .x11.geometry_recovery import execute_geometry_recovery
from .desktop_wayland import PURE_WAYLAND_CASES, execute_pure_wayland_case
from .records import CaseUnavailable, FirstLaunch, Installation, Journal, retain


def observed_journal(binding: dict, root: Path, transaction: dict, phase: str, *, first_launch=False) -> dict:
    schema = FirstLaunch if first_launch else Installation
    row = evidence.object_fields(transaction, schema.__required_keys__)
    if first_launch and (not isinstance(binding.get("execution_nonce"), str)
            or re.fullmatch(r"[a-f0-9]{32}", binding["execution_nonce"]) is None):
        raise ValueError("first launch journal requires the actual fresh execution nonce")
    if (type(row["format_version"]) is not int or row["format_version"] != 1
            or row["status"] not in evidence.CASE_EXIT_CODES
            or row["source_commit"] != binding["source_commit"] or row["artifact_id"] != binding["artifact"]["id"]
            or first_launch and row["execution_nonce"] != binding.get("execution_nonce")
            or not isinstance(row["evidence"], list) or not 1 <= len(row["evidence"]) <= 17):
        raise ValueError("installation journal differs from the selected native execution")
    journal, seen = None, set()
    prefix = "installation/" + phase + "/"
    for record in row["evidence"]:
        evidence.retained_file(record, root)
        if record["path"] in seen or not record["path"].startswith(prefix):
            raise ValueError("installation journal repeats or crosses retained operation evidence")
        seen.add(record["path"])
        if record["path"] == prefix + "execution.json":
            path = root / record["path"]
            if path.stat().st_size > 1 << 20:
                raise ValueError("installation journal exceeds its bound")
            journal = json.loads(path.read_text())
    expected = Journal(format_version=1, source_commit=binding["source_commit"], artifact=binding["artifact"],
                       capability="installation", case=phase, status=row["status"], observations=row["observations"])
    if journal != expected or type(journal["format_version"]) is not int or not isinstance(row["observations"], dict):
        raise ValueError("installation journal differs from its actual retained operation")
    return row


def installation_transaction(binding: dict, root: Path) -> list[dict] | None:
    if binding.get("installation_transaction") is None:
        return None
    row = observed_journal(binding, root, binding["installation_transaction"], "preinstallation-transaction")
    observations = row["observations"]
    if (row["status"] != "passed" or observations.get("operation") != "fresh-install"
            or observations.get("expected_absent") is not True or observations.get("profile_absent") is not True
            or observations.get("webview_profile_absent") is not True
            or observations.get("installed") is not True or observations.get("recovery_required") is not False
            or observations.get("output_limit") is not False):
        raise ValueError("fresh installation journal did not observe successful absent-to-installed effects")
    return row["evidence"]


NIXOS_SYSTEM_COMMAND = Path("/run/current-system/sw/bin/painted-wolf-code")
NIXOS_PER_USER_PROFILES = Path("/etc/profiles/per-user")


class ExistingProfilePrecludesFirstLaunch(CaseUnavailable):
    """A pre-existing profile means this guest cannot prove a first launch."""


def observe_profile_paths() -> dict:
    observed_at = datetime.now(timezone.utc).isoformat()
    profile_path = Path.home() / ".config/paintedwolf"
    webview_path = Path.home() / ".local/share/dev.paintedwolf.code"
    return {
        "observed_at": observed_at,
        "profile": {"path": str(profile_path), "absent": not os.path.lexists(profile_path)},
        "webview_profile": {"path": str(webview_path), "absent": not os.path.lexists(webview_path)},
    }


def _nix_installed_command_paths(installation: str) -> tuple[Path, ...]:
    if installation == "nixos-system":
        return (NIXOS_SYSTEM_COMMAND,)
    if installation == "nix-profile":
        return (
            Path.home() / ".nix-profile/bin/painted-wolf-code",
            Path.home() / ".local/state/nix/profile/bin/painted-wolf-code",
        )
    if installation == "home-manager":
        user = os.environ.get("USER") or getpass.getuser()
        return (
            Path.home() / ".local/state/nix/profiles/home-manager/home-path/bin/painted-wolf-code",
            Path.home() / ".nix-profile/bin/painted-wolf-code",
            NIXOS_PER_USER_PROFILES / user / "bin/painted-wolf-code",
        )
    return ()


def _observe_nix_installation(installation: str, expected_launcher: str) -> dict:
    candidates = _nix_installed_command_paths(installation)
    if candidates:
        observed_at = datetime.now(timezone.utc).isoformat()
        command_path = next((path for path in candidates if os.path.lexists(path)), None)
        if command_path is None:
            checked = ", ".join(str(path) for path in candidates)
            raise ValueError(
                f"installed Nix command for {installation} is missing (checked {checked})"
            )
        try:
            resolved = command_path.resolve(strict=True)
        except OSError as error:
            raise ValueError(
                f"installed Nix command {command_path} for {installation} is missing"
            ) from error
        if str(resolved) != expected_launcher:
            raise ValueError(
                f"installed Nix command {command_path} for {installation} resolves to {resolved}, "
                f"not selected artifact launcher {expected_launcher}"
            )
        return {
            "installation": installation,
            "invocation_act": "installed-command-link",
            "command_path": str(command_path),
            "resolved_path": str(resolved),
            "observed_at": observed_at,
        }
    if installation in {"nix-package", "nix-run"}:
        return {
            "installation": installation,
            "invocation_act": "direct-store-package-launcher",
            "launcher_path": expected_launcher,
        }
    raise ValueError(f"unsupported Nix installation kind {installation!r}")


def _nix_fresh_start_binding(binding: dict, *, observe_host: bool = False) -> dict | None:
    artifact = binding.get("artifact")
    if not isinstance(artifact, dict):
        return None
    identity = artifact.get("identity")
    if not isinstance(identity, dict) or identity.get("kind") != "nix-closure":
        return None
    installation = artifact.get("installation")
    if installation in package_extensions():
        raise ValueError("native package artifact cannot use Nix fresh-start proof")
    store_path = identity.get("store_path")
    sha256_hex = identity.get("sha256")
    if (not isinstance(store_path, str) or not store_path.startswith("/nix/store/")
            or not isinstance(sha256_hex, str) or re.fullmatch(r"[a-f0-9]{64}", sha256_hex) is None):
        raise ValueError("Nix fresh start requires an exact /nix/store artifact path and sha256")
    expected_nar_hash = "sha256-" + base64.b64encode(bytes.fromhex(sha256_hex)).decode()
    expected_install_root = str(Path(store_path) / "lib/painted-wolf-code")
    expected_launcher = str(Path(store_path) / "bin/painted-wolf-code")
    payload = binding.get("payload")
    launcher = binding.get("launcher")
    if (not isinstance(payload, dict) or payload.get("status") != "passed"
            or payload.get("content_verified") is not True
            or payload.get("store_path") != store_path
            or payload.get("nar_hash") != expected_nar_hash
            or binding.get("install_root") != expected_install_root
            or not isinstance(launcher, dict) or launcher.get("path") != expected_launcher):
        raise ValueError("first Nix launch store path or NAR hash differs from the selected artifact")
    selected_identity = {
        "installation": installation,
        "store_path": store_path,
        "nar_hash": expected_nar_hash,
        "launcher_path": expected_launcher,
    }
    if not observe_host:
        return {"selected_artifact_identity": selected_identity}
    installation_observation = _observe_nix_installation(installation, expected_launcher)
    profile_observation = observe_profile_paths()
    if not profile_observation["profile"]["absent"] or not profile_observation["webview_profile"]["absent"]:
        raise ExistingProfilePrecludesFirstLaunch(
            "first Nix launch requires absent product and webview profiles before startup"
        )
    return {
        "selected_artifact_identity": selected_identity,
        "nix_installation_observation": installation_observation,
        "profile_observation": profile_observation,
    }


def prepare_first_launch(binding: dict, root: Path) -> dict:
    nonce = binding.get("execution_nonce")
    if not isinstance(nonce, str) or re.fullmatch(r"[a-f0-9]{32}", nonce) is None:
        raise ValueError("first postinstallation launch requires the fresh controller nonce")
    installation = installation_transaction(binding, root)
    nix_proof = None
    if installation is None:
        nix_proof = _nix_fresh_start_binding(binding, observe_host=True)
        if nix_proof is None:
            raise ValueError("first postinstallation launch requires its actual fresh installation")
    observations = {
        "execution_nonce": nonce,
        "profile_absent_before": True,
        "webview_profile_absent_before": True,
        "preinstallation_evidence": installation,
    }
    if nix_proof is not None:
        observations["profile_absent_before"] = nix_proof["profile_observation"]["profile"]["absent"]
        observations["webview_profile_absent_before"] = nix_proof["profile_observation"]["webview_profile"]["absent"]
        observations.update(nix_proof)
    return observe_startup(binding, root, "first-launch-transaction", observations)


def observe_startup(binding: dict, root: Path, phase: str, observations: dict) -> dict:
    app, status = InstalledApp(binding), "failed"
    nonce = binding["execution_nonce"]
    try:
        with app:
            observations["interactive_window"] = interactive_window(app)
            response = app.request("GET", "/health")
            observations["engine_health"] = response["status"]
            if response["status"] != 200:
                raise ValueError("first installed application launch did not establish its actual engine")
        status = "passed"
    except (OSError, ValueError) as error:
        observations["error_type"], observations["reason"] = type(error).__name__, str(error)
        observations["failure_observations"] = getattr(error, "observations", {})
        status = "unverified" if isinstance(error, CaseUnavailable) else "failed"
    finally:
        app.stop()
        observations["desktop"] = app.observations
    if status == "passed" and (not app.observations.get("capture_complete") or app.observations.get("output_limit")):
        status = "failed"
    result = retain(binding, "installation", phase, root, status, observations, app.streams())
    return FirstLaunch(format_version=1, status=status, source_commit=binding["source_commit"],
                       artifact_id=binding["artifact"]["id"], execution_nonce=nonce,
                       observations=observations, evidence=result["evidence"])


def execute(binding: dict, capability: str, case: str, root: Path) -> dict:
    inputs = binding.get("case_inputs", {}).get("desktop", {})
    if inputs not in ({}, {"format_version": 1}):
        raise ValueError("desktop driver does not accept arbitrary fixture or command inputs")
    if (capability, case) in OPS_CASES:
        return execute_ops_case(binding, capability, case, root)
    if capability == "accessibility":
        return desktop_a11y.execute(binding, capability, case, root)
    if (capability, case) == ("clipboard", "text-and-image-clipboard"):
        return execute_text_and_image_clipboard(binding, root)
    if (capability, case) in {("external-files", "unicode-and-uri-paths"), ("recovery", "credential-preservation")}:
        from . import desktop_unicode_recovery
        return desktop_unicode_recovery.execute(binding, capability, case, root)
    if (capability, case) == ("external-files", "flatpak-file-forwarding"):
        return execute_flatpak_file_forwarding(binding, root)
    if (capability, case) in PURE_WAYLAND_CASES:
        return execute_pure_wayland_case(binding, capability, case, root)
    if (capability, case) == ("windowing", "geometry-recovery"):
        return execute_geometry_recovery(binding, root)
    if (capability, case) in MENU_AND_NOTIFICATION_CASES:
        return execute_menu_or_notification_case(binding, capability, case, root)
    if (capability, case) == ("clipboard", "primary-selection"):
        return execute_primary_selection(binding, root)
    if (capability, case) in NETWORKING_CASES:
        return execute_networking_case(binding, capability, case, root)
    if (capability, case) == ("networking", "inherited-and-immutable-kconfig"):
        return execute_inherited_and_immutable_kconfig(binding, root)
    if (capability, case) == ("recovery", "low-and-full-disk"):
        return execute_low_and_full_disk(binding, root)
    if (capability, case) == ("git", "lfs-and-signing"):
        return execute_git_lfs_and_signing(binding, root)
    if (capability, case) in GIT_TRANSPORT_CASES:
        return execute_git_transport_case(binding, capability, case, root)
    if (capability, case) in EXTENDED_NOTIFICATION_CASES:
        return execute_extended_notification_case(binding, capability, case, root)
    if (capability, case) in CLIPBOARD_LIFETIME_CASES:
        return execute_clipboard_lifetime_case(binding, capability, case, root)
    if (capability, case) in PORTAL_FILE_CASES:
        return execute_portal_file_case(binding, capability, case, root)
    if (capability, case) == ("input", "pointer-and-drag-drop"):
        return execute_pointer_and_drag_drop(binding, root)
    if (capability, case) == ("recovery", "ext4-and-reflink-storage"):
        return execute_ext4_and_reflink_storage(binding, root)
    if (capability, case) in IME_DEAD_KEY_CASES:
        return execute_ime_dead_keys_case(binding, capability, case, root)
    if (capability, case) != ("installation", "clean-install-and-launch"):
        from . import desktop_git_recovery
        if (capability, case) in desktop_git_recovery.CASES:
            return desktop_git_recovery.execute(binding, capability, case, root)
        return retain(binding, capability, case, root, "unverified",
                      {"reason": "native-desktop-interaction-driver-required"})
    transaction = installation_transaction(binding, root)
    nix_proof = _nix_fresh_start_binding(binding) if transaction is None else None
    if transaction is not None or nix_proof is not None:
        first = binding.get("first_launch_transaction")
        if first is None:
            return retain(binding, capability, case, root, "unverified",
                          {"reason": binding.get("first_launch_unavailable_reason")
                           or "fresh-first-postinstallation-launch-not-observed"})
        first = observed_journal(binding, root, first, "first-launch-transaction", first_launch=True)
        observations = first["observations"]
        if (observations.get("execution_nonce") != binding["execution_nonce"]
                or observations.get("profile_absent_before") is not True
                or observations.get("webview_profile_absent_before") is not True
                or observations.get("preinstallation_evidence") != transaction):
            raise ValueError("first launch journal differs from the fresh preinstallation request")
        if nix_proof is not None:
            selected = nix_proof["selected_artifact_identity"]
            prof_obs = observations.get("profile_observation")
            inst_obs = observations.get("nix_installation_observation")
            if (observations.get("selected_artifact_identity") != selected
                    or not isinstance(prof_obs, dict)
                    or not isinstance(prof_obs.get("observed_at"), str) or not prof_obs["observed_at"]
                    or prof_obs.get("profile", {}).get("absent") is not True
                    or prof_obs.get("webview_profile", {}).get("absent") is not True
                    or not isinstance(inst_obs, dict)
                    or inst_obs.get("installation") != selected["installation"]):
                raise ValueError("first Nix launch journal differs from the selected artifact or observed host state")
            if _nix_installed_command_paths(selected["installation"]) and (
                inst_obs.get("invocation_act") != "installed-command-link"
                or inst_obs.get("resolved_path") != selected["launcher_path"]
            ):
                raise ValueError("first Nix launch journal omitted verified installed command resolution")
        interactive = observations.get("interactive_window", {})
        if first["status"] == "passed" and (observations.get("engine_health") != 200
                or not isinstance(interactive, dict) or interactive.get("visible") is not True
                or interactive.get("sensitive") is not True or interactive.get("defunct") is not False
                or interactive.get("normal_actionable_control") is not True
                or observations.get("desktop", {}).get("capture_complete") is not True
                or observations.get("desktop", {}).get("output_limit")):
            raise ValueError("first launch journal omitted its actual interaction and capture witnesses")
        result = retain(binding, capability, case, root, first["status"],
                        {"first_postinstallation_launch": observations})
        if transaction is not None:
            result["evidence"].extend(transaction)
        result["evidence"].extend(first["evidence"])
        return result
    app = InstalledApp(binding)
    try:
        with app:
            app.observations["interactive_window"] = interactive_window(app)
            response = app.request("GET", "/health")
            if response["status"] != 200:
                raise ValueError("selected installed application engine is not healthy")
    finally:
        app.stop()
    complete = app.observations.get("capture_complete") and not app.observations.get("output_limit")
    if transaction is None:
        app.observations["remaining_interaction"] = "fresh-install-transaction-not-yet-observed"
    result = retain(binding, capability, case, root,
                    "passed" if complete and transaction is not None else "unverified" if complete else "failed",
                    app.observations, app.streams())
    if transaction is not None:
        result["evidence"].extend(transaction)
    return result


def diagnostic_main(arguments: list[str]) -> int:
    """A partial artifact can prove diagnostic startup, never campaign admission."""
    import argparse
    import stat
    from ..campaign.execution import current_tree, execute_case, read
    from ..campaign.runtime import bind
    from .native_workflows import prepare_install
    parser = argparse.ArgumentParser(description=diagnostic_main.__doc__)
    parser.add_argument('--candidate-inputs', type=Path, required=True)
    parser.add_argument('--artifact-id', required=True)
    parser.add_argument('--candidate-run-id', type=int, required=True)
    parser.add_argument('--candidate-artifact-id', type=int, required=True)
    parser.add_argument('--candidate-controller-commit', required=True)
    parser.add_argument('--source-commit', required=True)
    parser.add_argument('--source-tree', required=True)
    parser.add_argument('--driver-tree', required=True)
    parser.add_argument('--execution-nonce', required=True)
    parser.add_argument('--output', type=Path, required=True)
    parser.add_argument('--continue-installed', action='store_true')
    parser.add_argument('--input-vm-id')
    args = parser.parse_args(arguments)
    try:
        source = evidence.source(args.source_commit)
        tree = evidence.source(args.source_tree)
        driver_tree = evidence.source(args.driver_tree)
        controller = evidence.source(args.candidate_controller_commit)
        if (min(args.candidate_run_id, args.candidate_artifact_id) < 1
                or re.fullmatch(r'[a-f0-9]{32}', args.execution_nonce) is None):
            raise ValueError('diagnostic selection requires positive server IDs and its fresh nonce')
        checkout = Path(__file__).resolve().parents[3]
        if current_tree(checkout) != driver_tree:
            raise ValueError('diagnostic driver differs from the selected immutable controller')
        inputs = args.candidate_inputs
        for path in (inputs, inputs / 'packages', inputs / 'candidate-selection.json', inputs / 'final-artifacts.json'):
            info = path.lstat()
            if (path.resolve(strict=True) != path or info.st_uid != 0 or info.st_mode & 0o022
                    or not (stat.S_ISDIR(info.st_mode) if path in {inputs, inputs / 'packages'} else stat.S_ISREG(info.st_mode))):
                raise ValueError('diagnostic inputs must be physically staged read-only by the guest owner')
        selected = evidence.object_fields(read(inputs / 'candidate-selection.json'),
            CandidateSelection.__required_keys__)
        if not isinstance(selected['source'], dict) or not isinstance(selected['provenance'], dict):
            raise ValueError('diagnostic selection requires typed source and producer identities')
        final = read(inputs / 'final-artifacts.json')
        provenance = selected.get('provenance', {})
        if (type(selected.get('format_version')) is not int or selected['format_version'] != 1
                or selected.get('partial') is not True or selected.get('qualification_authority') is not False
                or selected.get('publication_authority') is not False
                or selected.get('source', {}).get('source_commit') != source
                or selected['source'].get('source_tree') != tree
                or provenance.get('run_id') != args.candidate_run_id
                or provenance.get('artifact_id') != args.candidate_artifact_id
                or provenance.get('controller_commit') != controller):
            raise ValueError('diagnostic inputs differ from the selected partial producer and application source')
        artifacts = evidence.artifacts(final, source)
        if args.artifact_id not in artifacts or artifacts[args.artifact_id]['installation'] not in package_extensions():
            raise ValueError('diagnostic startup requires one selected native package')
        if not args.output.is_absolute() or args.output.resolve().is_relative_to(checkout):
            raise ValueError('diagnostic output must be independent from the controller checkout')
        args.output.mkdir(parents=True, mode=0o700, exist_ok=False)
        retained = args.output / 'evidence'
        retained.mkdir()
        case_inputs = {'native_packages': evidence.fresh_package(inputs / 'packages' / args.artifact_id)}
        transaction = None if args.continue_installed else prepare_install(
            final, source, args.artifact_id, inputs / 'packages', Path('/opt/painted-wolf-code'), case_inputs, retained)
        first = None
        if args.continue_installed or transaction['status'] == 'passed':
            binding = bind(final, source, args.artifact_id, inputs / 'packages', Path('/opt/painted-wolf-code'))
            binding.update(case_inputs=case_inputs, installation_transaction=transaction,
                           execution_nonce=args.execution_nonce)
            if args.input_vm_id is not None:
                from ..installed_input.mailbox import Mailbox
                execution = evidence.ExecutionBinding(
                    format_version=1,
                    execution_nonce=args.execution_nonce,
                    source_commit=source,
                    driver_tree=driver_tree,
                    artifact_id=args.artifact_id,
                    environment_id='diagnostic-desktop',
                    variant_id='diagnostic-native-input',
                )
                mailbox = Mailbox(execution, args.input_vm_id)
                mailbox.create()
                binding['native_input'] = mailbox.native_input()
            first = (observe_startup(binding, retained, "continued-startup",
                {"execution_nonce": args.execution_nonce, "existing_profile_preserved": True})
                if args.continue_installed else prepare_first_launch(binding, retained))
        status = first['status'] if first else transaction['status']
        cases = []
        if first is not None and first['status'] == 'passed':
            from ..campaign.execution import CaseTimeBudgetExceeded, retain_case_timeout, retain_preserving_partial
            binding['first_launch_transaction'] = first
            for capability, case in [('vault', 'wrong-launcher-and-memory'), ('session', 'inhibitor-lifetime'),
                                     ('conversation', 'provider-onboarding'), ('files', 'edit-search-review')]:
                try:
                    observed = execute_case(binding, capability, case, retained)
                except CaseTimeBudgetExceeded as error:
                    observed = retain_case_timeout(binding, capability, case, retained, error)
                except (OSError, ValueError, TypeError) as error:
                    outcome = 'unverified' if isinstance(error, CaseUnavailable) else 'failed'
                    observed = retain_preserving_partial(binding, capability, case, retained, outcome,
                        {'reason': str(error), **getattr(error, 'observations', {})}, getattr(error, 'streams', None))
                cases.append({'capability': capability, **observed})
            if any(case['status'] == 'failed' for case in cases):
                status = 'failed'
            elif any(case['status'] != 'passed' for case in cases):
                status = 'unverified'
        document = {'format_version': 1, 'scope': ('partial-native-onboarding-continuation' if args.continue_installed
                                                   else 'partial-native-first-launch-diagnostic'),
                    'source_commit': source, 'source_tree': tree, 'driver_tree': driver_tree,
                    'candidate_provenance': provenance, 'status': status, 'installation': transaction,
                    'first_launch': None if args.continue_installed else first,
                    'continued_startup': first if args.continue_installed else None, 'cases': cases, 'complete_candidate': False, 'application_qualified': False,
                    'qualification_authority': False, 'publication_authority': False}
        (args.output / 'diagnostic.json').write_text(json.dumps(document, indent=2, sort_keys=True) + '\n')
        return evidence.CASE_EXIT_CODES[status]
    except (OSError, ValueError, TypeError, KeyError) as error:
        parser.exit(2, 'Native startup diagnostic refused: ' + str(error) + '\n')

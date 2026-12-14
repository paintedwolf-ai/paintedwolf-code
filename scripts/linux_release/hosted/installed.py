"""Stage and retain real native installed interactions on a disposable hosted desktop."""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import pwd
import secrets
import shutil
import stat
import subprocess

from .. import installed_evidence as evidence
from . import update_source
from .desktop import USER, fresh, validate_host
from .plan import controller, read as selection
from ..campaign.artifact_bundle import Limits, retain_tree
from ..campaign.guests import verify_execution_receipt
from ..campaign.capacity import limits
from ..campaign.environment import release
from ..installed_evidence import artifacts, retained_file
from ..campaign.execution import read
from ..installed_results import admit
from ..campaign.runtime import file_identity, stable
from ..campaign.variants import requirements
from ..support_matrix import CATALOG, expand

ROOT = Path('/var/lib/paintedwolf-installed-rehearsal')
INSTALL = Path('/opt/painted-wolf-code')
LEAF_METADATA_FILES = frozenset({'binding.json', 'environment.json', 'environment-facts.json',
                                 'driver-registry.json', 'variant.json'})
LEAF_COMPLETE_FILES = LEAF_METADATA_FILES | {'campaign.json', 'execution.json'}


def command(arguments: list[str], timeout=1200) -> str:
    result = subprocess.run(arguments, stdin=subprocess.DEVNULL, capture_output=True, timeout=timeout,
                            env={'PATH': '/usr/sbin:/usr/bin:/sbin:/bin', 'DEBIAN_FRONTEND': 'noninteractive', 'LC_ALL': 'C.UTF-8'})
    if result.returncode or len(result.stdout) + len(result.stderr) > 16 << 20:
        raise ValueError('fixed hosted installation operation failed: ' + arguments[0])
    return result.stdout.decode('utf-8', 'strict').strip()


def context(selected: dict, checkout: Path, facts: dict):
    import platform
    validate_host(os.environ, os.getuid(), platform.machine(), release())
    controller(checkout, selected)
    account = pwd.getpwnam(USER)
    if (facts.get('controller_commit') != selected['controller_commit'] or facts.get('workflow_commit') != os.environ['GITHUB_SHA']
            or facts.get('github_run_id') != os.environ['GITHUB_RUN_ID'] or facts.get('user') != USER
            or facts.get('uid') != account.pw_uid or facts.get('display_protocol') != 'x11'
            or facts.get('application_qualified') is not False or facts.get('physical_gpu_qualified') is not False
            or facts.get('architecture') != {'amd64': 'x86_64', 'arm64': 'aarch64'}[selected['architecture']]):
        raise ValueError('hosted runtime differs from its separately observed native desktop')
    return account


def candidate_package(selected: dict, candidate: Path):
    final, producer = read(candidate / 'final-artifacts.json'), read(candidate / 'candidate-selection.json')
    if (producer.get('qualification_authority') is not False or producer.get('publication_authority') is not False
            or producer.get('partial') is not selected['partial']
            or producer.get('source', {}).get('source_commit') != selected['source_commit']
            or producer.get('source', {}).get('source_tree') != selected['source_tree']):
        raise ValueError('hosted package inputs differ from the selected nonpublishing candidate')
    provenance = producer.get('provenance', {})
    if (provenance.get('run_id') != selected['candidate_run_id'] or provenance.get('artifact_id') != selected['candidate_artifact_id']
            or provenance.get('controller_commit') != selected['candidate_controller_commit']):
        raise ValueError('hosted packages differ from the independently selected candidate producer')
    chosen = [item for item in artifacts(final, selected['source_commit']).values()
              if item['installation'] == 'deb' and item['architecture'] == selected['architecture']]
    if len(chosen) != 1:
        raise ValueError('hosted Ubuntu rehearsal requires exactly one selected native Debian package')
    artifact = chosen[0]
    source = candidate / 'packages' / artifact['id']
    actual = file_identity(source)
    if source.is_symlink() or actual['sha256'] != artifact['identity']['sha256']:
        raise ValueError('hosted Debian package differs from the selected candidate bytes')
    return final, producer, artifact, source, actual


def prepare(selected: dict, checkout: Path, candidate: Path, facts: dict) -> dict:
    if selected.get('partial') is not False:
        raise ValueError('complete hosted preparation requires its independently selected complete candidate')
    account = context(selected, checkout, facts)
    if ROOT.exists() or ROOT.is_symlink() or INSTALL.exists() or INSTALL.is_symlink():
        raise ValueError('hosted installation must preserve any existing runtime or campaign')
    final, producer, artifact, source, actual = candidate_package(selected, candidate)
    marker = Path('/etc/paintedwolf-qualification.json')
    info = marker.lstat()
    expected_marker = {'format_version': 1, 'desktop': 'gnome', 'package': str(INSTALL)}
    if (not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or info.st_mode & 0o022 or read(marker) != expected_marker or type(read(marker).get('format_version')) is not int):
        raise ValueError('hosted desktop ownership marker changed before package installation')
    ROOT.mkdir(mode=0o755)
    packages = ROOT / 'packages'
    packages.mkdir(mode=0o755)
    target = packages / artifact['id']
    shutil.copyfile(source, target)
    target.chmod(0o444)
    copied = file_identity(target)
    if copied['sha256'] != actual['sha256'] or copied['bytes'] != actual['bytes']:
        raise ValueError('hosted Debian package changed while entering administrator custody')
    if (command(['/usr/bin/dpkg-deb', '--field', str(target), 'Package']) != 'painted-wolf-code'
            or command(['/usr/bin/dpkg-deb', '--field', str(target), 'Architecture']) != selected['architecture']):
        raise ValueError('hosted package native metadata differs from its selected package and CPU')
    catalog = read(CATALOG)
    environment = 'ubuntu-floor-gnome-x11'
    variants = [item for item in requirements(catalog, environment, 'windowing')
                if item['release']['version_id'] == '24.04' and item['scales_percent'] == [100]]
    if len(variants) != 1:
        raise ValueError('hosted Ubuntu baseline differs from the independently declared support catalog')
    nonce = secrets.token_hex(16)
    request = evidence.ExecutionBinding(
        format_version=1,
        execution_nonce=nonce,
        source_commit=selected['source_commit'],
        driver_tree=selected['controller_tree'],
        artifact_id=artifact['id'],
        environment_id=environment,
        variant_id=variants[0]['id'],
    )
    inputs = {'native_packages': {'format_version': 1, 'current_package': str(target),
                                 'installation': {'operation': 'fresh-install', 'expected_absent': True}}}
    output = Path(account.pw_dir) / 'installed-observations'
    if output.exists() or output.is_symlink():
        raise ValueError('hosted graphical account already owns an installed observation campaign')
    bootstrap = Path(account.pw_dir) / 'native-bootstrap'
    if bootstrap.exists() or bootstrap.is_symlink():
        raise ValueError('hosted graphical account already owns a bootstrap transaction')
    contract = {**request, 'snapshot': None, 'output': str(output), 'user': USER,
                'bootstrap_output': str(bootstrap), 'bootstrap_frozen': False,
                'controller_commit': selected['controller_commit'], 'candidate_selection': producer}
    update_source.prepare(ROOT, target, selected['architecture'], command)
    for name, value in [('final-artifacts.json', final), ('case-inputs.json', inputs),
                        ('execution-request.json', request), ('contract.json', contract)]:
        fresh(ROOT / name, json.dumps(value, sort_keys=True, indent=2) + '\n', 0o444)
    return contract


def freeze(selected: dict, checkout: Path, facts: dict) -> dict:
    """Freeze preparation observations before the qualifying fresh-install leaf."""
    from ..installed_cases.native_bootstrap import verify
    if selected.get('partial') is not False:
        raise ValueError('complete hosted snapshot freeze refuses partial diagnostic packages')
    account = context(selected, checkout, facts)
    contract_path = ROOT / 'contract.json'
    original_identity = (stable(contract_path.lstat()), file_identity(contract_path))
    original_bytes = contract_path.read_bytes()
    contract = read(contract_path)
    if (contract['controller_commit'] != selected['controller_commit'] or contract['bootstrap_frozen'] is not False
            or contract['snapshot'] is not None or Path(contract['bootstrap_output']) != Path(account.pw_dir) / 'native-bootstrap'):
        raise ValueError('hosted bootstrap differs from its pending preparation contract')
    original = Path(contract['bootstrap_output'])
    info = original.lstat()
    if (original.resolve() != original or not stat.S_ISDIR(info.st_mode)
            or info.st_uid != account.pw_uid or stat.S_IMODE(info.st_mode) != 0o700):
        raise ValueError('hosted bootstrap is not the fresh graphical user transaction')
    request, final = read(ROOT / 'execution-request.json'), read(ROOT / 'final-artifacts.json')
    from ..installed_input.protocol import binding as execution_binding
    execution_binding(request)
    if (request['source_commit'] != selected['source_commit'] or request['driver_tree'] != selected['controller_tree']
            or any(request[key] != contract[key] for key in request)):
        raise ValueError('hosted bootstrap request differs from its selected preleaf execution')
    from .bootstrap import verify as verify_supervision
    verify_supervision(ROOT, selected, account, request)
    artifact = artifacts(final, selected['source_commit'])[contract['artifact_id']]
    retained = ROOT / 'bootstrap'
    retain_tree(original, retained, root_files={'bootstrap.json'}, root_dirs={'evidence'},
                limits=Limits(max_files=64, max_bytes=64 << 20, max_file=32 << 20))
    observed = verify(retained, request, artifact)
    contract.update(snapshot=observed['snapshot'], bootstrap_frozen=True)
    replacement = ROOT / 'frozen-contract.json'
    fresh(replacement, json.dumps(contract, sort_keys=True, indent=2) + '\n', 0o444)
    if ((stable(contract_path.lstat()), file_identity(contract_path)) != original_identity or contract_path.read_bytes() != original_bytes):
        raise ValueError('hosted bootstrap contract changed before snapshot freeze')
    os.replace(replacement, ROOT / 'contract.json')
    return contract


def _interrupted_binding_matches(leaf: Path, contract: dict, source_commit: str, artifact: dict) -> bool:
    binding_path = leaf / 'binding.json'
    if not binding_path.is_file():
        return False
    try:
        binding = read(binding_path)
    except (OSError, ValueError):
        return False
    if not isinstance(binding, dict):
        return False
    bound_artifact = binding.get('artifact')
    expected_nonce = contract.get('execution_nonce')
    return (binding.get('source_commit') == source_commit
            and isinstance(expected_nonce, str) and bool(expected_nonce)
            and binding.get('execution_nonce') == expected_nonce
            and isinstance(bound_artifact, dict)
            and bound_artifact.get('id') == artifact['id']
            and bound_artifact.get('identity') == artifact['identity'])


def _preserved_case_status(evidence_dir: Path, source_commit: str, artifact: dict,
                           capability: str, case: str, *, binding_valid: bool) -> str:
    if ((evidence_dir / capability / f'{case}-product-failure' / 'execution.json').is_file()
            or (evidence_dir / capability / case / 'driver-failure.json').is_file()):
        return 'failed'
    receipt = evidence_dir / capability / case / 'execution.json'
    if not receipt.is_file():
        return 'unverified'
    try:
        document = read(receipt)
    except (OSError, ValueError):
        return 'unverified'
    case_artifact = document.get('artifact') if isinstance(document, dict) else None
    if (isinstance(document, dict) and document.get('format_version') == 1
            and document.get('source_commit') == source_commit
            and isinstance(case_artifact, dict)
            and case_artifact.get('id') == artifact['id']
            and case_artifact.get('identity') == artifact['identity']
            and document.get('capability') == capability and document.get('case') == case
            and document.get('status') in {'passed', 'failed', 'unverified'}):
        if document['status'] == 'passed' and not binding_valid:
            return 'unverified'
        return document['status']
    return 'unverified'


def _campaign_interrupted(campaign: dict, evidence_dir: Path) -> bool:
    for row in campaign.get('results', []):
        if not isinstance(row, dict):
            continue
        for case in row.get('cases', []):
            if not isinstance(case, dict):
                continue
            for record in case.get('evidence', []):
                try:
                    retained_file(record, evidence_dir)
                    candidate = (evidence_dir / record['path']).resolve(strict=True)
                    document = read(candidate)
                except (OSError, ValueError):
                    continue
                reason = document.get('reason') if isinstance(document, dict) else None
                observations = document.get('observations') if isinstance(document, dict) else None
                if reason is None and isinstance(observations, dict):
                    reason = observations.get('reason')
                if reason in {'campaign-interrupted', 'campaign-interrupted-before-case'}:
                    return True
    return False


def _interrupted_admission(catalog: dict, final: dict, contract: dict, source_commit: str,
                           leaf: Path) -> tuple[dict, dict[str, int]]:
    evidence_dir = leaf / 'evidence'
    artifact = artifacts(final, source_commit)[contract['artifact_id']]
    binding_valid = _interrupted_binding_matches(leaf, contract, source_commit, artifact)
    environment_id = contract['environment_id']
    variant_id = contract['variant_id']
    rows = [row for row in expand(catalog) if row['environment'] == environment_id
            and row['installation'] == artifact['installation'] and row['architecture'] == artifact['architecture']]
    rows = [row for row in rows if variant_id in {item['id'] for item in requirements(catalog, environment_id, row['capability'])}]
    counts = {'passed': 0, 'failed': 0, 'unverified': 0}
    admitted_rows = []
    for row in rows:
        case_outcomes = {}
        errors = ['campaign interrupted before final campaign assembly']
        if not binding_valid:
            errors.append('interrupted leaf binding could not be verified against the fresh execution request')
        for case in row['cases']:
            status = _preserved_case_status(evidence_dir, source_commit, artifact, row['capability'], case,
                                            binding_valid=binding_valid)
            counts[status] += 1
            case_outcomes[case] = status
            if status != 'passed':
                errors.append(f'case {case}: {status}')
        row_status = 'failed' if 'failed' in case_outcomes.values() else 'unverified'
        admitted_rows.append({**row, 'status': row_status, 'cases': case_outcomes, 'errors': errors})
    admission_errors = ['campaign interrupted before final campaign assembly']
    if not binding_valid:
        admission_errors.append('interrupted leaf binding could not be verified against the fresh execution request')
    admission = {'format_version': 1, 'source_commit': source_commit, 'accepted': False, 'interrupted': True,
                 'errors': admission_errors, 'rows': admitted_rows}
    return admission, counts


def retain(selected: dict, checkout: Path, facts: dict, output: Path) -> dict:
    if selected.get('partial') is not False:
        raise ValueError('complete hosted campaign retention refuses partial diagnostic packages')
    account = context(selected, checkout, facts)
    contract, final = read(ROOT / 'contract.json'), read(ROOT / 'final-artifacts.json')
    if (contract['controller_commit'] != selected['controller_commit'] or contract['source_commit'] != selected['source_commit']
            or Path(contract['output']) != Path(account.pw_dir) / 'installed-observations'
            or contract.get('bootstrap_frozen') is not True):
        raise ValueError('hosted execution contract differs from the selected controller and account')
    if output.exists() or output.is_symlink() or output.resolve().is_relative_to(checkout.resolve()):
        raise ValueError('hosted evidence requires a fresh independent retention path')
    catalog = read(CATALOG)
    bound = limits(catalog, final)
    capacity = Limits(**{key: bound[key] for key in ('max_files', 'max_bytes', 'max_file')})
    output.mkdir(mode=0o755)
    # Keep unrelated/private bootstrap material restricted under ROOT; retain only scrubbed case evidence in output.
    target = output / 'target'
    target.mkdir(mode=0o755)
    leaf = target / 'leaf'
    retain_tree(Path(contract['output']), leaf, root_files=set(),
                optional_root_files=LEAF_COMPLETE_FILES, root_dirs={'evidence'}, limits=capacity)
    shutil.copyfile(ROOT / 'execution-request.json', target / 'execution-request.json')
    campaign_path = leaf / 'campaign.json'
    execution_path = leaf / 'execution.json'
    if campaign_path.is_file() and execution_path.is_file():
        missing = sorted(name for name in LEAF_COMPLETE_FILES if not (leaf / name).is_file())
        if missing:
            raise ValueError('complete hosted leaf is missing required metadata: ' + ', '.join(missing))
        verify_execution_receipt(target, contract, selected['source_commit'], selected['controller_tree'])
        campaign = read(campaign_path)
        admission = admit(catalog, campaign, final, selected['source_commit'], leaf / 'evidence')
        counts = {status: sum(case['status'] == status for row in campaign['results'] for case in row['cases'])
                  for status in ('passed', 'failed', 'unverified')}
        interrupted = _campaign_interrupted(campaign, leaf / 'evidence')
        complete = not interrupted
    else:
        admission, counts = _interrupted_admission(catalog, final, contract, selected['source_commit'], leaf)
        interrupted = True
        complete = False
    report = {'format_version': 1, 'selection': selected, 'desktop': facts, 'case_counts': counts,
              'complete': complete, 'interrupted': interrupted,
              'complete_matrix_accepted': False if interrupted else admission['accepted'],
              'application_qualified': False, 'physical_gpu_qualified': False,
              'publication_authority': False, 'qualification_authority': False}
    for name, value in [('rehearsal.json', report), ('admission.json', admission), ('final-artifacts.json', final)]:
        fresh(output / name, json.dumps(value, sort_keys=True, indent=2) + '\n', 0o444)
    # Actions uploader runs as the original runner account; it receives read-only scrubbed observations.
    for path in output.rglob('*'):
        path.chmod(0o755 if path.is_dir() else 0o444)
    return report


def main(arguments=None) -> int:
    if arguments and arguments[0] == 'desktop':
        from .desktop import main as prepare_desktop
        return prepare_desktop(arguments[1:])
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('mode', choices=('prepare', 'bootstrap', 'freeze', 'retain', 'prepare-diagnostic', 'retain-diagnostic'))
    parser.add_argument('--selection', type=Path, required=True)
    parser.add_argument('--checkout', type=Path, required=True)
    parser.add_argument('--facts', type=Path, required=True)
    parser.add_argument('--candidate', type=Path)
    parser.add_argument('--output', type=Path)
    args = parser.parse_args(arguments)
    try:
        selected, facts = selection(args.selection), read(args.facts)
        if args.mode in {'prepare-diagnostic', 'retain-diagnostic'}:
            from .diagnostic import prepare as diagnostic_prepare, retain as diagnostic_retain
            if args.mode == 'prepare-diagnostic' and args.candidate is not None:
                diagnostic_prepare(selected, args.checkout, args.candidate, facts)
            elif args.mode == 'retain-diagnostic' and args.output is not None:
                status = diagnostic_retain(selected, args.checkout, facts, args.output)['status']
                if status != 'passed':
                    print(f'Hosted installed diagnostic retained with status {status}')
                    return 2
            else:
                raise ValueError('diagnostic mode requires its explicit input or output path')
        elif args.mode == 'prepare' and args.candidate is not None:
            prepare(selected, args.checkout, args.candidate, facts)
        elif args.mode == 'bootstrap':
            if selected.get('partial') is not False:
                raise ValueError('complete bootstrap refuses partial diagnostic packages')
            from .bootstrap import supervise
            supervise(ROOT, selected, context(selected, args.checkout, facts))
        elif args.mode == 'freeze':
            freeze(selected, args.checkout, facts)
        elif args.mode == 'retain' and args.output is not None:
            report = retain(selected, args.checkout, facts, args.output)
            if not report['complete_matrix_accepted']:
                print('Hosted installed campaign retained but not accepted: ' + json.dumps(report['case_counts'], sort_keys=True))
                return 2
        else:
            raise ValueError('hosted runtime mode requires its explicit input or output path')
    except (OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError) as error:
        parser.exit(1, 'Hosted installed rehearsal refused: ' + str(error) + '\n')
    return 0

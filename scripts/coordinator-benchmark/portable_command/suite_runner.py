"""Full Q01-Q22 Portable Command suite runner."""
import json
import pathlib
import smoke
from portable_command.contracts import ROOT, load_suite
from portable_command.harness import (
    SSECollector,
    run_case,
    session_posture,
)
from portable_command.observe import source_identity
from portable_command.reporting import (
    aggregate_qualification,
    archive_case_evidence,
    build_discrepancy_breakdown,
    classify_case_disposition,
)
from progress import save


def _case_metadata(case):
    profile = case['profile']
    posture = session_posture(profile)
    return {
        'case_id': case['id'],
        'qualification_cases': list(case['qualification_cases']),
        'profile_binding': {'requested': profile, 'posture': posture, 'exact_match': profile == 'implement'},
        'setup_summary': {
            'files': len(case['setup'].get('files', {})),
            'drafts': sorted(case['setup'].get('drafts', {}).keys()),
            'generators': len(case['setup'].get('generators', [])),
            'host_facts': sorted(case['setup'].get('host_facts', {}).keys()),
            'turns': len(case['turns']),
        },
    }


def run_suite(
    out_dir,
    *,
    case_ids=None,
    export_dir=None,
    engine_bin=None,
    engine_manifest=None,
    app_factory=smoke.Application,
    sse_factory=SSECollector,
    case_runner=run_case,
):
    """Run all 40 Q01-Q22 cases (or a subset), archive durable raw evidence, and emit suite-report.json."""
    out_dir = pathlib.Path(out_dir).resolve()
    out_dir.mkdir(parents=True, exist_ok=True)
    durable_root = (pathlib.Path(export_dir).resolve() if export_dir is not None else out_dir / 'bundles')
    durable_root.mkdir(parents=True, exist_ok=True)
    suite = load_suite()
    by_id = {c['id']: c for c in suite['cases']}
    if case_ids:
        unknown = [cid for cid in case_ids if cid not in by_id]
        if unknown:
            raise ValueError('unknown portable-command case(s): ' + ', '.join(unknown))
        if len(set(case_ids)) != len(case_ids):
            dupes = sorted({cid for cid in case_ids if list(case_ids).count(cid) > 1})
            raise ValueError('duplicate portable-command case(s): ' + ', '.join(dupes))
        selected = [by_id[cid] for cid in case_ids]
    else:
        selected = list(suite['cases'])

    identity = source_identity(ROOT, engine_bin=engine_bin, engine_manifest=engine_manifest)
    engine_prov = identity.get('engine_provenance')
    records = []
    for case in selected:
        cid = case['id']
        meta = _case_metadata(case)
        case_out = out_dir / 'cases' / cid
        case_export = (pathlib.Path(export_dir).resolve() / cid) if export_dir is not None else None
        run_kwargs = {'export_dir': case_export, 'app_factory': app_factory, 'sse_factory': sse_factory}
        if engine_bin is not None:
            run_kwargs['engine_bin'] = engine_bin
        if engine_manifest is not None:
            run_kwargs['engine_manifest'] = engine_manifest
        try:
            res = case_runner(case, case_out, **run_kwargs)
            grade = res['grade']
            audit = res.get('audit') or {}
            gaps = list(audit.get('observation_gaps', []))
            surface = audit.get('session_surface') or {}
            pb = dict(meta['profile_binding'], effective_posture=surface.get('effective_posture', ''), offered_tools=surface.get('offered_tools', []))
            rec = {
                **meta, 'profile_binding': pb, 'attempt': 'measured', 'session_id': res.get('session_id'),
                'qualification': grade['qualification'], 'passed': grade['passed'],
                'dimensions': grade['dimensions'], 'observation_gaps': gaps, 'error': None,
            }
        except Exception as exc:
            rec = {
                **meta, 'attempt': 'unmeasured', 'session_id': None, 'qualification': 'unqualified',
                'passed': False, 'dimensions': {}, 'observation_gaps': ['execution_error'], 'error': str(exc),
            }
        rec.update(classify_case_disposition(rec, engine_provenance=engine_prov))
        rec['evidence'] = archive_case_evidence(case_out, durable_root, case_id=cid, session_id=rec['session_id'])
        records.append(rec)

    per_q, passed_selected, passed_full = aggregate_qualification(suite['cases'], records)
    breakdown = build_discrepancy_breakdown(records)
    summary = {
        'selection_mode': 'full' if {r['case_id'] for r in records} == set(by_id) else 'partial',
        'planned_total': len(suite['cases']),
        'total': len(records),
        'measured': sum(1 for r in records if r['attempt'] == 'measured'),
        'unmeasured': sum(1 for r in records if r['attempt'] == 'unmeasured'),
        'qualified': sum(1 for r in records if r['disposition'] == 'qualified'),
        'unqualified': sum(1 for r in records if r['disposition'] == 'unqualified'),
        'qualified_passed': sum(1 for r in records if r['qualified_pass']),
        'diagnostic_passed': sum(1 for r in records if r['passed']),
        'passed': sum(1 for r in records if r['qualified_pass']),
        'failed': sum(1 for r in records if not r['qualified_pass']),
        'cases_with_observation_gaps': sum(1 for r in records if r['observation_gaps']),
        'qualification_cases_covered': sorted({q for r in records for q in r['qualification_cases']}),
        'qualification_cases_passed_selected': passed_selected,
        'qualification_cases_passed_full': passed_full,
        'qualification_cases_passed': passed_full,
    }
    report = {
        'version': 1, 'identity': identity, 'durable_bundle_root': str(durable_root),
        'summary': summary, 'qualification_by_id': per_q,
        'discrepancy_breakdown': breakdown, 'cases': records,
    }
    save(out_dir / 'suite-report.json', report)
    return report

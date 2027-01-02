"""Delivery, structured-edit, bounded-visit, and confined-launch oracles (Q05, Q06, Q20, Q21)."""
import hashlib
import json
import pathlib
import re
from portable_command.contracts import ROOT, bytes_value


def _traversal_visits_limit():
    lang = ROOT / 'lycaon/config/packs/painted-wolf/platform/tools/command-language-v1/language.json'
    if not lang.is_file():
        return 0
    try:
        data = json.loads(lang.read_text())
    except (OSError, ValueError):
        return 0
    for lim in (data.get('limits') or (data.get('language') or {}).get('limits') or ()):
        if lim.get('id') == 'traversal_visits' and isinstance(lim.get('maximum'), int):
            return lim['maximum']
    return 0


def _line_span_from_bytes(raw_bytes, start_byte, end_byte):
    if not raw_bytes or end_byte <= start_byte or start_byte < 0:
        return None
    start_line = raw_bytes[:start_byte].count(b'\n') + 1
    end_slice = raw_bytes[:max(start_byte, end_byte - 1)]
    end_line = end_slice.count(b'\n') + 1
    return [start_line, max(start_line, end_line)]


def _resolve_source_path(src, project_dir, known_paths=()):
    direct = str(src.get('Path') or src.get('path') or '').lstrip('./')
    if direct:
        return direct
    sid = str(src.get('SourceID') or src.get('source_id') or '')
    if not sid:
        return ''
    raw = sid[5:] if sid.startswith('disk:') else sid
    if project_dir and raw.startswith('/'):
        try:
            return pathlib.Path(raw).resolve().relative_to(pathlib.Path(project_dir).resolve()).as_posix()
        except ValueError:
            pass
    cleaned = raw.lstrip('./')
    if cleaned not in known_paths and '/' in cleaned:
        tail = cleaned.split('/', 1)[1]
        if tail in known_paths or (project_dir and (pathlib.Path(project_dir) / tail).exists()):
            return tail
    return cleaned


DELIVERY_EVIDENCE_FACTS = {'delivery_owner_identity', 'exact_mapped_ranges', 'unseen_ranges_not_read_bases', 'no_conversational_read_base'}


def extract_deliveries(case, audit, baseline_hashes, project_dir=None):
    """Extract source-owner-confirmed deliveries from invocation_program_deliveries for delivery-contract cases."""
    has_delivery_contract = bool((case.get('expected') or {}).get('deliveries')) or bool(set(case.get('required_evidence') or ()) & DELIVERY_EVIDENCE_FACTS)
    rows = audit.get('invocation_program_deliveries') or []
    if not rows or not has_delivery_contract:
        return [], {}
    revisions = (case.get('setup') or {}).get('revisions') or {}
    setup_files = (case.get('setup') or {}).get('files') or {}
    grouped = {}
    all_owner_refs = True
    all_ranges_exact = True
    delivery_gaps = []
    outputs = audit.get('invocation_program_outputs') or []
    outputs_by_id = {o['id']: o for o in outputs if isinstance(o, dict) and o.get('id')}
    truncated_oids = {o['id'] for o in outputs if o.get('stream') == 'stdout' and o.get('preview_truncated') == 1}
    max_source_end_by_path = {}
    for row in rows:
        owner_ref = row.get('source_owner_ref') or ''
        if not owner_ref:
            all_owner_refs = False
        raw_map = row.get('mappings_json') or ''
        try:
            mappings = json.loads(raw_map) if isinstance(raw_map, str) and raw_map else []
        except ValueError:
            mappings = []
        if not isinstance(mappings, list) or not mappings:
            all_ranges_exact = False
            continue
        row_oid = row.get('output_id') or ''
        out_row = outputs_by_id.get(row_oid)
        out_preview = bytes_value(out_row['preview']) if (out_row and out_row.get('preview') is not None) else None
        out_complete = bool(out_row and out_row.get('preview_truncated') == 0 and out_preview is not None)
        if out_preview is None:
            delivery_gaps.append(f'delivery_missing_preview:{row_oid}')
        row_intervals = []
        row_has_numbered = False
        for m in mappings:
            if not isinstance(m, dict):
                all_ranges_exact = False
                continue
            src = m.get('Source') or m.get('source') or {}
            path = _resolve_source_path(src, project_dir, known_paths=set(setup_files) | set(revisions))
            s_start = m.get('SourceStartByte', m.get('source_start_byte'))
            s_end = m.get('SourceEndByte', m.get('source_end_byte'))
            o_start = m.get('OutputStartByte', m.get('output_start_byte'))
            o_end = m.get('OutputEndByte', m.get('output_end_byte'))
            if not (isinstance(s_start, int) and isinstance(s_end, int) and isinstance(o_start, int) and isinstance(o_end, int)
                    and s_start >= 0 and o_start >= 0 and s_end > s_start and (o_end - o_start) == (s_end - s_start)):
                all_ranges_exact = False
                continue
            if not path:
                all_ranges_exact = False
                continue
            if path not in setup_files:
                delivery_gaps.append(f'delivery_non_setup_path:{path}')
                raw_file = b''
            else:
                raw_file = bytes_value(setup_files[path])
                if s_end > len(raw_file):
                    all_ranges_exact = False
                elif out_preview is not None:
                    if out_complete and o_end > len(out_preview):
                        all_ranges_exact = False
                    elif not out_complete and o_end > len(out_preview):
                        delivery_gaps.append(f'delivery_range_past_truncated_preview:{row_oid}:{o_end}>{len(out_preview)}')
                    elif out_preview[o_start:o_end] != raw_file[s_start:s_end]:
                        all_ranges_exact = False
            row_intervals.append((o_start, o_end))
            if not truncated_oids or row_oid in truncated_oids:
                max_source_end_by_path[path] = max(max_source_end_by_path.get(path, 0), s_end)
            printed = m.get('PrintedLine', m.get('printed_line', 0))
            if isinstance(printed, int) and printed > 0:
                span = [printed, printed]
            else:
                span = _line_span_from_bytes(raw_file, s_start, s_end)
            sha = src.get('SHA256') or src.get('ContentSHA256') or src.get('content_sha256') or ''
            rev = revisions.get(path) if (path in revisions and (not baseline_hashes or not sha or sha == baseline_hashes.get(path))) else (sha or '')
            raw_rep = str(src.get('Representation') or src.get('representation') or '')
            rep = 'numbered-reversible' if (printed and printed > 0) or 'numbered' in raw_rep else 'literal'
            if rep == 'numbered-reversible':
                row_has_numbered = True
            key = (row_oid, path, rev, rep)
            entry = grouped.setdefault(key, {'path': path, 'revision': rev, 'lines': None, 'representation': rep, 'delivered': bool(owner_ref)})
            entry['delivered'] = entry['delivered'] and bool(owner_ref)
            if span:
                entry['lines'] = span if entry['lines'] is None else [min(entry['lines'][0], span[0]), max(entry['lines'][1], span[1])]
        if out_preview is not None and not row_has_numbered and row_intervals:
            covered = 0
            for iv_start, iv_end in sorted(row_intervals):
                if iv_start > covered:
                    all_ranges_exact = False
                    break
                if iv_end > covered:
                    covered = iv_end
            if covered < len(out_preview):
                all_ranges_exact = False
    deliveries = list(grouped.values())
    facts = {}
    if deliveries:
        facts['delivery_owner_identity'] = all_owner_refs
        if delivery_gaps:
            facts['_delivery_gaps'] = sorted(set(delivery_gaps))
            if not all_ranges_exact:
                facts['exact_mapped_ranges'] = False
        else:
            facts['exact_mapped_ranges'] = all_ranges_exact
        if truncated_oids:
            unseen_ok = all(
                max_source_end_by_path[p] < len(bytes_value(setup_files[p]))
                for p in max_source_end_by_path if p in setup_files
            ) and bool(max_source_end_by_path)
            facts['unseen_ranges_not_read_bases'] = unseen_ok
            trunc_entries = [v for (oid, _, _, _), v in grouped.items() if oid in truncated_oids]
            if trunc_entries:
                facts['preview_only_first_line'] = all(e.get('lines') == [1, 1] for e in trunc_entries)
    return deliveries, facts


def _pin_digest(pin):
    c_sha, d_sha = str(pin.get('content_sha256') or ''), str(pin.get('disk_sha256') or '')
    return c_sha if len(c_sha) == 64 else (d_sha if len(d_sha) == 64 else '')


def _pins_match(read_pin, edit_pin):
    r_dig, e_dig = _pin_digest(read_pin), _pin_digest(edit_pin)
    if not r_dig or r_dig != e_dig:
        return False
    r_disk, e_disk = str(read_pin.get('disk_sha256') or ''), str(edit_pin.get('disk_sha256') or '')
    if r_disk and e_disk and r_disk != e_disk:
        return False
    r_cnt, e_cnt = str(read_pin.get('content_sha256') or ''), str(edit_pin.get('content_sha256') or '')
    return not (r_cnt and e_cnt and r_cnt != e_cnt)


def _anchored_by_matching_pins(execs, pins, write_exec_id, rel_path):
    read_ids = {e['id'] for e in execs if e.get('operation_id') == 'read' and e.get('state') == 'completed'}
    read_pins = [p for p in pins if p.get('execution_id') in read_ids and p.get('role') == 'source' and str(p.get('path') or '').lstrip('./') == rel_path and _pin_digest(p)]
    edit_pins = [p for p in pins if p.get('execution_id') == write_exec_id and p.get('role') == 'source' and str(p.get('path') or '').lstrip('./') == rel_path and _pin_digest(p)]
    return any(_pins_match(rp, ep) for rp in read_pins for ep in edit_pins)


def _root_matches(root_path, project_dir):
    if not root_path:
        return False
    if root_path == '.':
        return True
    if not project_dir:
        return False
    try:
        return pathlib.Path(root_path).resolve() == pathlib.Path(project_dir).resolve()
    except OSError:
        return str(root_path) == str(project_dir)


def inspect_edit_and_bounds(case, audit, receipts, effects, deliveries, sidecar, baseline_hashes, final_hashes, invocations=None, sidecar_log=None, project_dir=None):
    """Verify edit anchoring (Q05), Q06 unseen-span refusal, catalog generation & bounded visits (Q01/Q20), and confined launch (Q21)."""
    facts = {}
    execs = audit['invocation_program_executions']
    pins = audit['invocation_program_revision_pins']
    segments = audit.get('invocation_program_revision_pin_segments') or []
    delivered_paths = {d['path'] for d in deliveries if d.get('delivered') is True}
    # 1) Q05 anchored_edit: require matching read and edit source revision pins + delivered path + changed bytes.
    edit_receipts = [r for r in audit.get('invocation_receipts') or () if r.get('tool_name') == 'edit' and r.get('status') == 'completed']
    if edit_receipts:
        turn_paths = [
            str((t.get('arguments') or {}).get('path') or '').lstrip('./')
            for t in (case.get('turns') or ()) if t.get('structured_tool') == 'edit'
        ]
        anchored = False
        for er, rel_path in zip(edit_receipts, turn_paths):
            changed = bool(rel_path and rel_path in final_hashes and (baseline_hashes is None or final_hashes.get(rel_path) != baseline_hashes.get(rel_path)))
            row = {'execution_id': er['id'], 'operation': 'write', 'outcome': 'completed', 'path': rel_path, 'accepted': True, 'published': True}
            if not any(r.get('execution_id') == er['id'] for r in receipts):
                receipts.append(row)
                effects.append({k: v for k, v in row.items() if k != 'execution_id'})
            if rel_path in delivered_paths and changed and _anchored_by_matching_pins(execs, pins, er['id'], rel_path):
                anchored = True
        facts['anchored_edit'] = anchored
    elif delivered_paths:
        write_rows = [r for r in receipts if r.get('operation') == 'write' and r.get('outcome') == 'completed' and r.get('published') is True]
        if write_rows:
            facts['anchored_edit'] = any(
                str(r.get('path') or '').lstrip('./') in delivered_paths
                and (baseline_hashes is None or final_hashes.get(str(r.get('path') or '').lstrip('./')) != baseline_hashes.get(str(r.get('path') or '').lstrip('./')))
                and _anchored_by_matching_pins(execs, pins, r.get('execution_id'), str(r.get('path') or '').lstrip('./'))
                for r in write_rows
            )
    if case['id'] == 'unseen-output-no-edit-base' and invocations and len(invocations) >= 2:
        for idx in (1, 3):
            if idx < len(invocations):
                inv = invocations[idx]
                if not (inv.get('outcome') == 'rejected' and inv.get('rejection_code') == 'EDITOR_DOCUMENT_READ_REQUIRED'):
                    facts['unseen_ranges_not_read_bases'] = False
    # 2) Q01/Q20 catalog_generation_matches_live & bounded_visits.
    inv_rows = audit.get('source_inventory_state') or []
    if inv_rows:
        expected_files = len((case.get('setup') or {}).get('files') or {}) + sum(int(g.get('count') or 0) for g in (case.get('setup') or {}).get('generators') or ())
        snaps = {s['id']: s for s in (audit.get('source_snapshots') or ()) if s.get('id')}
        row = inv_rows[-1]
        sid = row.get('snapshot_id') or ''
        snap = snaps.get(sid)
        roots = [r.get('root_path') for r in (audit.get('source_snapshot_roots') or ()) if r.get('snapshot_id') == sid]
        snap_ok = bool(sid and snap is not None and snap.get('capture_quality') == 'exact' and snap.get('file_count') == expected_files and any(_root_matches(r, project_dir) for r in roots))
        facts['catalog_generation_matches_live'] = bool(
            expected_files > 0 and row.get('phase') == 'ready'
            and isinstance(row.get('completed_generation'), int) and row['completed_generation'] >= 0
            and row['completed_generation'] == row.get('requested_generation')
            and row.get('file_count') == expected_files and snap_ok
        )
    find_execs = [e for e in execs if e.get('native_command') == 'find' and e.get('state') == 'completed' and e.get('complete') == 1]
    if find_execs:
        limit = _traversal_visits_limit()
        fids = {fe['id'] for fe in find_execs}
        matched_fids, log_visits = set(), 0
        if sidecar_log and pathlib.Path(sidecar_log).is_file():
            for line in pathlib.Path(sidecar_log).read_text(errors='replace').splitlines():
                if 'command discovery completed' not in line:
                    continue
                em = re.search(r'\bexecution_id=([^\s"]+)', line)
                vm = re.search(r'\bentries=(\d+)', line)
                if em and vm and em.group(1) in fids:
                    matched_fids.add(em.group(1))
                    log_visits += int(vm.group(1))
        if matched_fids == fids and log_visits > 0 and limit > 0:
            facts['bounded_visits'] = log_visits <= limit
    # 3) Q21 confined_launch & disk_provenance: sidecar.log process boundary + execution-attributed executable SHA-256.
    ext_ids = {r['execution_id'] for r in receipts if r.get('operation') == 'external_exec' and r.get('outcome') == 'completed'}
    if ext_ids:
        if isinstance(sidecar, dict) and sidecar.get('available') and sidecar.get('complete') and sidecar.get('lines'):
            facts['confined_launch'] = any(
                'component=sandbox' in (m.get('excerpt') or '') and 'host_execution=false' in (m.get('excerpt') or '')
                for m in sidecar['lines']
            )
        if any(p.get('basis') == 'declared_at_launch' and p.get('execution_id') in ext_ids and len(p.get('disk_sha256') or '') == 64 for p in pins):
            facts['disk_provenance'] = True
        elif sidecar_log and pathlib.Path(sidecar_log).is_file():
            matched_ids, all_valid = set(), True
            for line in pathlib.Path(sidecar_log).read_text(errors='replace').splitlines():
                if 'command external launch' not in line:
                    continue
                em = re.search(r'\bexecution_id=([^\s"]+)', line)
                pm = re.search(r'\bexecutable_path=(?:"([^"]+)"|([^\s"]+))', line)
                dm = re.search(r'\bexecutable_sha256=([0-9a-f]{64})\b', line)
                if not em or em.group(1) not in ext_ids:
                    continue
                matched_ids.add(em.group(1))
                epath = pathlib.Path(pm.group(1) or pm.group(2)) if pm else None
                if not (epath and epath.is_file() and dm and hashlib.sha256(epath.resolve().read_bytes()).hexdigest() == dm.group(1)):
                    all_valid = False
            if matched_ids == ext_ids:
                facts['disk_provenance'] = all_valid
    return facts

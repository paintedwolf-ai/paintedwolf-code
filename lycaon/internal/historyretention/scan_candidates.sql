SELECT scan.id, root.project_id, '' session_id, '' anchor_id, '' sha, scan.completed_at created_at,
 COALESCE(length(scan.result_json),0) + COALESCE(length(scan.ingest_json),0) + COALESCE(length(scan.guidance_json),0) logical_bytes,
 COALESCE(length(scan.result_json),0) + COALESCE(length(scan.ingest_json),0) + COALESCE(length(scan.guidance_json),0) reclaimable_bytes
 FROM code_scans scan JOIN project_roots root ON root.path = scan.canonical_path
 WHERE scan.status IN (
   -- codegen:CodeScanStatus.terminal:start
   'complete', 'failed', 'timed_out', 'canceled', 'superseded'
   -- codegen:CodeScanStatus.terminal:end
 ) AND scan.completed_at IS NOT NULL
 AND NOT EXISTS(SELECT 1 FROM project_roots other WHERE other.path = root.path AND other.project_id != root.project_id)
 AND NOT EXISTS(SELECT 1 FROM history_pruned_bodies p WHERE p.class = 'scan_detail' AND p.owner_id = scan.id)
 AND NOT EXISTS(SELECT 1 FROM scan_series series WHERE series.last_successful_scan_id = scan.id OR series.active_scan_id = scan.id)
 AND NOT EXISTS(SELECT 1 FROM session_scan_bindings b WHERE b.scan_id = scan.id)
 AND NOT EXISTS(SELECT 1 FROM workflow_scan_bindings b WHERE b.scan_id = scan.id)
 AND NOT EXISTS(SELECT 1 FROM assessment_scan_bindings b WHERE b.scan_id = scan.id)
 AND NOT EXISTS(SELECT 1 FROM scan_finding_sets child JOIN scan_finding_sets parent ON child.base_set_id = parent.id WHERE parent.scan_id = scan.id)

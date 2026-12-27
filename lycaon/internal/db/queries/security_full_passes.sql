
-- name: InsertFullPass :exec
INSERT INTO security_full_passes (id, canonical_path, scanners_json, trigger, requested_at)
VALUES (sqlc.arg(id), sqlc.arg(canonical_path), sqlc.arg(scanners_json), sqlc.arg(trigger), sqlc.arg(requested_at));

-- name: GetFullPass :one
SELECT id, canonical_path, scanners_json, trigger, requested_at, started_at, required_roots_json, start_order
FROM security_full_passes
WHERE id = sqlc.arg(id);

-- name: ListFullPassesForPath :many
SELECT id, canonical_path, scanners_json, trigger, requested_at, started_at, required_roots_json, start_order
FROM security_full_passes
WHERE canonical_path = sqlc.arg(canonical_path)
ORDER BY requested_at DESC, rowid DESC
LIMIT sqlc.arg(max_passes);

-- The one definition of which passes a project or folder has, and of their order,
-- newest first. No project selects every pass. A pass recorded without its roots
-- belongs to its folder. A scan id selects through the indexes of that scan alone.
-- name: ListFullPassesInOrder :many
SELECT p.id, p.scanners_json, p.required_roots_json, p.start_order,
       CAST(CASE WHEN p.started_at != '' THEN p.started_at ELSE p.requested_at END AS TEXT) AS effective_at
FROM security_full_passes AS p
WHERE p.id IN (
    SELECT id FROM security_full_passes WHERE CAST(sqlc.arg(scan_id) AS TEXT) = ''
    UNION
    SELECT assessment_id FROM scan_run_facts WHERE scan_id = CAST(sqlc.arg(scan_id) AS TEXT)
    UNION
    SELECT assessment_id FROM assessment_scan_bindings WHERE scan_id = CAST(sqlc.arg(scan_id) AS TEXT)
  )
  AND (sqlc.narg(project_id) IS NULL
    OR (json_valid(p.required_roots_json)
      AND json_type(p.required_roots_json) = 'array'
      AND EXISTS (
        SELECT 1 FROM json_each(p.required_roots_json) AS root
        WHERE CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.project_id') END = sqlc.narg(project_id)
          AND (CAST(sqlc.arg(root_id) AS TEXT) = '' OR CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.root_id') END = CAST(sqlc.arg(root_id) AS TEXT))
          AND (CAST(sqlc.arg(incarnation) AS TEXT) = '' OR CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.incarnation') END = CAST(sqlc.arg(incarnation) AS TEXT))
      ))
    OR p.canonical_path = sqlc.arg(canonical_path) AND p.required_roots_json = '[]')
ORDER BY effective_at DESC, p.start_order DESC, p.id DESC;

-- Scans of one folder, or one scan by id, each with the first of the given passes
-- that holds it. A changed folder is scanned for whoever works in it, so a scan in
-- no pass at all belongs to its folder and has no pass id. A scan that only other
-- passes hold is left out. passes_json lists id and at in the order of the passes.
-- name: ListScansWithPass :many
WITH input AS (SELECT CAST(sqlc.arg(passes_json) AS TEXT) AS passes),
selected AS (
    SELECT listed.id, listed.created_at FROM code_scans AS listed
    WHERE listed.canonical_path = sqlc.arg(canonical_path) AND CAST(sqlc.arg(scan_id) AS TEXT) = ''
    UNION ALL
    SELECT named.id, named.created_at FROM code_scans AS named WHERE named.id = CAST(sqlc.arg(scan_id) AS TEXT)
),
passes AS (
    SELECT CAST(entry.key AS INTEGER) AS place, CAST(json_extract(entry.value, '$.id') AS TEXT) AS id,
           CAST(json_extract(entry.value, '$.at') AS TEXT) AS effective_at
    FROM input, json_each(input.passes) AS entry
),
placed AS (
    SELECT held.scan_id, CAST(MIN(held.place) AS INTEGER) AS place FROM (
        SELECT facts.scan_id, passes.place FROM passes
        CROSS JOIN scan_run_facts AS facts ON facts.assessment_id = passes.id
        UNION ALL
        SELECT binding.scan_id, passes.place FROM passes
        CROSS JOIN assessment_scan_bindings AS binding ON binding.assessment_id = passes.id
    ) AS held
    GROUP BY held.scan_id
)
SELECT selected.id, CAST(COALESCE(passes.id, '') AS TEXT) AS pass_id
FROM selected
LEFT JOIN placed ON placed.scan_id = selected.id
LEFT JOIN passes ON passes.place = placed.place
WHERE passes.id IS NOT NULL
   OR NOT EXISTS (
        SELECT 1 FROM scan_run_facts AS facts
        JOIN security_full_passes AS held ON held.id = facts.assessment_id
        WHERE facts.scan_id = selected.id
    ) AND NOT EXISTS (
        SELECT 1 FROM assessment_scan_bindings AS binding
        JOIN security_full_passes AS held ON held.id = binding.assessment_id
        WHERE binding.scan_id = selected.id
    )
ORDER BY COALESCE(passes.effective_at, selected.created_at) DESC, passes.place IS NULL, passes.place,
         selected.created_at DESC, selected.id DESC
LIMIT sqlc.arg(max_scans);

-- name: ListFullPassIDsWithoutRoots :many
SELECT id FROM security_full_passes
WHERE canonical_path = sqlc.arg(canonical_path) AND required_roots_json = '[]'
ORDER BY id;

-- name: ListFullPassesForWorkflowRun :many
SELECT pass.id, pass.canonical_path, pass.scanners_json, pass.trigger, pass.requested_at, pass.started_at, pass.required_roots_json, pass.start_order
FROM security_full_passes AS pass
JOIN full_pass_workflow_bindings AS binding ON binding.pass_id = pass.id
WHERE binding.workflow_run_id = sqlc.arg(workflow_run_id)
ORDER BY pass.requested_at DESC, pass.rowid DESC;

-- A pass takes new scanners only until it starts.
-- name: WidenFullPass :execrows
UPDATE security_full_passes
SET scanners_json = sqlc.arg(scanners_json)
WHERE id = sqlc.arg(id) AND started_at = '';

-- name: MarkFullPassStarted :execrows
UPDATE security_full_passes
SET started_at = sqlc.arg(started_at)
WHERE id = sqlc.arg(id) AND started_at = '';

-- name: BindFullPassSession :exec
INSERT INTO full_pass_session_bindings (pass_id, session_id, created_at)
VALUES (sqlc.arg(pass_id), sqlc.arg(session_id), sqlc.arg(created_at))
ON CONFLICT (pass_id, session_id) DO NOTHING;

-- name: BindFullPassWorkflowRun :exec
INSERT INTO full_pass_workflow_bindings (pass_id, workflow_run_id, created_at)
VALUES (sqlc.arg(pass_id), sqlc.arg(workflow_run_id), sqlc.arg(created_at))
ON CONFLICT (pass_id, workflow_run_id) DO NOTHING;

-- name: ListFullPassSessions :many
SELECT session_id FROM full_pass_session_bindings
WHERE pass_id = sqlc.arg(pass_id)
ORDER BY session_id;

-- name: ListFullPassWorkflowRuns :many
SELECT workflow_run_id FROM full_pass_workflow_bindings
WHERE pass_id = sqlc.arg(pass_id)
ORDER BY workflow_run_id;

-- name: ListFullPassScans :many
SELECT scan.id, scan.canonical_path, scan.categories_json, scan.scanner_id, scan.claimed_by, scan.claim_token, scan.attempt, scan.heartbeat_at, scan.lease_expires_at, scan.status, scan.result_json, scan.created_at,
       scan.delegation_id, scan.head_sha, scan.source_snapshot_id, scan.replacement_scan_id, scan.trigger, scan.completed_at, scan.paths_json, scan.reuse_key, scan.error,
       scan.guidance_json, scan.ingest_json, scan.runtime_json, scan.progress_json, scan.delta_json, scan.started_at, scan.long_running_at
FROM code_scans AS scan
JOIN assessment_scan_bindings AS binding ON binding.scan_id = scan.id
WHERE binding.assessment_id = sqlc.arg(pass_id)
ORDER BY scan.created_at DESC, scan.rowid DESC;

-- name: FullPassOwedForSession :one
SELECT CAST(EXISTS (
  SELECT 1 FROM full_pass_session_bindings AS binding
  JOIN scan_series AS series
    ON series.desired_pass_id = binding.pass_id OR series.dispatch_pass_id = binding.pass_id
  WHERE binding.session_id = sqlc.arg(session_id)
) OR EXISTS (
  SELECT 1 FROM full_pass_session_bindings AS binding
  JOIN security_full_passes AS p ON p.id = binding.pass_id
  JOIN scan_series AS s ON s.canonical_path = p.canonical_path
  WHERE binding.session_id = sqlc.arg(session_id)
    AND (s.desired_pass_id != '' OR s.dispatch_pass_id != '')
    AND p.required_roots_json = '[]'
    AND p.started_at = ''
    AND json_valid(p.scanners_json) AND json_type(p.scanners_json) = 'array'
    AND EXISTS (SELECT 1 FROM json_each(p.scanners_json) AS sc WHERE sc.value = s.scanner_id)
    AND NOT EXISTS (
      SELECT 1 FROM assessment_scan_bindings AS b
      JOIN code_scans AS cs ON cs.id = b.scan_id
      WHERE b.assessment_id = p.id AND cs.canonical_path = p.canonical_path
    )
) OR EXISTS (
  SELECT 1 FROM full_pass_session_bindings AS binding
  JOIN security_full_passes AS p ON p.id = binding.pass_id
  CROSS JOIN json_each(p.required_roots_json) AS root
  JOIN scan_series AS s
    ON s.canonical_path = CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END
  WHERE binding.session_id = sqlc.arg(session_id)
    AND (s.desired_pass_id != '' OR s.dispatch_pass_id != '')
    AND p.required_roots_json != '[]'
    AND json_valid(p.required_roots_json) AND json_type(p.required_roots_json) = 'array'
    AND root.type = 'object'
    AND CAST(COALESCE(CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END, '') AS TEXT) != ''
    AND (
      (CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END != p.canonical_path
        AND CAST(COALESCE(CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.snapshot_id') END, '') AS TEXT) = '')
      OR
      (CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END = p.canonical_path
        AND (p.started_at = '' OR EXISTS (
          SELECT 1 FROM security_assessments AS a WHERE a.id = p.id AND a.source_snapshot_id = ''
        )))
    )
    AND (
      (CASE WHEN root.type = 'object' AND json_type(root.value, '$.scanners') = 'array' AND json_array_length(root.value, '$.scanners') > 0 THEN 1 ELSE 0 END = 1
        AND EXISTS (SELECT 1 FROM json_each(root.value, '$.scanners') AS sc WHERE sc.value = s.scanner_id))
      OR
      (CASE WHEN root.type = 'object' AND json_type(root.value, '$.scanners') = 'array' AND json_array_length(root.value, '$.scanners') > 0 THEN 1 ELSE 0 END = 0
        AND CASE WHEN root.type = 'object' AND json_type(root.value, '$.missing_categories') = 'array' AND json_array_length(root.value, '$.missing_categories') > 0 THEN 1 ELSE 0 END = 0
        AND json_valid(p.scanners_json) AND json_type(p.scanners_json) = 'array'
        AND EXISTS (SELECT 1 FROM json_each(p.scanners_json) AS sc WHERE sc.value = s.scanner_id))
    )
    AND NOT EXISTS (
      SELECT 1 FROM assessment_scan_bindings AS b
      JOIN code_scans AS cs ON cs.id = b.scan_id
      WHERE b.assessment_id = p.id
        AND cs.canonical_path = CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END
    )
) AS INTEGER) AS owed;

-- name: FullPassAwaitsScan :one
SELECT CAST(EXISTS (
  SELECT 1 FROM scan_series AS series
  WHERE series.desired_pass_id = sqlc.arg(pass_id) OR series.dispatch_pass_id = sqlc.arg(pass_id)
) OR EXISTS (
  SELECT 1 FROM security_full_passes AS p
  JOIN scan_series AS s ON s.canonical_path = p.canonical_path
  WHERE p.id = sqlc.arg(pass_id)
    AND (s.desired_pass_id != '' OR s.dispatch_pass_id != '')
    AND p.required_roots_json = '[]'
    AND p.started_at = ''
    AND json_valid(p.scanners_json) AND json_type(p.scanners_json) = 'array'
    AND EXISTS (SELECT 1 FROM json_each(p.scanners_json) AS sc WHERE sc.value = s.scanner_id)
    AND NOT EXISTS (
      SELECT 1 FROM assessment_scan_bindings AS b
      JOIN code_scans AS cs ON cs.id = b.scan_id
      WHERE b.assessment_id = p.id AND cs.canonical_path = p.canonical_path
    )
) OR EXISTS (
  SELECT 1 FROM security_full_passes AS p
  CROSS JOIN json_each(p.required_roots_json) AS root
  JOIN scan_series AS s
    ON s.canonical_path = CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END
  WHERE p.id = sqlc.arg(pass_id)
    AND (s.desired_pass_id != '' OR s.dispatch_pass_id != '')
    AND p.required_roots_json != '[]'
    AND json_valid(p.required_roots_json) AND json_type(p.required_roots_json) = 'array'
    AND root.type = 'object'
    AND CAST(COALESCE(CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END, '') AS TEXT) != ''
    AND (
      (CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END != p.canonical_path
        AND CAST(COALESCE(CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.snapshot_id') END, '') AS TEXT) = '')
      OR
      (CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END = p.canonical_path
        AND (p.started_at = '' OR EXISTS (
          SELECT 1 FROM security_assessments AS a WHERE a.id = p.id AND a.source_snapshot_id = ''
        )))
    )
    AND (
      (CASE WHEN root.type = 'object' AND json_type(root.value, '$.scanners') = 'array' AND json_array_length(root.value, '$.scanners') > 0 THEN 1 ELSE 0 END = 1
        AND EXISTS (SELECT 1 FROM json_each(root.value, '$.scanners') AS sc WHERE sc.value = s.scanner_id))
      OR
      (CASE WHEN root.type = 'object' AND json_type(root.value, '$.scanners') = 'array' AND json_array_length(root.value, '$.scanners') > 0 THEN 1 ELSE 0 END = 0
        AND CASE WHEN root.type = 'object' AND json_type(root.value, '$.missing_categories') = 'array' AND json_array_length(root.value, '$.missing_categories') > 0 THEN 1 ELSE 0 END = 0
        AND json_valid(p.scanners_json) AND json_type(p.scanners_json) = 'array'
        AND EXISTS (SELECT 1 FROM json_each(p.scanners_json) AS sc WHERE sc.value = s.scanner_id))
    )
    AND NOT EXISTS (
      SELECT 1 FROM assessment_scan_bindings AS b
      JOIN code_scans AS cs ON cs.id = b.scan_id
      WHERE b.assessment_id = p.id
        AND cs.canonical_path = CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END
    )
) AS INTEGER) AS awaits;

-- name: FullPassPrimarySnapshotPending :one
SELECT CAST(EXISTS (
  SELECT 1 FROM security_assessments
  WHERE id = sqlc.arg(pass_id) AND source_snapshot_id = ''
) AS INTEGER) AS pending;

-- Open passes that still owe a scan on canonical_path, oldest first.
-- name: ListOwedFullPassesForPath :many
WITH input AS (
  SELECT CAST(sqlc.arg(canonical_path) AS TEXT) AS canonical_path
)
SELECT p.id, p.canonical_path, p.scanners_json, p.trigger, p.requested_at, p.started_at, p.required_roots_json, p.start_order
FROM security_full_passes AS p
CROSS JOIN input
WHERE (
    (p.required_roots_json = '[]'
      AND p.canonical_path = input.canonical_path
      AND p.started_at = '')
    OR
    (p.required_roots_json != '[]'
      AND json_valid(p.required_roots_json)
      AND json_type(p.required_roots_json) = 'array'
      AND EXISTS (
        SELECT 1 FROM json_each(p.required_roots_json) AS root
        WHERE root.type = 'object'
          AND CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END = input.canonical_path
          AND (
            (input.canonical_path != p.canonical_path
              AND CAST(COALESCE(CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.snapshot_id') END, '') AS TEXT) = '')
            OR
            (input.canonical_path = p.canonical_path
              AND (p.started_at = '' OR EXISTS (
                SELECT 1 FROM security_assessments AS a WHERE a.id = p.id AND a.source_snapshot_id = ''
              )))
          )
      ))
  )
  AND NOT EXISTS (
    SELECT 1 FROM assessment_scan_bindings AS b
    JOIN code_scans AS cs ON cs.id = b.scan_id
    WHERE b.assessment_id = p.id AND cs.canonical_path = input.canonical_path
  )
ORDER BY p.start_order ASC, p.requested_at ASC, p.id ASC;

-- name: FullPassOwedForPath :one
SELECT CAST(EXISTS (
  SELECT 1 FROM scan_series
  WHERE canonical_path = sqlc.arg(canonical_path)
    AND (desired_pass_id != '' OR dispatch_pass_id != '')
) AS INTEGER) AS owed;

-- name: GetFullPassRequiredRoots :one
SELECT required_roots_json FROM security_full_passes WHERE id = sqlc.arg(id);

-- name: SetFullPassRequiredRoots :exec
UPDATE security_full_passes SET required_roots_json = sqlc.arg(required_roots_json) WHERE id = sqlc.arg(id);

-- name: SetFullPassStart :exec
UPDATE security_full_passes
SET required_roots_json = sqlc.arg(required_roots_json), start_order = sqlc.arg(start_order)
WHERE id = sqlc.arg(id);

-- name: NextFullPassStartOrder :one
SELECT CAST(COALESCE(MAX(start_order), 0) + 1 AS INTEGER) AS next_order FROM security_full_passes;

-- name: ListFullPassSessionsInBindingOrder :many
SELECT session_id FROM full_pass_session_bindings
WHERE pass_id = sqlc.arg(pass_id)
ORDER BY created_at, session_id;

-- name: UpsertPassRootProof :exec
INSERT INTO scan_pass_root_proofs (pass_id, root_id, incarnation, operation, result_digest, inventory_revision, audience, complete, withheld, proof_digest, recorded_at)
VALUES (sqlc.arg(pass_id), sqlc.arg(root_id), sqlc.arg(incarnation), sqlc.arg(operation), sqlc.arg(result_digest), sqlc.arg(inventory_revision), sqlc.arg(audience), sqlc.arg(complete), sqlc.arg(withheld), sqlc.arg(proof_digest), sqlc.arg(recorded_at))
ON CONFLICT (pass_id, root_id, audience) DO UPDATE SET
  incarnation = excluded.incarnation,
  operation = excluded.operation,
  result_digest = excluded.result_digest,
  inventory_revision = excluded.inventory_revision,
  complete = excluded.complete,
  withheld = excluded.withheld,
  proof_digest = excluded.proof_digest,
  recorded_at = excluded.recorded_at;

-- name: ListPassRootProofs :many
SELECT pass_id, root_id, incarnation, operation, result_digest, inventory_revision, audience, complete, withheld, proof_digest, recorded_at
FROM scan_pass_root_proofs
WHERE pass_id = sqlc.arg(pass_id)
ORDER BY root_id, audience;

-- Owed (pass_id, canonical_path, audience) triples: frozen roots whose scans
-- have ended without a proof for the host or for one of the pass's sessions.
-- Empty pass_id selects every pass; non-empty pass_id scopes to that pass.
-- name: ListOwedPassProofs :many
WITH input AS (
  SELECT CAST(sqlc.arg(pass_id) AS TEXT) AS pass_id,
         CAST(sqlc.arg(host_audience) AS TEXT) AS host_audience,
         CAST(sqlc.arg(session_audience_suffix) AS TEXT) AS session_audience_suffix
),
candidate_roots AS (
  SELECT p.id AS pass_id,
         p.start_order,
         CAST(CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.root_id') END AS TEXT) AS root_id,
         CAST(CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END AS TEXT) AS canonical_path
  FROM security_full_passes AS p
  CROSS JOIN input
  CROSS JOIN json_each(p.required_roots_json) AS root
  WHERE p.start_order > 0
    AND (input.pass_id = '' OR p.id = input.pass_id)
    AND p.required_roots_json != '[]'
    AND json_valid(p.required_roots_json)
    AND json_type(p.required_roots_json) = 'array'
    AND root.type = 'object'
    AND CAST(COALESCE(CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.root_id') END, '') AS TEXT) != ''
    AND CAST(COALESCE(CASE WHEN root.type = 'object' THEN json_extract(root.value, '$.canonical_path') END, '') AS TEXT) != ''
),
missing_proofs AS (
  SELECT cr.pass_id, cr.start_order, cr.root_id, cr.canonical_path, input.host_audience AS audience
  FROM candidate_roots AS cr
  CROSS JOIN input
  WHERE NOT EXISTS (
    SELECT 1
    FROM scan_pass_root_proofs AS proof
    WHERE proof.pass_id = cr.pass_id
      AND proof.root_id = cr.root_id
      AND proof.audience = input.host_audience
  )
  UNION ALL
  SELECT cr.pass_id, cr.start_order, cr.root_id, cr.canonical_path,
         trim(sess.session_id) || input.session_audience_suffix AS audience
  FROM candidate_roots AS cr
  CROSS JOIN input
  JOIN full_pass_session_bindings AS sess ON sess.pass_id = cr.pass_id
  WHERE trim(sess.session_id) != ''
    AND NOT EXISTS (
      SELECT 1
      FROM scan_pass_root_proofs AS proof
      WHERE proof.pass_id = cr.pass_id
        AND proof.root_id = cr.root_id
        AND proof.audience = trim(sess.session_id) || input.session_audience_suffix
    )
)
SELECT mp.pass_id, mp.canonical_path, mp.audience
FROM missing_proofs AS mp
WHERE EXISTS (
    SELECT 1
    FROM assessment_scan_bindings AS binding
    JOIN code_scans AS scan ON scan.id = binding.scan_id
    WHERE binding.assessment_id = mp.pass_id
      AND scan.canonical_path = mp.canonical_path
  )
  AND NOT EXISTS (
    SELECT 1
    FROM assessment_scan_bindings AS binding
    JOIN code_scans AS scan ON scan.id = binding.scan_id
    WHERE binding.assessment_id = mp.pass_id
      AND scan.canonical_path = mp.canonical_path
      AND scan.status IN (
        -- codegen:CodeScanStatus.active:start
        'pending', 'running'
        -- codegen:CodeScanStatus.active:end
      )
  )
  AND NOT EXISTS (
    SELECT 1
    FROM scan_series AS series
    WHERE series.canonical_path = mp.canonical_path
      AND (series.desired_pass_id = mp.pass_id OR series.dispatch_pass_id = mp.pass_id)
  )
ORDER BY mp.start_order, mp.pass_id, mp.canonical_path, mp.audience;

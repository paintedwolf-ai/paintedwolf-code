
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
-- newest first. Roots are readable when each of them names its project: then the
-- project decides. Otherwise the folder decides that the pass was requested for,
-- and roots_state says whether the roots are damaged or were never recorded. A
-- scan id selects through the indexes of that scan alone.
-- name: ListFullPassesInOrder :many
WITH input AS (SELECT CAST(sqlc.arg(folders_json) AS TEXT) AS folders),
pass AS (
    SELECT p.id, p.canonical_path, p.scanners_json, p.required_roots_json, p.start_order,
           CAST(CASE WHEN p.started_at != '' THEN p.started_at ELSE p.requested_at END AS TEXT) AS effective_at,
           CAST(CASE
             WHEN p.required_roots_json = '[]' THEN 'unrecorded'
             WHEN NOT json_valid(p.required_roots_json) THEN 'unreadable'
             WHEN json_type(p.required_roots_json) != 'array' OR json_array_length(p.required_roots_json) = 0 THEN 'unreadable'
             WHEN EXISTS (
               SELECT 1 FROM json_each(p.required_roots_json) AS root
               WHERE CASE WHEN root.type = 'object' AND json_type(root.value, '$.project_id') = 'text'
                          THEN trim(json_extract(root.value, '$.project_id')) ELSE '' END = ''
             ) THEN 'unreadable'
             ELSE 'readable' END AS TEXT) AS roots_state
    FROM security_full_passes AS p
    WHERE p.id IN (
        SELECT id FROM security_full_passes WHERE CAST(sqlc.arg(scan_id) AS TEXT) = ''
        UNION
        SELECT assessment_id FROM scan_run_facts WHERE scan_id = CAST(sqlc.arg(scan_id) AS TEXT)
        UNION
        SELECT assessment_id FROM assessment_scan_bindings WHERE scan_id = CAST(sqlc.arg(scan_id) AS TEXT)
    )
)
SELECT pass.id, pass.scanners_json, pass.required_roots_json, pass.start_order, pass.effective_at, pass.roots_state
FROM pass
WHERE CASE WHEN pass.roots_state = 'readable' THEN EXISTS (
        SELECT 1 FROM json_each(pass.required_roots_json) AS root
        WHERE json_extract(root.value, '$.project_id') = CAST(sqlc.arg(project_id) AS TEXT)
          AND (CAST(sqlc.arg(root_id) AS TEXT) = '' OR json_extract(root.value, '$.root_id') = CAST(sqlc.arg(root_id) AS TEXT))
          AND (CAST(sqlc.arg(incarnation) AS TEXT) = '' OR json_extract(root.value, '$.incarnation') = CAST(sqlc.arg(incarnation) AS TEXT))
      )
      ELSE pass.canonical_path IN (SELECT folder.value FROM input, json_each(input.folders) AS folder) END
ORDER BY pass.effective_at DESC, pass.start_order DESC, pass.id DESC;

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

-- name: ListFullPassesForWorkflowRun :many
SELECT pass.id, pass.canonical_path, pass.scanners_json, pass.trigger, pass.requested_at, pass.started_at, pass.required_roots_json, pass.start_order
FROM security_full_passes AS pass
JOIN full_pass_workflow_bindings AS binding ON binding.pass_id = pass.id
WHERE binding.workflow_run_id = sqlc.arg(workflow_run_id)
ORDER BY pass.requested_at DESC, pass.rowid DESC;

-- name: ListFullPassesForWorkflowEntry :many
SELECT pass.id, pass.canonical_path, pass.scanners_json, pass.trigger, pass.requested_at, pass.started_at, pass.required_roots_json, pass.start_order
FROM security_full_passes AS pass
JOIN full_pass_workflow_entry_bindings AS binding ON binding.pass_id = pass.id
WHERE binding.workflow_run_id = sqlc.arg(workflow_run_id)
  AND binding.workflow_entry_id = sqlc.arg(workflow_entry_id)
ORDER BY pass.requested_at DESC, pass.rowid DESC;

-- A pass takes new scanners only until it starts.
-- name: WidenFullPass :execrows
UPDATE security_full_passes
SET scanners_json = sqlc.arg(scanners_json),
    required_roots_json = sqlc.arg(required_roots_json)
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

-- name: BindFullPassWorkflowEntry :exec
INSERT INTO full_pass_workflow_entry_bindings (pass_id, workflow_run_id, workflow_entry_id, created_at)
VALUES (sqlc.arg(pass_id), sqlc.arg(workflow_run_id), sqlc.arg(workflow_entry_id), sqlc.arg(created_at))
ON CONFLICT (pass_id, workflow_run_id, workflow_entry_id) DO NOTHING;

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

-- One answer per (pass, folder, scanner):
--   'put_back'    - folder started; claim still held on scan_series
--   'not_started' - folder not started yet; an available series owes a pass
--   'corrupt'     - stored scanners_json or required_roots_json unreadable
--   'done'        - scan bound, scanner missing, or folder started without it
-- Rows with 'put_back' sort before younger 'not_started' passes.
-- name: ListFullPassMemberObligations :many
WITH filter AS (
  SELECT
    CAST(sqlc.arg(pass_id) AS TEXT) AS pass_id,
    CAST(sqlc.arg(canonical_path) AS TEXT) AS canonical_path,
    CAST(sqlc.arg(session_id) AS TEXT) AS session_id
),
scoped_passes AS (
  SELECT p.id, p.canonical_path, p.scanners_json, p.trigger, p.requested_at, p.started_at, p.required_roots_json, p.start_order
  FROM filter
  CROSS JOIN security_full_passes AS p ON p.id = filter.pass_id
  WHERE filter.pass_id != ''
  UNION
  SELECT p.id, p.canonical_path, p.scanners_json, p.trigger, p.requested_at, p.started_at, p.required_roots_json, p.start_order
  FROM filter
  CROSS JOIN full_pass_session_bindings AS fb ON fb.session_id = filter.session_id
  CROSS JOIN security_full_passes AS p ON p.id = fb.pass_id
  WHERE filter.pass_id = '' AND filter.session_id != ''
  UNION
  SELECT p.id, p.canonical_path, p.scanners_json, p.trigger, p.requested_at, p.started_at, p.required_roots_json, p.start_order
  FROM filter
  CROSS JOIN scan_series AS s ON s.canonical_path = filter.canonical_path
  CROSS JOIN security_full_passes AS p ON p.id = s.desired_pass_id OR p.id = s.dispatch_pass_id
  WHERE filter.pass_id = '' AND filter.session_id = '' AND filter.canonical_path != ''
    AND (s.desired_pass_id != '' OR s.dispatch_pass_id != '')
  UNION
  SELECT p.id, p.canonical_path, p.scanners_json, p.trigger, p.requested_at, p.started_at, p.required_roots_json, p.start_order
  FROM filter
  CROSS JOIN security_full_passes AS p
  WHERE filter.pass_id = '' AND filter.session_id = '' AND filter.canonical_path != ''
    AND EXISTS (
      SELECT 1 FROM scan_series AS s
      WHERE s.canonical_path = filter.canonical_path
        AND (s.desired_pass_id = p.id OR s.dispatch_pass_id = p.id OR p.start_order >= s.owes_from_order)
    )
    AND (
      (p.started_at = '' AND (
        p.canonical_path = filter.canonical_path
        OR (
          p.required_roots_json != '[]'
          AND json_valid(p.required_roots_json)
          AND json_type(p.required_roots_json) = 'array'
          AND EXISTS (
            SELECT 1 FROM json_each(p.required_roots_json) AS rr
            WHERE rr.type = 'object'
              AND CAST(json_extract(rr.value, '$.canonical_path') AS TEXT) = filter.canonical_path
          )
        )
      ))
      OR (
        p.started_at != ''
        AND p.required_roots_json != '[]'
        AND json_valid(p.required_roots_json)
        AND json_type(p.required_roots_json) = 'array'
        AND NOT EXISTS (
          SELECT 1 FROM assessment_scan_bindings AS b
          CROSS JOIN code_scans AS cs ON cs.id = b.scan_id
          WHERE b.assessment_id = p.id
            AND cs.canonical_path = filter.canonical_path
        )
        AND EXISTS (
          SELECT 1 FROM json_each(p.required_roots_json) AS rr
          WHERE rr.type = 'object'
            AND CAST(json_extract(rr.value, '$.canonical_path') AS TEXT) = filter.canonical_path
        )
      )
    )
),
corrupt_passes AS (
  SELECT
    p.id AS pass_id,
    COALESCE(
      (SELECT s.canonical_path FROM scan_series AS s
       WHERE (s.desired_pass_id = p.id OR s.dispatch_pass_id = p.id)
         AND (filter.canonical_path = '' OR s.canonical_path = filter.canonical_path)
       LIMIT 1),
      p.canonical_path
    ) AS canonical_path,
    '' AS scanner_id,
    p.trigger,
    p.requested_at,
    p.start_order,
    p.scanners_json,
    p.required_roots_json,
    'corrupt' AS obligation_state
  FROM scoped_passes AS p
  CROSS JOIN filter
  WHERE (NOT json_valid(p.scanners_json) OR json_type(p.scanners_json) != 'array'
         OR NOT json_valid(p.required_roots_json) OR json_type(p.required_roots_json) != 'array'
         OR (
           p.required_roots_json = '[]'
           AND EXISTS (
             SELECT 1 FROM json_each(p.scanners_json) AS sc
             WHERE sc.type != 'text' OR TRIM(CAST(sc.value AS TEXT)) = ''
           )
         )
         OR (
           p.required_roots_json != '[]'
           AND EXISTS (
             SELECT 1 FROM json_each(p.required_roots_json) AS rr
             WHERE rr.type != 'object'
                OR TRIM(CAST(COALESCE(json_extract(rr.value, '$.root_id'), '') AS TEXT)) = ''
                OR COALESCE(json_type(rr.value, '$.scanners'), '') != 'array'
                OR EXISTS (
                  SELECT 1 FROM json_each(rr.value, '$.scanners') AS sc
                  WHERE sc.type != 'text' OR TRIM(CAST(sc.value AS TEXT)) = ''
                )
           )
         ))
    AND (filter.canonical_path = ''
         OR p.canonical_path = filter.canonical_path
         OR EXISTS (
           SELECT 1 FROM scan_series AS s
           WHERE s.canonical_path = filter.canonical_path
             AND (s.desired_pass_id = p.id OR s.dispatch_pass_id = p.id)
         ))
),
pass_targets AS (
  SELECT
    p.id AS pass_id,
    p.canonical_path AS pass_canonical_path,
    p.canonical_path AS canonical_path,
    CAST(sc.value AS TEXT) AS scanner_id,
    p.trigger,
    p.requested_at,
    p.started_at,
    p.start_order,
    p.scanners_json,
    p.required_roots_json,
    0 AS has_roots,
    '' AS root_snapshot_id
  FROM scoped_passes AS p
  JOIN json_each(p.scanners_json) AS sc
  WHERE p.required_roots_json = '[]'
    AND json_valid(p.scanners_json) AND json_type(p.scanners_json) = 'array'
    AND sc.type = 'text' AND CAST(sc.value AS TEXT) != ''
  UNION ALL
  SELECT
    p.id AS pass_id,
    p.canonical_path AS pass_canonical_path,
    CAST(json_extract(root.value, '$.canonical_path') AS TEXT) AS canonical_path,
    CAST(sc.value AS TEXT) AS scanner_id,
    p.trigger,
    p.requested_at,
    p.started_at,
    p.start_order,
    p.scanners_json,
    p.required_roots_json,
    1 AS has_roots,
    CAST(COALESCE(json_extract(root.value, '$.snapshot_id'), '') AS TEXT) AS root_snapshot_id
  FROM scoped_passes AS p
  JOIN json_each(p.required_roots_json) AS root
  JOIN json_each(root.value, '$.scanners') AS sc
  WHERE p.required_roots_json != '[]'
    AND json_valid(p.required_roots_json) AND json_type(p.required_roots_json) = 'array'
    AND json_valid(p.scanners_json) AND json_type(p.scanners_json) = 'array'
    AND root.type = 'object'
    AND CAST(COALESCE(json_extract(root.value, '$.canonical_path'), '') AS TEXT) != ''
    AND COALESCE(json_type(root.value, '$.scanners'), '') = 'array'
    AND COALESCE(json_array_length(root.value, '$.scanners'), 0) > 0
    AND sc.type = 'text' AND CAST(sc.value AS TEXT) != ''
),
target_state AS (
  SELECT
    t.pass_id,
    t.canonical_path,
    t.scanner_id,
    t.trigger,
    t.requested_at,
    t.start_order,
    t.scanners_json,
    t.required_roots_json,
    s.scanner_id AS series_scanner_id,
    CASE WHEN s.desired_pass_id = t.pass_id OR s.dispatch_pass_id = t.pass_id THEN 1 ELSE 0 END AS series_holds_pass,
    CASE WHEN s.desired_pass_id = t.pass_id
           OR s.dispatch_pass_id = t.pass_id
           OR (s.scanner_id IS NOT NULL AND t.start_order >= s.owes_from_order)
         THEN 1 ELSE 0 END AS series_owes_pass,
    CASE WHEN EXISTS (
      SELECT 1 FROM assessment_scan_bindings AS b
      CROSS JOIN code_scans AS cs ON cs.id = b.scan_id
      WHERE b.assessment_id = t.pass_id
        AND cs.canonical_path = t.canonical_path
        AND cs.scanner_id = t.scanner_id
    ) THEN 1 ELSE 0 END AS has_scan_for_scanner,
    CASE WHEN EXISTS (
      SELECT 1 FROM assessment_scan_bindings AS b
      CROSS JOIN code_scans AS cs ON cs.id = b.scan_id
      WHERE b.assessment_id = t.pass_id
        AND cs.canonical_path = t.canonical_path
    )
    OR (t.has_roots = 0 AND (
      t.started_at != ''
      OR EXISTS (SELECT 1 FROM security_assessments AS a WHERE a.id = t.pass_id AND a.source_snapshot_id != '')
    ))
    OR (t.has_roots = 1 AND t.canonical_path != t.pass_canonical_path AND t.root_snapshot_id != '')
    OR (t.has_roots = 1 AND t.canonical_path = t.pass_canonical_path AND (
      EXISTS (SELECT 1 FROM security_assessments AS a WHERE a.id = t.pass_id AND a.source_snapshot_id != '')
      OR (t.started_at != '' AND NOT EXISTS (SELECT 1 FROM security_assessments AS a WHERE a.id = t.pass_id AND a.source_snapshot_id = ''))
    ))
    THEN 1 ELSE 0 END AS folder_started
  FROM pass_targets AS t
  CROSS JOIN filter
  LEFT JOIN scan_series AS s
    ON s.canonical_path = t.canonical_path AND s.scanner_id = t.scanner_id
  WHERE filter.canonical_path = '' OR t.canonical_path = filter.canonical_path
),
evaluated AS (
  SELECT
    pass_id,
    canonical_path,
    scanner_id,
    trigger,
    requested_at,
    start_order,
    scanners_json,
    required_roots_json,
    CASE
      WHEN series_scanner_id IS NULL OR has_scan_for_scanner = 1 THEN 'done'
      WHEN folder_started = 1 AND series_holds_pass = 1 THEN 'put_back'
      WHEN folder_started = 0 AND series_owes_pass = 1 THEN 'not_started'
      ELSE 'done'
    END AS obligation_state
  FROM target_state
),
combined AS (
  SELECT pass_id, canonical_path, scanner_id, trigger, requested_at, start_order, scanners_json, required_roots_json, obligation_state
  FROM evaluated
  WHERE obligation_state != 'done'
  UNION ALL
  SELECT pass_id, canonical_path, scanner_id, trigger, requested_at, start_order, scanners_json, required_roots_json, obligation_state
  FROM corrupt_passes
)
SELECT pass_id, canonical_path, scanner_id, trigger, requested_at, start_order, scanners_json, required_roots_json, obligation_state
FROM combined
ORDER BY
  CASE WHEN obligation_state = 'put_back' THEN 0 WHEN obligation_state = 'corrupt' THEN 1 ELSE 2 END ASC,
  start_order ASC,
  requested_at ASC,
  pass_id ASC,
  canonical_path ASC,
  scanner_id ASC;

-- name: GetFullPassRequiredRoots :one
SELECT required_roots_json FROM security_full_passes WHERE id = sqlc.arg(id);

-- name: SetFullPassRequiredRoots :exec
UPDATE security_full_passes SET required_roots_json = sqlc.arg(required_roots_json) WHERE id = sqlc.arg(id);

-- name: SetFullPassStart :exec
UPDATE security_full_passes
SET required_roots_json = sqlc.arg(required_roots_json), start_order = sqlc.arg(start_order)
WHERE id = sqlc.arg(id);

-- name: NextFullPassStartOrder :one
SELECT CAST(
  MAX(
    COALESCE((SELECT MAX(start_order) FROM security_full_passes), 0) + 1,
    COALESCE((SELECT MAX(owes_from_order) FROM scan_series), 1)
  ) AS INTEGER
) AS next_order;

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

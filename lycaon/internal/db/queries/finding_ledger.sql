-- name: ListFindingLedger :many
WITH input AS (
    SELECT CAST(sqlc.arg(filter_json) AS TEXT) AS filters,
           CAST(sqlc.arg(sort_key) AS TEXT) AS sort_key,
           CAST(sqlc.arg(sort_descending) AS INTEGER) AS sort_descending,
           COALESCE(NULLIF(CAST(sqlc.arg(as_of_date) AS TEXT), ''), date('now')) AS as_of_date
), filter AS (
    SELECT sort_key, sort_descending, as_of_date,
        json_extract(filters, '$.levels') AS levels,
        json_extract(filters, '$.states') AS states,
        json_extract(filters, '$.scanners') AS scanners,
        json_extract(filters, '$.kind') AS kind,
        json_extract(filters, '$.rule') AS rule,
        json_extract(filters, '$.code') AS code,
        json_extract(filters, '$.fingerprint') AS fingerprint,
        json_extract(filters, '$.path') AS path,
        json_extract(filters, '$.path_prefix') AS path_prefix,
        json_extract(filters, '$.advisory') AS advisory,
        json_extract(filters, '$.text') AS text,
        json_extract(filters, '$.introduced_since') AS introduced_since
    FROM input
), resolved AS (
    SELECT
        ledger.canonical_path, ledger.scanner_id, ledger.fingerprint,
        ledger.level, ledger.level_rank, ledger.kind, ledger.rule_id, ledger.message,
        ledger.uri, ledger.start_line, ledger.advisory_ids, ledger.hint_code,
        ledger.first_seen_at, ledger.first_scan_id, ledger.first_snapshot_id,
        ledger.last_event_at, ledger.last_scan_id, ledger.observations,
        ledger.left_coverage, ledger.left_execution, ledger.finding_json,
        ledger.ignore_entry_id, ledger.ignore_reason, ledger.ignore_matched_on,
        ledger.ignore_justification, ledger.ignore_expires,
        series.last_completed_at AS series_completed_at,
        series.last_covered_execution_fingerprint AS series_execution,
        CAST(CASE
            WHEN ledger.state IN (
                -- codegen:FindingLedgerState.present:start
                'open', 'reopened'
                -- codegen:FindingLedgerState.present:end
            ) AND ledger.ignore_entry_id != ''
                 AND (ledger.ignore_expires = '' OR ledger.ignore_expires > filter.as_of_date) THEN 'ignored'
            WHEN ledger.state IN (
                -- codegen:FindingLedgerState.present:start
                'open', 'reopened'
                -- codegen:FindingLedgerState.present:end
            ) THEN ledger.state
            WHEN ledger.left_execution != ''
                 AND series.last_covered_execution_fingerprint != ''
                 AND ledger.left_execution != series.last_covered_execution_fingerprint THEN 'unverified'
            WHEN ledger.left_target_kind = 'paths'
                 AND ledger.left_coverage IN (
                     -- codegen:ScanCoverageStatus.establishes_absence:start
                     'complete', 'bounded'
                     -- codegen:ScanCoverageStatus.establishes_absence:end
                 ) THEN 'fixed'
            WHEN ledger.left_coverage = 'complete' THEN 'fixed'
            WHEN ledger.left_coverage IN (
                     -- codegen:ScanCoverageStatus.incomplete_observation:start
                     'bounded', 'partial'
                     -- codegen:ScanCoverageStatus.incomplete_observation:end
                 ) THEN 'not_observed'
            WHEN ledger.left_coverage = '' OR ledger.left_coverage = 'unavailable' THEN 'unverified'
        END AS TEXT) AS ledger_state
    FROM scan_finding_ledger AS ledger
    JOIN scan_series AS series
      ON series.canonical_path = ledger.canonical_path
     AND series.scanner_id = ledger.scanner_id
    CROSS JOIN filter
    WHERE ledger.canonical_path = sqlc.arg(canonical_path)
)
SELECT ledger.finding_json, ledger.scanner_id, ledger.fingerprint,
       ledger.first_seen_at, ledger.first_scan_id, ledger.first_snapshot_id,
       ledger.last_event_at, ledger.last_scan_id, ledger.observations,
       ledger.left_coverage, ledger.left_execution,
       CAST(ledger.ledger_state AS TEXT) AS state,
       ledger.series_completed_at, ledger.series_execution,
       ledger.ignore_entry_id, ledger.ignore_reason, ledger.ignore_matched_on,
       ledger.ignore_justification, ledger.ignore_expires
FROM resolved AS ledger, filter
WHERE (json_array_length(filter.levels) = 0 OR ledger.level IN (SELECT value FROM json_each(filter.levels)))
  AND (json_array_length(filter.states) = 0 OR ledger.ledger_state IN (SELECT value FROM json_each(filter.states)))
  AND (json_array_length(filter.scanners) = 0 OR ledger.scanner_id IN (SELECT value FROM json_each(filter.scanners)))
  AND (filter.kind = '' OR ledger.kind = filter.kind)
  AND (filter.rule = '' OR ledger.rule_id = filter.rule)
  AND (filter.code = '' OR ledger.hint_code = filter.code)
  AND (filter.fingerprint = '' OR ledger.fingerprint = filter.fingerprint)
  AND (filter.path = '' OR ledger.uri = filter.path OR like(filter.path_prefix, ledger.uri, '\'))
  AND (filter.advisory = '' OR like(filter.advisory, ledger.advisory_ids, '\'))
  AND (filter.text = '' OR like(filter.text, lower(ledger.message), '\')
       OR like(filter.text, lower(ledger.rule_id), '\')
       OR like(filter.text, lower(ledger.uri), '\')
       OR like(filter.text, ledger.advisory_ids, '\'))
  AND (filter.introduced_since = '' OR ledger.first_seen_at >= filter.introduced_since)
ORDER BY
    CASE WHEN filter.sort_key = 'severity' AND filter.sort_descending = 0 THEN ledger.level_rank END ASC,
    CASE WHEN filter.sort_key = 'severity' AND filter.sort_descending = 1 THEN ledger.level_rank END DESC,
    CASE WHEN filter.sort_key = 'finding' AND filter.sort_descending = 0 THEN ledger.message END COLLATE NOCASE ASC,
    CASE WHEN filter.sort_key = 'finding' AND filter.sort_descending = 1 THEN ledger.message END COLLATE NOCASE DESC,
    CASE WHEN filter.sort_key = 'location' AND filter.sort_descending = 0 THEN ledger.uri END COLLATE NOCASE ASC,
    CASE WHEN filter.sort_key = 'location' AND filter.sort_descending = 1 THEN ledger.uri END COLLATE NOCASE DESC,
    CASE WHEN filter.sort_key = 'location' AND filter.sort_descending = 0 THEN ledger.start_line END ASC,
    CASE WHEN filter.sort_key = 'location' AND filter.sort_descending = 1 THEN ledger.start_line END DESC,
    CASE WHEN filter.sort_key = 'state' AND filter.sort_descending = 0 THEN CASE ledger.ledger_state
        -- codegen:FindingLedgerState#state_sort:start
        WHEN 'open' THEN 1 WHEN 'reopened' THEN 0 WHEN 'fixed' THEN 5 WHEN 'not_observed' THEN 3 WHEN 'ignored' THEN 4 WHEN 'unverified' THEN 2
        -- codegen:FindingLedgerState#state_sort:end
    END END ASC,
    CASE WHEN filter.sort_key = 'state' AND filter.sort_descending = 1 THEN CASE ledger.ledger_state
        -- codegen:FindingLedgerState#state_sort:start
        WHEN 'open' THEN 1 WHEN 'reopened' THEN 0 WHEN 'fixed' THEN 5 WHEN 'not_observed' THEN 3 WHEN 'ignored' THEN 4 WHEN 'unverified' THEN 2
        -- codegen:FindingLedgerState#state_sort:end
    END END DESC,
    CASE WHEN filter.sort_key = 'first_seen' AND filter.sort_descending = 0 THEN ledger.first_seen_at END ASC,
    CASE WHEN filter.sort_key = 'first_seen' AND filter.sort_descending = 1 THEN ledger.first_seen_at END DESC,
    CASE WHEN filter.sort_key = 'last_seen' AND filter.sort_descending = 0 THEN ledger.last_event_at END ASC,
    CASE WHEN filter.sort_key = 'last_seen' AND filter.sort_descending = 1 THEN ledger.last_event_at END DESC,
    ledger.level_rank ASC, ledger.fingerprint ASC
LIMIT CAST(sqlc.arg(page_limit) AS INTEGER) OFFSET CAST(sqlc.arg(page_offset) AS INTEGER);

-- name: CountFindingLedger :one
WITH input AS (
    SELECT CAST(sqlc.arg(filter_json) AS TEXT) AS filters,
           COALESCE(NULLIF(CAST(sqlc.arg(as_of_date) AS TEXT), ''), date('now')) AS as_of_date
), filter AS (
    SELECT as_of_date,
        json_extract(filters, '$.levels') AS levels,
        json_extract(filters, '$.states') AS states,
        json_extract(filters, '$.scanners') AS scanners,
        json_extract(filters, '$.kind') AS kind,
        json_extract(filters, '$.rule') AS rule,
        json_extract(filters, '$.code') AS code,
        json_extract(filters, '$.fingerprint') AS fingerprint,
        json_extract(filters, '$.path') AS path,
        json_extract(filters, '$.path_prefix') AS path_prefix,
        json_extract(filters, '$.advisory') AS advisory,
        json_extract(filters, '$.text') AS text,
        json_extract(filters, '$.introduced_since') AS introduced_since
    FROM input
), resolved AS (
    SELECT
        ledger.canonical_path, ledger.scanner_id, ledger.fingerprint,
        ledger.level, ledger.kind, ledger.rule_id, ledger.message,
        ledger.uri, ledger.advisory_ids, ledger.hint_code,
        ledger.first_seen_at,
        CAST(CASE
            WHEN ledger.state IN (
                -- codegen:FindingLedgerState.present:start
                'open', 'reopened'
                -- codegen:FindingLedgerState.present:end
            ) AND ledger.ignore_entry_id != ''
                 AND (ledger.ignore_expires = '' OR ledger.ignore_expires > filter.as_of_date) THEN 'ignored'
            WHEN ledger.state IN (
                -- codegen:FindingLedgerState.present:start
                'open', 'reopened'
                -- codegen:FindingLedgerState.present:end
            ) THEN ledger.state
            WHEN ledger.left_execution != ''
                 AND series.last_covered_execution_fingerprint != ''
                 AND ledger.left_execution != series.last_covered_execution_fingerprint THEN 'unverified'
            WHEN ledger.left_target_kind = 'paths'
                 AND ledger.left_coverage IN (
                     -- codegen:ScanCoverageStatus.establishes_absence:start
                     'complete', 'bounded'
                     -- codegen:ScanCoverageStatus.establishes_absence:end
                 ) THEN 'fixed'
            WHEN ledger.left_coverage = 'complete' THEN 'fixed'
            WHEN ledger.left_coverage IN (
                     -- codegen:ScanCoverageStatus.incomplete_observation:start
                     'bounded', 'partial'
                     -- codegen:ScanCoverageStatus.incomplete_observation:end
                 ) THEN 'not_observed'
            WHEN ledger.left_coverage = '' OR ledger.left_coverage = 'unavailable' THEN 'unverified'
        END AS TEXT) AS ledger_state
    FROM scan_finding_ledger AS ledger
    JOIN scan_series AS series
      ON series.canonical_path = ledger.canonical_path
     AND series.scanner_id = ledger.scanner_id
    CROSS JOIN filter
    WHERE ledger.canonical_path = sqlc.arg(canonical_path)
)
SELECT COUNT(*)
FROM resolved AS ledger, filter
WHERE (json_array_length(filter.levels) = 0 OR ledger.level IN (SELECT value FROM json_each(filter.levels)))
  AND (json_array_length(filter.states) = 0 OR ledger.ledger_state IN (SELECT value FROM json_each(filter.states)))
  AND (json_array_length(filter.scanners) = 0 OR ledger.scanner_id IN (SELECT value FROM json_each(filter.scanners)))
  AND (filter.kind = '' OR ledger.kind = filter.kind)
  AND (filter.rule = '' OR ledger.rule_id = filter.rule)
  AND (filter.code = '' OR ledger.hint_code = filter.code)
  AND (filter.fingerprint = '' OR ledger.fingerprint = filter.fingerprint)
  AND (filter.path = '' OR ledger.uri = filter.path OR like(filter.path_prefix, ledger.uri, '\'))
  AND (filter.advisory = '' OR like(filter.advisory, ledger.advisory_ids, '\'))
  AND (filter.text = '' OR like(filter.text, lower(ledger.message), '\')
       OR like(filter.text, lower(ledger.rule_id), '\')
       OR like(filter.text, lower(ledger.uri), '\')
       OR like(filter.text, ledger.advisory_ids, '\'))
  AND (filter.introduced_since = '' OR ledger.first_seen_at >= filter.introduced_since);

-- name: CountFindingLedgerTotals :many
SELECT CAST(ledger_state AS TEXT) AS state, level, COUNT(*) AS total
FROM scan_finding_ledger_view
WHERE canonical_path = ?
GROUP BY ledger_state, level;

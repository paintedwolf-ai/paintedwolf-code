DROP VIEW IF EXISTS scan_finding_ledger_view;

-- Only selected scanner series contribute to the project ledger.
CREATE VIEW scan_finding_ledger_view AS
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
             AND (ledger.ignore_expires = '' OR ledger.ignore_expires > date('now')) THEN 'ignored'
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
 AND series.scanner_id = ledger.scanner_id;

-- The accepted report of each worker job. source_revision and source_root_digest
-- name the workspace content when the job delivered; both are empty until read.
CREATE TABLE IF NOT EXISTS worker_deliveries (
    job_id TEXT PRIMARY KEY REFERENCES worker_jobs(id) ON DELETE CASCADE,
    report_json TEXT NOT NULL CHECK (json_valid(report_json)),
    tool_call_id TEXT NOT NULL,
    source_revision TEXT NOT NULL DEFAULT '',
    source_root_digest TEXT NOT NULL DEFAULT '',
    accepted_at TEXT NOT NULL
) STRICT, WITHOUT ROWID;

-- Jobs that have yet to settle or land take their report from the tool result
-- that released builds kept it in. Other reports stay readable there.
INSERT INTO worker_deliveries (job_id, report_json, tool_call_id, source_revision, source_root_digest, accepted_at)
SELECT w.id,
       json_extract(m.tool_result_json, '$.worker_report'),
       COALESCE(json_extract(m.tool_result_json, '$.tool_call_id'), ''),
       COALESCE(json_extract(m.tool_result_json, '$.invocation.source_revision'), ''),
       COALESCE(json_extract(m.tool_result_json, '$.invocation.source_root_digest'), ''),
       m.created_at
FROM worker_jobs w
JOIN messages m ON m.id = (
    SELECT r.id FROM messages r
    WHERE r.session_id = w.child_session_id AND r.worker_job_id = w.id AND r.role = 'tool'
      AND json_extract(r.tool_result_json, '$.tool') = 'complete_leg'
      AND json_extract(r.tool_result_json, '$.outcome') = 'completed'
      AND json_extract(r.tool_result_json, '$.worker_report.worker_id') = w.id
      AND json_type(r.tool_result_json, '$.worker_report.report') = 'object'
      AND json_type(r.tool_result_json, '$.worker_report.grounding') = 'object'
    ORDER BY r.ord DESC LIMIT 1
)
WHERE w.status NOT IN ('complete', 'failed', 'canceled')
   OR w.merge_status IN ('pending', 'applying', 'rebasing');

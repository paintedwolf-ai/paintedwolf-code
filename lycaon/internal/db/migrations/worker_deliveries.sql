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

-- A released build kept the report as the arguments of the completed
-- complete_leg call and checked its citations only when the job settled. Jobs
-- that have yet to settle or land take it from there, as traced only when their
-- result says so. Other reports stay readable in the conversation.
INSERT INTO worker_deliveries (job_id, report_json, tool_call_id, source_revision, source_root_digest, accepted_at)
SELECT w.id,
       json_object(
           'worker_id', w.id,
           'report', json_remove(json_extract(m.tool_result_json, '$.tool_args'), '$.files_modified', '$.evidence_obligations'),
           'grounding', CASE WHEN json_type(NULLIF(w.result_json, ''), '$.grounding') = 'object'
                             THEN json_extract(w.result_json, '$.grounding')
                             ELSE json_object('traced', json('false')) END),
       COALESCE(json_extract(m.tool_result_json, '$.tool_call_id'), ''),
       COALESCE(json_extract(m.tool_result_json, '$.invocation.source_revision'), ''),
       COALESCE(json_extract(m.tool_result_json, '$.invocation.source_root_digest'), ''),
       m.ts
FROM worker_jobs w
JOIN messages m ON m.id = (
    SELECT r.id FROM messages r
    WHERE r.session_id = w.child_session_id AND r.worker_job_id = w.id AND r.role = 'tool'
      AND json_extract(r.tool_result_json, '$.tool') = 'complete_leg'
      AND json_extract(r.tool_result_json, '$.outcome') = 'completed'
      AND json_type(r.tool_result_json, '$.tool_args.leg_status') = 'text'
    ORDER BY r.ord DESC LIMIT 1
)
WHERE w.status NOT IN ('complete', 'failed', 'canceled')
   OR w.merge_status IN ('pending', 'applying', 'rebasing');

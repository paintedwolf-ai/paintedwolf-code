-- Only the originating transcript row can present a staged notice.
CREATE TABLE worker_result_notices (
    message_id TEXT PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
    result_id TEXT NOT NULL UNIQUE REFERENCES worker_results(id) ON DELETE CASCADE
) STRICT, WITHOUT ROWID;

-- Route identifiers survive pruning of the input history and wait lease.
CREATE TABLE worker_result_presentations (
    result_id TEXT PRIMARY KEY REFERENCES worker_results(id) ON DELETE CASCADE,
    output_id TEXT REFERENCES model_outputs(id) ON DELETE SET NULL,
    notice_id TEXT NOT NULL DEFAULT '',
    lease_id TEXT NOT NULL DEFAULT '',
    summary_id TEXT NOT NULL DEFAULT '',
    CHECK ((notice_id != '') + (lease_id != '') + (summary_id != '') = 1)
) STRICT, WITHOUT ROWID;
CREATE INDEX idx_worker_result_presentations_output ON worker_result_presentations(output_id);

-- Settled worker rounds whose results have not yet been accounted for.
CREATE VIEW IF NOT EXISTS unaccounted_worker_results AS
SELECT w.session_id,
       r.worker_id,
       w.name AS worker_name,
       w.agent_type,
       r.ordinal,
       r.job_id,
       r.brief,
       r.settled_at,
       res.id AS result_id,
       res.status AS result_status,
       CAST(COALESCE(res.result_json, '') AS TEXT) AS result_json
FROM worker_rounds r
JOIN workers w ON w.id = r.worker_id
JOIN worker_results res ON res.worker_job_id = r.job_id
LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
WHERE r.settled_at IS NOT NULL AND d.accounted_at IS NULL;

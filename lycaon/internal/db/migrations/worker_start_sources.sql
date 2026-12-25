-- One command can start several workers, each with its own request.
DROP INDEX idx_worker_jobs_source_tool_call;
CREATE UNIQUE INDEX idx_worker_jobs_source_tool_call
    ON worker_jobs(parent_session_id, source_tool_call_id, source_args_digest)
    WHERE parent_session_id IS NOT NULL AND source_tool_call_id != '';

-- Workers that already exist were given their coordinator's own words.
ALTER TABLE workers ADD COLUMN text_copied INTEGER NOT NULL DEFAULT 0 CHECK (text_copied IN (0, 1));

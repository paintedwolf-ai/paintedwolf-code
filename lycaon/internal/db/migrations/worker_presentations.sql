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
    CHECK ((notice_id != '') != (lease_id != ''))
) STRICT, WITHOUT ROWID;
CREATE INDEX idx_worker_result_presentations_output ON worker_result_presentations(output_id);

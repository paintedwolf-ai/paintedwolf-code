ALTER TABLE workers ADD COLUMN findings_since TEXT NOT NULL DEFAULT '';

-- When a shared finding's complete summary reached a worker's model in an
-- answered request. Written once: the first read stands. read_at is NULL where
-- a store upgraded from an earlier shape had recorded no time.
CREATE TABLE shared_finding_reads (
    finding_id INTEGER NOT NULL REFERENCES findings(id) ON DELETE CASCADE,
    reader_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    read_at TEXT CHECK (read_at != ''),
    source TEXT NOT NULL CHECK (source IN (
        'presented', 'query'
    )),
    ref TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (finding_id, reader_session_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_shared_finding_reads_reader ON shared_finding_reads(reader_session_id, finding_id);

CREATE TRIGGER shared_finding_reads_immutable BEFORE UPDATE ON shared_finding_reads
BEGIN SELECT RAISE(ABORT, 'shared finding reads are immutable'); END;

-- A finding whose summary could not be shown whole to a worker.
CREATE TABLE shared_finding_blocks (
    finding_id INTEGER NOT NULL REFERENCES findings(id) ON DELETE CASCADE,
    reader_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    reason TEXT NOT NULL CHECK (reason IN (
        'screened'
    )),
    at TEXT NOT NULL CHECK (at != ''),
    PRIMARY KEY (finding_id, reader_session_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_shared_finding_blocks_reader ON shared_finding_blocks(reader_session_id, finding_id);

-- Each finding with the worker that shared it. findings.agent holds a job or a
-- worker identity; worker_id is empty when it names neither.
CREATE VIEW published_findings AS
SELECT f.id, f.session_id, f.agent, f.summary, f.ref, f.body, f.created_at,
    CAST(COALESCE(w.id, '') AS TEXT) AS worker_id,
    CAST(COALESCE(w.name, '') AS TEXT) AS worker_name
FROM findings f
LEFT JOIN worker_rounds r ON r.job_id = f.agent
LEFT JOIN workers w ON w.id = COALESCE(r.worker_id, f.agent);

-- The one answer to which workers a finding is addressed to and what each has
-- seen of it. A read supersedes an earlier block.
CREATE VIEW finding_addressees AS
SELECT f.id AS finding_id, f.session_id, w.id AS worker_id, w.child_session_id AS reader_session_id,
    CAST(CASE
        WHEN r.finding_id IS NOT NULL THEN 'read'
        WHEN b.finding_id IS NOT NULL THEN 'blocked'
        ELSE 'unread'
    END AS TEXT) AS read_state,
    CAST(COALESCE(r.read_at, '') AS TEXT) AS read_at
FROM published_findings f
JOIN workers w ON w.session_id = f.session_id
    AND w.child_session_id IS NOT NULL
    AND f.created_at > w.findings_since
    AND f.worker_id != w.id
LEFT JOIN shared_finding_reads r ON r.finding_id = f.id AND r.reader_session_id = w.child_session_id
LEFT JOIN shared_finding_blocks b ON b.finding_id = f.id AND b.reader_session_id = w.child_session_id;

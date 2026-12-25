CREATE TABLE IF NOT EXISTS process_runs (
    handle TEXT NOT NULL CHECK (handle != ''),
    attempt INTEGER NOT NULL CHECK (attempt >= 1),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    incarnation TEXT NOT NULL CHECK (incarnation != ''),
    mode TEXT NOT NULL CHECK (mode IN ('awaited', 'background')),
    command TEXT NOT NULL,
    started_at TEXT NOT NULL,
    ended_at TEXT,
    outcome TEXT CHECK (outcome IN ('succeeded', 'failed', 'canceled', 'lost')),
    sub_state TEXT CHECK (sub_state IN ('exited', 'stopped', 'unavailable', 'lost')),
    reason TEXT CHECK (reason != ''),
    failure TEXT CHECK (failure != ''),
    exit_code INTEGER,
    signal TEXT CHECK (signal != ''),
    refusals INTEGER CHECK (refusals >= 0),
    not_started TEXT CHECK (not_started != ''),
    not_started_count INTEGER CHECK (not_started_count >= 0),
    PRIMARY KEY (handle, attempt),
    CHECK ((outcome IS NULL) = (sub_state IS NULL)),
    CHECK (outcome IS NOT NULL OR (reason IS NULL AND failure IS NULL AND exit_code IS NULL AND signal IS NULL)),
    -- Nobody saw a lost run end.
    CHECK ((ended_at IS NOT NULL) = (outcome IS NOT NULL AND outcome != 'lost')),
    CHECK (refusals IS NULL OR ended_at IS NOT NULL),
    CHECK (not_started IS NULL OR ended_at IS NOT NULL),
    CHECK (not_started_count IS NULL OR ended_at IS NOT NULL)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_process_runs_session ON process_runs(session_id, started_at);
CREATE INDEX IF NOT EXISTS idx_process_runs_open ON process_runs(incarnation) WHERE outcome IS NULL;

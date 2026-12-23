CREATE TABLE IF NOT EXISTS process_runs (
    handle TEXT NOT NULL CHECK (handle != ''),
    attempt INTEGER NOT NULL CHECK (attempt >= 1),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    incarnation TEXT NOT NULL CHECK (incarnation != ''),
    mode TEXT NOT NULL CHECK (mode IN ('awaited', 'background')),
    -- 1 once the call that started the run can return before its end.
    backgrounded INTEGER NOT NULL DEFAULT 0 CHECK (backgrounded IN (0, 1)),
    command TEXT NOT NULL,
    started_at TEXT NOT NULL,
    phase TEXT NOT NULL CHECK (phase IN ('starting', 'running', 'ended')),
    ended_at TEXT,
    outcome TEXT CHECK (outcome IN ('succeeded', 'failed', 'canceled', 'lost')),
    sub_state TEXT CHECK (sub_state IN ('exited', 'stopped', 'unavailable', 'lost')),
    reason TEXT CHECK (reason != ''),
    failure TEXT CHECK (failure != ''),
    exit_code INTEGER,
    signal TEXT CHECK (signal != ''),
    refusals INTEGER NOT NULL DEFAULT 0 CHECK (refusals >= 0),
    PRIMARY KEY (handle, attempt),
    CHECK ((phase = 'ended') = (ended_at IS NOT NULL)),
    CHECK ((phase = 'ended') = (outcome IS NOT NULL)),
    CHECK ((phase = 'ended') = (sub_state IS NOT NULL)),
    CHECK (phase = 'ended' OR (reason IS NULL AND failure IS NULL AND exit_code IS NULL AND signal IS NULL))
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_process_runs_session ON process_runs(session_id, started_at);
CREATE INDEX IF NOT EXISTS idx_process_runs_open ON process_runs(incarnation) WHERE phase != 'ended';

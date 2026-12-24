ALTER TABLE turns ADD COLUMN stopped_by TEXT NOT NULL DEFAULT '' CHECK (stopped_by = '' OR stopped_by IN (
        -- values:internal/session/store.TurnStop
        'person', 'app_exit', 'app_loss'
    ));
ALTER TABLE turns ADD COLUMN loss_recovered INTEGER NOT NULL DEFAULT 0 CHECK (loss_recovered IN (0, 1));
-- Only an app that ended without exiting left a turn recovering.
UPDATE turns SET stopped_by = 'app_loss', loss_recovered = 1 WHERE status = 'recovering';

-- One finished result a session has not been shown. The row opens with the
-- fact and closes with the message that shows it; the result itself stays in
-- its own record.
CREATE TABLE owed_results (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN (
        -- values:internal/owedresults.Kind
        'worker_result', 'worker_question', 'scan', 'process', 'watch_fire'
    )),
    source_id TEXT NOT NULL CHECK (source_id != ''),
    attempt INTEGER NOT NULL DEFAULT 0 CHECK (attempt >= 0),
    opened_at TEXT NOT NULL,
    -- 0 for a command's end and for a row an upgrade or a rewind left owed: only
    -- a turn that starts for another reason shows it.
    starts_turn INTEGER NOT NULL DEFAULT 1 CHECK (starts_turn IN (0, 1)),
    closed_at TEXT,
    closed_by TEXT CHECK (closed_by IN (
        -- values:internal/owedresults.ClosedBy
        'opening', 'wait', 'read', 'subscription'
    )),
    -- The message or response that showed the result.
    closed_ref TEXT CHECK (closed_ref != ''),
    PRIMARY KEY (session_id, kind, source_id, attempt),
    CHECK ((closed_at IS NULL) = (closed_by IS NULL) AND (closed_at IS NULL) = (closed_ref IS NULL))
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_owed_results_open ON owed_results(session_id, opened_at) WHERE closed_at IS NULL;
CREATE INDEX idx_owed_results_closed_ref ON owed_results(session_id, closed_ref) WHERE closed_ref IS NOT NULL;

-- The fires of --deliver wake subscriptions that a session was not told of. Its
-- workers read theirs with wait.
CREATE VIEW watch_fires_owed_turn AS
SELECT fire.session_id, fire.presentation_id
FROM watch_query_deliveries fire
JOIN owed_results owed
  ON owed.session_id = fire.session_id AND owed.kind = 'watch_fire' AND owed.source_id = fire.presentation_id
WHERE fire.owner_id = fire.session_id AND owed.starts_turn = 1 AND owed.closed_at IS NULL AND fire.offered_at IS NOT NULL AND fire.shown_at IS NULL;

-- A settled job the host never finished handling was never shown. It starts no
-- turn: the person's next turn shows it.
INSERT INTO owed_results (session_id, kind, source_id, attempt, opened_at, starts_turn)
SELECT j.parent_session_id,
       CASE WHEN j.status = 'held' THEN 'worker_question' ELSE 'worker_result' END,
       j.id, j.attempt, COALESCE(j.completed_at, j.created_at), 0
FROM worker_jobs j
WHERE j.parent_session_id IS NOT NULL
  AND (j.status IN ('complete', 'failed', 'canceled')
       OR (j.status = 'held' AND EXISTS (SELECT 1 FROM worker_decisions d WHERE d.job_id = j.id)))
  AND NOT EXISTS (SELECT 1 FROM worker_outcome_deliveries d WHERE d.worker_job_id = j.id);

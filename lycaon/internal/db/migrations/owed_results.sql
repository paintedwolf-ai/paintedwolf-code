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
    -- 1 for a worker's result that came while the session's checklist had an open
    -- step: the checklist waits for the session to account for it.
    checklist_waits INTEGER NOT NULL DEFAULT 0 CHECK (checklist_waits = 0 OR (checklist_waits = 1 AND kind = 'worker_result')),
    closed_at TEXT,
    -- The message or response that showed the result; null when its source is gone.
    closed_ref TEXT CHECK (closed_ref != ''),
    PRIMARY KEY (session_id, kind, source_id, attempt),
    CHECK (closed_ref IS NULL OR closed_at IS NOT NULL)
) STRICT, WITHOUT ROWID;

CREATE INDEX idx_owed_results_open ON owed_results(session_id, opened_at) WHERE closed_at IS NULL;
CREATE INDEX idx_owed_results_closed_ref ON owed_results(session_id, closed_ref) WHERE closed_ref IS NOT NULL;

-- The unread fires in the output of a job that runs or whose end the session is
-- still owed. Once neither holds, no message will show them with the job.
CREATE VIEW watch_fires_with_job AS
SELECT fire.presentation_id
FROM watch_query_deliveries fire
WHERE fire.job_handle != '' AND fire.shown_at IS NULL AND (
    EXISTS (SELECT 1 FROM process_runs run WHERE run.handle = fire.job_handle AND run.outcome IS NULL)
    OR EXISTS (SELECT 1 FROM owed_results owed WHERE owed.session_id = fire.session_id AND owed.kind = 'process' AND owed.source_id = fire.job_handle AND owed.closed_at IS NULL)
);

-- The fires of --deliver wake subscriptions that a session was not told of. Its
-- workers read theirs with wait.
CREATE VIEW watch_fires_owed_turn AS
SELECT fire.session_id, fire.presentation_id
FROM watch_query_deliveries fire
JOIN owed_results owed
  ON owed.session_id = fire.session_id AND owed.kind = 'watch_fire' AND owed.source_id = fire.presentation_id
WHERE fire.owner_id = fire.session_id AND owed.starts_turn = 1 AND owed.closed_at IS NULL AND fire.offered_at IS NOT NULL AND fire.shown_at IS NULL
  AND fire.presentation_id NOT IN (SELECT presentation_id FROM watch_fires_with_job);

-- A settled job the host never finished handling was never shown. It starts no
-- turn: the person's next turn shows it.
INSERT INTO owed_results (session_id, kind, source_id, attempt, opened_at, starts_turn)
SELECT o.parent_session_id,
       CASE o.outcome_kind WHEN 'decision' THEN 'worker_question' ELSE 'worker_result' END,
       o.worker_job_id, j.attempt, COALESCE(o.completed_at, o.created_at), 0
FROM worker_current_outcomes o
JOIN worker_jobs j ON j.id = o.worker_job_id
WHERE o.parent_session_id != '' AND o.outcome_id IS NOT NULL AND o.delivered_at IS NULL;

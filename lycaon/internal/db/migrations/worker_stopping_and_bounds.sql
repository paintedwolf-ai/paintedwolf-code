ALTER TABLE workers ADD COLUMN results_ahead INTEGER NOT NULL DEFAULT 8 CHECK (results_ahead >= 0);

-- Every stop asked for a job that had not ended. A second stop is another row;
-- one that repeats keeps its id and its first row.
CREATE TABLE worker_stops (
    worker_job_id TEXT NOT NULL REFERENCES worker_jobs(id) ON DELETE CASCADE,
    id TEXT NOT NULL CHECK (id != ''),
    requested_by TEXT NOT NULL CHECK (requested_by IN ('coordinator', 'person', 'host')),
    reason TEXT NOT NULL DEFAULT '',
    -- The worker's last message when the stop was asked for. What comes after it
    -- was sent in knowledge of the stop.
    message_seq INTEGER NOT NULL CHECK (message_seq >= 0),
    requested_at TEXT NOT NULL CHECK (requested_at != ''),
    -- Whether the stop also closes the worker once its round has settled.
    withdraws INTEGER NOT NULL DEFAULT 0 CHECK (withdraws IN (0, 1)),
    PRIMARY KEY (worker_job_id, id)
) STRICT, WITHOUT ROWID;
CREATE TRIGGER worker_stops_immutable BEFORE UPDATE ON worker_stops
BEGIN SELECT RAISE(ABORT, 'a recorded stop is immutable'); END;

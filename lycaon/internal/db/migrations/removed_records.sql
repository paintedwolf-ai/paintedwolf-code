-- What the store once held and removed. Files kept outside the store are
-- cleaned up only with a row here: a store that merely lacks a record may be
-- new, or older than the files.
CREATE TABLE removed_records (
    kind TEXT NOT NULL CHECK (kind IN (
        -- values:internal/db.RemovedKind
        'session', 'worker_job', 'worker', 'scan'
    )),
    id TEXT NOT NULL,
    PRIMARY KEY (kind, id)
) STRICT, WITHOUT ROWID;
CREATE TRIGGER removed_records_sessions AFTER DELETE ON sessions
BEGIN
    INSERT OR IGNORE INTO removed_records(kind, id) VALUES ('session', OLD.id);
END;
CREATE TRIGGER removed_records_worker_jobs AFTER DELETE ON worker_jobs
BEGIN
    INSERT OR IGNORE INTO removed_records(kind, id) VALUES ('worker_job', OLD.id);
END;
CREATE TRIGGER removed_records_workers AFTER DELETE ON workers
BEGIN
    INSERT OR IGNORE INTO removed_records(kind, id) VALUES ('worker', OLD.id);
END;
CREATE TRIGGER removed_records_code_scans AFTER DELETE ON code_scans
BEGIN
    INSERT OR IGNORE INTO removed_records(kind, id) VALUES ('scan', OLD.id);
END;

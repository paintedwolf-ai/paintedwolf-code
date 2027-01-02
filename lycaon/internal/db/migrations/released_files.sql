-- Files outside the store that a record let go. Only a name written here may be
-- cleaned up: a store that merely lacks a record may be new, or older than the
-- files. The row leaves once the files are gone.
CREATE TABLE released_files (
    kind TEXT NOT NULL CHECK (kind IN (
        -- values:internal/db.ReleasedKind
        'session', 'scan', 'worker_folder'
    )),
    -- The id the files are kept under, or the path of a worker folder.
    name TEXT NOT NULL CHECK (name != ''),
    PRIMARY KEY (kind, name)
) STRICT, WITHOUT ROWID;
CREATE TRIGGER released_files_sessions AFTER DELETE ON sessions
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name) VALUES ('session', OLD.id);
END;
CREATE TRIGGER released_files_scans AFTER DELETE ON code_scans
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name) VALUES ('scan', OLD.id);
END;
-- Before a job has a folder, its id names one that is being prepared.
CREATE TRIGGER released_files_worker_jobs AFTER DELETE ON worker_jobs
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name)
    VALUES ('worker_folder', COALESCE(NULLIF(OLD.workspace_relpath, ''), OLD.id));
END;
CREATE TRIGGER released_files_worker_job_folders AFTER UPDATE OF workspace_relpath ON worker_jobs
WHEN COALESCE(OLD.workspace_relpath, '') != '' AND NEW.workspace_relpath IS NOT OLD.workspace_relpath
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name) VALUES ('worker_folder', OLD.workspace_relpath);
END;
CREATE TRIGGER released_files_worker_lanes AFTER DELETE ON worker_workspace_preparations
WHEN OLD.preparation_ref != ''
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name) VALUES ('worker_folder', OLD.preparation_ref);
END;
CREATE TRIGGER released_files_worker_lane_folders AFTER UPDATE OF preparation_ref ON worker_workspace_preparations
WHEN OLD.preparation_ref != '' AND NEW.preparation_ref != OLD.preparation_ref
BEGIN
    INSERT OR IGNORE INTO released_files(kind, name) VALUES ('worker_folder', OLD.preparation_ref);
END;

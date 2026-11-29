CREATE TABLE recovery_storage (
    owner TEXT PRIMARY KEY,
    state TEXT NOT NULL CHECK (state IN ('compact', 'complete'))
) STRICT, WITHOUT ROWID;

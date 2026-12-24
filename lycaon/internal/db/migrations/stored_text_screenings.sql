-- What was screened again when a secret became known. An owed session has text
-- that no pass has finished with; screened is a digest of the evidence.
CREATE TABLE IF NOT EXISTS stored_text_screenings (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    screened TEXT NOT NULL,
    owed INTEGER NOT NULL CHECK (owed IN (0, 1))
) STRICT;

CREATE INDEX IF NOT EXISTS idx_stored_text_screenings_owed
    ON stored_text_screenings(session_id) WHERE owed = 1;

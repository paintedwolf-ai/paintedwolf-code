-- What each session's stored text was last screened against, as a digest of the
-- evidence that a restart restores; empty while a pass is owed. rewriting is set
-- while a pass is at the session and opens settled worker text to it. The chat's
-- root keeps in found the secrets that only memory knows, sealed with a key from
-- the credential vault, until no text is left that needs them.
CREATE TABLE IF NOT EXISTS stored_text_screenings (
    session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
    screened TEXT NOT NULL,
    rewriting INTEGER NOT NULL CHECK (rewriting IN (0, 1)),
    found BLOB
) STRICT;

CREATE INDEX IF NOT EXISTS idx_stored_text_screenings_found
    ON stored_text_screenings(session_id) WHERE found IS NOT NULL;

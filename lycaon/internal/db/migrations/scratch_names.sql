ALTER TABLE sessions ADD COLUMN scratch_name TEXT NOT NULL DEFAULT '' CHECK (
    scratch_name = '' OR (length(scratch_name) = 10 AND scratch_name NOT GLOB '*[^a-z2-7]*')
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_scratch_name ON sessions(scratch_name) WHERE scratch_name != '';

-- The application assigns a fresh random base32 name per row in bounded
-- pages. A colliding name leaves that row untouched and is retried.

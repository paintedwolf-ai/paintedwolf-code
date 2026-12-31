CREATE TABLE invocation_program_publications (
    program_id TEXT PRIMARY KEY REFERENCES invocation_programs(id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    state TEXT NOT NULL DEFAULT 'preparing' CHECK (state IN ('preparing','staged','committed','abandoned')),
    intent_json TEXT NOT NULL DEFAULT '',
    intent_digest TEXT NOT NULL DEFAULT '',
    primary_custody_start INTEGER NOT NULL DEFAULT 0 CHECK (primary_custody_start >= 0),
    chat_session_id TEXT NOT NULL DEFAULT '',
    shared_custody_start INTEGER NOT NULL DEFAULT 0 CHECK (shared_custody_start >= 0),
    materialized INTEGER NOT NULL DEFAULT 0 CHECK (materialized IN (0,1)),
    damaged_error TEXT NOT NULL DEFAULT '',
    CHECK ((chat_session_id = '') = (shared_custody_start = 0)),
    CHECK (state = 'staged' OR (primary_custody_start = 0 AND shared_custody_start = 0)),
    CHECK (materialized = 0 OR state = 'committed'),
    CHECK (damaged_error = '' OR (state = 'committed' AND materialized = 0)),
    CHECK ((state IN ('preparing','abandoned') AND intent_json = '' AND intent_digest = '') OR
           (state = 'staged' AND json_valid(intent_json) AND length(CAST(intent_json AS BLOB)) <= 1048576 AND length(intent_digest) = 64) OR
           (state = 'committed' AND intent_json = '' AND length(intent_digest) = 64))
) STRICT;

CREATE INDEX idx_program_publications_pending
    ON invocation_program_publications(program_id)
    WHERE state IN ('staged','committed') AND materialized = 0 AND damaged_error = '';

CREATE INDEX idx_program_publications_primary_custody
    ON invocation_program_publications(session_id, primary_custody_start)
    WHERE state = 'staged' AND primary_custody_start > 0;

CREATE INDEX idx_program_publications_shared_custody
    ON invocation_program_publications(chat_session_id, shared_custody_start)
    WHERE state = 'staged' AND shared_custody_start > 0;

CREATE INDEX idx_program_publications_session
    ON invocation_program_publications(session_id);

CREATE TABLE invocation_program_publication_pages (
    program_id TEXT NOT NULL REFERENCES invocation_program_publications(program_id) ON DELETE CASCADE,
    page_index INTEGER NOT NULL CHECK (page_index >= 0),
    page_json TEXT NOT NULL CHECK (json_valid(page_json) AND length(CAST(page_json AS BLOB)) <= 1048576),
    PRIMARY KEY (program_id, page_index)
) WITHOUT ROWID, STRICT;

CREATE TABLE invocation_program_publication_fallbacks (
    write_id TEXT NOT NULL CHECK (write_id <> ''),
    program_id TEXT REFERENCES invocation_program_publications(program_id) ON DELETE CASCADE,
    portion_index INTEGER NOT NULL CHECK (portion_index >= 0),
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    chat_session_id TEXT NOT NULL,
    fallback_json TEXT NOT NULL CHECK (json_valid(fallback_json) AND length(CAST(fallback_json AS BLOB)) <= 1048576),
    fallback_digest TEXT NOT NULL CHECK (length(fallback_digest) = 64),
    CHECK (program_id IS NULL OR program_id = write_id),
    PRIMARY KEY (write_id, portion_index)
) WITHOUT ROWID, STRICT;

CREATE INDEX idx_program_publication_fallbacks_session
    ON invocation_program_publication_fallbacks(session_id);

CREATE INDEX IF NOT EXISTS idx_evidence_records_custody_seq
    ON evidence_records(session_id, CAST(json_extract(line_ranges, '$.custody_seq') AS INTEGER))
    WHERE json_extract(line_ranges, '$.custody_seq') IS NOT NULL;

CREATE INDEX idx_program_publication_fallbacks_chat
    ON invocation_program_publication_fallbacks(chat_session_id);
CREATE INDEX idx_program_publication_fallbacks_program
    ON invocation_program_publication_fallbacks(program_id);

CREATE TRIGGER invocation_program_publications_no_abandon_with_fallback
BEFORE UPDATE OF state ON invocation_program_publications
WHEN NEW.state = 'abandoned'
  AND EXISTS (SELECT 1 FROM invocation_program_publication_fallbacks f WHERE f.program_id = NEW.program_id)
BEGIN
    SELECT RAISE(ABORT, 'program publication with fallback cannot be abandoned');
END;

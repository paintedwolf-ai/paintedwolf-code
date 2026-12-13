CREATE TABLE chat_grants_new (
    chat_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    checkpoint_id TEXT NOT NULL,
    delta_json TEXT NOT NULL CHECK (
        json_valid(delta_json) AND
        json_extract(delta_json, '$.kind') IN (
            'grant',
            'ask_quiet'
        )
    ),
    created_at TEXT NOT NULL,
    expires_at TEXT,
    -- Lossless native authority; the JSON columns hold only its screened display.
    authority_format TEXT NOT NULL DEFAULT '' CHECK (authority_format IN ('', 'native_approval_authority_v1')),
    authority_digest TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_digest = '') AND (authority_digest = '' OR length(authority_digest) = 64)),
    authority_body TEXT NOT NULL DEFAULT '' CHECK ((authority_format = '') = (authority_body = '') AND (authority_body = '' OR json_valid(authority_body))),
    PRIMARY KEY (chat_session_id, id)
) STRICT, WITHOUT ROWID;

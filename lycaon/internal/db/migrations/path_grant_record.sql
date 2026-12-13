CREATE TABLE chat_grants_new (
    chat_session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    id TEXT NOT NULL,
    checkpoint_id TEXT NOT NULL,
    delta_json TEXT NOT NULL CHECK (
        json_valid(delta_json) AND
        json_extract(delta_json, '$.kind') IN (
            'generic_grant',
            'socket_chat',
            'direct_ip_chat',
            'local_listen_chat',
            'loopback_connect_chat',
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

INSERT INTO chat_grants_new (chat_session_id, id, checkpoint_id, delta_json, created_at, expires_at, authority_format, authority_digest, authority_body)
SELECT chat_session_id, id, checkpoint_id, delta_json, created_at, expires_at, authority_format, authority_digest, authority_body
FROM chat_grants;

DROP TABLE chat_grants;
ALTER TABLE chat_grants_new RENAME TO chat_grants;
CREATE INDEX idx_chat_grants_id ON chat_grants(id);

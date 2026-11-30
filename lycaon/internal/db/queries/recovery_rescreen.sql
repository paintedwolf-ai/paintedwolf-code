-- name: EnableMessagesFTSSecureDelete :exec
INSERT INTO messages_fts(messages_fts, rank) VALUES('secure-delete', 1);

-- name: EnableEvidenceFTSSecureDelete :exec
INSERT INTO evidence_fts(evidence_fts, rank) VALUES('secure-delete', 1);

-- name: RescreenPendingMessageEvents :exec
UPDATE event_outbox
SET data_json = json_set(
    data_json, '$.message',
    json_set(json(CAST(sqlc.arg(message_data) AS TEXT)), '$.seq', json_extract(data_json, '$.seq'))
)
WHERE topic = sqlc.arg(topic)
  AND session_id = CAST(sqlc.arg(target_session_id) AS TEXT)
  AND CASE WHEN json_valid(data_json) THEN json_extract(data_json, '$.message.id') END = CAST(sqlc.arg(message_id) AS TEXT);

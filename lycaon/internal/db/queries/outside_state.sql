-- What others change for a session: the chat's mode, a person's approval anywhere in
-- the chat, and the results of jobs and workers that the session is or was owed.
-- name: SessionOutsideState :one
SELECT CAST(COALESCE(chat.mode, '') AS TEXT) AS mode,
       CAST(COALESCE((SELECT MAX(r.ordinal) FROM sessions member
           JOIN checkpoints c ON c.session_id = member.id
           JOIN checkpoint_resolution_ordinals r ON r.checkpoint_id = c.id
           WHERE member.root_session_id = chat.id AND c.status = 'approved' AND c.resolved_by = 'human'), 0) AS INTEGER) AS approval,
       CAST((SELECT COUNT(*) FROM owed_results owed WHERE owed.session_id = own.id) AS INTEGER) AS results,
       CAST(COALESCE((SELECT MAX(owed.opened_at) FROM owed_results owed WHERE owed.session_id = own.id), '') AS TEXT) AS latest_result
FROM sessions own
JOIN sessions chat ON chat.id = own.root_session_id
WHERE own.id = sqlc.arg(session_id);

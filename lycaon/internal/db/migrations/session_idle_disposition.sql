ALTER TABLE sessions ADD COLUMN idle_disposition TEXT CHECK (idle_disposition IS NULL OR (status = 'idle' AND idle_disposition IN (
    -- codegen:SessionIdleDisposition:start
    'completed', 'user_stopped', 'turn_error', 'interrupted'
    -- codegen:SessionIdleDisposition:end
)));

-- An interrupted turn does not record whether the person or the engine stopped
-- it, so only failures are carried over.
UPDATE sessions SET idle_disposition = 'turn_error'
WHERE status = 'idle' AND id IN (
    SELECT head.session_id FROM session_turn_heads head
    JOIN turns turn ON turn.id = head.turn_id
    WHERE turn.status = 'failed'
);

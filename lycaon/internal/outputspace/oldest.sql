-- What a chat may give up, the longest kept first. Nothing goes that was kept
-- since the last model step but one began: a call may use what the step before
-- it returned. What a program still writes or publishes stays too.
SELECT o.id, o.retained_bytes
FROM invocation_receipts i
JOIN invocation_programs p ON p.parent_receipt_id = i.id
JOIN invocation_program_outputs o ON o.program_id = p.id
WHERE i.session_id = ?1
  AND o.state = 'present'
  AND o.retained_bytes > 0
  AND p.settled_at IS NOT NULL
  AND NOT EXISTS (
      SELECT 1 FROM invocation_program_publications w
      WHERE w.program_id = p.id AND w.materialized = 0 AND w.damaged_error = ''
        AND w.state IN (
            -- codegen:ProgramPublicationState.unfinished:start
            'preparing', 'staged', 'committed'
            -- codegen:ProgramPublicationState.unfinished:end
        ))
  AND unixepoch(o.created_at, 'subsec') < (
      SELECT unixepoch(m.ts, 'subsec') FROM messages m
      WHERE m.session_id = ?1 AND m.role = 'assistant' AND m.tool_calls_json <> ''
      ORDER BY m.ord DESC LIMIT 1 OFFSET 1)
ORDER BY unixepoch(o.created_at, 'subsec'), o.id

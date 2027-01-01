SELECT p.id, p.state, p.status_code, p.stop_code, p.detail_ref, COALESCE(p.settled_at, ''),
       COALESCE((SELECT e.id FROM invocation_program_executions e
         WHERE e.program_id = p.id AND e.owner_invoked = 1 AND e.id <> p.root_execution_id
         ORDER BY e.ordinal DESC LIMIT 1), '')
FROM invocation_programs p
WHERE p.id IN (SELECT value FROM json_each(?))

SELECT o.program_id, o.session_id, o.root_session_id, o.turn_id, o.objective_id, o.check_id,
       o.tool_call_id, o.tool_name, o.run_disposition,
       o.artifact_kind, o.artifact_identity, o.artifact_version,
       o.predicate_kind, o.predicate_checker, o.predicate_selector, o.predicate_expected,
       o.display_name, o.declared_at, o.admitted_at,
       p.state, p.status_code, p.stop_code, p.detail_ref, COALESCE(p.settled_at, ''),
       (SELECT COUNT(*) FROM invocation_program_executions e
         WHERE e.program_id = o.program_id AND e.owner_invoked = 1 AND e.id <> p.root_execution_id),
       COALESCE((SELECT e.id FROM invocation_program_executions e
         WHERE e.program_id = o.program_id AND e.owner_invoked = 1 AND e.id <> p.root_execution_id
         ORDER BY e.ordinal DESC LIMIT 1), '')
FROM invocation_program_objectives o
JOIN invocation_programs p ON p.id = o.program_id
WHERE (o.root_session_id = ? OR o.session_id = ?)
  AND p.state NOT IN (
    -- codegen:InvocationProgramState.active:start
    'running', 'waiting'
    -- codegen:InvocationProgramState.active:end
  )
  AND NOT EXISTS (SELECT 1 FROM verification_settlements s WHERE s.program_id = o.program_id)
ORDER BY COALESCE(p.settled_at, o.admitted_at) ASC, o.program_id ASC

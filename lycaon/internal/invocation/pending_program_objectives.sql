SELECT o.program_id, o.session_id, o.root_session_id, o.turn_id, o.objective_id, o.check_id,
       o.tool_call_id, o.tool_name, o.run_disposition,
       o.artifact_kind, o.artifact_identity, o.artifact_version,
       o.predicate_kind, o.predicate_checker, o.predicate_selector, o.predicate_expected,
       o.display_name, o.declared_at, o.admitted_at
FROM invocation_program_objectives o
JOIN invocation_programs p ON p.id = o.program_id
WHERE (o.root_session_id = ? OR o.session_id = ?)
  AND p.state IN (
    -- codegen:InvocationProgramState.active:start
    'running', 'waiting'
    -- codegen:InvocationProgramState.active:end
  )
  AND NOT EXISTS (SELECT 1 FROM verification_settlements s WHERE s.program_id = o.program_id)
ORDER BY o.admitted_at ASC, o.program_id ASC

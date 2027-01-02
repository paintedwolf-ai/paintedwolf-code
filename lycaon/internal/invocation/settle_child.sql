UPDATE invocation_program_executions SET state=?,owner_invoked=?,status_code=?,stop_code=?,host_stop_code=?,output_publishable=?,complete=?,publication_eligible=?,publication_basis=?,failure_handled=?,effect_certainty=?,evidence_kind=?,evidence_ref=?,owner_ref=?,recovery_ref=?,held_version_id=?,accepted_revision=?,published_revision=?,detail_ref=?,job_handle=?,conflict_path=?,conflict_expected_revision=?,conflict_observed_revision=?,statements_json=?,settled_at=? WHERE id=? AND state IN (
  -- codegen:InvocationExecutionState.active:start
  'prepared', 'waiting', 'running'
  -- codegen:InvocationExecutionState.active:end
)

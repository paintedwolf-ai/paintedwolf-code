UPDATE invocation_program_executions SET consumer_closed=1
 WHERE program_id=? AND parent_execution_id=? AND consumer_closed=0 AND state IN (
   -- codegen:InvocationExecutionState.exited:start
   'completed', 'failed'
   -- codegen:InvocationExecutionState.exited:end
 )
 AND stop_code='' AND host_stop_code='' AND conflict_path=''
 AND id IN (SELECT value FROM json_each(?))

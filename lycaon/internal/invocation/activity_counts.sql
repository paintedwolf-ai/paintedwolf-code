WITH outcomes AS (
 SELECT ordinal,node_id,operation_id,scope_json,id,state,effect_certainty,consumer_closed,
 CASE
   WHEN state NOT IN (
     -- codegen:InvocationExecutionState.exited:start
     'completed', 'failed'
     -- codegen:InvocationExecutionState.exited:end
   ) THEN 0
   WHEN conflict_path<>'' OR stop_code<>'' OR host_stop_code<>'' THEN 1
   WHEN consumer_closed OR (state='completed' AND complete AND publication_eligible) THEN 0
   WHEN state='failed' OR COALESCE(status_code,0)<>0 THEN 1
   ELSE 0
 END AS failed,
 complete AND COALESCE(status_code,0)<>0 AND conflict_path='' AND stop_code='' AND host_stop_code='' AS utility_exit
 FROM invocation_program_executions WHERE program_id=?
 )
 SELECT min(ordinal),count(*),
 sum(state IN (
   -- codegen:InvocationExecutionState.proceeding:start
   'prepared', 'running'
   -- codegen:InvocationExecutionState.proceeding:end
 )),sum(state='waiting'),sum(failed),
 sum(state='interrupted'),sum(state='refused'),
 sum(effect_certainty IN (
   -- codegen:InvocationEffectCertainty.uncertain:start
   'attempted', 'unknown'
   -- codegen:InvocationEffectCertainty.uncertain:end
 )),sum(effect_certainty='completed'),
 sum(consumer_closed),sum(failed AND utility_exit)
 FROM outcomes
 GROUP BY node_id,operation_id,scope_json,CASE WHEN operation_id=? THEN id ELSE '' END ORDER BY min(ordinal)

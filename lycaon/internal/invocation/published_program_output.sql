 AND (o.stream NOT IN (
   -- codegen:InvocationOutputStream.awaits_publication:start
   'stdout', 'stderr', 'effects', 'detail'
   -- codegen:InvocationOutputStream.awaits_publication:end
 ) OR NOT EXISTS (SELECT 1 FROM invocation_program_publications pub WHERE pub.program_id=o.program_id AND pub.state<>'committed'))

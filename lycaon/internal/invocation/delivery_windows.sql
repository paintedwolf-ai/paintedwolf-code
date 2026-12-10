SELECT o.reference,o.preview,o.preview_truncated,o.complete,length(CAST(o.preview AS BLOB)),json_extract(o.blob_json,'$.Size'),f.reference,json_extract(f.blob_json,'$.Size'),f.complete FROM invocation_program_outputs o JOIN invocation_program_outputs f ON f.program_id=o.program_id AND f.execution_id IS NULL AND f.stream IN (
  -- codegen:InvocationOutputStream.process:start
  'stdout', 'stderr'
  -- codegen:InvocationOutputStream.process:end
) AND o.reference='output:program:'||f.program_id||':window:'||f.stream WHERE o.program_id=? AND o.execution_id IS NULL AND o.stream='detail' AND o.reference IN (?,?)

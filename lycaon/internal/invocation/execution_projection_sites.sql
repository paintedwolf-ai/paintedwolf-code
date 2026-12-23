SELECT e.ordinal,n.source_unit_id,n.start_byte,n.end_byte,n.line,n.column_number
FROM invocation_program_executions e JOIN invocation_program_nodes n ON n.program_id=e.program_id AND n.node_id=e.node_id
WHERE e.program_id=? AND

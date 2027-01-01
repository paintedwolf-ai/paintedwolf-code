UPDATE invocation_receipts SET invoked = NULL, failure_retryable = 0
WHERE status IN ('running', 'interrupted');
UPDATE messages SET tool_result_json = json_set(tool_result_json, '$.invocation.invoked', json('null'))
WHERE json_valid(tool_result_json)
  AND json_extract(tool_result_json, '$.invocation.status') IN ('running', 'interrupted');
UPDATE messages SET tool_result_json = json_set(tool_result_json, '$.invocation.failure.retryable', json('false'))
WHERE json_valid(tool_result_json)
  AND json_extract(tool_result_json, '$.invocation.status') = 'interrupted'
  AND json_type(tool_result_json, '$.invocation.failure') = 'object';
DELETE FROM compaction_views WHERE instr(view_json, '"interrupted"') > 0;

SELECT id, status, plan_json FROM extension_operations WHERE status IN (
  -- codegen:ExtensionOperationStatus.pending:start
  'prepared', 'files_applied'
  -- codegen:ExtensionOperationStatus.pending:end
) ORDER BY created_at, id

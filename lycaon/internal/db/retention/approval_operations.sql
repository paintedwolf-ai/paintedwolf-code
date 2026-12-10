DELETE FROM approval_operations WHERE rowid IN (
  SELECT rowid FROM approval_operations
  WHERE status IN (
    -- codegen:ApprovalOperationStatus.purgeable:start
    'committed', 'rolled_back'
    -- codegen:ApprovalOperationStatus.purgeable:end
  ) AND created_at < ?
  ORDER BY rowid LIMIT ?
)

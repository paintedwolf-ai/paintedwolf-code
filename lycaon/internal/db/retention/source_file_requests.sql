DELETE FROM source_file_requests WHERE rowid IN (
  SELECT rowid FROM source_file_requests
  WHERE state IN (
    -- codegen:SourceFileRequestState.purgeable:start
    'completed', 'canceled'
    -- codegen:SourceFileRequestState.purgeable:end
  ) AND COALESCE(completed_at, created_at) < ?
  ORDER BY rowid LIMIT ?
)

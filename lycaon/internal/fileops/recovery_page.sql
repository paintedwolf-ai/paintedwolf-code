 FROM source_file_requests WHERE state IN (
   -- codegen:SourceFileRequestState.recoverable:start
   'queued', 'running', 'failed', 'interrupted'
   -- codegen:SourceFileRequestState.recoverable:end
 ) AND id>? ORDER BY id LIMIT ?

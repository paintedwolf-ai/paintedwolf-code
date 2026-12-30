 FROM source_file_requests WHERE project_id=? AND person_id=? ORDER BY CASE WHEN state IN (
   -- codegen:SourceFileRequestState.active:start
   'queued', 'running'
   -- codegen:SourceFileRequestState.active:end
 ) THEN 0 ELSE 1 END,strftime('%Y-%m-%dT%H:%M:%f', COALESCE(completed_at, created_at)) DESC,CASE WHEN instr(COALESCE(completed_at, created_at), '.') > 0 THEN COALESCE(completed_at, created_at) ELSE substr(COALESCE(completed_at, created_at), 1, 19) || '.000000000Z' END DESC,id LIMIT 100

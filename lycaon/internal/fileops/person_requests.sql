 FROM source_file_requests WHERE project_id=? AND person_id=? ORDER BY CASE WHEN state IN (
   -- codegen:SourceFileRequestState.active:start
   'queued', 'running'
   -- codegen:SourceFileRequestState.active:end
 ) THEN 0 ELSE 1 END,strftime('%Y-%m-%dT%H:%M:%f', COALESCE(completed_at, created_at)) DESC,COALESCE(completed_at, created_at) DESC,id LIMIT 100

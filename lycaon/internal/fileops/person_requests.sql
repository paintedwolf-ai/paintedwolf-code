 FROM source_file_requests WHERE project_id=? AND person_id=? ORDER BY CASE WHEN state IN (
   -- codegen:SourceFileRequestState.active:start
   'queued', 'running'
   -- codegen:SourceFileRequestState.active:end
 ) THEN 0 ELSE 1 END,CASE WHEN COALESCE(completed_at, created_at) LIKE '%Z' THEN substr(COALESCE(completed_at, created_at), 1, 19) ELSE strftime('%Y-%m-%dT%H:%M:%S', COALESCE(completed_at, created_at)) END DESC,CASE WHEN substr(COALESCE(completed_at, created_at), 20, 1) = '.' THEN substr(rtrim(COALESCE(completed_at, created_at), 'Z') || '000000000', 21, 9) ELSE '000000000' END DESC,id LIMIT 100

SELECT id, project_id, kind, status, plan_json FROM source_mutations
WHERE kind='delete'
ORDER BY created_at ASC, id ASC

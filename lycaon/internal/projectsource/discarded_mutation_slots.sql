SELECT id, project_id, kind, status, plan_json FROM source_mutations
WHERE kind IN ('delete','restore')
ORDER BY created_at ASC, id ASC

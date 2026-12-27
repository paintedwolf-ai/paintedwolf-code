SELECT id, status, plan_json FROM source_mutations
WHERE CASE WHEN json_valid(plan_json) THEN json_extract(plan_json,'$.disposal')='discard' AND json_type(plan_json,'$.native_trash') IS NOT NULL ELSE 1 END
ORDER BY created_at ASC, id ASC

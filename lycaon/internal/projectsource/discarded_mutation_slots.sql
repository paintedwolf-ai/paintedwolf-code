WITH candidates AS (
  SELECT id, project_id, kind, status, plan_json, created_at,
    CASE WHEN kind='restore' AND status<>'committed' AND json_valid(plan_json)
      THEN json_extract(plan_json, '$.native_trash.recovery_key')
    END AS recovery_key
  FROM source_mutations
  WHERE kind IN ('delete','restore')
)
SELECT id, project_id, kind, status, plan_json,
  CASE WHEN recovery_key IS NOT NULL AND NOT EXISTS (
    SELECT 1 FROM source_mutations m WHERE m.id=candidates.recovery_key
  ) THEN recovery_key END
FROM candidates
ORDER BY created_at ASC, id ASC

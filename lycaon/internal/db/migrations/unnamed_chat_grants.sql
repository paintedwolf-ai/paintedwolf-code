-- Chat leases a local socket card saved without naming them: write access to
-- the service's folders, and direct network access described as this action's.
DELETE FROM chat_grants
WHERE json_extract(delta_json, '$.grant.coverage') = 'writes required by the reviewed local service'
   OR (json_extract(delta_json, '$.grant.predicate.category') = 'direct_ip'
       AND EXISTS (
           SELECT 1
           FROM checkpoints AS card,
                json_each(CASE WHEN json_valid(card.payload_json) THEN card.payload_json ELSE '{}' END,
                          '$.approval_plan.subject.targets') AS target
           WHERE card.id = chat_grants.checkpoint_id
             AND json_extract(target.value, '$.kind') = 'socket'));

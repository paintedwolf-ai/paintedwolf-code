-- Chat leases for one command's network that name no folder. Their card did not
-- say which folder the command runs in, so they hold nowhere.
DELETE FROM chat_grants
WHERE json_extract(delta_json, '$.grant.predicate.category') = 'egress_command'
  AND COALESCE(json_extract(delta_json, '$.grant.predicate.working_dir'), '') = '';

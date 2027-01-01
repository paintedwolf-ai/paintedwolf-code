## Workflow compose

Compose a workflow for this session when the user wants to:

- Skip phases (hotfix, confirm-skip-research)
- Extend `plan@1.0.0` with a custom phase mix
- Check a manifest with `check_only` before it is stored

After compose succeeds, **paraphrase** `coordinator_brief` from the host context, then propose it with its `workflow_id` and `workflow_version`. The user starts it.

Prefer a bundled template, as `template_id` with `params`. {% if can_read.workflows %}List them with `sqlite3 -readonly {{ coordination_records }} "SELECT id, source, name, summary, parameters FROM workflows"`; do not invent an id.{% else %}Do not invent an id.{% endif %}{% if can_write.workflow_compositions_insert %}

{% include "partials/act-compose-workflow.md" %}{% endif %}{% if can_write.workflow_proposals_insert %}

{% include "partials/act-propose-workflow.md" %}{% endif %}

Use `/plan` or start bundled `plan@1.0.0` when the user wants the **full** plan workflow — do not compose a session manifest for the standard plan path.

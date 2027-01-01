## Workflow compose

Compose a workflow for this session when the user wants to:

- Skip phases (hotfix, confirm-skip-research)
- Extend `plan@1.0.0` with a custom phase mix
- Check a manifest with `check_only` before it is stored

After compose succeeds, **paraphrase** `coordinator_brief` from the host context, then propose it with its `workflow_id` and `workflow_version`. The user starts it.

Prefer a bundled template, as `template_id` with `params`. Do not invent an id.{% if can_write.workflow_compositions_insert %}

{% include "partials/act-compose-workflow.md" %}{% endif %}{% if can_write.workflow_proposals_insert %}

{% include "partials/act-propose-workflow.md" %}{% endif %}{% if can_write.workflow_saves_insert %}

When the user wants to keep the workflow in the project: {% include "partials/act-save-workflow.md" %}{% endif %}

Use `/plan` or start bundled `plan@1.0.0` when the user wants the **full** plan workflow — do not compose a session manifest for the standard plan path.

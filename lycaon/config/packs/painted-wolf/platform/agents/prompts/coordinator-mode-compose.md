## Workflow compose

Compose a workflow for this chat when the user wants to:

- Skip phases (hotfix, confirm-skip-research)
- Extend `plan@1.0.0` with a custom phase mix
- Check a workflow before it is kept

{% if can_write.workflow_compositions_insert %}{% include "partials/act-compose-workflow.md" %}

Prefer a template, and do not invent the name of one.

{% endif %}After that, **paraphrase** `coordinator_brief` from the host context.{% if can_write.workflow_proposals_insert %} Then propose the workflow with {% include "partials/act-propose-workflow.md" %}{% endif %} Wait for the user's Start action.{% if can_write.workflow_saves_insert %}

When the user wants to keep the workflow in the project, save it with {% include "partials/act-save-workflow.md" %}{% endif %}

Use `/plan` or start bundled `plan@1.0.0` when the user wants the **full** plan workflow — do not compose a session manifest for the standard plan path.

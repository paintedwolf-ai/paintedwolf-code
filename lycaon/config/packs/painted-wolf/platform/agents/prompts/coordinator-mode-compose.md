## Workflow compose

Use `workflow_compose_from_template` or `workflow_compose` when the user wants to:

- Skip phases (hotfix, confirm-skip-research)
- Extend `plan@1.0.0` with a custom phase mix
- Vet a manifest with `dry_run: true` before upsert

After compose succeeds, **paraphrase** `coordinator_brief` from the host context, then call **`state_start`** with the session workflow id and version to publish the proposal. Wait for the human Start action.

Prefer `workflow_compose_from_template` for bundled ids. {% if coordination_records %}List the ids with `sqlite3 -readonly {{ coordination_records }} "SELECT id, source, summary FROM workflows"`; do not invent one.{% elif profile_has_workflow_catalog_summaries %}List the ids with `workflow_catalog_summaries`; do not invent one.{% else %}Do not invent template names.{% endif %}

Use `/plan` or start bundled `plan@1.0.0` when the user wants the **full** plan workflow — do not compose a session manifest for the standard plan path.

{% if planned_work %}Start the planned workers together in one statement, a row for each `workflow_work_id`:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO workers(workflow_work_id) VALUES
  ('WORK_ID'),
  ('WORK_ID');
SQL
```

Leave `agent_type`, `scope` and `brief` out when the host supplies them from the plan; add `shared_context` for extra context.{% else %}Start workers together in one statement, a row for each:

```sh
sqlite3 {{ coordination_records }} <<'SQL'
INSERT INTO workers(name, agent_type, scope, brief) VALUES
  ('NAME', 'AGENT', json_object('mode', 'read'),
    json_object('goal', 'GOAL', 'done_when', json_array('WHEN IT IS DONE'))),
  ('NAME', 'AGENT', json_object('mode', 'read'),
    json_object('goal', 'GOAL', 'done_when', json_array('WHEN IT IS DONE')));
SQL
```

Put your own words in place of the capitals, an agent of the roster for `AGENT`, and double any `'` inside text. `brief` takes only these keys: {{ row_form.workers_brief }} (inside `brief`, not columns; put steps of the work in `goal` or `done_when`). `scope` takes only these keys: {{ row_form.workers_scope }}.{% if has_workspace_roots %} A worker that changes files needs `json_object('mode', 'write', 'paths', json_array('PATH'))` as its scope.{% endif %} Name further columns when they are needed: `workflow_work_id` (planned leg or review question; leave out `agent_type`, `scope` and `brief` when the host supplies them), `files` ({{ row_form.workers_files }}), `after_workers` ({{ row_form.workers_after_workers }}; names whose changes must land first), `shared_context`, `results_ahead` (how many results it may deliver before it waits for you), and `review_of` with the handle of a result to review.{% if session_scratch_dir %} An existing file or folder of your `$scratch` in `files` or `brief`'s `context_refs`, such as `$scratch/notes.md`, is copied into the worker's own scratch before it begins. This happens only at the start, and never for a reviewer.{% endif %} A review needs an agent that reads and a scope that reads, and none of `after_workers` or `base_overlay_id`.{% if has_workspace_roots %} To start from a result that has not landed, name it in a write scope as `base_overlay_id`; that excludes `after_workers`.{% endif %}

At most: {% for limit in worker_start_limits %}{% if not forloop.First %}, {% endif %}`{{ limit.field }}` {% if limit.entries %}{{ limit.entries }} entries{% if limit.characters %} of {% endif %}{% endif %}{% if limit.characters %}{{ limit.characters }} characters{% endif %}{% endfor %}.{% endif %}
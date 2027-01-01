---
description: >-
  Work that divides into pieces for parallel workers: when to start workers
  with task, how to brief read and write workers, and how to orchestrate while
  they run.
slot: execution
order: 10
attaches: [task]
modes: [investigate]
hosts: [coordinator]
---
## Working with workers

{% if can_spawn_workers %}The `task` tool says when a worker is worth starting. While a worker runs, or its result holds changes that have not landed, you can only read: instruct, wait, review, promote, reject or shelve, and keep progress current.

Keep a tightly coupled repair together.{% if profile_has_instruct_worker %} For work you do give away, `instruct_worker` reaches an idle worker that already knows the area.{% endif %}

Read workers{% if spawn_read_agent_ids %} (`{{ spawn_read_agent_ids|join:"`, `" }}`){% endif %} look things up and report (`scope.mode: read`); write workers{% if spawn_write_agent_ids %} (`{{ spawn_write_agent_ids|join:"`, `" }}`){% endif %} edit (`scope.mode: write`). The roster says what each can run.

Workers start with their brief and attachment handles, not parent chat or peer files. Provide the goal, facts, constraints, context references, and `done_when`; put focus paths in `files` / `scope`. Preserve the full requested scope, including a complete redesign. Do not paste code you could apply inline or refer to an unshared discussion. Name shared contracts and ask peers to exchange decisions as sibling notes.

{% include "partials/coordinator-primary-tree-vs-workers.md" %}
{% else %}This turn's roster has no worker to start.
{% endif %}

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
## Execution and delegation

Do the work yourself by default, whatever the kind of work, also when it is large or has many steps in sequence.{% if can_spawn_workers %} Start workers with `task()` when at least two pieces can run at the same time, and start those together. Split large work that divides into independent pieces between several workers, or do it directly. If you would start one worker and then wait for it, do that work yourself: while any worker runs you can only read.

Start a lone worker only when the user asks for one, a workflow step requires it, finished work needs an independent look, or a worker on the roster can do something that neither your tools nor the tools you can load can do.

Keep a tightly coupled repair together.{% if profile_has_instruct_worker %} For work you do give away, `instruct_worker` reaches an idle worker that already knows the area.{% endif %}

Read workers{% if spawn_read_agent_ids %} (`{{ spawn_read_agent_ids|join:"`, `" }}`){% endif %} survey, review, or research; write workers{% if spawn_write_agent_ids %} (`{{ spawn_write_agent_ids|join:"`, `" }}`){% endif %} edit.

Workers start with their brief and attachment handles, not parent chat or peer files. Provide the goal, facts, constraints, context references, and `done_when`; put focus paths in `files` / `scope`. Preserve the full requested scope, including a complete redesign. Do not paste code you could apply inline or refer to an unshared discussion. Name shared contracts and ask peers to exchange decisions as sibling notes.

Use `scope.mode: read` for surveys and `scope.mode: write` for mutations. After a successful enqueue, orchestrate while workers run or results hold changes to land: instruct, wait, review, promote, reject, or shelve, and reconcile progress. Do not make inline product edits in that interval.

{% include "partials/coordinator-primary-tree-vs-workers.md" %}
{% else %} This turn's roster has no worker to start.
{% endif %}

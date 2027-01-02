---
description: >-
  How to start and brief read and write workers in one statement, which
  agents the roster offers, and the limits on a start.
slot: procedures
order: 6
attaches: [workers.insert]
hosts: [coordinator]
---
#### Starting workers

{% if can_spawn_workers %}{% include "partials/act-start-worker.md" %}

{% if spawn_read_agent_ids %}Workers that look things up and report: `{{ spawn_read_agent_ids|join:"`, `" }}`. {% endif %}{% if spawn_write_agent_ids %}Workers that change files: `{{ spawn_write_agent_ids|join:"`, `" }}`. {% endif %}The roster says what each can run: ask a worker for nothing beyond that, and do yourself what none of them can. {% if root_count > 1 %}Write paths as the host shows them, `@folder/path` for a file outside the session folder. {% endif %}Up to {{ max_in_flight }} run at once. A statement starts all of its workers or none; repair it and run it again when it is refused.

A worker sees its brief and the files, not this chat or what another worker has not landed. Give the goal, the facts that it cannot find out, the limits that the user set, and when it is done. Keep the full scope that was asked for, including a complete redesign. Put an agreement between workers into `shared_context` of each. Pass findings, not your judgment of them, and do not paste code that you could apply yourself. Pick unspecified names and other routine defaults yourself.
{% else %}This turn's roster has no worker to start.
{% endif %}

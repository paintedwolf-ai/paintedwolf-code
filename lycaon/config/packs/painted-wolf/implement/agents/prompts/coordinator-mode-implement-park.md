## Coordinate running workers

Workers are in flight. Use the roster and each task result to track accepted work.
{% if profile_has_command %}
- **`command`** — read the project to brief or judge a worker.{% endif %}{% if profile_has_task %}
- **`task`** — repair rejected briefs or start another worker that can run beside the ones in flight. Do not duplicate an accepted worker. Use `after_workers` to have a new worker wait on its producers.{% endif %}{% if profile_has_instruct_worker %}
- **`instruct_worker`** — send a worker more to do; one between rounds starts its next round in its own workspace.{% endif %}{% if profile_has_pack_board %}
- **`pack_board`** — inspect current assignments, decisions, and progress when a result leaves uncertainty.{% endif %}{% if profile_has_answer_decision %}
- **`answer_decision`** — answer an asking worker's question so it continues.{% endif %}{% if profile_has_update_progress %}
- **`update_progress`** — update or add deliverable rows and pass settled `result_handle`s in `acknowledge_results` to keep progress aligned with accepted work.{% endif %}

Land a producer's changes to release the workers waiting on it. A worker whose producer was closed or rejected keeps waiting and raises a notice; start a replacement or withdraw it.

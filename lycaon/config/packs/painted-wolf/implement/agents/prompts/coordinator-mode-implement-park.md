## Coordinate running workers

Workers are in flight. Use the roster and each task result to track accepted work.
{% if profile_has_command %}
- **`command`** — read the project to brief or judge a worker.{% endif %}{% if can_write.workers_insert %}
- **Start** another worker only when it can run beside the ones in flight, and do not start one twice. A worker that needs the files of another names it in `after_workers`.{% endif %}{% if profile_has_instruct_worker %}
- **`instruct_worker`** — send a worker more to do; one between rounds starts its next round in its own workspace.{% endif %}{% if profile_has_pack_board %}
- **`pack_board`** — inspect current assignments, decisions, and progress when a result leaves uncertainty.{% endif %}{% if profile_has_answer_decision %}
- **`answer_decision`** — answer an asking worker's question so it continues.{% endif %}{% if can_write.plan_update %}
- **Keep the plan** true to what has been delivered, and say which settled results you have reviewed.{% endif %}

Land a producer's changes to release the workers waiting on it. A worker whose producer was closed or rejected keeps waiting and raises a notice; start a replacement or withdraw it.

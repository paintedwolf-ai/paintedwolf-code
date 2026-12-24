# Workers and their results

{% if can_read.workers %}Run these on the session records.

{% if is_coordinator %}Workers that need you come first:{% else %}Your own row:{% endif %}

```sql
SELECT worker_id, name, state, reason, about, latest_task_id FROM workers ORDER BY attention_rank IS NULL, attention_rank, updated_at, worker_id LIMIT 20
```

What a worker was told and what it asked, in order:

```sql
SELECT round, seq, from_actor, text, needs_reply, overlay_id, result_handle FROM worker_rounds WHERE worker_id = 'WORKER_ID' ORDER BY round, seq
```

Its report, with `latest_task_id` as the task:

```sql
SELECT leg_status, brief, findings, remaining_risk, coverage_gaps, verification, error FROM worker_reports WHERE task_id = 'TASK_ID'
```

The paths it worked on:

```sql
SELECT root_id, path, kind FROM worker_paths WHERE task_id = 'TASK_ID' ORDER BY path
```

The paths its result changes, with `overlay_id` from its rounds:

```sql
SELECT root_id, path, change_kind, complete FROM overlay_paths WHERE overlay_id = 'OVERLAY_ID' ORDER BY path
```

Paths that are reserved now, and the task that holds each:

```sql
SELECT path, task_id, leg_label FROM path_reservations ORDER BY path
```

Findings that workers shared, newest first:

```sql
SELECT seq, agent, summary, ref FROM shared_findings ORDER BY seq DESC LIMIT 20
```
{% else %}The workers' records are not readable here.{% endif %}

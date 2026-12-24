# Commands of this session

{% if can_read.process_details %}Run these on the session records.

Which commands ran, the newest first. `ended_at` is empty while a command still runs:

```sql
SELECT id AS command_id, command, exit_code, signal, reason, failure, started_at, ended_at FROM process_details ORDER BY started_at DESC LIMIT 20
```

What one printed, in order:

```sql
SELECT seq, text FROM output WHERE task_id = 'COMMAND_ID' ORDER BY seq
```

The host keeps output only while it runs, and only up to a limit. Exit status 3 means that a part is gone.

When a command failed, first see whether its connections were allowed. `allowed` is 1 when the rules let the connection start; it says nothing about the answer:

```sql
SELECT host, port, allowed, outcome, response_status, dial_error, attempts FROM network WHERE task_id = 'COMMAND_ID'
```

Then see whether the sandbox is a likely cause. An empty `boundary_refusal` means that nothing points to it:

```sql
SELECT boundary_refusal, network_mode, local_listen, loopback_connect, process_control FROM confinement WHERE task_id = 'COMMAND_ID'
```

```sql
SELECT operation, target, process, recovery, count FROM sandbox_refusals WHERE task_id = 'COMMAND_ID'
```{% else %}The records of commands are not readable here.{% endif %}

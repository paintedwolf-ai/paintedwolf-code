# Sandbox and local services

{% if can_read.sandbox_roots %}Run these on the session records. They describe the sandbox when you ask, so ask again after a permission or a service changed.

Which folders commands can read or write, and why:

```sql
SELECT path, access, source FROM sandbox_roots ORDER BY access, path
```

Which permissions are granted, and which can be requested:

```sql
SELECT name, state, scope, ask_required FROM grants ORDER BY name
```

Which programs and services of this machine commands can use:

```sql
SELECT id, kind, status, connection_mode, access_policy, required_grant FROM host_resources ORDER BY kind, id
```

Which ports the programs of this session listen on, and the job behind each. The ports of other programs are listed only in a command that was granted `process_control`:

```sql
SELECT port, protocol, address, owned, job_id FROM listening_ports ORDER BY port
```

When a program cannot connect, first look for its port. A port that is not listed can still be open in a program outside this session. Then read `grants` and `host_resources` for what the connection needs.{% else %}The sandbox's records are not readable here.{% endif %}

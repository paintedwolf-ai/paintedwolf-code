## Routing turn

{% if has_file_tools %}
Read the latest result of a read worker. Start read workers only for gaps it did not cover — {% if profile_has_task %}`task(agent_type=…)`{% else %}read workers{% endif %} with **`scope.mode: read`**.

{% include "partials/coordinator-parallel-read-scout-fanout.md" %}

{% if profile_has_command %}- unscoped `ls` at `.` in `command` when layout is unknown — never `cat` a directory.
{% endif %}
- **`Scan: complete`** → read it with `scan_summary`.{% if profile_has_scan_pack %} Run `scan_pack` only when the board shows `failed` or `stale`.{% endif %}
{% if profile_has_wait %}- End: **`wait(timeout_ms=120000–300000, conditions=[{kind: next_worker_done}])`** for a wave of any width; switch to **`wait(timeout_ms=900000–1800000, conditions=[{kind: all_workers_idle}])`** only when the workers answer one question together and no single envelope is actionable alone.{% endif %}
{% endif %}

## Routing turn

{% if has_file_tools %}
Read the latest scout envelope. Dispatch read scouts only for gaps it did not cover — {% if profile_has_task %}`task(agent_type=…)`{% else %}read workers{% endif %} with **`scope.mode: read`**.

{% include "partials/coordinator-parallel-read-scout-fanout.md" %}

{% if profile_has_command %}- unscoped `ls` at `.` in `command` when layout is unknown — never `cat` a directory.
{% endif %}
- **`Scan: complete`** →{% if profile_has_recall_scan_summary %} read it with `recall` (`scan.summary`).{% else %} read its summary rather than re-running.{% endif %}{% if profile_has_scan_pack %} Run `scan_pack` only when the board shows `failed` or `stale`.{% endif %}
{% if profile_has_wait %}- End: **`wait(timeout_ms=120000–300000, conditions=[{kind: next_worker_done}])`** for a wave of any width; switch to **`wait(timeout_ms=900000–1800000, conditions=[{kind: all_workers_idle}])`** only when the scouts answer one question together and no single envelope is actionable alone.{% endif %}
{% elif can_spawn_web_research %}
Dispatch external research with {% if profile_has_task %}`task(agent_type="web-researcher", …)`{% else %}a web research worker{% endif %}. Attach a project folder to enable codebase scouts and implementers.
{% endif %}

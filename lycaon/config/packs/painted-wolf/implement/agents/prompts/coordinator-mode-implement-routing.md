## Routing turn

{% if has_file_tools %}
Read the latest result of a read worker. Start read workers only for gaps it did not cover.

{% include "partials/coordinator-parallel-read-scout-fanout.md" %}

- unscoped `ls` at `.` in `command` when layout is unknown — never `cat` a directory.

{% if can_read.scan_findings %}- **`Scan: complete`** → read `scan_runs` and `scan_findings` on {{ folder_databases }}; scan again only when the board shows `failed` or `stale`.{% endif %}
{% if can_read.workers and token_await_host_condition %}- End: {% include "partials/act-wait-workers.md" %} for a wave of any width. Only when the workers answer one question together and no single result is of use alone, wait for all: {% include "partials/act-wait-workers.md" with wait_all=true %}.{% endif %}
{% endif %}

---
description: >-
  Choosing the first read when a request is about an unfamiliar area, a named
  file or package, a JSON or YAML config, or the findings of a completed scan;
  the ladder from a directory listing to a bounded read.
slot: orientation
order: 10
hosts: [coordinator, worker]
---
**Choose the next read from the question and existing evidence.**

{% if command_runs_programs %}
- **Locate an unfamiliar area** → `ls` or `find . -maxdepth 2 -type d` in `command` (`.` walks every attached folder), then scope the next read.
{% endif %}
{% if command_runs_programs %}
- **Path in hand is JSON or YAML and you need fields** → `jq '.field' file`{% if can_run.yq %} or `yq`{% endif %} in `command`; print raw lines only for a verbatim anchor.
{% endif %}
{% if profile_has_scan_drilldown %}
{% if profile_has_scan_summary and profile_has_scan_query %}- **Board shows `Scan: complete`** and the question is those findings → **`scan_summary`** then **`scan_query`**.{% if profile_has_scan_list %} Do not start a threat-model from `scan_list`.{% endif %}
{% endif %}{% endif %}

Cite what a numbered read or drill tool returned; a summary or digest orients only.

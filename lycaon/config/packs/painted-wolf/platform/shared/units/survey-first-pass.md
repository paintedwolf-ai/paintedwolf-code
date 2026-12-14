---
description: >-
  Choosing the first read when a request is about an unfamiliar area, a named
  file or package, a JSON or YAML config, or the findings of a completed scan;
  the ladder from a repository map to a bounded read.
slot: orientation
order: 10
hosts: [coordinator, worker]
---
**Choose the next read from the question and existing evidence.**

{% if profile_has_summarize %}
- **Named file or area** → `summarize` (`path` + task); for a search hit, summarize its containing path.
{% endif %}
{% if profile_has_command %}
- **Unfamiliar area** → `ls` or `find . -maxdepth 2 -type d` in `command` (`.` walks attached folders), then scope the read.
{% endif %}
{% if profile_has_survey_repo %}
- **No destination yet** → `survey_repo`, then inspect it.
{% endif %}
{% if profile_has_command %}
- **JSON/YAML fields** → `jq '.field' file` or `yq` in `command`; print raw lines only for verbatim anchors.
{% endif %}
{% if profile_has_scan_drilldown and profile_has_recall %}
- **`Scan: complete` findings** → `recall` (`scan.summary`, then `scan.findings`); do not start from `scan.list`.
{% endif %}

Cite numbered read/drill output; summaries orient only.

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

{% if profile_has_command %}
- **Unfamiliar area** → `ls` or `find . -maxdepth 2 -type d` in `command` (`.` walks attached folders), then scope the read.
{% endif %}
{% if profile_has_command %}
- **JSON/YAML fields** → `jq '.field' file` or `yq` in `command`; print raw lines only for verbatim anchors.
{% endif %}
{% if profile_has_recall_scan_summary and profile_has_recall_scan_findings %}
- **`Scan: complete` findings** → `recall` (`scan.summary`, then `scan.findings`){% if profile_has_recall_scan_list %}; do not start from `scan.list`{% endif %}.
{% elif profile_has_recall_scan_summary %}
- **`Scan: complete` findings** → `recall` (`scan.summary`).
{% elif profile_has_recall_scan_findings %}
- **`Scan: complete` findings** → `recall` (`scan.findings`).
{% endif %}

Cite numbered read/drill output; summaries orient only.

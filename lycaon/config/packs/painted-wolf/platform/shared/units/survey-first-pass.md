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
- **Known path, package, or symbol** → go straight to a bounded read or scoped `rg` in `command`; reserve shallow `ls` or `find . -maxdepth 2 -type d` (`.` walks attached folders) for an unknown destination.
{% endif %}
{% if profile_has_command %}
- **JSON/YAML fields** → `jq '.field' file` or `yq` in `command`; print raw lines only for verbatim anchors.
{% endif %}
{% if profile_has_recall_scan_summary %}
- **`Scan: complete` status** → `recall` (`scan.summary`){% if profile_has_recall_scan_list %}; do not start from `scan.list`{% endif %}.
{% endif %}{% if profile_has_recall_scan_findings %}
- **`Scan: complete` findings** → `recall` (`scan.findings`).
{% endif %}

Cite numbered read/drill output; summaries orient only.

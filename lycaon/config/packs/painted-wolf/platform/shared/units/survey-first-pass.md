---
description: >-
  Choosing the first read for the findings of a completed scan.
slot: orientation
order: 10
hosts: [coordinator, worker]
---
{% if profile_has_recall_scan_summary %}- **`Scan: complete` status** → `recall` (`scan.summary`){% if profile_has_recall_scan_list %}; do not start from `scan.list`{% endif %}.
{% endif %}{% if profile_has_recall_scan_findings %}- **`Scan: complete` findings** → `recall` (`scan.findings`).
{% endif %}{% if profile_has_scan_drilldown %}Cite numbered read/drill output; summaries orient only.
{% endif %}

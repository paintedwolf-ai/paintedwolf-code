## Targeted context (finding paths only)

After {% if profile_has_recall_scan_summary and profile_has_recall_scan_findings %}`recall` (`scan.summary` or `scan.findings`){% elif profile_has_recall_scan_summary %}`recall` (`scan.summary`){% elif profile_has_recall_scan_findings %}`recall` (`scan.findings`){% else %}the scan findings{% endif %} name files, rules, or directories:

{{ units.orientation }}

Do **not** repo-wide manual audit: no broad survey across `.` or an entire unscoped directory for security patterns when scan tools are available.

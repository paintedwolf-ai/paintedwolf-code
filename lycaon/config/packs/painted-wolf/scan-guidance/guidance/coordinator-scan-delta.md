Security delta observed — a background scan of files that changed in this project finished.{% if scanner_id %} Scanner `{{ scanner_id }}`{% endif %}{% if scan_id %}, scan `{{ scan_id }}`{% endif %}.
{% if introduced_by_edits_count > 0 %}
Introduced by recent edits ({{ introduced_by_edits_count }}):
{% for f in introduced_by_edits %}
  • {{ f.level }} {{ f.rule_id }} — {{ f.path }}{% if f.line %}:{{ f.line }}{% endif %}{% if f.message %} — {{ f.message }}{% endif %}
{% endfor %}{% if introduced_by_edits_omitted_count > 0 %}
  … {{ introduced_by_edits_omitted_count }} more{% if profile_has_scan_query %}; use `scan_query` with `introduced_since` for the full list{% endif %}.
{% endif %}{% endif %}{% if newly_recorded_count > 0 %}
Newly recorded ({{ newly_recorded_count }}):
{% for f in newly_recorded %}
  • {{ f.level }} {{ f.rule_id }} — {{ f.path }}{% if f.line %}:{{ f.line }}{% endif %}{% if f.message %} — {{ f.message }}{% endif %}
{% endfor %}{% if newly_recorded_omitted_count > 0 %}
  … {{ newly_recorded_omitted_count }} more{% if profile_has_scan_query %}; use `scan_query` with `introduced_since` for the full list{% endif %}.
{% endif %}{% endif %}{% if fixed_by_edits_count > 0 %}
Fixed by recent edits ({{ fixed_by_edits_count }}):
{% for f in fixed_by_edits %}
  • {{ f.level }} {{ f.rule_id }} — {{ f.path }}{% if f.line %}:{{ f.line }}{% endif %}
{% endfor %}{% if fixed_by_edits_omitted_count > 0 %}
  … {{ fixed_by_edits_omitted_count }} more.
{% endif %}{% endif %}{% if cleared_count > 0 %}
No longer reported ({{ cleared_count }}):
{% for f in cleared %}
  • {{ f.level }} {{ f.rule_id }} — {{ f.path }}{% if f.line %}:{{ f.line }}{% endif %}
{% endfor %}{% if cleared_omitted_count > 0 %}
  … {{ cleared_omitted_count }} more.
{% endif %}{% endif %}
This scan did not block your work and nothing waits on it. Fix a finding when it belongs to the task at hand; otherwise note it and continue. {% if profile_has_scan_query %}`scan_query` reads the details; {% endif %}a full pass runs only when asked for.

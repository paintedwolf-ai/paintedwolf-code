Security delta observed — a background scan of files that changed in this project finished.{% if scanner_id %} Scanner `{{ scanner_id }}`{% endif %}{% if scan_id %}, scan `{{ scan_id }}`{% endif %}: **{{ introduced_count }} {% if introduced_by_edits %}introduced{% else %}newly recorded{% endif %}**, **{{ fixed_count }} {% if fixed_by_edits %}fixed{% else %}cleared{% endif %}**.
{% if introduced_count > 0 %}
{% if introduced_by_edits %}Introduced by recent edits:{% else %}Newly recorded:{% endif %}
{% for f in introduced %}
  • {{ f.level }} {{ f.rule_id }} — {{ f.path }}{% if f.line %}:{{ f.line }}{% endif %}{% if f.message %} — {{ f.message }}{% endif %}
{% endfor %}{% if introduced_omitted_count > 0 %}
  … {{ introduced_omitted_count }} more{% if profile_has_scan_query %}; use `scan_query` with `introduced_since` for the full list{% endif %}.
{% endif %}{% endif %}{% if fixed_count > 0 %}
{% if fixed_by_edits %}Fixed by recent edits:{% else %}No longer reported:{% endif %}
{% for f in fixed %}
  • {{ f.level }} {{ f.rule_id }} — {{ f.path }}{% if f.line %}:{{ f.line }}{% endif %}
{% endfor %}{% if fixed_omitted_count > 0 %}
  … {{ fixed_omitted_count }} more.
{% endif %}{% endif %}
This scan did not block your work and nothing waits on it. Fix {% if introduced_by_edits %}an introduced{% else %}a newly recorded{% endif %} finding when it belongs to the task at hand; otherwise note it and continue. {% if profile_has_scan_query %}`scan_query` reads the details; {% endif %}a full pass runs only when asked for.

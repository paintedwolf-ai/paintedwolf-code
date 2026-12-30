{% if include_scan_legend %}{% include "partials/pack-board-legend.md" %}{% endif %}

<!-- lycaon-board-orientation:v1 -->
## Pack board
{% if inventory_at %}File inventory observed at {{ inventory_at }}. Later tool receipts supersede this inventory.
{% endif %}

{% autoescape off %}{{ pack_sentinel }}
{% endautoescape %}{% if now_line %}{{ now_line }}
{% endif %}{% if multi_root %}Project spans {{ root_count }} folders.
{% for root in orientation_roots %}## {% if root.variable %}${{ root.variable }}{% if root.label != root.variable %} — {{ root.label }}{% endif %}{% else %}{{ root.label }}{% endif %}
{% for line in root.lines %}{{ line.text }}
{% endfor %}{% if root.truncated %}(brief trimmed to fit budget)
{% endif %}{% endfor %}{% if root_omitted_count > 0 %}Folders omitted: {{ root_omitted_count }}; use workspace tools for the complete set.
{% endif %}{% endif %}{% for line in lines %}{{ line.text }}
{% endfor %}{% if reserved_paths_unread %}{% include "partials/reserved-paths-unread.md" %}
{% endif %}{% if scan_coverage_query %}Scan limitations: inspect with `{{ scan_coverage_query }}`
{% endif %}{% if workers_omitted > 0 %}Workers omitted: {{ workers_omitted }} older workers{% if coordination_records %}; `sqlite3 -readonly {{ coordination_records }} "SELECT name, state, about, updated_at FROM workers ORDER BY updated_at DESC"` lists them all{% elif profile_has_pack_board %}; `pack_board` lists them all{% elif profile_can_request.pack_board %}; load the board tool with `request_tools(need="pack_board")` to list them all{% endif %}.
{% endif %}

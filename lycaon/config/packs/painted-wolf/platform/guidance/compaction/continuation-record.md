{% if level == "references" %}{% if omitted_through_ord %}[host:omitted history ordinals {{ omitted_from_ord }} through {{ omitted_through_ord }}; no summary covers them{% if omitted_reports == 1 %}; one is the report of a worker{% elif omitted_reports %}; {{ omitted_reports }} are reports of workers{% endif %}]{% elif through_ord %}[host:compacted history through ordinal {{ through_ord }}]{% else %}[host:earlier history omitted; no summary covers it]{% endif %}
{% if session_records and through_ord %}Earlier results of this session stay on record, as seen then and not as files stand now. {% include "partials/session-record-queries.md" %}{% else %}Reacquire omitted observations before relying on them.{% endif %}
{% for s in compacted_sources %}- {% if s.handles %}`{% for h in s.handles %}{{ h }}{% if not forloop.Last %}`, `{% endif %}{% endfor %}`{% if s.tool %} ({{ s.tool }}){% endif %}{% else %}{% if s.tool %}{{ s.tool }}, {% endif %}message `{{ s.message_id }}`{% endif %}{% if s.conclusion %} · completion report: {{ s.conclusion }}{% else %}{% if s.command %} · command: {{ s.command }}{% endif %}{% if s.exit_code %} · exit {{ s.exit_code }}{% endif %}{% if s.verdict %} · verification verdict: {{ s.verdict }}{% endif %}{% if s.program_state %} · program state: {{ s.program_state }}{% endif %}{% if s.stop_code %} · stop code: {{ s.stop_code }}{% endif %}{% endif %}
{% endfor %}{% if sources_omitted %}Omitted: {{ sources_omitted }} earlier.
{% endif %}{% else %}## Compacted continuation record
{% if summary_through_ord %}Latest summarized observation: ordinal {{ summary_through_ord }}. This is a selective summary.
{% endif %}{% if unsummarized_from_ord %}{% if unsummarized_from_ord == unsummarized_through_ord %}The observation at ordinal {{ unsummarized_from_ord }} has{% else %}Some observations from ordinal {{ unsummarized_from_ord }} through {{ unsummarized_through_ord }} have{% endif %} no summary here. {% if session_records %}Read their records{% else %}Reacquire them{% endif %} before relying on their details.
{% endif %}
{% if facts %}
### Summary clues from the transcript
{% for line in facts %}- {{ line }}
{% endfor %}{% endif %}{% if completed %}
### Completed
{% for line in completed %}- {{ line }}
{% endfor %}{% endif %}
### Earlier results on record
{% if session_records %}Read an earlier result from its record before running the same command again on unchanged source; a record shows what was seen then, not what files hold now.
{% for line in reacquire %}- {{ line }}
{% endfor %}{% else %}Reacquire needed evidence through the reads this surface offers before relying on it.
{% endif %}{% for s in compacted_sources %}- {% if s.handles %}`{% for h in s.handles %}{{ h }}{% if not forloop.Last %}`, `{% endif %}{% endfor %}`{% if s.tool %} ({{ s.tool }}){% endif %}{% else %}{% if s.tool %}{{ s.tool }}, {% endif %}message `{{ s.message_id }}`{% endif %}{% if s.conclusion %} · completion report: {{ s.conclusion }}{% else %}{% if s.command %} · command: {{ s.command }}{% endif %}{% if s.exit_code %} · exit {{ s.exit_code }}{% endif %}{% if s.verdict %} · verification verdict: {{ s.verdict }}{% endif %}{% if s.program_state %} · program state: {{ s.program_state }}{% endif %}{% if s.stop_code %} · stop code: {{ s.stop_code }}{% endif %}{% endif %}
{% endfor %}{% if sources_omitted %}Earlier observations beyond this list: {{ sources_omitted }}.
{% endif %}
{% if through_ord %}### Covered history
Observations through ordinal {{ through_ord }} remain on record. {% if session_records %}{% include "partials/session-record-queries.md" %} {% endif %}Recorded execution facts take precedence over summary prose. Re-read changed sources and reacquire missing verification.
{% endif %}
{% endif %}

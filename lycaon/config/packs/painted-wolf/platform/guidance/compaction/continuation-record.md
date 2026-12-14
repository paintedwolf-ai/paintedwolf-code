{% if level == "references" %}{% if omitted_through_ord %}[host:omitted history ordinals {{ omitted_from_ord }} through {{ omitted_through_ord }}; no summary covers them]{% elif through_ord %}[host:compacted history through ordinal {{ through_ord }}]{% else %}[host:earlier history omitted; no summary covers it]{% endif %}
{% if can_recall_history and through_ord %}Results this session already observed remain on record; recall reports what was seen then, not what files hold now. Recover recorded details with `recall(history={"after_ord":0,"through_ord":{{ through_ord }}})`.{% if can_recall_history_record %} Use `search` for an index, `message_id` for a body, and `format="record"` for original tool arguments.{% endif %} Pass returned `next_request` to continue.{% else %}Results this session already observed; reacquire omitted observations before relying on them.{% endif %}
{% for s in compacted_sources %}- {% if s.handles %}`{% for h in s.handles %}{{ h }}{% if not forloop.Last %}`, `{% endif %}{% endfor %}`{% if s.tool %} ({{ s.tool }}){% endif %}{% elif s.message_id %}{% if s.tool %}{{ s.tool }}, {% endif %}message `{{ s.message_id }}`{% elif s.tool %}{{ s.tool }}{% endif %}{% if s.conclusion %} · completion report: {{ s.conclusion }}{% else %}{% if s.command %} · command: {{ s.command }}{% endif %}{% if s.exit_code %} · exit {{ s.exit_code }}{% endif %}{% if s.verdict %} · verification verdict: {{ s.verdict }}{% endif %}{% if s.program_state %} · program state: {{ s.program_state }}{% endif %}{% if s.stop_code %} · stop code: {{ s.stop_code }}{% endif %}{% endif %}{% if s.handles %}{% if can_recall_query %}{% for h in s.handles %} · `recall(query="handle:{{ h }}")`{% endfor %}{% endif %}{% elif can_recall_history_record and through_ord and s.message_id %} · `recall(history={"through_ord":{{ through_ord }},"message_id":"{{ s.message_id }}","format":"record"})`{% endif %}
{% endfor %}{% if sources_omitted %}Earlier observations beyond this list: {{ sources_omitted }}.
{% endif %}{% else %}## Compacted continuation record
{% if summary_through_ord %}Latest summarized observation: ordinal {{ summary_through_ord }}. This is a selective summary.{% if summary_through_ord < through_ord %} Newer covered observations remain references.{% endif %}
{% endif %}
{% if facts %}
### Summary clues from the transcript
{% for line in facts %}- {{ line }}
{% endfor %}{% endif %}{% if completed %}
### Completed
{% for line in completed %}- {{ line }}
{% endfor %}{% endif %}
### Earlier results on record
{% if can_recall_query or can_recall_history %}Results this session already observed; retained results can be recalled as bounded excerpts or recorded history entries while available. Recall an earlier result before running the same command again on unchanged source; recall reports what was seen then, not what files hold now.
{% for line in reacquire %}- {{ line }}
{% endfor %}{% else %}Results this session already observed. Reacquire needed evidence through the reads this surface offers before relying on it.
{% endif %}{% for s in compacted_sources %}- {% if s.handles %}`{% for h in s.handles %}{{ h }}{% if not forloop.Last %}`, `{% endif %}{% endfor %}`{% if s.tool %} ({{ s.tool }}){% endif %}{% elif s.message_id %}{% if s.tool %}{{ s.tool }}, {% endif %}message `{{ s.message_id }}`{% elif s.tool %}{{ s.tool }}{% endif %}{% if s.conclusion %} · completion report: {{ s.conclusion }}{% else %}{% if s.command %} · command: {{ s.command }}{% endif %}{% if s.exit_code %} · exit {{ s.exit_code }}{% endif %}{% if s.verdict %} · verification verdict: {{ s.verdict }}{% endif %}{% if s.program_state %} · program state: {{ s.program_state }}{% endif %}{% if s.stop_code %} · stop code: {{ s.stop_code }}{% endif %}{% endif %}{% if s.handles %}{% if can_recall_query %}{% for h in s.handles %} · `recall(query="handle:{{ h }}")`{% endfor %}{% endif %}{% elif can_recall_history_record and through_ord and s.message_id %} · `recall(history={"through_ord":{{ through_ord }},"message_id":"{{ s.message_id }}","format":"record"})`{% endif %}
{% endfor %}{% if sources_omitted %}Earlier observations beyond this list: {{ sources_omitted }}.{% if can_recall_history and through_ord %} Page them with `recall(history={"after_ord":0,"through_ord":{{ through_ord }}})`.{% endif %}
{% endif %}
{% if through_ord %}### Covered history
Canonical observations through ordinal {{ through_ord }} remain on record. {% if can_recall_history %}Use `recall(history={"after_ord":0,"through_ord":{{ through_ord }}})` to page their index.{% if can_recall_history_record %} Supply a returned `message_id` to recover its body; `format="record"` includes original parts and tool arguments; `offset` and `next_offset` page long bodies.{% endif %} {% endif %}Recorded execution facts take precedence over summary prose. Re-read changed sources and reacquire missing verification.
{% endif %}
{% endif %}{% if reference_only %}Some covered observations have no accepted prose summary. Recover the relevant records before relying on their details.
{% endif %}

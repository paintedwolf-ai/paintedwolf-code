## In view

{% if editors or worker_files or diffs or folder or search_query or findings %}What the person had in view when they sent the next message, most recently focused first within each kind:
{% for e in editors %}- Editor: {{ e.path }}{% if e.unsaved %} (unsaved){% endif %}{% if e.selected %}{% if e.cursor %}, cursor on line {{ e.start_line }}{% elif e.start_line == e.end_line %}, line {{ e.start_line }} selected{% else %}, lines {{ e.start_line }}-{{ e.end_line }} selected{% endif %}{% endif %}
{% endfor %}{% for w in worker_files %}- Worker file: {{ w.path }} in worker {{ w.worker }}'s workspace, a read-only copy and not the project file{% if w.selected %}{% if w.cursor %}, cursor on line {{ w.start_line }}{% elif w.start_line == w.end_line %}, line {{ w.start_line }} selected{% else %}, lines {{ w.start_line }}-{{ w.end_line }} selected{% endif %}{% endif %}
{% endfor %}{% for d in diffs %}- Diff: {{ d }}
{% endfor %}{% if folder %}- File tree, folder last opened: {{ folder }}{% if folder_worker %} in worker {{ folder_worker }}'s workspace{% endif %}
{% endif %}{% if search_query %}- Search for {{ search_query }}{% if search_hit %}, result {{ search_hit }} selected{% endif %}
{% endif %}{% for f in findings %}- Security finding {{ f.rule_id }} ({{ f.level }}){% if f.location %} at {{ f.location }}{% endif %}
{% endfor %}{% else %}The person had nothing in view when they sent the next message.
{% endif %}

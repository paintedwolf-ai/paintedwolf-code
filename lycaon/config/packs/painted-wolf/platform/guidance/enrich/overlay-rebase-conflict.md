>>> stacked child rebase conflict
Result {{ overlay_id }} (stacked on {{ base_overlay_id }}) has {{ conflict_count }} path(s) in conflict after rebasing onto the just-promoted parent: {% for path in conflict_paths %}`{{ path }}`{% if not forloop.Last %}, {% endif %}{% endfor %}
The landing stands. Result `{{ overlay_id }}` keeps its handle and its other changes.{% if coordination_records %} Look at its conflicts with {% include "partials/act-see-changes.md" with result=overlay_id %}, then land it with a choice for every conflicting path, or instruct its worker when the source needs rework.{% endif %} How near the two sides are does not decide which one to keep.
Code: OVERLAY_REBASE_CONFLICT

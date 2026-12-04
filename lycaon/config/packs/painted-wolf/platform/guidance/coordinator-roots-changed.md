Folders changed: {% for c in changes %}{% if c.kind == "added" %}added ${{ c.variable }} (“{{ c.label }}”){% elif c.kind == "removed" %}removed ${{ c.variable }} (“{{ c.label }}”){% else %}renamed ${{ c.old_variable }} (“{{ c.old_label }}”) → ${{ c.variable }} (“{{ c.label }}”){% endif %}{% if not forloop.Last %}; {% endif %}{% endfor %}{% if changes_omitted > 0 %}; {{ changes_omitted }} more{% endif %}{% if primary_changed %}{% if changes %}; {% endif %}primary is now ${{ new_primary.variable }} (“{{ new_primary.label }}”){% endif %}.
{% if after_count == 0 %}
No folder is attached now. File and command tools stay off until one is attached.
{% else %}
Current folders:
{% for r in after %}
{% if r.requires_exact_approval %}  • ${{ r.variable }}   (exact item access requires approval; the person calls it “{{ r.label }}”)
{% elif r.is_active %}  • ${{ r.variable }}   (session folder; the person calls it “{{ r.label }}”)
{% else %}  • ${{ r.variable }}   (the person calls it “{{ r.label }}”)
{% endif %}{% endfor %}
{% if after_omitted_count > 0 %}
{{ after_omitted_count }} more folders are omitted; the workspace block lists them all.
{% endif %}
Removed or renamed-away variables no longer resolve; use the folders above.{% if session_folder_changed %} Your session folder changed to ${{ session_folder_changed.variable }} (“{{ session_folder_changed.label }}”).{% endif %}{% if active_root and not active_root.requires_exact_approval %} Relative paths and new programs start in ${{ active_root.variable }} (session folder).{% endif %}
{% endif %}

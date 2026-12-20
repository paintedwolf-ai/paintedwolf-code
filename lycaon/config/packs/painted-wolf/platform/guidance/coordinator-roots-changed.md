Folders changed: {% for c in changes %}{% if c.kind == "added" %}added ${{ c.variable }}{% if c.label != c.variable %} ({{ c.label }}){% endif %}{% elif c.kind == "removed" %}removed ${{ c.variable }}{% if c.label != c.variable %} ({{ c.label }}){% endif %}{% else %}renamed ${{ c.old_variable }}{% if c.old_label != c.old_variable %} ({{ c.old_label }}){% endif %} → ${{ c.variable }}{% if c.label != c.variable %} ({{ c.label }}){% endif %}{% endif %}{% if not forloop.Last %}; {% endif %}{% endfor %}{% if changes_omitted > 0 %}; {{ changes_omitted }} more{% endif %}{% if primary_changed %}{% if changes %}; {% endif %}primary is now ${{ new_primary.variable }}{% if new_primary.label != new_primary.variable %} ({{ new_primary.label }}){% endif %}{% endif %}.
{% if after_count == 0 %}
No folder is attached now. File and command tools stay off until one is attached.
{% else %}
Current folders
{% include "partials/workspace-folders.md" with folders=after %}{% if after_omitted_count > 0 %}
{{ after_omitted_count }} more folders omitted.
{% endif %}
{% for c in changes %}{% if c.unbound_variable %}${{ c.unbound_variable }} no longer resolves. {% endif %}{% endfor %}Use current folder bindings.{% if session_folder_changed %} Your session folder changed to ${{ session_folder_changed.variable }}{% if session_folder_changed.label != session_folder_changed.variable %} ({{ session_folder_changed.label }}){% endif %}.{% endif %}{% if active_root and not active_root.requires_exact_approval %} Relative paths and new programs start in ${{ active_root.variable }} (session folder).{% endif %}
{% endif %}

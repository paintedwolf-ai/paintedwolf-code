{% if root_count == 0 %}
No folder is attached. File and shell tools stay off until the user attaches one (Folders button); chat{% if web_search_enabled %} and web research{% endif %} still work.
{% else %}
Workspace folders:
{% for r in workspace_roots %}
{% if r.requires_exact_approval %}  • ${{ r.variable }}   (exact item access requires approval; the person calls it “{{ r.label }}”)
{% elif r.is_active %}  • ${{ r.variable }}   (session folder; the person calls it “{{ r.label }}”)
{% else %}  • ${{ r.variable }}   (the person calls it “{{ r.label }}”)
{% endif %}{% endfor %}{% if session_scratch_dir %}  • $scratch   (scratch)
{% endif %}{% if workspace_roots_omitted_count > 0 %}
{{ workspace_roots_omitted_count }} additional folders are omitted from this prompt view; use the workspace tools for the complete set.
{% endif %}
{% include "partials/multi-root-addressing.md" %}
{% endif %}
{% if root_count > 0 %}
For a path the person gives you, use it directly. The host will either allow access, ask the person, or return a refusal with `Code:`. Do not ask them to paste the file.
{% endif %}

{% if kept %}Git repositories with commits of the worker's own that the project does not have: {{ kept }}. {% if landed %}Their commits are in the recovery folder.{% else %}Their commits are saved with this result.{% endif %}
{% endif %}{% if unsaved %}Repositories, or folders with several, that have commits this result does not save: {{ unsaved }}.
{% endif %}{% if missing %}Commits that the landed history names and the project does not have: {{ missing }}.
{% endif %}{% if unread %}The repositories in this result could not be read. If it holds any that the project does not have, its landing names them.
{% else %}Which ones they are could not be listed here.
{% endif %}
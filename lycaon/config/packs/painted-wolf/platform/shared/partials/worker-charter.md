{% for part in charter %}{% if part.supplement %}

Coordinator supplement:
{% endif %}Goal:
{{ part.goal }}{% if part.known_facts %}

Known facts:
{% for item in part.known_facts %}- {{ item }}{% if not forloop.Last %}
{% endif %}{% endfor %}{% endif %}{% if part.constraints %}

Constraints:
{% for item in part.constraints %}- {{ item }}{% if not forloop.Last %}
{% endif %}{% endfor %}{% endif %}{% if part.done_when %}

Done when:
{% for item in part.done_when %}- {{ item }}{% if not forloop.Last %}
{% endif %}{% endfor %}{% endif %}{% if part.context_refs %}

Context references:
{% for item in part.context_refs %}- {{ item }}{% if not forloop.Last %}
{% endif %}{% endfor %}{% endif %}{% if part.shared_context %}

Shared context:
{{ part.shared_context }}{% endif %}{% endfor %}

Advisory: {{ code }}{% if tool %}
Tool: {{ tool }}{% endif %}{% if revision %}
Revision: {{ revision }}{% endif %}{% if occurrence %}
Occurrence: {{ occurrence }}{% endif %}

{{ body }}{% if items %}

Items:{% for item in items %}
- {{ item }}{% endfor %}{% if not complete %}
There are more items than these.{% elif more %}
{{ more }} more of {{ total }} items.{% endif %}{% endif %}

{% for option in options %}Area {{ dir }}: {% if option.counts %}{{ files }}{% if truncated %}+{% endif %} file{% if files != 1 %}s{% endif %}, {{ dirs }}{% if truncated %}+{% endif %} subdir{% if dirs != 1 %}s{% endif %}{% endif %}{% if option.guides %}{% if option.counts %}; {% endif %}guides: {{ option.guides }}{% endif %}.
{% endfor %}

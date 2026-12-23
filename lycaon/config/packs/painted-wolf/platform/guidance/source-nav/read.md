{% if missing_name %}Read {{ path }}:{{ read_first }}-{{ read_last }} is inside {{ kind }} {{ name }} (lines {{ first }}-{{ last }}).
Inside {{ kind }} {{ name }} ({{ path }}:{{ first }}-{{ last }}).
Inside {{ kind }} {{ name }} ({{ path }}:{{ name_line }}).
{% elif named %}Read {{ path }}:{{ read_first }}-{{ read_last }} covers part of {{ kind }} {{ name }} (lines {{ first }}-{{ last }}).
Read {{ path }}:{{ read_first }}-{{ read_last }}; {{ kind }} {{ name }} spans {{ first }}-{{ last }}.
{{ kind }} {{ name }} spans {{ first }}-{{ last }} (read {{ read_first }}-{{ read_last }}).
{% else %}Read {{ path }}:{{ read_first }}-{{ read_last }} covers part of {{ kind }} at {{ path }}:{{ first }}-{{ last }}.
Read {{ read_first }}-{{ read_last }} of {{ kind }} ({{ path }}:{{ first }}-{{ last }}).
{{ kind }} spans {{ first }}-{{ last }} (read {{ read_first }}-{{ read_last }}).
{% endif %}

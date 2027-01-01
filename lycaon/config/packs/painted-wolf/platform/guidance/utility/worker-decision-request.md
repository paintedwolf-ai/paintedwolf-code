NEEDS DECISION — {{ question }}
{% if options %}Options:
{% for option in options %}{{ forloop.Counter }}. {{ option }}
{% endfor %}{% else %}It offers no options; answer it in your own words.
{% endif %}The `request_id` of this question is `{{ request_id }}`.

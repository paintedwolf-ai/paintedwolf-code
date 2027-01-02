{% if can_write.deliveries_insert %}Stop surveying. This is the last request of the round: a command can now only read and deliver.

{% include "partials/act-deliver.md" %}

Keep the result whole and everything around it short: give the strongest findings, and do not paste file contents.{% else %}Stop surveying. This is the last request of the round: state what you found, with its evidence handles, in your response.{% endif %}

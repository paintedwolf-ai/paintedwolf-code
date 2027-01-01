## Left orchestrate

{% if product_writes_allowed %}No worker is running and every result with changes is landed, rejected or shelved. You can edit again; the remaining work is yours.{% else %}Follow the current surface card for the next action.{% endif %}
{% include "partials/execution-mode-supersession.md" %}

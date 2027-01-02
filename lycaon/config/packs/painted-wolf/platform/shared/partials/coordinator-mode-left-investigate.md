## Left investigate

{% if execution_mode == "orchestrate" %}Continue through the workers: {% if can_write.instructions_insert %}instruct a worker to give it more to do; {% endif %}{% if can_write.workers_insert %}start another worker when it can run beside the others; {% endif %}{% if can_read.workers %}wait for a worker when the next step depends on its result. {% endif %}Follow the current surface card. Do not retry an edit that was refused: {% if direct_work_returns %}hold it until the workers are done, or send it to the worker whose job it belongs to{% else %}give it to a worker{% endif %}.{% else %}Follow the current surface card for the remaining work; earlier inline calls do not establish tool availability.{% endif %}
{% include "partials/execution-mode-supersession.md" %}

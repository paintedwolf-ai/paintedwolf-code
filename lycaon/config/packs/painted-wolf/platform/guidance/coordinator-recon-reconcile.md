Reconcile the completed wave of read workers before deciding whether recon is deep enough.

{% if topology_output %}
**What the read workers found:**
{{ topology_output }}
{% endif %}

1. Compare the worker accounts against the user's actual question. Identify established facts, material conflicts, and unknowns that would change the answer.
2. If the question can be answered honestly, leave for the report{% if can_write.phase_exits_insert %} with {% include "partials/act-leave-phase.md" with transition="report" %}{% endif %}.
3. If one material gap remains, go deeper{% if can_write.phase_exits_insert %} with {% include "partials/act-leave-phase.md" with transition="deepen" %}{% endif %}. The next phase will stamp one targeted drill wave.

Do not dispatch workers or start a fresh repository survey here. Minor gaps belong in the report. Use `deepen` only for missing evidence that could materially change the answer.

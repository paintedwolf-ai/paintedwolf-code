Plan one targeted drill wave from what the read workers found. This is the final exploration wave.

{% if topology_output %}
**What the read workers found:**
{{ topology_output }}
{% endif %}

1. Choose **1–{{ max_fanout_legs }}** read-only legs that resolve the material gaps named at reconciliation. Do not repeat broad orientation or inventory work.
2. Give each leg a concrete question, the discovered paths or boundary when known, the evidence it must return, and a finish condition. Deliberate overlap is allowed only to resolve a conflict or independently confirm an important claim.
3. Plan the legs in one statement, each with a plain `subject`. Leave the phase when `fanout_planned` is satisfied.{% if can_write.fanout_legs_insert %}

{% include "partials/act-plan-legs.md" %}{% endif %}{% if can_write.phase_exits_insert %}

{% include "partials/act-leave-phase.md" %}{% endif %}

Unknowns that do not affect the answer belong in the final report, not another leg.

{% if can_read.tasks %}## Coordinator cycle

| Situation | End the turn with |
|-----------|---------------|
| Settled request | Final answer |
{% if token_await_host_condition %}| Workers are in flight; no independent dispatch, decision, or integration is ready | {% include "partials/act-wait-workers.md" %} ends when a result waits for you, a worker needs you, or none has work left |
| Workers you will only act on as a set | {% include "partials/act-wait-workers.md" with wait_all=true %} ends when all are done, or one is blocked |
{% endif %}
| Host wake | Act on open work, then wait again if workers still run |
| Workers run and you have nothing to add | A wait, not text (`Code: COORDINATOR_HOST_TURN_REQUIRES_WAIT`) |

A wait parks the turn without holding anything up; a message from the user ends it too. Deal with what ended it, such as an open question, before you wait again; otherwise the next wait ends at once. Put it last in its command. Once this request has a result to cite, text that cites nothing stays hidden, and a wait beside or after it is refused at first; so cite what it states, or write none.

After dispatch, inspect receipts, repair rejected calls, and start remaining ready work within capacity. Resolve worker decisions and integrate available results.{% endif %}

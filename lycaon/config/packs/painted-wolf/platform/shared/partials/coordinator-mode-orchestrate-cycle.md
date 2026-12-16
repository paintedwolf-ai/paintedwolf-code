{% if profile_has_wait %}## Coordinator cycle

**`wait()`** parks the agent; the first matching **`conditions`** entry resumes it, and `timeout_ms` is always the deadline backstop.

| Trigger | Fires when |
|---------|------------|
| `next_worker_done` | A named worker, or any worker, delivers or its round ends |
| `all_workers_idle` | Every in-flight job terminal |
| `overlay_promote_pending` | Write overlay awaits promote/reject |
| `scan_done` | Host security scan terminal |

| Situation | End turn with |
|-----------|---------------|
| User/synthesis idle | Final answer — no `wait()` |
| Workers are in flight; no independent dispatch, decision, or integration is ready | **`wait(timeout_ms=<120000–300000>, conditions=[{"kind": "next_worker_done"}])`** — resume on the next completion |
| Fan-out you will only act on as a set | use `{kind: all_workers_idle}` and raise the timeout (900000–1800000 ms) |
| Host — idle, not synthesis | **`wait(resume=true)`** — text only if cited |
| Host — dispatch/park | Tool call (`Code: COORDINATOR_HOST_TURN_REQUIRES_WAIT`) |
{% if profile_has_answer_decision %}| After `answer_decision`, when no other work is ready | **`wait(resume=true)`** — resume the interrupted wait |
{% endif %}
After dispatch, inspect receipts, repair rejected calls, and start remaining ready work within capacity. Resolve worker decisions and integrate available results. Use `wait` when the next useful action depends on a worker result.{% if profile_has_watch %} When independent coordination continues, use `watch` (`worker_decision_needed`, `worker_failed`, `next_worker_done`, `all_workers_idle`, `overlay_promote_pending`, `scan_done`, or `timer`) to collect observations quietly and pass its returned `watch_match` condition to `wait` once blocked.{% endif %}

Prefer **`wait(resume=true)`** when the only expected wake is the worker you just answered — a new lease is for a new wait, not a decision resume.{% endif %}

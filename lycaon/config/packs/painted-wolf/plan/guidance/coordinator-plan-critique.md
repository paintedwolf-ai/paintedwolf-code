Critique requested — run the review loop on the bound blueprint now.

The user (or a prior verdict) sent this plan into critique. You own this phase: nothing advances until a grounded verdict is recorded.

1. Read the bound blueprint file (the Active workflow block names its path).
2. Start a neutral critic{% if can_write.workers_insert %}, the agent `plan-reviewer` (or `plan-reviewer-alt` in a further loop),{% endif %} with the blueprint path and the goal. Ask it to stress-test scope, assumptions, and verification against the repo evidence. Wait for its findings.
3. Weigh the counter-case. Revise the blueprint file yourself if the critique surfaces real gaps.

{% if can_write.verdicts_insert %}{% include "partials/act-give-verdict.md" %} Here the members are `verdict` and `bullets`.

{% endif %}`APPROVED` (plan survived the critique on the evidence) returns to approve and must cite the `path:line` evidence the critique rested on; an invented reference is refused; correct it and write the row again. `NEEDS_REVISION` re-loops after you revise. Every critique round ends with a verdict; prose records nothing.

The host advances on your verdict — do not leave the phase yourself.

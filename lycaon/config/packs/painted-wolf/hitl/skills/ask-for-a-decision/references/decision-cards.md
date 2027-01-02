# Decision-card reference

The host keeps an open question, enforces its limits and adds the choices for images.{% if can_write.user_questions_insert %}

## Mode matrix

| Need | Columns of `user_questions` | Do not send |
|---|---|---|
| Open clarification | `question` (leave `response_type`, `options`, and `purpose` out) | Unrelated questions in one |
| One choice | `question`, `response_type` `'single_choice'`, `options` `json_array('A', 'B')` (2–6) | `purpose`; fewer than two options; an Other option |
| Several choices | `question`, `response_type` `'multi_choice'`, `options` `json_array('A', 'B')` (2–6) | `purpose`; an Other option |
| Review visual(s) | `question`, `artifacts` `json_array('REF', ...)` (1–4); optional `response_type` `'text'` | `purpose` (host derives review); `options` |
| Compare variants | `question`, `purpose` `'compare'`, `artifacts` `json_array('REF A', 'REF B')` (2–4) | `options`; more than four variants |

Do not include Other on clarify choice cards — the composer accepts off-menu answers (`off_menu: true`). An image is named by its artifact id{% if mints.render %}, or by the handle of a render such as `render#N`{% endif %}{% if mints.page %}, or by the handle of a page such as `page#N`{% endif %}. Review synthesizes Approve / Request changes / Reject (or accepts open text when `response_type` is `'text'`). Comparison synthesizes variant choices A/B/C/D. Human approval is preference evidence, not proof that console, geometry, or runtime behavior is correct.{% endif %}

## Timing and blockers

Ask before survey/write only when a product preference changes the work. Do not interview for facts repository or external tools can establish. A rare mid-batch clarification requires all three: proceeding down the wrong mutually exclusive fork wastes work, tools cannot resolve it, and it is not an approval or Settings action.

When a worker reports a decision request{% if can_write.decision_answers_insert %}, answer it with an option or free text when the coordinator can decide. If human preference is required, open one card and pass the answer on to the worker that asked.{% else %}, the coordinator answers it directly when it can decide.{% endif %} A sandbox/host/environment blocker card gives concrete human steps, not Allow/Deny language and not an invented grant.{% if can_write.decision_requests_insert %}

## Worker decision requests

A worker asks with `question`, optional concrete mutually exclusive `options` (omitted when the question is open), an honest `blocker_class` — `decision` when the coordinator may answer, `checkpoint` when the user must approve, `sandbox` only for a confinement or host-environment block after the write root is declared — and `artifacts`, a list of one image or of two to four variants. The row stops the round until an answer arrives; the worker resumes on the same workspace, applies the option or free-text answer, and continues the round, so the pause is not a failure.{% endif %}

## Pending and answered state

{% if can_write.user_questions_insert %}A question to the user is pending from the moment its row is accepted, and the turn stops there. The user's reply is the only answer path; there is no timeout, default response, or parallel ask. On the next wake, a message brings the answer. Choice answers include `choices[]`; use `response` for free text or Other detail.

{% endif %}{% if can_write.decision_requests_insert %}The coordinator's answer arrives as a message, and the round goes on from there. There is no timeout and no default answer.

{% endif %}If the user names one tab, surface, file, or target, that is already a decision. Proceed in scope unless a distinct unresolved preference materially changes the requested result.

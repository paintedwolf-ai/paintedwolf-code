---
name: ask-for-a-decision
description: Ask for a blocking product choice, required human action, or review of one to four visuals.
metadata:
  paintedwolf.any_of_operations: user_questions.insert, decision_requests.insert
---

# Ask for a decision

1. Isolate one decision that changes the next action. Resolve repository facts with tools and honor any target, surface, or file the user already named instead of asking for confirmation.
2. Choose a legitimate ask:
   - Before the first writer, clarify a product fork involving target, stack/runtime, shape, scope, or done-definition.
   - Mid-batch, ask only when a mutually exclusive preference fork would waste current work and survey cannot resolve it.
   - For a host/environment blocker, give plain-language steps the human can take; never frame the card as an approval or grant.
   - For visual judgment, attach 1–4 artifacts for review/feedback, or 2–4 for comparison between alternative directions.
{% if can_write.user_questions_insert %}3. Write a short `question` for a human glance (under 800 Unicode code points). For the usual case — a question with two to four text options — insert one row into `user_questions`, last in its command, and leave `purpose` out:

{% include "partials/act-ask-person.md" %}

4. Leave `purpose` out unless pictures are attached; the host derives the card kind from `artifacts` and `response_type`. Never add an Other option — the composer accepts off-menu answers. For pictures, omit `options` and attach 1–4 items in `artifacts`:
   - **Review 1–4 pictures:** leave `purpose` out and set `artifacts` to `json_array('IMAGE ID OR PATH')` (leave `response_type` out for Approve / Request changes / Reject, or set `response_type` to `'text'` for open feedback).
   - **Compare 2–4 pictures:** set `purpose` to `'compare'` and `artifacts` to `json_array('FIRST', 'SECOND')` (leave `response_type` out or set it to `'single_choice'`).
5. The turn stops until the user answers the card; add no wait, timeout or default, and no second question while one is pending.
6. On wake, read the answer message and prefer its `choices[]` field over splitting free-form `response`. `off_menu: true` resolves the fork the same as a listed pick. Apply the decision{% if can_write.decision_answers_insert %}, or pass the answer on to the worker that asked{% endif %}.{% else %}3. Write a short `question` that cites the real constraint; include concrete, mutually exclusive `options` when discrete choices fit, or omit `options` for an open question. Insert one row into `decision_requests`, last in its command:

{% include "partials/act-ask-lead.md" %}

4. Set `blocker_class` honestly: `'decision'` when the coordinator may answer, `'checkpoint'` when the user must approve, `'sandbox'` only for a confinement or host-environment block after the write root is declared — never for missing paths, typos, or a wrong cwd. Add `artifacts` as `json_array('IMAGE ID')` (one image, or two to four variants) when the choice needs visual judgment.
5. The round stops until the coordinator answers and then goes on in the same workspace; do not deliver while the question is open.
6. On wake, read the coordinator's answer, apply the selected option or free-text direction, and continue the round on the same workspace.{% endif %}
7. Branch on structured rejection `Code:` and correct the card. Never use asks for scanner triage, Settings nudges, workflow approvals, confinement exceptions, or automatic permission grants.

See [decision cards](references/decision-cards.md) for the mode matrix, row shapes, blocker/worker handling, and held boundaries.

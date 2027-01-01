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
3. {% if can_write.user_questions_insert %}Write a short prompt for a human glance. Prefer `single_choice` or `multi_choice` with two to four crisp options over open text. Do not add an Other option — the composer accepts off-menu answers. Keep one decision under 800 Unicode code points; six options is the host maximum.{% else %}Write a short question that cites the real constraint; include concrete, mutually exclusive options when discrete choices fit, or omit `options` for an open question.{% endif %}
4. {% if can_write.user_questions_insert %}For visual review or open feedback across 1–4 artifacts, use default `purpose: review` (pass `response_type: text` for free-form critique, or omit for Approve/Changes/Reject). Use `purpose: compare` only when asking the user to choose one alternative among 2–4 variants.{% else %}Set `blocker_class` honestly: `decision` when the coordinator may answer, `checkpoint` when the user must approve, `sandbox` only for a confinement or host-environment block after the write root is declared — never for missing paths, typos, or a wrong cwd. Attach `artifact_id` for one artifact or `artifact_ids` for two to four variants when the choice needs visual judgment.{% endif %}
{% if can_write.user_questions_insert %}5. Insert one row into `user_questions`, last in its command. The turn stops until the user answers the card; add no wait, timeout or default, and no second question while one is pending.{% endif %}{% if can_write.decision_requests_insert %}5. Insert one row into `decision_requests`, last in its command. The round stops until the coordinator answers and then goes on in the same workspace; do not deliver while the question is open.{% endif %}
6. {% if can_write.user_questions_insert %}On wake, read the message with the answer and prefer `choices[]` over splitting free-form `response`. `off_menu: true` resolves the fork the same as a listed pick. Apply the decision{%if can_write.decision_answers_insert %}, or pass the answer on to the worker that asked{% endif %}.{% endif %}{% if can_write.decision_requests_insert %}On wake, read the coordinator's answer, apply the selected option or free-text direction, and continue the round on the same workspace.{% endif %}
7. Branch on structured rejection `Code:` and correct the card. Never use asks for scanner triage, Settings nudges, workflow approvals, confinement exceptions, or automatic permission grants.

See [decision cards](references/decision-cards.md) for the mode matrix, argument shapes, blocker/worker handling, and held boundaries.

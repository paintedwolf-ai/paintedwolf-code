{% include "partials/act-deliver.md" %}

It delivers and ends your round, so finish {% if profile_command_mutation %}edits and {% endif %}checks first. Nothing else is saved or run after it in the same command, and a response without it does not deliver.

- `leg_status`: `complete` when the assigned work is delivered and shown, `partial` when work remains, `blocked` when {% if profile_command_mutation %}it needs a project or machine change beyond your isolated copy; name that change{% else %}it cannot go on; name what is missing{% endif %}.{% if can_write.decision_requests_insert %} What the coordinator can decide is a question to it, not a blocked delivery.{% endif %}
- Each finding rests on a result of this round, named by its handle in `evidence`, never by its text:
{% if mints.read %}  - **A line of a file:** `path`, `line` and `excerpt` as a result printed them{% if multi_root %}, the path bare in the session folder and as `@label/path` in another folder{% endif %}. The result named must itself show that line; a command that only wrote the file does not, so read the line first.{% if mints.scan %} For what the source says, cite the source, not the scan that led you there.{% endif %}
{% endif %}  - **{% if mints.read %}Anything else{% else %}What a result shows{% endif %}{% if mints.web %}, such as a page (`web#N`){% endif %}{% if command_runs_programs %}{% if mints.web %} or{% else %}, such as{% endif %} a program's output (`command#N`){% endif %}{% if mints.scan %}{% if mints.web or command_runs_programs %} or{% else %}, such as{% endif %} rows of a scan (`scan#N`){% endif %}:** the handle and your conclusion in `note`, without `path`, `line` and `excerpt`.
{% if mints.web %}- `cited_urls`: the addresses you rely on, exactly as your web tools returned them: {{ delivery_form.cited_urls }}.
{% endif %}- `coverage_gaps`: what stayed unexamined or unclear, even without findings: {{ delivery_form.coverage_gaps }}.
- `objectives_met` and `remaining_risk`, when needed: {{ delivery_form.objectives_met }}, short sentences.{% if worker_summary_max_chars %} `summary` and `objectives_met` together take at most {{ worker_summary_max_chars }} characters.{% endif %}
{% if command_runs_programs %}- `verification`, when you checked the work: {{ delivery_form.verification }}.
{% endif %}- If the row is refused, the round stays open. Go by the `Code:`, change what it names and send the whole row again{% if mints.read or mints.web %}; when citations are dropped, set `leg_status` by what remains{% endif %}.

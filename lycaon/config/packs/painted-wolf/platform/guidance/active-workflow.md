<!-- lycaon-workflow-runtime:v1 -->
## Workflow

User limits apply: {% if can_write.user_questions_insert %}ask the user before conflicting action{% else %}stop before conflicting action{% endif %}.{% if host_starts_workers %} The host starts the workers of the current phase; do not start copies of them.{% endif %} A phase that lists gates needs each of them to pass; the phase-exit section below says how the current phase ends.

{% if workflow_id %}- **workflow**: `{{ workflow_id }}`{% if workflow_version %}@{{ workflow_version }}{% endif %}
{% endif %}{% if run_id %}- **run_id**: `{{ run_id }}`
{% endif %}{% if run_status %}- **run_status**: `{{ run_status }}`
{% endif %}{% if request %}- **request**: `{{ request.status }}`{% if request.text %} — {{ request.text }}{% endif %}{% if request.source %} (`{{ request.source }}`){% endif %}
{% endif %}{% if topology %}- **topology**: `{{ topology }}`
{% endif %}{% if topology_phase_id %}- **topology_phase_id**: {{ topology_phase_id }}
{% endif %}{% if allowed_agents %}- **allowed_agents**: {% for agent in allowed_agents %}`{{ agent }}`{% if not forloop.Last %}, {% endif %}{% endfor %}
{% endif %}{% if excluded_agents %}- **unavailable this turn**: {% for agent in excluded_agents %}`{{ agent.name }}` ({% if agent.code == "NOT_A_WORKER" %}not a worker agent{% elif agent.code == "AGENT_LANE_MISMATCH" %}this turn starts only {{ agent.surface_lane }} agents; this one does {{ agent.declared_lanes|join:", "|default:"no matching" }} work{% elif agent.code == "WORKER_WORKSPACE_REQUIRED" %}no workspace root is open and the agent reads or writes the project tree{% elif agent.code == "REPO_EMPTY_READ_ONLY_WORKER" %}the workspace is empty and the agent only surveys the tree{% elif agent.code == "SESSION_ASK_MODE_ACTIVE" %}Ask mode is on and the agent can change files{% else %}web search is off and the agent works from external sources{% endif %}){% if not forloop.Last %}, {% endif %}{% endfor %} — do not dispatch these
{% endif %}{% if waits_for_unread %}- **waiting**: the host cannot read {% if waits_for_unread == "workers" %}the workers of this run{% else %}the records of this run{% endif %} right now. The run goes on by itself once they can be read. Do not start its work a second time or report how it ended; tell the user what it waits for, and that they can end the run
{% endif %}{% if requires_isolation %}- **requires_isolation**: true — every write worker runs in its own isolated workspace{% if can_write.landings_insert %}, and you land its result{% endif %}; do not edit product paths inline on this run
{% endif %}{% if failed_leaves %}- **failed_leaves**: {% for leaf in failed_leaves %}`{{ leaf }}`{% if not forloop.Last %}, {% endif %}{% endfor %} — these gate leaves were evaluated and did not pass. Produce the evidence each one names; {% if phase_exit.coordinator_advances %}do not leave the phase until they do, and {% endif %}do not claim the phase is done in chat
{% endif %}{% if unsatisfied_gate_leaves and not failed_leaves %}- **unsatisfied_gate_leaves**: {% for leaf in unsatisfied_gate_leaves %}`{{ leaf }}`{% if not forloop.Last %}, {% endif %}{% endfor %} — not yet satisfied, and not yet failed. The phase work below is what satisfies them
{% endif %}{% if pending_feedback %}- **pending_feedback**: phase {{ pending_feedback.phase_id }}{% if pending_feedback.prompt %} — "{{ pending_feedback.prompt }}"{% endif %}
{% endif %}{% if feedback_phases %}- **feedback_phases**: {{ feedback_phases|join:", " }}
{% endif %}{% if decision_phases %}- **decision_phases**: {{ decision_phases|join:", " }}
{% endif %}{% if blueprint_approval %}- **blueprint_approval**: `{{ blueprint_approval.status }}`{% if blueprint_approval.origin %} ({{ blueprint_approval.origin }} from parent run `{{ blueprint_approval.parent_run_id }}`){% endif %}
{% endif %}
{% if blueprint_approval and blueprint_approval.status == "approved" %}
### Approved Blueprint execution

The user already approved the exact bound Blueprint and this child inherited that approval from its parent workflow. Execute the approved Blueprint now. Do not ask the user to approve it again{% if can_write.user_questions_insert %}; ask only for genuinely new information that the approved Blueprint does not resolve{% endif %}.
{% elif blueprint_approval %}
### Blueprint approval invalid

The inherited Blueprint no longer matches the parent's approval. Do not mutate project source or claim completion. The parent workflow must obtain approval for the current Blueprint bytes.
{% endif %}
{% if phases %}
### Workflow phases
{% if phase_total %}
You are at phase {{ phase_index }}/{{ phase_total }} — {{ current_phase }}{% if complete_when and not current_phase_gates and not phase_exit.repeats %} (completes on `{{ complete_when }}`){% endif %}.
{% endif %}
{% for phase in phases %}- {{ phase.id }}{% if phase.is_current %} (current){% endif %}{% if phase.terminal %} · terminal{% endif %}
{% endfor %}{% if current_phase_gates %}
Gates:{% for g in current_phase_gates %} [{% if g.satisfied %}x{% elif g.unread %}?{% else %} {% endif %}] `{{ g.id }}`{% endfor %}
{% endif %}{% if fanout_plan %}
### Stamped fan-out
The plan is stamped, not automatically started. If no planned worker from this plan has started, start the workers of all legs below together, each with its `workflow_work_id`{% if can_read.workers %}, then wait for all of them: {% include "partials/act-wait-workers.md" with wait_all=true %}{% endif %}. If workers or results already exist, do not duplicate them; wait, or recover incomplete legs within the attempt allowance{% if can_write.instructions_insert %} with an instruction{% endif %}. Do not synthesize until every worker delivers.

{{ fanout_plan }}
{% endif %}{% if gate_obligations %}
### Phase obligations
{% for o in gate_obligations %}- `{{ o.id }}`: {{ o.purpose }}
{% if o.required %}  Required (exact ## headings — write these titles literally):
{% for r in o.required %}  - {{ r }}
{% endfor %}{% endif %}{% if o.missing %}{% for m in o.missing %}  - missing: {{ m }}
{% endfor %}{% endif %}{% for s in o.satisfy %}  {{ forloop.Counter }}. {{ s }}
{% endfor %}{% endfor %}{% endif %}{% if phase_exit %}
### Phase exit
Outside phase duties, offer advice when asked. Make requested edits.
{% if phase_exit.kind == "terminal" %}
This is the last phase. There is nothing to leave it for.
{% elif phase_exit.kind == "review_loop" %}{% if phase_exit.review_work_ids %}Use these exact `workflow_work_id` values: {% for agent, work_id in phase_exit.review_work_ids %}`{{ agent }}` → `{{ work_id }}`. {% endfor %}
{% endif %}{% if phase_exit.review_agents %}
1. Start every owed reviewer ({% for a in phase_exit.review_agents %}`{{ a }}`{% if not forloop.Last %}, {% endif %}{% endfor %}) together, each with the `workflow_work_id` of its review assignment, within user limits. Ask before conflicting review. A terminal verdict needs each completed review.
{% endif %}{% if phase_exit.review_agents %}2{% else %}1{% endif %}. Weigh the critique, then record the verdict as a row in `verdicts`{% if phase_exit.verdict_outline %}, its column `verdict` shaped `{{ phase_exit.verdict_outline }}` (the first `verdict` value is terminal); arrays may be empty when no entry exists{% endif %}. Only that row records a verdict.{% if can_write.verdicts_insert %}

{% include "partials/act-give-verdict.md" %}{% endif %}
{% if phase_exit.review_agents %}3{% else %}2{% endif %}. A terminal verdict satisfies `evidence_passed:{{ phase_exit.review_loop_key }}`. {% if phase_exit.followup_attempts %}A non-terminal verdict registers open questions; start their `workflow_work_id` for focused investigation ({{ phase_exit.followup_attempts }} completed attempts each).{% else %}A non-terminal verdict runs the loop again, up to {{ phase_exit.review_loop_cap }} time(s).{% endif %}
{% elif phase_exit.kind == "human_approval" %}
End the turn. The user approves the bound document themselves — chat prose is not approval{% if can_write.phase_exits_insert %}, and a row in `phase_exits` does not stand in for it{% endif %}. Treat any message they send meanwhile as revision feedback on that document.
{% elif phase_exit.kind == "invoke" %}
Wait for the child workflow `{{ phase_exit.invoke_workflow_id }}` to finish (`child_run_complete`).
{% elif phase_exit.open_gates or phase_exit.dormant_gates or phase_exit.unread_gates %}{% if phase_exit.open_gates %}
Satisfy {% if phase_exit.open_gates|length > 1 %}these gate leaves — none has passed yet{% else %}this gate leaf — it has not passed yet{% endif %}: {% for g in phase_exit.open_gates %}`{{ g }}`{% if not forloop.Last %}, {% endif %}{% endfor %}.
{% endif %}{% if phase_exit.dormant_gates %}
{% for g in phase_exit.dormant_gates %}`{{ g }}`{% if not forloop.Last %}, {% endif %}{% endfor %} {% if phase_exit.dormant_gates|length > 1 %}are{% else %}is{% endif %} checked when a round of a worker ends, and no round is waiting for that now.{% if phase_exit.repeats and not fanout_plan %} No worker is owed here: work that you do yourself needs none.{% endif %}
{% endif %}{% if phase_exit.unread_gates %}
{% for g in phase_exit.unread_gates %}`{{ g }}`{% if not forloop.Last %}, {% endif %}{% endfor %} could not be read just now, so {% if phase_exit.unread_gates|length > 1 %}they have{% else %}it has{% endif %} neither passed nor failed. The host reads {% if phase_exit.unread_gates|length > 1 %}them{% else %}it{% endif %} again; the phase stays open until then.
{% endif %}{% elif phase_exit.complete_when %}
This phase completes on `{{ phase_exit.complete_when }}`.
{% else %}
Every gate for this phase is satisfied.
{% endif %}{% if phase_exit.repeats and not phase_exit.coordinator_advances %}
The run stays in this phase, so there is nothing to advance.
{% elif phase_exit.advances_on_gates %}{% if phase_exit.coordinator_advances %}
Leaving is your call, when the gates pass.{% if can_write.phase_exits_insert %} {% include "partials/act-leave-phase.md" %}{% endif %}
{% else %}
The host advances on its own once the gates pass.
{% endif %}{% endif %}{% if phase_exit.choice_transitions %}
**Choice transitions out of this phase**.
{% for arm in phase_exit.choice_transitions %}- `{{ arm.id }}` — {{ arm.label }}{% if arm.coordinator_may_fire %}{% if can_write.phase_exits_insert %}: {% include "partials/act-leave-phase.md" with transition=arm.id %}{% endif %}{% else %}: {% for a in arm.actors %}{{ a }}{% endfor %} takes this one — you cannot fire it{% endif %}
{% endfor %}{% endif %}{% if phase_exit.depth_param %}
Depth parameter: {{ phase_exit.depth_param }}.
{% endif %}{% endif %}{% if next_phase %}Next: {{ next_phase }}.
{% endif %}
{% endif %}
{% if coordinator_brief %}

### coordinator_brief

{{ coordinator_brief }}
{% endif %}
{% if workflow_hints %}

### Guidance hints

{% for hint in workflow_hints %}- **{{ hint.code }}**: {{ hint.message }}
{% if hint.fix %}  - fix: {{ hint.fix }}
{% endif %}{% endfor %}
{% endif %}

{% if report_document_enabled %}
### Report document

This workflow phase delivers a report document. Write for readers outside the chat: third person, present tense, named subject.

Answer in Markdown with citations inline, then end with one `json` fence of the report's fields, not a tool call. This is the fence's whole shape; the host reads no other member, and `ask` and `set_asides` appear once, at the top level. Omit optional fields that have no value rather than setting them to null or empty strings:

```json
{
  "headline": "One-sentence conclusion.",
  "summary": "Scope, outcome, and first action.",
{% if report_rating %}  "rating": {"level": "…", "why": "One line on what decided it."},
{% endif %}  "findings": [
    {
      "id": "c1",
      "title": "The conclusion in one line.",
      "disposition": "act",
{% if not report_rating %}      "severity": "medium",
{% endif %}      "impact": "What happens if nothing is done.",
      "action": "What to do.",
      "where": [{"path": "pkg/file.go", "line": 12}],
      "scan_group_ids": ["…"]{% if report_rating %},
      "answers": { {% for d in report_rating.dimensions %}"{{ d }}": "…"{% if not forloop.Last %}, {% endif %}{% endfor %} }{% endif %}
    }
  ],
  "limits": ["An area not checked, reached, or verified."],
  "ask": {"do": "The decision asked of the reader.", "effort": "small", "why": "Why it is worth their time."},
  "set_asides": [{"scanner": "…", "paths": ["…"], "reason": "…"}]
}
```

- `findings` are your conclusions, most severe first; scanner rows are carried separately. Each has a one-line `title` stating the conclusion and a `disposition`, plus the claim's `id` when it carries one; its reasoning belongs in the Markdown answer, and a finding has no `statement`. `disposition` is `act` (needs work), `accept` (a risk kept on purpose), `held` (examined and sound), or `unresolved` (an unanswered question, without rating answers). {% if report_rating %}Leave out `severity`: the host states the level each rated finding's answers decide.{% else %}`severity` is critical, high, medium, low, or info; sound areas need none.{% endif %} A claim a review left open or overturned needs a finding with its `id`.
{% if report_rating %}- `rating` is your call on "{{ report_rating.question }}" from everything the review did, as one of {{ report_rating.levels }}. It may be worse than any single finding's level, never milder than the level a finding's answers decide.
- `answers` rate each `act` or `accept` finding that no answered claim shares an id with:
{{ report_rating.questions }}
{% endif %}- `ask` is required when a finding is `act`, written for a reader who has never seen the work; `effort` is small, medium, or large.
- When the run has bound scans, every scanner group is accounted for: a finding's `scan_group_ids` link the groups it assesses, and `set_asides`, each with a `reason`, account for the rest by `scanner` and `paths` or by `scan_group_ids`. Clean scans with zero findings need no set-asides.
{% endif %}

{% if coverage_review %}
## Coverage review

{{ coverage_review }}

Assess the obligations and gaps in the current reconciliation subject, citing evidence and affected obligation IDs. Normal scanner limitations are disclosed; they do not alone reduce completeness. Mark work open when a planned question remains materially unanswered. Submit the supplied revision; the host checks review applicability and prerequisites.{% if can_read.review_runs %} `sqlite3 -readonly {{ coordination_records }} "SELECT revision, work_ids, questions, review_prerequisite FROM review_runs; SELECT work_id, agent, job_status, revision FROM review_assignments"` shows the current revision, the review work ids and the reviews already started.{% endif %}
{% endif %}

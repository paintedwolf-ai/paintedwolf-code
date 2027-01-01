# Briefs and topologies

The dispatch guidance below is coordinator-only: a worker applies the matching guidance within its own assignment and reports dispatch needs to the parent.

## Topology selection

| Situation | Dispatch shape | Stop condition |
|---|---|---|
| Unknown repository layout | Parallel bounded read workers, then builders | The read workers identify assigned paths and the remaining decision |
| Current external fact changes design | Research, coordinator synthesis, then builders | Each blocking claim has fetched evidence or is reported unknown |
| Supplemental external question | Research beside independent builders | Builders have a safe default that does not depend on the answer |
| Stable cross-component interface | One write worker per assigned component | Every shared invariant appears in each affected brief |
| Configuration matrix | One worker per independent configuration group | Every declared cell has an outcome or explicit omission |
| Competing approaches | Independent alternatives against one frozen rubric | Reject losers and integrate one selected result |
| Independent fix set | Partition by root cause and non-overlapping paths | Every finding maps to exactly one worker |
| Integrated change needs confidence | Parallel read-only review and verification workers | Findings are resolved or reported as remaining risk |
| Complementary facts from different roles | Role set in one wave (e.g. web + repo research, research + implement){% if profile_has_record_finding %}; brief `record_finding` sharing{% endif %} | Each role's questions have grounded notes or explicit unknowns |

Do not mix read and write workers in one slice when the read workers are expected to discover write assignments. Do not parallelize stages whose outputs determine the next stage's interface or scope.

## Sizing by shape

Host sizing integers are in [the orchestration procedure](references/orchestrate_a_large_task.md) (**Sizing by shape**{% if profile_has_skills_read and root_count %}, rendered at `skills_read`{% endif %}). This file is topology-only.

Every row above names what to count — components, root causes, configuration groups, areas, roles, approaches. That count is the wave. Prefer{% if profile_has_task %} another focused `task` over a kitchen-sink brief, and{% endif %} a role set{% if profile_has_record_finding %} with `record_finding` sibling notes{% endif %} when complementary agents should share facts mid-flight.

## Dependencies and shared agreements

{% if profile_has_task %}Name dependencies in the dispatch fields rather than hoping waves line up:

- `after_workers` — the consumer worker starts only after each listed producer worker delivers a complete result and its write changes land. A producer sent back for corrections holds its consumers until it delivers again. Use it for stages that build on landed output, and do not combine it with `scope.base_overlay_id`.
- `scope.base_overlay_id` — stacks a fresh write worker on a pending result handle so both workers edit the same line of work; the base result must still promote for the stack to land.
{% if profile_has_instruct_worker %}- Follow-up for an existing worker goes through `instruct_worker`, not `task`: the worker keeps its conversation and workspace, so it is not a way to pick up a sibling's new edits before they land.{% endif %}
- `shared_context` — up to 8192 bytes of interface agreements copied to each collaborating worker; give every collaborator the same text so their interfaces cannot diverge.{% else %}Report dependencies and shared interface agreements to the parent, which names them in the dispatch fields.{% endif %}

## Self-contained worker brief

Use this order so a worker can act without the parent transcript:

1. **Goal:** one observable outcome.
2. **Known facts:** repository receipts or external evidence that the worker may trust as the coordinator's synthesis.
3. **Decisions:** interfaces, formats, naming, compatibility bounds, and choices already settled.
4. **Assigned output:** paths or external state assigned only to this worker. Say what the result should contain. Build output and caches a worker produces can be left out when landing with `drop`.
5. **Constraints:** project policy, generated-file rules, non-goals, and irreversible-action boundaries.
6. **Recommended procedure:** at most one clearly applicable skill, stated as advice.
7. **Done criteria:** edits, checks, evidence, and completion-report expectations.
8. **Allowed uncertainty:** questions that may remain unresolved without blocking the round.

Avoid pasted conversation, loaded conclusions, open-ended repository searches, or instructions to wait for sibling file state. If a worker must learn a fact before acting, run that research round first.

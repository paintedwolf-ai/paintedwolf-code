# Orchestrate a large task

**Entry check:** use this when the work divides into pieces for several workers. Finish small work of your own before dispatching: while workers run you read and direct, and edits wait for them or go to them.

Dispatch steps are coordinator-only: workers apply decomposition, dependency, and verification within their assignment and report dispatch needs to the parent.

## Workflow

1. Investigate until you can name the deliverables, stable interfaces, constraints, likely paths, and unresolved decisions. Use current external research before dispatch when a changing fact can alter the design.
2. Classify every unresolved fact as blocking or supplemental. Finish blocking research before dependent builders start. Run supplemental research in parallel only when builders have a safe default.
3. Write down the deliverables{% if can_write.plan_insert %} as rows of the plan{% endif %} before the first worker starts, one for each, and update them from what the workers deliver. Do not keep a parallel prose plan. Open rows identify remaining outcomes, not a required worker count.
4. Match the topology to the work with **Sizing by shape** below, and read [briefs and topologies](references/orchestrate_a_large_task-briefs-and-topologies.md) when choosing between read workers, staged research, responsibility fan-out, configuration fan-out, alternatives, role sets, or independent fixes. Choose coherent assignments within the available capacity.{% if can_write.workers_insert %}
5. Pick each worker's `agent_type` from the spawn roster in your prompt. It is host-generated and lists every id you may pass, what each one may edit, and which run commands; an id that is not on it rejects with `DISALLOWED_AGENT`. Match the roster entry's capability to the worker's effect: reading and research, product edits, test edits, review, or running commands.
6. Give each worker one focus and a self-contained `brief`: one goal, only material facts and references, decided constraints, and concrete `done_when`. Workers cannot read this conversation or each other's files.{% else %}
5. Apply the worker guidance in the note above to your own assignment; verify your outcome against its `done_when` before reporting.
6. Do not dispatch; report what a dispatch decision needs to the parent.{% endif %}
{% if can_write.workers_insert %}7. Set the remaining columns deliberately:
   - `files` — likely starting points only, not a reading list.
   - `paths` in `scope` — optional focus hints for any worker; they do not limit access or promotion.
{% if profile_has_instruct_worker %}   - To continue or reuse an existing worker, call `instruct_worker` by worker name instead of starting another.
{% endif %}   - `base_overlay_id` in `scope` — a pending write result handle when a fresh worker must stack on unlanded changes.
   - `after_workers` — sibling producer worker names that must deliver a complete result and land their changes before this worker starts; a producer sent back holds this worker until it delivers again. Do not combine it with `base_overlay_id`.
   - `shared_context` — up to 8192 bytes of interface agreements copied to each collaborating worker; give collaborators the same text.
8. Add a recommended procedure to the `constraints` of the brief when one listed skill clearly fits: `Recommended procedure: use the <name> skill.` This does not replace a complete brief. Do not prescribe a skill because its name is adjacent to the topic.{% else %}7. Report likely starting paths, focus hints, and any producer this work must follow to the parent.
8. Name a fitting skill in your report when the parent should recommend one.{% endif %}
9. Keep dependent stages sequential{% if can_write.workers_insert %}; when a consumer must start only after a producer's changes land, name the producer workers in `after_workers`{% endif %}. Workers can share findings with one another, but one that arrives after a design choice is no prerequisite.
10. Wait for every dispatched worker, read each result's report and change summary, open what needs a closer look{% if profile_has_preview_overlay %} with `preview_overlay`{% endif %}, integrate write overlays explicitly, send partial work back{% if profile_has_instruct_worker %} with `instruct_worker`{% endif %}, and verify the combined result once no worker is running.

## Sizing by shape

Host in-flight cap **{{ max_in_flight }}**. A worker round runs as long as its work takes; you hear when a round runs long or goes quiet.

Use these shapes to identify useful assignments. Group small related outputs when separate workers would add little value.

| Shape | Count |
|---|---|
| Responsibility fan-out — a stable interface with several components behind it | one worker per component with assigned output paths |
| Independent fix set — findings partitioned by root cause | one worker per root cause, non-overlapping paths |
| Configuration matrix — the same change across independent groups | one worker per group |
| Hunt / breadth — unknown layout across distinct areas | one bounded read worker per area; **~{{ hunt_wave_workers }}** in a wave is ordinary when scopes do not duplicate |
| Role set — one deliverable needing complementary roles | one worker per role, same wave, briefed to share their findings |
| Competing approaches — one decision, several candidate designs | one worker per approach, judged against one frozen rubric |

Useful independent workers can overlap within the host cap; duration and shared resources still determine latency. The host wakes you per envelope. Start independent outcomes together; sequence workers for dependencies you can name.

A long round is not a failed one. A worker that cannot finish reports what remains in its result; direct that worker to continue{% if profile_has_instruct_worker %} with `instruct_worker`{% endif %}, or re-scope the work.

## Stopping rule

Orchestration ends when every checklist row is closed by an integrated overlay, an explicit rejection{% if profile_has_shelve_overlay %} or shelved result{% endif %}, or a named blocker — not when the last worker returns. Send a partial worker back{% if profile_has_instruct_worker %} with `instruct_worker`{% endif %} at most once; work that fails twice is a decomposition problem, so re-scope it or take it inline rather than sending a third round. Do not add a wave to chase a deliverable no one claimed: put it on the checklist and decide it deliberately.

{% if can_write.workers_insert %}## The statement

Start workers that are ready together; further independent ones may follow while they run.

{% include "partials/act-start-worker.md" %}

A brief with every list:

```sql
json_object(
  'goal', 'Implement the named component.',
  'known_facts', json_array('A fact that the worker cannot find out on its own.'),
  'constraints', json_array('A settled interface, name or limit.', 'Recommended procedure: use the `evolve-a-system` skill.'),
  'done_when', json_array('Something that can be observed.', 'verify passes on the final revision'),
  'context_refs', json_array('path/to/reference.go:120'))
```

{% endif %}## Report

State the topology and why, each worker's outcome (integrated, repaired, rejected, still open), the combined verification evidence, and any deliverable no worker claimed. Report only evidence that survived integration.

# Orchestrate a large task

**Entry check:** use this for work with several concurrent or dependent worker outcomes, or one bounded assignment needing isolation, a worker capability, or extra context. Keep trivial work inline, and do it before dispatching: while workers run you read and direct, and edits wait for them or go to them.

Dispatch steps are coordinator-only: workers apply decomposition, dependency, and verification within their assignment and report dispatch needs to the parent.

## Workflow

1. Investigate until you can name the deliverables, stable interfaces, constraints, likely paths, and unresolved decisions. Use current external research before dispatch when a changing fact can alter the design.
2. Classify every unresolved fact as blocking or supplemental. Finish blocking research before dependent builders start. Run supplemental research in parallel only when builders have a safe default.
3. Seed progress deliverables{% if profile_has_update_progress %} with `update_progress(replace=[…])`{% endif %} before the first dispatch — one pending row per deliverable{% if profile_has_update_progress %}, updated by ID (`update`) and reconciled via `acknowledge_results`{% else %}, updated from worker outcomes{% endif %}. Do not keep a parallel prose plan. Open rows identify remaining outcomes, not a required worker count.
4. Match the topology to the work with **Sizing by shape** below, and read [briefs and topologies](references/orchestrate_a_large_task-briefs-and-topologies.md) when choosing between scouts, staged research, responsibility fan-out, configuration fan-out, alternatives, role sets, or independent fixes. Choose coherent assignments within the available capacity.{% if profile_has_task %}
5. Pick each worker's `agent_type` from the spawn roster in your prompt. It is host-generated and lists every id you may pass, what each one may edit, and which run commands; an id that is not on it rejects with `DISALLOWED_AGENT`. Match the roster entry's capability to the worker's effect: reading and research, product edits, test edits, review, or running commands.
6. Give each `task()` one focus and a self-contained `brief`: one goal, only material facts and references, decided constraints, and concrete `done_when`. Workers cannot read this conversation or each other's files.{% else %}
5. Apply the worker guidance in the note above to your own assignment; verify your outcome against its `done_when` before reporting.
6. Do not dispatch; report what a dispatch decision needs to the parent.{% endif %}
{% if profile_has_task %}7. Set the remaining fields deliberately:
   - `files` — likely starting points only, not a reading list.
   - `scope.paths` — optional focus hints for any worker; they do not limit access or promotion.
{% if profile_has_instruct_worker %}   - To continue or reuse an existing worker, call `instruct_worker` by worker name instead of `task`.
{% endif %}   - `scope.base_overlay_id` — a pending write result handle when a fresh worker must stack on unlanded changes.
   - `after_workers` — sibling producer worker names that must deliver a complete result and land their changes before this worker starts; a producer sent back holds this worker until it delivers again. Do not combine it with `scope.base_overlay_id`.
   - `shared_context` — up to 8192 bytes of interface agreements copied to each collaborating worker; give collaborators the same text.
8. Add a recommended worker procedure to `brief.constraints` when one listed skill clearly fits: `Recommended procedure: use the <name> skill.` This does not replace a complete brief. Do not prescribe a skill because its name is adjacent to the topic, and do not invent a task argument for skills.{% else %}7. Report likely starting paths, focus hints, and any producer this work must follow to the parent.
8. Name a fitting skill in your report when the parent should recommend one.{% endif %}
9. Keep dependent stages sequential{% if profile_has_task %}; when a consumer must start only after a producer's changes land, name the producer workers in `after_workers`{% endif %}.{% if profile_has_record_finding %} Workers may exchange short grounded findings via `record_finding`, but a message arriving after a design choice is not a prerequisite.{% endif %}
10. Wait for every dispatched worker, read each result's report and change summary, open what needs a closer look{% if profile_has_preview_overlay %} with `preview_overlay`{% endif %}, integrate write overlays explicitly, send back a worker that stopped with work left{% if profile_has_instruct_worker %} with `instruct_worker`{% endif %}, and verify the combined result once no worker is running.

## Sizing by shape

Host in-flight cap **{{ max_in_flight }}**. A worker round runs as long as its work takes; you hear when a round runs long or goes quiet.

Use these shapes to identify useful assignments. Group small related outputs when separate workers would add little value.

| Shape | Count |
|---|---|
| Responsibility fan-out — a stable interface with several components behind it | one worker per component with assigned output paths |
| Independent fix set — findings partitioned by root cause | one worker per root cause, non-overlapping paths |
| Configuration matrix — the same change across independent groups | one worker per group |
| Hunt / breadth — unknown layout across distinct areas | one bounded read worker per area; **~{{ hunt_wave_workers }}** in a wave is ordinary when scopes do not duplicate |
| Role set — one deliverable needing complementary roles | one worker per role, same wave{% if profile_has_record_finding %}, briefed to share via `record_finding`{% endif %} |
| Competing approaches — one decision, several candidate designs | one worker per approach, judged against one frozen rubric |
| Deep single thread — sequential diagnosis or one assigned deep edit path that materially benefits from isolation, a worker-only capability, or extra context | 1 |
| Throwaway / bounded — smoke, verify, single-path check | 1 per check |

Useful independent workers can overlap within the host cap; duration and shared resources still determine latency. The host wakes you when a worker finishes or needs you. Start independent outcomes together; sequence workers for dependencies you can name. Reuse an idle worker when follow-on work touches paths it already knows; start a new worker for unrelated work.

A long round is not a failed one. A worker that cannot go on reports what it needs in its result; direct that worker to continue{% if profile_has_instruct_worker %} with `instruct_worker`{% endif %}, or re-scope the work.

## Stopping rule

Orchestration ends when every checklist row is closed by an integrated overlay, an explicit rejection{% if profile_has_shelve_overlay %} or shelved result{% endif %}, or a named blocker — not when the last worker returns. Send back a worker that stopped with work left{% if profile_has_instruct_worker %} with `instruct_worker`{% endif %} at most once; work that fails twice is a decomposition problem, so re-scope it or take it inline rather than sending a third round. Do not add a wave to chase a deliverable no one claimed: put it on the checklist and decide it deliberately.

## Dispatch shape

Batch ready peers when practical; additional independent workers may follow while workers run. `brief` is a structured object, not prose.

```text
task(
  agent_type="<id from the spawn roster>",
  brief={
    "goal": "Implement the named component.",
    "known_facts": ["<fact the worker cannot recover on its own>"],
    "constraints": ["<settled interface, naming, or non-goal>",
                    "Recommended procedure: use the `evolve-a-system` skill."],
    "done_when": ["<observable acceptance criterion>",
                  "verify passes on the final revision"],
    "context_refs": ["path/to/reference.go:120"]
  },
  files=["named/start/path"],
  scope={mode: "write", paths: ["assigned/**"]}
)
```

## Report

State the topology and why, each worker's outcome (integrated, repaired, rejected, still open), the combined verification evidence, and any deliverable no worker claimed. Report only evidence that survived integration.

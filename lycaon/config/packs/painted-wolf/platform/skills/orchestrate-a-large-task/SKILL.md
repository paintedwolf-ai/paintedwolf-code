---
name: orchestrate-a-large-task
description: Split broad work across task workers and integrate it, for staged research, parallel fixes, configuration matrices, competing approaches, or repo-wide rule sweeps.
metadata:
---

# Orchestrate a large task

**Entry check:** the work divides into pieces for several workers. Finish small work of your own before dispatching: while workers run, edits to the project wait for them or go to them.{% if not can_write.workers_insert %}

You are a worker: apply decomposition, dependency, and verification within your assignment and report work needing another role to the parent. Do not dispatch, invent results, or widen scope.{% endif %}

## The loop

1. **Investigate until you can name** the deliverables, stable interfaces, constraints, likely paths, and open decisions.
2. **Classify each open fact as blocking or supplemental.** Finish blocking research before dependent builders start.
3. **Write down the deliverables**{% if can_write.plan_insert %} as rows of the plan{% endif %}{% if can_write.workers_insert %} before the first worker starts{% endif %}, one for each outcome.
4. **Choose topology from the work's shape**, not capacity; the host runs at most **{{ max_in_flight }}** workers at once.{% if can_write.workers_insert %}
5. **Pick `agent_type` from the prompt's spawn roster**, matching effect (read, edit, test, review, run). Unlisted ids fail.
6. **Give each worker one focus and a self-contained `brief`**: goal, facts, constraints, concrete `done_when`. Workers share neither this chat nor sibling files.{% else %}
5. **Verify your own assignment against its `done_when` before reporting.**
6. **Hand back evidence, not prose**: integrated overlays, explicit rejections, or a named blocker.{% endif %}
7. **Keep dependent stages sequential.** Workers can share findings with one another, but a finding releases no one who waits.
8. **Wait for every worker, read each result's report and change summary, open what needs a closer look{% if can_read.result_changes %} in `result_changes` of the session records{% endif %}, integrate write overlays explicitly, and verify the combined result once no worker is running.**

Stop when every checklist row is closed by an integrated overlay, an explicit rejection{% if can_write.shelvings_insert %} or shelved result{% endif %}, or a named blocker. Send a partial result back to its worker{% if can_write.instructions_insert %} with an instruction{% endif %} at most once; a second failure is a decomposition problem.

## Procedures

{% if can_write.workers_insert %}Read the full procedure before first dispatch for sizing, the columns of a worker and the form of the statement.

- [Orchestrate a large task](references/orchestrate_a_large_task.md): briefing, width, integration. Topologies: [briefs and topologies](references/orchestrate_a_large_task-briefs-and-topologies.md).
- [Research then implement](references/research_then_implement.md): versions, APIs, or unfamiliar architecture could change the build.
- [Compare implementation approaches](references/compare_implementation_approaches.md): undecided design; judge isolated alternatives on a frozen rubric.
- [Parallelize a configuration matrix](references/parallelize_a_configuration_matrix.md): one contract across platforms, versions, providers, or flags.
- [Parallelize independent fixes](references/parallelize_independent_fixes.md): separable failures partitioned by root cause on disjoint paths.
- [Sweep a policy class](references/sweep_a_policy_class.md): one rule applied across scope with a regression guard.
{% else %}The procedure and references are for a session that can dispatch workers; put what you need from them in your report.
{% endif %}
## Report

The topology and why; each worker's outcome (integrated, repaired, rejected, open); the combined verification evidence; and any deliverable no worker claimed.

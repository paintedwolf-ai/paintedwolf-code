# Parallelize independent fixes

**Entry check:** you have a list of concrete items, each with its own evidence, and fixing one does not change the diagnosis of another. If the items likely share one root cause, fix that first — a wave of workers all patching the same bug produces conflicting overlays.

The dispatch steps below are coordinator-only: a worker applies the matching fix guidance within its own assignment and reports dispatch needs to the parent.

## Workflow

1. Normalize the input into an item table before counting workers. One row per item, each row carrying the evidence that proves it exists:

   | Item | Evidence | Suspected root cause | Assigned paths | Worker |
   |---|---|---|---|---|
   | `TestCheckoutTotal` fails | `want 1050, got 1000` | rounding in `price.go` | `billing/price*.go` | 1 |
   | `TestCartTotal` fails | `want 1050, got 1000` | rounding in `price.go` | `billing/price*.go` | 1 |
   | SARIF `G402` in `tls.go` | finding id `G402-3` | separate | `net/tls.go` | 2 |

2. Group by root cause first. Items sharing a suspected cause go to one worker, as in rows 1–2 above — splitting them races two workers to write the same fix.
3. Assign every item to exactly one worker, and give each worker non-overlapping paths. Assign a shared helper to one worker, or to a foundational worker that runs first and lands before the rest start.
4. Pick each worker's `agent_type` from the spawn roster in your prompt, matching the roster entry's capability to the worker's effect.
5. {% if can_write.workers_insert %}Put item ids and evidence into the brief's `known_facts`, boundaries into `constraints`, and completion checks into `done_when`.{% else %}Report item ids, evidence, boundaries, and completion checks for each item to the parent.{% endif %} Recommend a focused skill when one fits — `design-and-debug-tests`, `triage-security-findings`, or the applicable migration procedure.
6. Require every worker to account for each assigned item as fixed, invalid, duplicate, blocked, or still failing. A green command without per-item accounting is an incomplete result, not a pass.
7. Wait for all workers, integrate complete overlays deliberately, and send only the specific items a partial worker left unresolved back to that worker{% if profile_has_instruct_worker %} with `instruct_worker`{% endif %}.
8. Run one combined verification after integration. Isolated workers cannot observe shared-state and ordering failures, so this run is the only evidence that the fixes compose.

## Stopping rule

Reconcile against the original item table: every row ends in one of the five states. Items nobody mentioned are unresolved, never assumed passing. Send a worker back at most once per item — an item that fails twice needs diagnosis, not another round.

## Report

The item table with each row's final state, which workers received follow-up instructions and why, the combined verification result, and any item still unresolved with its blocker.

Work sequentially instead when items overlap heavily, when one foundational change will invalidate later diagnoses, or when the verification environment cannot run safely in parallel. For wave width, follow the sizing table in `references/orchestrate_a_large_task.md`.

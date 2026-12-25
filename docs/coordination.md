# Coordination

Coordination lets one session use parallel workers without shared scratch, racing writes or a history spread over several transcripts.

A worker is a durable named collaborator whose rounds each settle an immutable result. The coordinator sees its work as ordinary transcript rows and a bounded summary; the person follows it, and any workers it starts, in the **Workers** tab. The record of what a worker changed is complete; what is shown of it is bounded and counted.

**See also:** [Worker result contract](worker-result-contract.md) · [Architecture](architecture.md) · [Session](session.md) · [Tools](tools.md) · [Grounding](grounding.md)

**Machine truth:** `coordinator-flow.yaml` and `coordinator-surfaces.yaml` in `lycaon/config/packs/painted-wolf/platform/host/`, compiled by `lycaon/internal/coordinator/surface/` · tool schemas and rejection codes in the same pack · `lycaon/internal/worker`, `workerrecords`, `workerplan`, `spawn` and `sourceworkspace`

---

## Why workers are isolated

Each worker has its own child session and, for write work, its own private workspace, kept across rounds. Workers share no transcript scratch, no write tree and no authority merely because the coordinator has it; what the coordinator needs comes back in the result or a message.

Write workers change private views, and the host lands observed changes only after verification and conflict review. Task paths name the assignment's focus and never grant, restrict or filter anything: permissions come from the tool profile and confinement, and promotion uses the changes the host observed.

## Four planes

| Plane | Question | Durable authority |
|---|---|---|
| **Progress** | What work remains in this root session? | Session checklist |
| **Findings** | What should other workers or the coordinator know? | Findings store |
| **Board** | What is true about the project and active work now? | Query-time projection |
| **Blueprints** | What governing plan has been reviewed? | Project overlay file |

A finding does not close a progress item, a checklist is not a governing plan, and the board is derived orientation, not a notebook. Findings carry a resolvable evidence or path reference and reach other workers as untrusted observations.

---

## Execution modes

Machine state, not the request's wording, selects the mode:

| Mode | Purpose | Project changes |
|---|---|---|
| **Investigate** | Understand the request, do bounded direct work, decide whether parallel work helps | Writing tools load only when the coordinator takes that step |
| **Orchestrate** | Brief, monitor, review and integrate workers | Read-only while any worker runs; results land through promotion |
| **Wrap up** | Reconcile proof and produce one grounded answer | None |

**While any worker runs, the coordinator is read-only.** It reads the project and the workers' results, briefs and instructs workers, and lands, rejects or shelves results; it does not write or execute. A coordinator editing alongside its workers turns integration into a race. Read-only serves better than removing tools: briefing workers needs reads, and a refusal can say why and until when, where a missing tool teaches nothing. Every refused write or executing command, by any route, returns `COORDINATOR_ORCHESTRATE_WRITE_DENIED` with the live counts of running workers and pending results and whether direct work returns. The purpose is also stated on entering and leaving the mode.

Direct work returns once no worker runs and every result is landed or set aside. With no worker running and a result pending, the coordinator may run checks on what it lands. Whether direct work returns at all is computed, not assumed: the host evaluates the same flow table with the worker counts at zero. A session a workflow keeps orchestrating, or an Ask or vet session, stays a director, and nothing promises otherwise.

The host compiles each turn's tool surface from workflow phase, worker state, pending results and posture. A tool absent from the compiled surface cannot be requested into the turn. Each surface has a **floor**, offered on every call, and a **loadable** set; on the investigate surface every mutating, running or delegating tool is loadable, so mutation is a step the coordinator takes rather than falls into. Loading is a habit boundary, not a permission one ([Decision engine](decision-engine.md)).

## Coordinator batch lifecycle

One visible human request defines one batch and one final synthesis.

```mermaid
stateDiagram-v2
    [*] --> pre_dispatch: visible human request
    pre_dispatch --> dispatch: first write worker enqueued
    dispatch --> integrate: write results ready
    dispatch --> synthesize: workers settled, no write results
    integrate --> synthesize: results resolved and proof current
    synthesize --> closed: grounded response committed
    closed --> pre_dispatch: next visible human request
```

Host wakes and worker completions belong to the existing batch. A partial worker or merge problem routes back to investigation. Failed verification calls for repair unless the coordinator can report the blocker at synthesis. Once synthesis is accepted the batch closes, and no later wake can create a second answer.

---

## Worker model and rounds

`task` creates a worker with a role, a session-unique name, a brief and a read or write scope. It may wait on named sibling workers, stack onto a pending write result, or start a read-only reviewer bound to one exact result.

Each round is one job on the worker's child session and workspace; every claim appends a fenced attempt. Transient failures retry within a bounded policy; other failures settle the round at once. An idle worker keeps its conversation and workspace, so follow-on work goes back to the worker that knows the area.

**Collaboration** never blocks the sender: a worker messages the coordinator, and an instruction reaches a working worker before its next model call or starts a new round for an idle one. **Obligation** blocks: a worker's decision request suspends it in `asking` with its workspace held, and the coordinator's answer resumes the same round. Instructions are refused while a worker is asking, so the question is answered rather than bypassed.

Which worker tools reach the coordinator, and whether the sender keeps working, is declared once by the catalog's `chat_item` (`note` or `question`) in [`tool-presentation.yaml`](../lycaon/config/packs/painted-wolf/platform/tools/tool-presentation.yaml). The spawn roster and each worker's assignment list its check-ins from that field and the worker's resolved tools. The person follows the exchange in the [worker drawer](den.md#worker-drawer).

A round has no tool-round ceiling. It is bounded as any session is: by spend limits, concurrency admission, operation supervision and bounded repair. A worker that keeps answering in prose instead of calling a tool, or hits a spend ceiling, fails its round with its work kept; the host never writes a report for it. A result without a declared settlement status fails with `WORKER_RESULT_STATUS_MISSING`.

### Worker scope coordination

Path reservations bind to a worker across rounds until its changes resolve. They make intended scope visible; promotion stays authoritative for conflicts.

### Worker workspace, refresh, and dispositions

A write worker's workspace is a private, rebuildable cache over its last checkpoint: retention may clear it, and the person can restore it. Files shows it read-only under **Workers**, and reading it leaves no trace in the worker's evidence or retention ([Files stage](files-stage.md)).

Each write result has an explicit disposition:

- **Landed:** promotion applies the changes after verification and conflict checks, and the worker's workspace refreshes before its next round.
- **Rejected:** the changes are discarded and the workspace resets; the conversation stays.
- **Shelved:** left unlanded with a stated reason, so the batch can close without discarding the branch.
- **Open:** awaiting one of the above.

<a id="what-a-result-carries"></a>
**What a result carries.** A round continues from its worker's earlier changes, and a stacked worker's first round starts on another worker's result, so a result can contain changes that are not in the project yet. Its sealed checkpoint records what it was built on. The host reads that record, down to the first change the project already holds, for every decision about the result:

- Landing a result lands everything it carries in the same transaction. A change that landed before is not applied again.
- A result that carries rejected work cannot land. Rejecting a result also rejects its worker's later results that carry it, and sets aside other workers' results that do.
- A worker whose changes were rejected goes on from the newest point that holds no rejected work, or from the project if there is none. If that happens to the result a stacked worker was to start on, its round is told so.
- A result that shares changes with an unfinished landing waits for it. A landing that was interrupted is undone first.
- A result whose record cannot be read, or that contains work belonging to no result, cannot land, and no worker starts on it. Only rejected work is ever left out of what a worker starts with.

---

## Progress and waves

The coordinator writes one progress item per deliverable before dispatch. A dependent leg starts only after every named upstream worker delivers a complete result and lands it; a partial, failed or held upstream never releases it silently. A completion can wake the coordinator directly or join an all-workers-idle resume.

The host checks live worker state at delivery. A completion counts as presented once a model response commits with its result notice or a completed worker summary on the admitted batch resume. An omitted sibling remains eligible for its own wake. Presentation leaves acknowledgements, open decisions and pending changes independent.

The root checklist is the single human-visible account. Until the coordinator accounts for a completed result, by acknowledging its handle or acting on it, further dispatch and source changes are refused with `PROGRESS_RECONCILIATION_REQUIRED`. A committed review verdict accounts only for the worker results it accepts and leaves their changes unlanded.

## Decisions and human checkpoints

The coordinator reaches the person through a tool checkpoint, `ask_user` or a workflow gate. An approval raised in a worker stays attached to the child session: the family roster exposes it to the parent, resolution goes to the original checkpoint, and the **Workers** tab counts only approvals that wait on the person.

## Awaiting a person vs. host-managed continuation

Painted Wolf Code separates holds that require a person, waits that the host owns, and ordinary settled idle:

| State | Owner | What holds the session |
|---|---|---|
| **Awaiting a person (pending decision)** | Person | An explicit `ask_user` prompt, a tool approval checkpoint (including an approval raised by a worker), or a workflow gate. The host cannot satisfy these on its own; only the person's decision releases them. |
| **Host-managed continuation** | Host | Any runnable, running or parked worker round, an explicit `wait` lease (including `all_workers_idle`), an undelivered or unaccounted worker outcome, an unresolved overlay, or open required progress rows. An approval-waiting worker also stays outstanding for the host's round accounting, though the approval itself remains owned by the person. |
| **Ordinary settled idle** | None (settled) | All required work, worker rounds, overlays and report eligibility checks have passed. No action is required from the person unless they choose to start new work. |

- **Parked workers stay outstanding:** a worker parked on a watch, process or timer frees its execution slot, but its round remains outstanding. Whole-set waits (`all_workers_idle`) stay armed until every outstanding round and pending delivery settles, while waking immediately with a dedicated reason if a worker asks for a decision or a dependent faces a failed producer.
- **Turn settlement shares report eligibility:** when a host turn ends with open required progress, active or parked workers, unaccounted outcomes, unresolved overlays, or an unreadable/stale state version, turn settlement fails closed and never installs an awaiting-user idle sleep. A settled idle turn is installed only when the committed worker generation and progress document version still match the validated report eligibility.
- **Side replies do not settle background work:** a direct user status question answered without adopting or mutating an active assignment settles its own reply visibly while preserving the running assignment's lease and queued continuation.
- **Genuine holds stay protected:** a worker finish never replaces an active `ask_user`, approval checkpoint, workflow gate or host-owned observation; the completion stays owed and drains once the person resolves a pending user decision or the host-owned trigger releases.

## Worker result boundary

A worker returns one bounded result, never its transcript. The host commits the result and terminal job head in one transaction, publishes the job event, projects the result onto the parent's round-starting tool row, then acknowledges delivery and admits the wake. The last two steps are idempotent: if interrupted, startup resumes delivery from the committed result, and the worker is neither rerun nor marked failed. Details: [Worker result contract](worker-result-contract.md).

## Tasks, events and requirements

An agent reads its session's work as tables of `records.db`: `tasks` for what runs or ran, `events` for what happened, `requirements` for what is still open. `lycaon/internal/questionrelations` computes the rows from the stores that hold the facts, all in one read transaction, so the rows of one statement agree with each other. Every column is listed in the [generated schema](../lycaon/internal/howl/schema/README.md).

**A task** is a worker's round or a scan. Its `state` is `queued`, `running`, `waiting` or `done`; `sub_state` keeps the host's own word for it. Only a done task has an `outcome`:

| Outcome | The task |
|---|---|
| `succeeded` | reached what it was asked for; its changes may still await promotion |
| `partial` | ended without finishing, or was held or undecided at its end |
| `failed` | failed or ran out of time |
| `canceled` | was stopped |
| `superseded` | was replaced by another one |
| `lost`, `not_run` | ended unobserved, or was skipped; no worker or scan ends this way |

`carries_on` says whether the worker works on by itself, so nobody needs to act on the result yet.

**An event** is written in the transaction of the change it reports. When a worker goes quiet, uses much of its budget or cannot start, the event is the only record of that, and the coordinator is told only once it is stored. `seq` counts the events of the kinds that a reader may see, from 1. A session may always see the events of its own workers while their work is open, so they count for every reader, also when a rule withholds them afterwards. The count belongs to an `epoch`: a session whose rights differ has another epoch with a count of its own, so a `seq` means something only together with its `epoch`. `started_seq` and `settled_seq` place a task in the same count. They are empty for a task that ended before the host kept events.

**A requirement** is one thing that has to be true, computed when it is read:

| State | Meaning |
|---|---|
| `open` | not true yet; `reason` says what it waits for |
| `met` | true now |
| `void` | no longer asked, such as a question whose worker has ended or changes that were rejected |
| `blocked` | cannot become true without somebody's decision |
| `unknown` | the host cannot tell, for example while a worker needs recovery |

`workers_idle` applies the rule that wakes the coordinator. A promotion stays `open` while the changes are being applied, because that can still fail. When a job ends in any way, its open question becomes `void` in the same transaction.

Rows about workers and rows about scans need different permissions. The person is asked about each kind the table can hold before anything is read. If one kind is denied, the other rows are returned and `coverage` names the missing kind with the reason `withheld_kind`. A stored record the host cannot decode is named there as `unreadable_record`, and the other rows stay complete.

## Synthesis

The batch closes only when no worker is working or asking, every write result is landed, rejected or shelved, every completed result is accounted for, and grounding and other closeout gates pass. Verification must pass for a successful closeout. A blocked report may leave a failed verification row open only when a host receipt confirms that failure on the current source. A child observation never becomes the parent's first-hand read. If no valid closeout comes after bounded repair, the host may assemble a conservative result from the ledger, so a formatting failure never erases work or leaves the batch open.

## Invariants

- One visible human request defines one batch and one synthesis.
- Promotion is the integration boundary; while any worker runs, the coordinator neither writes nor executes.
- Machine state selects coordinator surfaces; prose does not.
- Reading `coordination` records comes with the work: a worker while its round runs, and a coordinator while a worker is open or a result has not reached it, read `coordination` within their topology with no approval, whatever a rule says. After that a rule holds in full. A profile omitting `coordination` from `records:` cannot dispatch or run as a worker, and a `records` approval rule on `coordination` may only be `deny` (turning new worker starts, continuations and instructions off while running rounds finish and results and unread messages are kept). While such a rule stands, each coordinator request that offers `task` or `instruct_worker` names it in the turn state, asked from the same check that refuses the call; a finished round that would have started another settles with `next_refused: coordination_denied`, or with `coordination_profile_required` when a profile no longer includes the kind.
- A parent row, wake or kick can lag a committed result; it never defines it, and it reflects the obligation current at delivery.

# Coordination

Coordination lets one session use parallel workers without shared scratch, racing writes or a history spread over several transcripts.

A worker is a durable named collaborator whose rounds each settle an immutable result. The coordinator sees its work as ordinary transcript rows and a bounded summary; the person follows it, and any workers it starts, in the **Workers** tab. The record of what a worker changed is complete; what is shown of it is bounded and counted.

**See also:** [Worker result contract](worker-result-contract.md) · [Architecture](architecture.md) · [Session](session.md) · [Tools](tools.md) · [Grounding](grounding.md)

**Machine truth:** `coordinator-flow.yaml` and `coordinator-surfaces.yaml` in `lycaon/config/packs/painted-wolf/platform/host/`, compiled by `lycaon/internal/coordinator/surface/` · tool schemas and rejection codes in the same pack · `lycaon/internal/worker`, `workerrecords`, `workerplan`, `spawn` and `sourceworkspace`

---

## Why workers are isolated

Each worker has its own child session and, for write work, its own private workspace, kept across rounds. Workers share no transcript scratch, no write tree and no authority merely because the coordinator has it; what the coordinator needs comes back in the result or a message.

Private workspaces can share a storage folder on a volume. Each worker reserves its place before preparation, so cancelling one worker leaves the others’ files in place.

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

`task` creates a worker with a role, a session-unique name, a brief and a read or write scope. It may wait on named sibling workers, stack onto a pending write result, or start a read-only reviewer bound to one exact result. The worker, its job and its first round are recorded in one transaction, so a refused start leaves nothing behind.

A row does the same: `INSERT INTO workers` in the records database starts a worker, and an update that sets `stop` stops one. Both ways use one service, with the same rules, and a commit with several rows starts all of its workers or none. A session writes these rows only where its profile has the tool that does the same ([Authorization](authorization.md#approval-pipeline)).

Each round is one job on the worker's child session and workspace; every claim appends a fenced attempt. Transient failures retry within a bounded policy, and an attempt that ended in a wait or in a question to the coordinator does not count; other failures settle the round at once. A report the host accepted ends the model's work: whatever stops the job after that, later attempts only settle it. An idle worker keeps its conversation and workspace, so follow-on work goes back to the worker that knows the area.

**Collaboration** never blocks the sender: a worker messages the coordinator, and an instruction reaches a working worker before its next model call or starts a new round for an idle one. **Obligation** blocks: a worker's decision request suspends it in `asking` with its workspace held, and the coordinator's answer resumes the same round. Instructions are refused while a worker is asking, so the question is answered rather than bypassed.

A message is read once a model request that carried its whole body was answered. The host places outstanding messages in the next request; a coordinator can also read one from `worker_rounds` in the records database. A query's output counts only for rows that kept their identity and body through every pipe and limit. A cut message stays outstanding and the output notice offers the command that reads it alone; a message withheld by secret screening is blocked, and a later whole read supersedes the block. Waiting on or watching `worker_rounds` never reads a message. The relation shows this as `unread`, `read_state` and `read_at`, and [`record-relations.yaml`](../lycaon/config/packs/painted-wolf/platform/tools/record-relations.yaml) declares under `read_columns` which column completes a read.

Which worker tools reach the coordinator, and whether the sender keeps working, is declared once by the catalog's `chat_item` (`note` or `question`) in [`tool-presentation.yaml`](../lycaon/config/packs/painted-wolf/platform/tools/tool-presentation.yaml). The spawn roster and each worker's assignment list its check-ins from that field and the worker's resolved tools. The person follows the exchange in the [worker drawer](den.md#worker-drawer).

A round has no tool-round ceiling. It is bounded as any session is: by spend limits, concurrency admission, operation supervision and bounded repair. A worker that keeps answering in prose instead of calling a tool, or hits a spend ceiling, fails its round with its work kept; the host never writes a report for it. A result without a declared settlement status fails with `WORKER_RESULT_STATUS_MISSING`.

### What follows a round

The host decides whether a worker goes on in the transaction that settles its round, so no moment exists in which a result is stored and its next round is not:

- **Partial result:** the worker continues in a new round without being asked. The part's result is delivered, and it does not wake the coordinator.
- **Unread instruction:** one that arrived too late for a round that reported, or after the round was stopped, starts the next round.
- **Otherwise the worker stops,** and so does every round that failed. A result that is not complete asks for the coordinator.

A next round the host does not start is recorded on the settled round with its reason ([`WorkerRoundNextRefused.yaml`](openapi/vocab/WorkerRoundNextRefused.yaml)), and the worker counts as stopped with work left. One reason is the worker's `results_ahead` bound: a worker may not continue by itself while more of its results than that wait to be landed, rejected, shelved or accounted for. An instruction is the coordinator's own decision and is not held by it.

### Worker scope coordination

Path reservations bind to a worker across rounds until its changes resolve. They make intended scope visible; promotion stays authoritative for conflicts.

### Worker workspace, refresh, and dispositions

A write worker has a private workspace. A folder can be removed only when no one still needs it and every file is accounted for. If the host cannot read the folder or its records, it keeps the folder because it may hold the only copy of someone’s work. A missing Git repository leaves the previous checkpoint intact. Copy any files you need from the folder before continuing with a new worker. Files shows it read-only under **Workers**, and reading it leaves no trace in the worker's evidence or retention ([Files stage](files-stage.md)).

Each write result has an explicit disposition:

- **Landed:** promotion applies the changes after verification and conflict checks, and the worker's workspace refreshes before its next round.
- **Rejected:** the worker starts again without the rejected changes and keeps the conversation.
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
- **An unread instruction ends a parked worker's wait:** whether the instruction or the parked state is stored first, the worker resumes and reads it. A parked command stops first, and the worker resumes with the output it had produced.
- **Turn settlement shares report eligibility:** when a host turn ends with open required progress, active or parked workers, unaccounted outcomes, unresolved overlays, or an unreadable/stale state version, turn settlement fails closed and never installs an awaiting-user idle sleep. A settled idle turn is installed only when the committed worker generation and progress document version still match the validated report eligibility.
- **Side replies do not settle background work:** a direct user status question answered without adopting or mutating an active assignment settles its own reply visibly while preserving the running assignment's lease and queued continuation.
- **Genuine holds stay protected:** a worker finish never replaces an active `ask_user`, approval checkpoint, workflow gate or host-owned observation; the completion stays owed and drains once the person resolves a pending user decision or the host-owned trigger releases.

## Worker result boundary

A worker returns one bounded result, never its transcript. The host commits the result and terminal job head in one transaction, publishes the job event, projects the result onto the parent's round-starting tool row, then acknowledges delivery and admits the wake. The last two steps are idempotent: if interrupted, startup resumes delivery from the committed result, and the worker is neither rerun nor marked failed. Details: [Worker result contract](worker-result-contract.md). How an agent reads the state of its workers and scans: [Tasks, events and requirements](session.md#tasks-events-and-requirements).

## Synthesis

The batch closes only when no worker is working or asking, every write result is landed, rejected or shelved, every completed result is accounted for, and grounding and other closeout gates pass. Verification must pass for a successful closeout. A blocked report may leave a failed verification row open only when a host receipt confirms that failure on the current source. A child observation never becomes the parent's first-hand read. If no valid closeout comes after bounded repair, the host may assemble a conservative result from the ledger, so a formatting failure never erases work or leaves the batch open.

## Invariants

- One visible human request defines one batch and one synthesis.
- Promotion is the integration boundary; while any worker runs, the coordinator neither writes nor executes.
- Machine state selects coordinator surfaces; prose does not.
- A parent row, wake or kick can lag a committed result; it never defines it, and it reflects the obligation current at delivery.

# Session

A session is the durable boundary for one conversation and its work: ordered prompts, workflow lineage, workers, evidence, checkpoints, recovery, and the final transcript.

**See also:** [Architecture](architecture.md#one-turn-loop) · [Workflows](workflows.md) · [Coordination](coordination.md) · [Grounding](grounding.md) · [Host contract](host-contract.md) · [Prompt assembly](prompt-assembly.md)

---

## Agent and Ask modes

The host records a chat's mode at first admission. Ask investigates and answers with read-only commands, read tools, and read-scoped workers, and blocks agent-initiated edits, outside programs, overlay and secret changes, and mutating workflow phases; MCP tools rely on their provider's read-only declaration. An Ask chat can switch to Agent once, never back. Workers inherit the root chat's ceiling, and an active turn uses new authority from its next model round.

## Run model

A session has one active leaf `WorkflowRun`, which coordinator turns, tool policy, and attribution always target. A new Agent chat attaches ambient `implement@`; a human-started catalog recipe atomically replaces the lineage; a phase may invoke one child, pausing the parent. Exiting a root catalog run creates a fresh ambient run, so the session never falls into an unowned gap.

The host evaluates the manifest's phases, gates, and transitions from machine state; the coordinator may call a declared transition but never decides that an undeclared proof passed. Ambient `implement@` is a `boot → work ↺ → done` loop that stays active across idle gaps, because idle is an execution state, not the end of the workflow.

Human commands carry the run revision they displayed, so a stale approval, transition, or exit changes nothing and the client rehydrates.

---

## Turn admission and the next-turn queue

Every human prompt and host wake is persisted as a submission, with a stable operation identity and session-local order, before it executes, so a crash never loses accepted direction. Retries reuse the identity and cannot duplicate a user row. Startup resumes queued human submissions in order but drops a wake whose initiator is gone.

Text sent while the session is busy queues. The editable queue is a projection of submissions, not a second execution source: claiming its head is one transaction, so a failed claim leaves the draft intact. Linked prompts are asked as one message, except a slash command: it is always a request of its own, and what is linked behind it follows as the next one. A prompt whose turn had begun, or whose message is stored, is no longer a draft: after a restart it runs again as it was sent, and stopping the chat cancels it and keeps its text in the chat, while waiting drafts stay. **Send** hands the head to the running loop at its next safe boundary as a `user_continuation` inside the open turn; an obsolete uncommitted proposal is withdrawn, and started tools and workers continue. A withdrawn proposal stays in the transcript as audit but never enters model history, which also closes any tool call no result answers, because providers reject an unanswered call and the rows replay on every later turn.

**Keep going** is a typed recovery action anchored on the last message the person saw, not intent inferred from text; a stale anchor is refused with what changed. It preserves the turn clock, budgets, and phase, and cannot answer a pending approval.

Claiming a submission creates a `turn` and its first `turn_attempt`. A crash fences the attempt; re-admission starts a new attempt on the same turn, never a duplicate user boundary or worker result. A settled model output is committed before its message row is projected, so recovery repairs the row from it and never asks the provider again. A reused worker child session keeps each job's immutable `worker_id` on its messages.

### Visible user-turn lifetime

A visible user turn ends only when no host continuation remains: `Session.status` stays `busy` through further cycles, waits on processes, timers, or workers, unmet obligations, and resumable checkpoints. Execution occupancy is a separate in-memory fact that keeps two cycles out of the lane at once. The turn clock is durable, keyed by the opening user message, and excludes time the host was down (`TurnClock`).

An explicit `wait()` result is a durable delivery obligation that retries until acknowledged and survives restart; new direction or Stop retires it. A deferred wake rechecks execution ownership after queueing, so a completion that arrives during release is never stranded. A worker-finished wake or kick is decided at delivery against the current obligation, not frozen when the worker finished: an already-acknowledged completion neither ends a parked wait nor opens a turn.

The host publishes `idle` with one terminal disposition only at that boundary; a client never infers completion from a model call ending or a lull in tools. When admitted human direction will run next, `Session.prompt_pending` is already true on that idle event ([Host contract](host-contract.md#2-prompt-loop-sequence)).

Stop is a root-session barrier: it blocks admission, converges turns and descendants, settles receipts, and only then reports `user_stopped`. With a next-turn queue, Stop preserves the queue and dispatches its head, because queued direction is the person's reason to stop. A prompt that Stop meets after it was taken from the queue and before its turn opened goes back to the front of the queue, which then holds until the person sends it. A hold, whether the person paused the queue or Stop did, is stored, so a restart starts nothing that was held. Convergence is bounded, so a tool that never unwinds cannot hold the session.

### View context

Each message records what the person had in view: open editors and selections, the selected folder, files outside the project, and worker copies. The model is told only when that view changes, so an unchanged view costs nothing, and the user message's bar shows it, so the person sees what the agent was told. Naming a file in view grants no access; authority still comes from grants. When a worker's file is in view, the agent is told it is a read-only copy in that worker's workspace, not the project file, so it never mistakes one for the other. Shape: `ViewContext` in `docs/openapi/components/schemas/session/messages.yaml`.

---

## Human checkpoints vs workflow gates

A workflow gate asks whether a declared phase obligation is satisfied; a tool checkpoint asks whether a concrete effect may proceed; a worker decision and `ask_user` carry questions to the coordinator and the person. A gate grants no authority, a tool approval advances no phase, and rewind is separate from both.

Parked requests are durable and fail closed; restart rehydrates them rather than guessing an answer from later prose. Checkpoint events share the ordered outbox with worker registration, so Den learns a child's parent before its approval, and a parent's attention includes its workers' checkpoints.

### Attention

A completed turn newer than the person's `seen_at` stamp is unread. Each attention row ages from `since`, when its own reason began, never from `updated_at`. A failed attention read is an error, never evidence that nothing waits ([Den notices](den-notices.md)).

---

## Session recovery (rewind)

Rewind removes a visible human prompt and everything after it, reversing the source contributions from that suffix. The host owns it so the agent cannot erase its own transcript or evidence. Only a turn opener is a boundary; a `user_continuation` stays inside its turn. Source attribution keeps permanent turn identities after removal, so a later prompt cannot inherit discarded work. A worker landing made in the removed turns stays on record, marked undone, and no reader counts it as current.

### Preview and conflicts

The host previews an idle session's suffix against retained versions and current state, and execution requires that preview's `plan_digest`, so any change requires renewed review. Collaborative documents undo selectively and keep later human text. Missing history, uncertain authorship, unrecorded changes, or a changed Blueprint binding block the whole operation rather than leaving part of the suffix applied.

### Apply and recovery

The host journals the plan, applies it through the same effect boundary and version ledger as other edits, then removes the session state. A failed application compensates without overwriting independent changes, and startup resumes it without duplicate versions.

## Chat lifecycle

Delete is one lifecycle transition, not a cascade: held processes are disposed before their parent disappears, and grants that rely on the session end in the same operation.

### Creation and preparation

A chat and its task start, the boundary its changes are reviewed against, commit in one transaction. If the first turn recorded no boundary of its own, the chat's changes are measured from the task start, never from a later turn, which would hide work. Preparation interrupted by an engine stop resumes for each chat separately and ends as ready or failed. A chat stored for a blueprint launch says so until the launch arms it with the blueprint or starts its workflow. If the engine stops in between, the empty chat is removed at the next start, because the person never saw it and launches again.

### Reading and exporting

A chat opens whole or returns an error: a part that could not be read must not look absent. A workflow run that cannot continue is known state, so its chat still opens. A run whose own stored definition this version cannot use ends when the person next writes, and the message is accepted. A run whose version is only missing from the catalog stays, because the version can return.

An export reads the transcript from one snapshot. It carries messages, tool results, worker results and the file changes recorded with them in full, because the file has no later read to fetch them. JSON holds each changed file whole, before and after, even for a one-line change; Markdown shows only the diff. For changes past the recorded bound it states how many more files changed. JSON is the transcript as the API returns it; Markdown is the same conversation to read, without the internal rows the chat page hides.

### Order: activity, record changes, and pins

`activity_at` advances only when the chat gains a visible message; `updated_at` records any change, so nothing orders by it, and reading or pinning never moves a chat. `pin_rank` is written only by pin commands, so a concurrent title write cannot reinstate a stale position (`PATCH /v1/sessions/{id}`).

---

## Continuous context budgets

The durable transcript is not the model prompt. Synchronous fitting reduces history toward the model's ceiling without dropping the task or policy; background compaction prepares better projections while canonical messages stay intact, and a view is rebuilt if anything it covers changed. [Prompt assembly](prompt-assembly.md) owns the mechanism.

### Prompt caching

[Prompt assembly](prompt-assembly.md#prompt-cache-tiers) defines the cache tiers, what invalidates them and how history cutoffs survive rewinds and restarts.

During an active foreground host wait (a parked command, subagent or explicit `wait()` lease), Painted Wolf Code may send bounded prefix refreshes only while the lease remains active and the exact prefix, provider controls, lifetime horizon and spend cap still hold. Stopping, canceling, renewing or observing a cache miss ends the refresh sequence immediately, late responses never advance foreground state, and refreshes never mutate the transcript. Every session send—coordinator, workers, helpers, retries and refreshes—is captured and bounded against resolved usable capacity. Each provider declares how it expresses caching on the wire ([Providers](providers.md#prompt-cache-policy)).

---

## Process-lifetime retention

In-memory state is a durable projection (rebuilt from its source), a rebuildable cache (warmed again), a live resource registry (disposed with its session, settling its durable reference), or a bounded replay buffer (falling back to the transcript). No process-local map is the only proof of a durable fact, and an absent cache reads as warming, never as an authoritative empty result.

---

## Tasks, events and requirements

A worker round or scan appears in `tasks` in `records.db`. Its state describes what it is doing. Only a finished task has an outcome. A worker's `carries_on` tells the coordinator whether the worker continues on its own. See the [schema](../lycaon/internal/howl/schema/README.md) for columns.

The host records each event in the transaction that makes it true. The `events` table numbers only events the reader can see. Compare `seq`, `started_seq` and `settled_seq` within one `epoch`. An earlier task can have unknown bounds.

The `requirements` table describes what still needs to happen. For example, a promotion stays open until the changes have actually been applied, and ending a job voids its open question. The [coordinator's wake rules](coordination.md) also govern `workers_idle`.

[Record access](host-records.md) depends on the tool profile and the reader's place in the session. A table can include both worker and scan rows. If the profile permits only one kind, `coverage` reports the other as `withheld_kind`. A stored row the host cannot decode can leave an `unreadable` gap.

### Watching a question

`wait DATABASE "SELECT …"` holds a command until a question has an answer, and `subscribe` returns a handle that `wait HANDLE` reads. `lycaon/internal/watch/queryengine` runs both.

- **No change is missed.** A write stores its revision and a wake row in its own transaction. A subscription is stored together with the revisions that its first look read. A look at the host's own records reads one state of them, so a write that goes on meanwhile shows as a later revision. A look at any other source is thrown away when that source changed, and stays owed until one holds. After a restart every subscription is evaluated once, so a file that changed while the host was down is found too. The wait of a command ends with the host, since nobody is left to read it.
- **Nothing is told twice.** The new position and the fires are stored in one transaction, and the stored message that shows a fire closes it. A fire is shown whole or not at all: while the engine looks, a fire it may take back is held from every reader.
- **What is not known is said.** When a source cannot be read in full, only rows that further records could not take away are told. A wait says before it blocks why it has no answer, and a watch that becomes incomplete says so once. `subscribe --change` may start without a first answer. The first look that has one is then what later changes are compared with, and a notice says from when on changes are told if anything moved meanwhile.
- **Rights are read at every evaluation.** When they change, unread fires are withdrawn and made again from what the reader may see now.
- **Amounts are bounded, and the reader is told.** Rows that do not fit into a fire come in the next one or are counted. A session whose unread fires are full stops collecting and goes on from the same place once one is read.
- **A subscription cannot keep itself alive.** `--deliver wake` counts against the session's limit of ambient wakes an hour, and a question about what its own delivery writes is refused.

A question is refused when the host could not tell that its answer changed. The catalog states for each relation which writes change it.

## Machine truth

| Concern | Authority |
|---------|-------|
| Session and prompt wire | `docs/openapi/paths/sessions/` and session schemas |
| Workflow-run state | `internal/workflow` and workflow manifests under `lycaon/config/` |
| Prompt admission and queue | `internal/session` submission/queue stores |
| Turns, attempts, settled model outputs, and session order | `internal/session/store` and `internal/db/schema.sql` |
| Checkpoints and rewind | Session checkpoint operations; `internal/sourcerewind` |
| Context fitting and compaction | `internal/session` prompt assembly and compaction configuration |
| Session deletion and retention | Database session operation and resource registries; `internal/historyretention` |

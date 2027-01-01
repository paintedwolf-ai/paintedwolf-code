# Worker result contract

A worker result is the bounded, host-verifiable handoff from a worker round to its coordinator. Each settled round produces an immutable result keyed by a session-scoped handle (`result_id`), while the worker stays available for follow-up.

**See also:** [Coordination](coordination.md) · [Grounding](grounding.md) · [Tools](tools.md) · [Session](session.md)

**Machine truth:** report, proof and summary in `lycaon/internal/session/workercompletion/` · finalizer in `lycaon/internal/session/workercloseout/` · the parent `<task>` block in `lycaon/internal/workercompletionxml/` · status vocabulary in `lycaon/pkg/api/session_types.go` · wire shapes in `docs/openapi/components/schemas/session/worker-reports.yaml`

The contract separates three layers:

| Layer | Authority | Purpose |
|---|---|---|
| Worker report | worker, validated and bounded by the host | findings, summary, requested decision, claimed outcome |
| Host proof | execution, workspace and evidence records | actual changed paths, receipts, revisions, artifacts, merge state |
| Parent projection | parent session | the round-starting tool row that the coordinator and Den read |

The worker may explain its work. It may not certify facts the host can observe.

## Why the handoff is structured

Worker transcripts are long, private and full of dead ends, and prose alone cannot tell a verified result from a confident claim. So the handoff combines a bounded narrative with typed identity and host proof. Anything left out for size stays addressable in the session records, with the worker's attribution; anything a gate needs is structured host state, because a query cannot repair a missing required field after the host has accepted the result.

## Lifecycle

```mermaid
flowchart LR
    D[Start worker or instruct round] --> W[Run round in worker workspace]
    W --> F[Worker delivers or pauses]
    F --> V[Host validates report and proof]
    V -->|delivered| T[Commit immutable result handle]
    T --> P[Project onto the round-starting row]
    V -->|asking| H[Hold round with decision request]
    P --> S[Land, reject, shelve, review, or instruct next round]
```

Worker identity is committed before the first round. The worker's messages and tool calls stay in the child session.

## Parent projection

Every coordinator worker call is an ordinary parent activity row at its call position, drawn from host-stated facts and never bound to the live roster. Only round-starting rows change after the call: when the round settles, the host rewrites that tool result with the worker summary, which is what the coordinator model saw. A dispatch refused before enqueue is its own refusal row and is not a worker.

The **Workers** tab lists the whole session family, nested workers included, from host records, and the [worker drawer](den.md#worker-drawer) takes rounds from the host's list of rounds, with their summary, evidence and disposition. Inside the child's Activity, the accepted call is the round's answer, with the round's evidence joined by job ID; refused attempts stay tool rows.

After the row is rewritten, a separate event wakes the coordinator. The wake is a scheduling signal; the committed result is the record. Whether a completion still wakes or kicks, and what the kick says, is decided at delivery, not when the worker finished ([Coordination](coordination.md#progress-and-waves)).

A decision request is not a terminal result. It holds the round in `asking` and delivers a parent checkpoint; the answer resumes the same round. Only settlement (a delivery, failure or cancellation) mints a result handle.

## Cancellation and retry

A stop is recorded before anything is interrupted: who asked, the job it ends, and its place among the worker's messages. Claims, retries, completion, decision suspension and wait resumption read it, after a restart too. It ends that job however its round comes out, and only what was asked before it: an instruction accepted after the latest stop starts a round of its own once the stopped one settles. The host observes the final changed paths and commits one canceled result. An interrupted cancellation stays recoverable and never becomes another attempt. Completion, failure and self-cancellation bind to the current claim, so a stale attempt cannot act for its replacement.

## Worker report and host proof

The worker supplies judgment: summary, findings with their evidence, open questions, next work and its own leg status. The host supplies what it can observe: changed files, receipts, source revision and digest, artifacts and overlay state. Worker-supplied copies of host-observed fields are discarded, so each fact has one authority.

The worker's leg status ([`CompletionLegStatus.yaml`](openapi/vocab/CompletionLegStatus.yaml)) and the host's execution status ([`WorkerSummaryStatus.yaml`](openapi/vocab/WorkerSummaryStatus.yaml), with its declared groups) are separate vocabularies. A complete report with unlanded changes reads as `open`, a success state, so an unlanded result never counts as a failure. A result must declare a status from the settlement vocabulary. The queue records a missing or unknown status as `failed` with `WORKER_RESULT_STATUS_MISSING`, retaining only host-observed changes.

## Changed paths

A job or worker can reuse a workspace only through its recorded binding. The host records it after preparing the view from a sealed checkpoint or saving the source snapshot for a fresh branch. An interruption before that commit leaves an unclaimed view. Reconciliation settles it before removal. A job that needs the same view identity settles the earlier attempt before preparing a new one.

Write workers change an isolated overlay, and the host computes changed paths from the overlay diff against an immutable baseline captured before the round. The baseline ignores Git ignore rules and scanner admission. An absent or unreadable baseline is not an empty one: it blocks automatic promotion and keeps the work open.

**The overlay diff is the complete record; every presentation of it is bounded.** The envelope, digest, kick, board, preview and promotion results, and rejection text each show a fixed-size summary: exact totals, the largest first-segment groups, a sample with in-scope paths first, and a count of what was left out. An entry that does not fit is omitted whole and counted, never truncated. Suggested paths order the sample and decide nothing else, and nothing reads a path's name, extension or tool to decide what matters.

Nothing a summary omits is lost. A preview naming a folder selects every changed entry below it. Whenever an output omits anything, the host writes a manifest listing every path with its outcome where the coordinator's file tools reach it, and the output names the manifest. The worker's own list of files it modified is bounded the same way and never merged with the host's diff.

## Promotion

The board groups open changes under each worker's newest open result. A preview compares the selected paths with other workers' open changes, including earlier rounds. It distinguishes a known overlap from a result it could not inspect. After landing one result, preview the others against the updated project.

Promotion commits the whole changeset atomically. That includes the unlanded results it [was built on](coordination.md#what-a-result-carries). Compatible edits merge; overlapping edits and opaque files need explicit resolution. The host neither prefers the worker's bytes over conflicting project changes nor silently drops a worker change: each path is applied, reported as a conflict, or dropped because the coordinator said so. A dropped path reports `dropped`, is not counted as applied, and keeps exactly what the project had; no directory is created or removed for it. A landing is never refused for the [syntax](supported-languages.md#syntax-health-boundary) of a file; what the host's grammar reports goes to the coordinator with the outcome.

Open editor documents at promoted paths join the same commit, keeping job attribution. If a landing fails, the host restores the project before releasing the claim. If recovery cannot identify a single journal or safely restore the files, the claim stays open for recovery. Landed text is recorded like any file edit: an edit over 512 KiB shows as an omitted-edit count rather than an inline diff, and every version stays in source history.

## Evidence obligations

A source change creates a verification obligation, satisfied only by a host receipt for a passing check against the current worker revision and root digest. The worker's declared validation scope selects which receipts count but never waives the obligation. A later change makes an earlier receipt stale, and narrative test output never discharges it. Unmet validation stays visible as advisory evidence; workflow verification gates require their own evidence on the integrated source.

## Completion path

Workers finish by writing a row into `deliveries`. Committing it validates the report against the current job; a refusal leaves the round open. The accepted report is recorded when the command that wrote it ends, which ends the round, and that record is the completion. An oversized report is refused with `WORKER_SUMMARY_TOO_LONG` for repair, never truncated; identity, leg status, proof, obligations and decision state are always delivered.

Before acknowledging, the host resolves every citation, finding path, line and excerpt against evidence delivered to this job. An unobserved path blocks its finding; a mismatched excerpt rejects the submission for repair. A later round may cite the worker's own earlier results as provenance, never as an observation of current source.

Prose without an accepted report is refused with `WORKER_REPORT_REQUIRED`. With no accepted report and no pending decision, the round fails with `WORKER_COMPLETION_REPORT_MISSING` and keeps its work; the host never writes a report on the worker's behalf.

## Invariants

- The worker supplies explanation; the host supplies observable proof.
- Changed paths come from the overlay, never the worker report, and that record is complete.
- Every model-facing presentation of a worker's changes is bounded and counts what it omits; omitted detail stays reachable.

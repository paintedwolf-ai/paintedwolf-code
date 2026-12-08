# Worker result contract

A worker result is the bounded, host-verifiable handoff from a worker round to its coordinator. Each settled round produces an immutable result keyed by a session-scoped result handle (`result_id`), recording what the worker concluded, what changed, what evidence exists, and the result's disposition while the worker itself stays available for follow-up instructions.

**See also:** [Coordination](coordination.md) · [Grounding](grounding.md) · [Tools](tools.md#worker-scope-coordination) · [Session](session.md)

**Machine truth:** report, proof, and summary in `lycaon/internal/session/workercompletion/` · finalizer in `lycaon/internal/session/workercloseout/` · the parent `<task>` block in `lycaon/internal/workercompletionxml/` · status vocabulary in `lycaon/pkg/api/session_types.go`

The contract separates three layers:

| Layer | Authority | Purpose |
|---|---|---|
| Worker report | worker, validated and bounded by host | findings, summary, requested decision, claimed outcome |
| Host proof | execution, workspace, and evidence records | actual changed paths, receipts, revisions, artifacts, merge state |
| Parent projection | parent session | one repairable round-starting tool result row that the coordinator and Den consume |

The worker may explain its work. It may not certify facts the host can observe directly.

## Why the handoff is structured

Worker transcripts are long, private, and full of dead ends; copying them into the parent would destroy isolation and overwhelm coordinator context. Passing only prose would leave the coordinator unable to distinguish a verified result from a confident claim. The handoff therefore combines bounded narrative with typed identity and host proof:

```text
worker explanation + host-observed proof -> committed result -> parent projection
```

Anything omitted for context remains addressable through recall; anything required for a gate must be present as structured host state.

## Lifecycle

```mermaid
flowchart LR
    D[Start worker or instruct round] --> W[Run round in worker workspace]
    W --> F[Worker delivers or pauses]
    F --> V[Host validates report and proof]
    V -->|delivered| T[Commit immutable result handle]
    T --> P[Project parent round result row]
    V -->|asking| H[Hold round with decision request]
    P --> S[Promote, reject, shelve, review, or instruct next round]
```

Worker identity (parent session, worker name, child session, and agent role) is committed before the first round starts. The worker's messages and tool calls remain in the child session and are never spliced into the parent transcript.

## Parent projection, briefings, and dispositions

Each coordinator worker tool call (`task`, `instruct_worker`, `worker_cancel`, `answer_decision`, `shelve_overlay`, `wait`, `worker_history`, and historical `delegate_dispatch`) appears in Den's parent transcript as an ordinary Activities entry at its call position, using host-stated action descriptors without binding to the live roster. Only round-starting rows (`task`, `delegate_dispatch`, and `instruct_worker` calls that started a round) update in place when the host rewrites the tool message with `worker_summary` and the completion envelope; briefings remain keyed by `result_id` (`worker_result` briefing target) so each delivered round keeps its own briefing. The Workers tab (`GET /v1/workers?scope=family`) and worker detail (`rounds` list) present each worker's full chronological rounds, evidence, changed paths, dispositions, and blocking checkpoints.

For write results, the host tracks disposition (`open`, `landed`, `rejected`, or `shelved`) alongside accounting. Promoting a result marks it `landed` and schedules workspace refresh before the worker's next round; `reject_overlay` marks it `rejected` and resets the workspace to current source; `shelve_overlay` marks it `shelved` with a recorded reason, accounting for the result without landing or discarding the branch until a later round starts.

`request_decision` is not a terminal result. It holds the active round in `asking`, records the attempt as suspended, and delivers a repairable parent checkpoint. Answering with `answer_decision` by worker name resumes the same round; only round settlement (`complete_leg`, failure, or cancellation) mints a terminal result handle.

A dispatch rejected before enqueue stays visible in normal chat as its refusal row, and is not listed as a worker in the Workers tab because no worker job ran. Once a job is admitted, its outcome is normal transcript history even when it fails, is canceled, or needs a decision.

## Cancellation and retry

An immediate stop records durable cancellation intent before interrupting execution. That intent fences claims, retries, completion, failure, decision suspension, and wait resumption. The host joins the worker runtime, observes its final changed paths, then commits one canceled result and releases the workspace. If interruption or runtime release fails, the intent remains recoverable; an abandoned cancellation cannot become another execution attempt after restart.

Workflow pause and stop commit that same intent with the workflow transition and retain the active attempt until runtime settlement; resuming a workflow cannot release a worker whose cancellation was already requested. Parked waits participate in cancellation, and one failed cleanup does not prevent the remaining jobs from settling.

Worker self-cancellation is bound to the current claim, like completion and failure, so a stale attempt cannot cancel its replacement. Typed cancellation takes precedence over a competing provider response. Provider response recovery owns its bounded replay budget; exhausting it does not authorize the worker queue to restart the job.

## Result shape

| Part | Meaning |
|---|---|
| Identity | job, child session, agent type, task/delegation ids |
| State | one value of `api.WorkerSummaryStatus`, the closed execution vocabulary |
| Summary | bounded explanation of the result and next consequence |
| Report | leg status, findings, brief, obligations, and decision request |
| Proof | changed paths, workspace state, tool receipts, artifacts, and merge status |
| Hint code | structured reason when the result needs remediation |

The wire fields are schema-defined (`docs/openapi/components/schemas/session/worker-reports.yaml`). The parent-visible body is marked as untrusted tool data when sent to the model. Host gates read the structured tag and proof, never the prose body.

Workflow review jobs additionally reference a durable dispatch assignment. Its
recorded subject determines completion requirements; current applicability is a
separate verdict check. Independent reviews, question investigations, and scoped
question reassessments have distinct purposes. A review result remains in the
single terminal-result slot even when later input changes require a successor.
Assignments reserve job identities before enqueue; an abandoned reservation is
run-scoped context, never runnable work or an accepted result.

## Worker report vs host proof

The worker supplies judgments that require reasoning: a concise summary and findings, which evidence supports each finding, unresolved questions and decision options, limitations and recommended next work, and its intended leg status.

The host supplies facts it can observe: files changed in the worker workspace; whether the workspace is dirty or promotable; tool and verification receipts; source revision and root digest; visual artifact ids; whether evidence obligations are current; and whether the overlay is pending, promoted, rejected, or retained. Worker-supplied copies of host-observed fields are discarded, so each fact has one authority.

## Changed paths

Write-capable workers mutate an isolated overlay. The host computes changed paths from the overlay diff against the task's starting baseline. After branch isolation is claimed, a worker write that would reach the primary tree is rejected.

The starting baseline is an immutable manifest captured from the prepared worker branch before execution, including edits inherited from a parent worker. It uses the worker's file inclusion rules, independent of Git ignore rules and scanner admission. Job rows store a host-local manifest reference; metadata lives in an indexed SQLite manifest (`worker_baselines`, `worker_baseline_objects`) and eligible merge content lives in the shared content-addressed object store. Capture and comparison do not assemble all file bodies in memory; merge assessment loads only the baseline bodies it needs.

The worker row retains that manifest and its objects through retries, restart, pending promotion, and branch cleanup. Durable-data clears preserve the manifests, and backups retain referenced files until archive creation finishes. Deleting the worker releases its object references; maintenance reclaims abandoned captures in bounded batches. An absent or unreadable baseline is not an empty baseline: it prevents automatic promotion and keeps unresolved work open. Files beyond the text merge limit and non-text files remain observed, with explicit conflicts when their content would be needed for a text merge.

The overlay diff is therefore the complete record of worker mutations. A read-only leg, or a write leg that never claimed a branch, has no changed paths. The worker cannot add, omit, or rename entries in that proof through its report. Promotion consumes the same overlay identity and merge status; a completed report does not itself authorize promotion.

While durable storage (`worker_jobs.changed_paths_json` and the overlay manifest) keeps every path, every model-facing presentation of a worker's changes—the `<task>` envelope's `proof_json.changed`, the host digest, the worker-finished kick, `pack_board`'s tool output, and board orientation—renders one bounded `ChangedPathSummary` computed once at completion from manifest entries with their kinds (`file`, `directory`, `symlink`) and deletion flags. Directory entries with a changed descendant are omitted from counts; empty directories with no changed descendant count under `directories`. The summary carries exact totals (`files`, `deleted`, `directories`), top-level folder `groups` (`segment`, `files`, `in_scope`, largest first with ties broken by first occurrence in input, plus `groups_omitted` and `groups_omitted_files`), and a `sample` ordered in-scope first in list order then remaining entries in list order (with `omitted`). Its serialized JSON is bounded to `MaxChangedPathSummaryBytes` (4,096 bytes), with at most 12 groups fitting in one quarter of that byte budget (1,024 bytes) and at most 24 sample entries; no path or segment is ever truncated—any entry that does not fit is omitted whole and counted. `report_json.files_modified` holds only what the worker's own report listed, bounded by the same item and byte limits with `files_modified_omitted`, and is never merged with the host's overlay diff.

Promotion commits the complete changeset atomically. Compatible three-way edits merge automatically; overlapping text edits and opaque files require explicit resolution. The host neither prefers the worker's bytes over conflicting primary changes nor silently drops opaque worker changes. An unresolved conflict leaves clean and already-resolved paths unlanded; all remaining choices must be supplied together, and failed preparation or durable commit preserves the primary files.

Open editor documents at the landing paths are part of that commit. Before any bytes land, the host reserves their sources so external observation cannot import the promoted bytes first and strip their job attribution. Document heads and job-attributed text contributions are written in the promotion transaction, ahead of the source records that reference them; editor change notifications publish only after that transaction commits. A failed promotion rolls back the landed bytes, discards the staged imports, and releases the reservation.

## Evidence obligations

A source mutation creates a source-verification obligation. It is satisfied only by a host receipt for a completed check whose verdict passed against the current worker source revision and root digest.

The worker declares the scope it validated at in `complete_leg.verification`: a `method` of `inspection`, `targeted`, `project`, or `blocked` (`internal/verification/assessment.go`), plus a `reason`. An assessment missing its reason, or naming a method outside that set, is treated as absent. The declaration is a claim about coverage, not a waiver: it selects which receipts count toward the obligation, so `targeted` admits scoped checks and `inspection` admits the closeout read-back itself, while `blocked` carries the worker's stated reason onto an obligation that stays unmet. The obligation is host-computed either way, and a workflow gate is unaffected by what the worker declared.

A later mutation makes the earlier receipt stale. A check stopped by confinement is `unverifiable`, not passed or failed. Narrative test output, a worker assertion, or a checkpoint state cannot discharge the obligation. Projects with a declared verification command require a matching receipt for that command; without one, an admitted repository command may provide the receipt only under the project's verification policy.

Unmet validation remains visible as advisory evidence; it does not by itself downgrade completed delivery or prevent promotion. Incomplete delivery remains partial and resumable. Explicit workflow verification gates independently require their declared evidence on the integrated source.

## Status model

Three closed vocabularies describe one worker. The worker's own verdict on its assignment is the report's **leg status**: `complete`, `partial`, or `blocked` (`internal/session/workercompletion/leg_status.go`). The host's record of how execution settled is **`api.WorkerSummaryStatus`**: `complete`, `partial`, `failed`, `canceled`, `held`, `open`, `needs_decision`. Den renders a third, narrower set for the row a person sees. A worker may report `blocked` on a leg the host settles as complete; `blocked` never appears as an execution status.

| Condition | Execution status | Consequence |
|---|---|---|
| Report complete, obligations satisfied, overlay resolved | `complete` | eligible for synthesis; promotion still checks overlay proof |
| Report complete but the overlay is still open or awaiting promote | `open` | a success state, held back from promotion until the overlay resolves |
| Missing or stale evidence, or a recoverable report defect | `partial` | resume the same child and workspace |
| A decision is required before the assignment can continue | `needs_decision` / `held` | suspension, not settlement: the job and workspace are preserved |
| The run could not settle, or was stopped | `failed` / `canceled` | preserve the trace; the coordinator decides retry, replace, or discard |

`ResolveWorkerSummaryStatus` (`internal/session/overlay_promote.go`) rewrites a `complete` report to `open` whenever the overlay is still open or awaiting promote, so a worker that did everything right reads as `open` until integration. `api.WorkerSummaryLegSucceeded` treats `complete` and `open` as the two success states, which keeps an unpromoted overlay out of the failure bucket.

## Bounded summary

Every narrative and list field has a per-field cap, followed by a live total budget derived from the active model window. The worker gets one structured opportunity to shorten an oversized report. If it still exceeds the budget, the parent receives a partial result with `WORKER_SUMMARY_TOO_LONG` rather than silent truncation of required fields. Typed identity, leg status, host proof, obligations, and decision state are always delivered.

## What the cap drops stays addressable

Worker observations are indexed under the root session tree, including completed and archived children. The coordinator reads the bounded result first and uses [recall](search.md#recall) for omitted detail. The result envelope is the push channel for gate-critical facts: recall cannot repair a missing required field after the host has accepted the result. A recalled observation remains attributed to the worker session and carries its currency; it is survey evidence, not a first-hand coordinator observation.

## Completion path

Workers close through the structured `complete_leg` tool. Submission validates the report shape, durable worker identity, assigned coverage, size, and evidence against the current worker job. Success stores a `worker_report` acceptance receipt on the tool result containing the validated report and its grounding decision. The acknowledgement may be compacted; the retained receipt is the completion record.

A later round may build on the worker's own earlier results. Its round frame lists their handles, and the report cites them in `cited_results`. Submission refuses a handle that is not a settled result of the same worker with `COMPLETE_LEG_RESULT_NOT_EARLIER`. A cited result is historical provenance: it is immutable, and it never stands in for an observation of current source, which still needs evidence from this job.

While tool invocation remains available, prose without an accepted report produces `WORKER_REPORT_REQUIRED` through the normal finish guard. Rejected submissions retain the normal tool surface so the worker can correct its report or acquire missing evidence within its round. A pending human decision parks the worker without requiring a report.

With no decision outstanding, finalization uses the latest accepted receipt for the current worker job. Without one the round fails with `WORKER_COMPLETION_REPORT_MISSING` and keeps its work; nothing is synthesized from the transcript.

Finalization consumes an accepted report without reevaluating its evidence or requesting another repair turn. Cancellation retains an existing acceptance receipt without another model turn. Otherwise a coordinator's stop gives the worker one report-only turn: a report delivered there is a partial result, and without one the round fails as stopped. A person's stop fences at once with no model turn.

The acceptance receipt is additive `bundle` wire retained in the existing `durable-db` tool-result JSON. Existing messages remain readable without a receipt, but their argument snapshots do not establish host acceptance. No SQL shape changes. The bundled worker-only grounding retry limit is removed; repairs use the ordinary rejection controls.

## Grounding validation

Before acknowledging a submission, the host resolves citations and evidence claims against evidence delivered to the current worker job. Typical structured failures include an unknown evidence handle, an unobserved URL, or a survey result with no survey evidence. The rejection carries the relevant measured facts and available recovery tools.

The accepted receipt preserves the normalized report, verification rationale, resolved citations, and grounding decision together. Its `worker_id` binds acceptance to the exact worker job. This additive, unreleased receipt is stored with the tool result; the OpenAPI schema and generated consumers define its wire shape. A round that ends without an accepted report fails with `WORKER_COMPLETION_REPORT_MISSING`; the host never writes a report on the worker's behalf.

The `worker.summary.trim` anchor is retired; `WORKER_SUMMARY_TOO_LONG` rejects an oversized report during submission. The retired anchor name must not be reused.

## Typed findings

Source findings identify an observed source span and may include its leg-scoped evidence handle:

```json
{
  "path": "internal/foo/bar.go",
  "evidence": "read#1",
  "line": 42,
  "excerpt": "return nil",
  "note": "Why this matters",
  "claim": "vulnerability",
  "adversary": "unauthenticated client",
  "precondition": "public listener",
  "severity": "high"
}
```

| Field | Meaning |
|---|---|
| `path` | session-folder-relative source identity (`@label/rel` in another attached root); what makes the finding resolvable |
| `evidence` | observed leg-scoped handle; source claims require source evidence |
| `line` | optional 1-based location |
| `excerpt` | source text used to resolve the citation |
| `note` | worker interpretation |
| `claim` | optional closed claim class |
| `adversary` / `precondition` | threat-model context where applicable |
| `severity` | retained only for vulnerability claims |

A finding is dropped only when it carries neither a path nor a note. That is permissive by design, not an invitation: a finding without a path is an assertion the host cannot resolve, so a worker that wants its observation to survive grounding supplies one. The finding schema is closed. The worker may reference an observed `evidence` handle; the host validates it and supplies the resolved `cite` for the coordinator.

The host resolves the path, line, and excerpt against observed evidence. An unobserved path is unverifiable and blocks the finding. Source excerpts must match the delivered source span; mismatches reject the submission for repair. Unknown optional claim vocabulary gains no special security meaning.

## Delegation grounding

The worker result proves that a particular job ran and produced a particular host-bound outcome. Coordinator prose about delegation proves nothing by itself. The grounding gate correlates job, child session, agent type, task/delegation ids, state, and envelope identity with the worker ledger, reading structured tags rather than summary text. Completion criteria declared at dispatch add deterministic checks. During synthesis the coordinator may cite the worker result and reacquired child evidence, but it must preserve attribution and may not upgrade a partial or unverified outcome through wording.

## Parent wake and presentation

After the round-starting tool message is patched with `worker_summary` and the completion envelope, a separate outcome event wakes the coordinator. The wake is a scheduling signal; the committed worker result, or the held decision checkpoint, is the execution record.

In Den, coordinator worker tool calls render as ordinary Activities rows from host action descriptors (`lycaon/internal/actioncard/workers.go`), while the Workers tab (`lycaon-den/src/chat/worker/`) lists the whole session family from host records (`scope=family`) and the [worker drawer](den.md#worker-drawer) takes rounds from the host's `rounds` list with result dispositions (`open`, `landed`, `rejected`, `shelved`), evidence, and changed paths without scanning resident chat messages. Inside the child's Activity, the accepted `complete_leg` call is the round's answer, with the round's evidence joined by job ID; refused attempts stay tool rows.

## Invariants

- Worker execution stays in an isolated child session and workspace across rounds.
- Each settled round commits an immutable result handle; round-starting Activities rows reflect the host-rewritten outcome while the worker drawer shows per-round summaries, briefings, and dispositions.
- The worker supplies explanation; the host supplies observable proof.
- Changed paths derive from the overlay, never the worker report.
- Verification receipts bind to the current source revision and digest.
- Gate-critical fields are bounded but never silently dropped.
- Omitted detail remains recallable with worker attribution.
- Partial or failed rounds preserve the worker's conversation and workspace for follow-up instructions without authorizing promotion.
- Grounding and synthesis branch on structured identity, evidence, and receipts, not prose.

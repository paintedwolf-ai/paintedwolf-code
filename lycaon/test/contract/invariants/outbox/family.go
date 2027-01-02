package outbox

import (
	"slices"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

// Family is the outbox-closure rule table: every durable transition that
// carries an event is enqueued inside the transaction that makes it durable.
var Family = invariants.Family{Name: "outbox-closure", Invariants: []invariants.Invariant{
	{Name: "mutators-announce-their-transition", Claim: "Every event table mutation announces the transition in the transaction making it durable.", Anchors: []invariants.Anchor{outboxDoor}, Exempt: silentMutators, Check: mutatorsAnnounceTheirTransition},
	{Name: "enqueues-take-a-mutation-transaction", Claim: "EnqueueTx receives a transaction held by its enclosing mutation.", Anchors: []invariants.Anchor{outboxDoor}, Check: enqueuesTakeAMutationTransaction},
	{Name: "outbox-bearing-stores-are-wired", Claim: "The application wires each concrete store that declares an outbox setter.", Anchors: []invariants.Anchor{invariants.Package("internal/app")}, Check: everyOutboxBearingStoreIsWired},
}}

var outboxDoor = invariants.Decl("internal/eventoutbox", "Outbox.EnqueueTx")

// silentMutators write an event-carrying table outside any announcing
// transaction, each with the reason the write needs no event of its own.
var silentMutators = []invariants.Exemption{
	// Worker rounds settle inside job completion and cancellation, which
	// announce the job; no event payload carries a round.
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/rounds.go:AdmitRound", Reason: "records the round an admitted job runs; the job announces its own admission and no event carries the round"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/rounds.go:StartWorkerRound", Reason: "starts a job's round; its AnnounceJob hook announces the job in the same transaction, and no event carries the round, the worker or its profile"},
	// Workers bind inside the job's child-session transaction; the roster reads
	// worker records on each request and no event payload carries one.
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/workers.go:createWorkerRow", Reason: "creates a worker for the task that starts it; the job announces its admission"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/workers.go:UpdatePlanned", Reason: "reconciles an unstarted planned worker from a blueprint; the roster reads worker records on each request"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/workers.go:setCharterRow", Reason: "changes a worker's charter, which no event payload carries"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/workers.go:SetResultsAhead", Reason: "changes how many results a worker may deliver ahead; the roster reads worker records on each request and no event payload carries the setting"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/workers.go:closeWorkerRow", Reason: "closes a worker; the roster drops it on the next request"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/workers.go:WithdrawPlannedOfRun", Reason: "closes unstarted planned workers for a run; the roster drops them on the next request"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/stops.go:MarkTextCopied", Reason: "marks that a stop's reason was copied from saved text; readers of the worker take it on their next request and no event payload carries it"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/messages.go:AppendMessage", Reason: "stores a message and advances its worker's sequence; recipients read their page on their next request"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/dispositions.go:accountResultRow", Reason: "marks one result accounted; the roster reads dispositions on each request and no event payload carries one"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/dispositions.go:setChangeInTx", Reason: "records a result's change state; the roster reads dispositions on each request and no event payload carries one"},
	{Call: "check", Finding: "violation", Key: "internal/worker/sql_queue_completion.go:MarkOutcomeDeliveredFor", Reason: "acknowledges that an outcome its job already announced reached the coordinator; no event payload carries the acknowledgement, the next claim is woken through NotifyRunnable, and the coordinator's reading sees its generation move"},

	// Path reservations.
	{Call: "check", Finding: "violation", Key: "internal/call/sql_store.go:InsertReservation", Reason: "records one path reservation"},
	{Call: "check", Finding: "violation", Key: "internal/call/sql_store.go:DeleteReservation", Reason: "releases one path reservation"},
	{Call: "check", Finding: "violation", Key: "internal/call/sql_store.go:DeleteAllReservationsForAgent", Reason: "clears an agent's path reservations"},

	// Project rows carry storage and allocation bookkeeping beside the wire.
	{Call: "check", Finding: "violation", Key: "internal/contentblob/density.go:densifyProject", Reason: "marks a densified project's storage tier cold; the tier is storage bookkeeping, not on the project wire"},
	{Call: "check", Finding: "violation", Key: "internal/project/sql_registry.go:SetCover", Reason: "moves the project cover reference; session.Manager publishes the project update after visual.DesignateCover"},
	{Call: "check", Finding: "violation", Key: "internal/sourceledger/gittrack.go:commitGitTransitions", Reason: "records observed git ref transitions; its projects write only allocates their source-history ordinals"},
	{Call: "check", Finding: "violation", Key: "internal/sourceledger/prepared.go:commitObserved", Reason: "records observed source-ledger transitions; its projects write only allocates their source-history ordinals"},
	{Call: "check", Finding: "violation", Key: "internal/sourceledger/reconcile.go:commitObservation", Reason: "reconciles source-ledger state; its projects write only allocates source-history ordinals"},
	{Call: "check", Finding: "violation", Key: "internal/sourceledger/recording.go:commitRecording", Reason: "records source-ledger entries; its projects write only allocates their source-history ordinals"},
	{Call: "check", Finding: "violation", Key: "internal/sourceledger/recording.go:recordBatchTx", Reason: "records a source-ledger batch; its projects write only allocates their source-history ordinals"},
	{Call: "check", Finding: "violation", Key: "internal/sourceledger/store.go:trackFileTx", Reason: "tracks a source-ledger file; its projects write only allocates its source-history ordinal"},
	{Call: "check", Finding: "violation", Key: "internal/editordoc/publication_failure.go:settle", Reason: "commits a held editor edit on publication failure; its projects write only allocates source-history ordinals"},
	{Call: "check", Finding: "violation", Key: "internal/sourceledger/commandwindow_retention.go:Retain", Reason: "keeps the private state a window began from until the window settles"},
	{Call: "check", Finding: "violation", Key: "internal/sourceledger/commandwindow.go:RecoverInterruptedWindows", Reason: "ends the windows of an earlier launch at boot, before any subscriber"},

	// The session plan is published through progress write observers.

	{Call: "check", Finding: "violation", Key: "internal/progress/sql_transition.go:Observe", Reason: "commits through AppendMessagesWith, which enqueues the returned transition rows in the same transaction; post-commit observers invalidate the progress projection"},
	{Call: "check", Finding: "violation", Key: "internal/progress/sql_transition.go:BindRun", Reason: "commits through AppendMessagesWith, which enqueues the returned transition rows in the same transaction; post-commit observers invalidate the progress projection"},
	{Call: "check", Finding: "violation", Key: "internal/progress/sql_transition.go:SeedIfMissing", Reason: "commits through AppendMessagesWith, which enqueues the returned transition rows in the same transaction; post-commit observers invalidate the progress projection"},
	{Call: "check", Finding: "violation", Key: "internal/progress/sql_transition.go:Clear", Reason: "clears visible rows while preserving next_item_seq; rewind announces through commitRewindSQL and post-commit observers invalidate the progress projection"},
	{Call: "check", Finding: "violation", Key: "internal/progress/plan_rows.go:MintItem", Reason: "gives out an item number for a row that may still be withdrawn; no event payload carries the counter"},
	{Call: "check", Finding: "violation", Key: "internal/progress/plan_rows.go:MintCheck", Reason: "gives out a check number for a row that may still be withdrawn; no event payload carries the counter"},

	// Security scan bookkeeping; the scans announce through emitScanTx.
	{Call: "check", Finding: "violation", Key: "internal/scan/authority_store.go:EnsureAssessment", Reason: "records the assessment a scan joins; the scans that join it announce through emitScanTx, which refreshes the assessment rollup"},
	{Call: "check", Finding: "violation", Key: "internal/scan/lease.go:RenewClaim", Reason: "extends a scan claim's lease deadline"},
	{Call: "check", Finding: "violation", Key: "internal/scan/ledger_ignore.go:applyIgnores", Reason: "rewrites the ledger's cached ignore verdicts from the ignore file; reads re-apply when the file's digest changes"},
	{Call: "check", Finding: "violation", Key: "internal/scan/ledger_ignore.go:InvalidateIgnoreDigest", Reason: "forces the next ledger read to re-apply the ignore file"},
	{Call: "check", Finding: "violation", Key: "internal/scan/store_execution.go:MarkDelta", Reason: "records a running scan's delta against its base; the scan's terminal transition announces it through emitScanTx"},
	{Call: "check", Finding: "violation", Key: "internal/scan/store_contexts.go:MarkWorkflowTerminalNotified", Reason: "acknowledges that a terminal scan reached its workflow run's gate; the acknowledgement is a delivery cursor off the scan wire, and the run announces its own gate refresh"},

	// What a request turned into; the pass and the scans announce themselves.
	{Call: "check", Finding: "violation", Key: "internal/scan/requests/rows.go:Start", Reason: "records why a request started nothing; its readers take the row on their next request, watches see the table change, and no event payload carries it"},
	{Call: "check", Finding: "violation", Key: "internal/scan/requests/rows.go:run", Reason: "records which scans a request started; the scans announce through emitScanTx, and no event payload carries the request"},

	// Prompt submission receipts reach clients only as the reply to a prompt
	// admission or its replay; the queue draft and the run announce the rest.
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_submission.go:claimPromptSubmissionSQL", Reason: "claims one admitted receipt for execution; the run announces through its session and message events"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_submission.go:claimPromptSubmissionsTx", Reason: "claims queued receipts for one dispatch; the queue snapshot is published through PublishQueue"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_submission.go:SettleSentPromptsTx", Reason: "settles sent prompts inside the append of their message, which announces it; no event payload carries the running attempt's checkpoint"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_submission.go:finishPromptSubmission", Reason: "finishes a claimed submission"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_submission.go:cancelQueuedSubmissions", Reason: "cancels queued receipts and releases the session queue hold when emptied; the queue snapshot is published through PublishQueue"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_attachment.go:InterruptPromptSubmissionsBySession", Reason: "interrupts a stopped session's receipts; the stop path publishes the queue snapshot"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_attachment.go:InterruptRunningPromptSubmissionsBySession", Reason: "interrupts a stopped session's running receipt; the stop path publishes the queue snapshot"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_attachment.go:ReturnStoppedPromptSubmissions", Reason: "lets a stopped session's unopened receipts wait again; the stop path publishes the queue snapshot"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_attachment.go:SetQueueHold", Reason: "stores or clears the session queue hold; the queue snapshot is published through PublishQueue"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_attachment.go:SetQueueArranging", Reason: "stores or clears the session queue arranging hold; the queue snapshot is published through PublishQueue"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/sql_prompt_attachment.go:recoverPromptSubmissionsSQL", Reason: "requeues interrupted receipts at boot, before any subscriber; recovered submissions announce as they dispatch"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/turn_sql_recovery.go:recoverSessionTurnsSQL", Reason: "completes a session's running receipts whose turns finished before the host exit or the panic; the session's idle transition after it announces the recovery"},

	// Turn admission can announce the session start latch. Turn records
	// support execution and recovery.
	{Call: "check", Finding: "violation", Key: "internal/session/store/turn_sql.go:CheckpointTurn", Reason: "saves the attempt's recovery checkpoint and advances its turn's progress clock"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/turn_closeout.go:recordCloseoutTx", Reason: "points the session at its saved closeout, which no event payload carries and no request returns"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/turn_closeout.go:sealTurnCloseoutSQL", Reason: "points the session at the finalized closeout used for recovery"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/turn_sql.go:TouchTurnProgress", Reason: "refreshes the running turn's progress clock for the watchdog"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/turn_sql_recovery.go:finishTurnSQL", Reason: "settles the turn and its attempt. Session lifecycle events announce session status"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/turn_status.go:ClearContinuationHandoff", Reason: "clears internal turn-head continuation handoff on person stop; session stop lifecycle events announce session status"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/turn_sql_recovery.go:interruptUnpublishedAttempts", Reason: "fences private execution receipts during recovery; the interrupted-idle session transition announces the recovery after commit"},

	// Session and transcript rows written beside an announced transition.
	{Call: "check", Finding: "violation", Key: "internal/session/store/append.go:ShowFurtherDecisionTx", Reason: "records a late checkpoint decision on the tool result message inside the checkpoint decision transaction, which announces through its outbox"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/secret_screen_generation.go:StampMessageScreenGeneration", Reason: "stamps the evidence revision a row was screened at; the content rewrite beside it goes through UpdateMessage, which announces"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/workspace_root_reassign.go:ReassignSessionsWorkspaceRoot", Reason: "repoints sessions at a new workspace root"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/rewind.go:PrepareRewind", Reason: "opens a rewind operation row"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/rewind.go:SetRewindPhase", Reason: "advances a rewind operation's phase"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/rewind.go:DeleteRewindOperation", Reason: "removes a committed rewind's internal recovery receipt after retention"},
	// Pending compaction enrichments are private internal staging rows until
	// PromotePendingCompactionEnrichment atomically publishes them and enqueues the transition.
	{Call: "check", Finding: "violation", Key: "internal/session/store/compaction_view.go:stagePendingCompactionEnrichment", Reason: "stages a private pending compaction enrichment off the active view and wire; PromotePendingCompactionEnrichment announces atomically on promotion"},
	{Call: "check", Finding: "violation", Key: "internal/session/store/spill_refs.go:writePendingCompactionSpillRefs", Reason: "pins private spill-artifact references for a staged pending compaction enrichment until promotion or discard"},
	{Call: "check", Finding: "violation", Key: "internal/session/decisions/sql.go:Put", Reason: "stores a decision surfaced by worker completion"},

	// Worker and workflow internal receipts and leases.
	{Call: "check", Finding: "violation", Key: "internal/worker/lease.go:RenewClaim", Reason: "extends a worker job's lease deadline"},
	{Call: "check", Finding: "violation", Key: "internal/worker/sql_queue_enqueue.go:RequestCancellation", Reason: "records a stop and fences the job's claims; no event payload carries either, and the job announces when it settles"},
	{Call: "check", Finding: "violation", Key: "internal/worker/sql_queue_enqueue.go:fenceJobTx", Reason: "fences a job's claims before its execution ends; no event payload carries the fence, and the job announces when it settles"},
	{Call: "check", Finding: "violation", Key: "internal/workerrecords/stops.go:RequestStop", Reason: "records the coordinator's stop, which the running worker reads on its next turn; the job announces when it settles"},
	{Call: "check", Finding: "violation", Key: "internal/worker/sql_merge_lease.go:RenewMergeApply", Reason: "extends a worker job's merge-apply lease deadline"},
	{Call: "check", Finding: "violation", Key: "internal/hitl/approval_operation_store.go:rollbackApprovalOperation", Reason: "takes back a prepared approval that never committed; the checkpoint keeps its state, and only the commit changes and announces it"},
	{Call: "check", Finding: "violation", Key: "internal/workflow/persistence/state.go:AcknowledgeWake", Reason: "records that the coordinator was told of a phase entry, which no event payload carries; the run keeps its revision, so a command that a person sends about the run they see stays valid"},
	{Call: "check", Finding: "violation", Key: "internal/workflow/persistence/verdicts.go:PrepareVerdictOperation", Reason: "prepares an internal replay/recovery receipt; the workflow transition announces atomically when the verdict commits"},
	{Call: "check", Finding: "violation", Key: "internal/workflow/persistence/verdicts.go:MarkVerdictEvidencePublished", Reason: "marks the internal accepted receipt's evidence delivery; the verdict commit already announced the run projection"},
	{Call: "check", Finding: "violation", Key: "internal/workflow/persistence/verdicts.go:ResolveVerdictOperationDiverged", Reason: "terminally resolves an internal recovery receipt without changing the run; diagnostic recovery state is not a workflow wire transition"},
	{Call: "check", Finding: "violation", Key: "internal/workflow/persistence/verdicts.go:RebaseVerdictOperation", Reason: "moves a prepared verdict operation, an internal recovery receipt, onto a newer phase revision; the verdict announces when it commits"},
}

// EventTables are the tables an announcing function writes, plus the floor.
func EventTables(r *invariants.Run) map[string]bool {
	return scanOf(r, lycaonOutbox).eventTables
}

// Each function that writes an event-carrying table enqueues the transition,
// reaches an enqueue in its own transaction scope, or runs under a caller
// that does.
func mutatorsAnnounceTheirTransition(r *invariants.Run) {
	scan := scanOf(r, lycaonOutbox)
	silent := scan.silentMutators()
	for _, key := range sortedKeys(silent) {
		fn := silent[key]
		r.ReportAt(fn.pos, invariants.ID{Call: "check", Finding: "violation", Key: key}, "%s writes %s and announces nothing; enqueue the transition in the transaction that makes it durable", key, scan.describeTables(fn.tableNames(scan.eventTables)))
	}
}

// This lexical check follows the transaction binding up to each enqueue.
// It does not analyze control flow or prove that the transaction is still open.
func enqueuesTakeAMutationTransaction(r *invariants.Run) {
	scan := scanOf(r, lycaonOutbox)
	r.Expect(len(scan.enqueueSites), "EnqueueTx call sites")
	for _, site := range scan.enqueueSites {
		if !site.heldTx {
			r.ReportAt(site.pos, invariants.ID{Call: "check", Finding: "violation", Key: site.key}, "enqueue uses %s outside the transaction held by this function", site.arg)
		}
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

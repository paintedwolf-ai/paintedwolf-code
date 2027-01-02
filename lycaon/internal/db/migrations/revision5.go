package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
)

// Part is one ordered transformation inside a registered step.
type Part struct {
	Source        []byte
	RebuildTables bool
	Apply         func(context.Context, *sql.Tx) error
	Validate      func(context.Context, *sql.Tx) error
	RetainedCopy  *RetainedCopy
	// Writes bounds the bytes the part writes. A part without it may rewrite
	// the whole store.
	Writes func(ctx context.Context, store DBTX, storeBytes uint64) (uint64, error)
}

//go:embed worker_round_changes.sql
var workerRoundChangesSQL []byte

//go:embed turn_continuation_handoff.sql
var turnContinuationHandoffSQL []byte

//go:embed full_pass_workflow_entry.sql
var fullPassWorkflowEntrySQL []byte

//go:embed undecided_worker_overlays.sql
var undecidedWorkerOverlaysSQL []byte

//go:embed worker_outcome_receipts.sql
var workerOutcomeReceiptsSQL []byte

//go:embed scan_worker_source.sql
var scanWorkerSourceSQL []byte

var workerDeliveryRetirement = Retirement{
	Table:   "worker_outcome_deliveries",
	Capture: "SELECT worker_job_id, delivered_at FROM worker_outcome_deliveries",
	Rebuild: "SELECT worker_job_id, delivered_at FROM worker_current_outcomes WHERE delivered_at IS NOT NULL",
}

func workerOutcomeReceipts() Part {
	return Part{Source: workerOutcomeReceiptsSQL, Apply: func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, string(workerOutcomeReceiptsSQL)); err != nil {
			return err
		}
		return DropReleased(ctx, tx, "source-manifests-and-command-records", workerDeliveryRetirement)
	}}
}

//go:embed scan_requests.sql
var scanRequestsSQL []byte

//go:embed content_review_skips.sql
var contentReviewSkipsSQL []byte

//go:embed landing_undone.sql
var landingUndoneSQL []byte

var dropSessionTitleIndexesSQL = []byte(`
DROP INDEX IF EXISTS idx_sessions_active_title;
DROP INDEX IF EXISTS idx_sessions_archived_title;
`)

//go:embed released_files.sql
var releasedFilesSQL []byte

// Revision5 composes the transformations to revision 5. Until a published
// build holds revision 5, a schema change appends its part here.
func Revision5() Step {
	return composeStep(Step{ID: "source-manifests-and-command-records", Revision: 5}, SourceManifestLayout(), VaultUnlockAway(), EffectPermitIdentity(), ProgramReceipts(), SourceLinkKind(), SessionProgressRows(), TurnLoadVisibility(), EvidenceRootID(), ToolResultFileEdits(), Briefings(), LiveModelOutputs(), WorkerRecords(), VersionReclaimProbe(), ProgramPublications(), WorkflowManifestStorage(), OutsideNamespace(), ChatLocations(), CommandWindowCoverage(), SessionMode(), SourceRequestFirstAnswer(), Watches(), WorktreeInventory(), WorktreeChatUsage(), HomeStarts(), CommandCompletions(), CompletionCues(), ScratchNames(),
		RecoveryFormat(), ProgressVerification(), SecretVariables(), PythonReceipts(), FolderVariables(), SessionDeleteReclamations(),
		WatchMatchReceipt(), CheckpointFamilyScopes(), PathGrantRecord(), LocalPortGrant(), CapabilityGrantStore(), AuthorityKinds(), WorkerRoundBrief(), SessionEntrySlots(), NoteCarrier(),
		DeclaredVocabularyLists(), DraftStepVisibility(), WorkerChangeSummary(), ScanFindingLedgerView(), JournalDiscriminators(),
		WorkerRoundSettlement(), WorkerStoppingAndBounds(), WorkerParentGenerations(), PendingCompactionEnrichment(), CheckpointDecisionStamps(), QueueHolds(),
		PromotionRecoveryState(), WorkerReplyRequests(), WorkerAssignmentState(), ScanPassRequiredRoots(), SourceHistoryEpoch(), ProcessRuns(), WorkerHoldReasons(), WorkerIsolatedWorkspace(), WorkflowPausedChildID(),
		sqlPart(workerRoundChangesSQL, 0), sqlPart(turnContinuationHandoffSQL, 0), sqlPart(fullPassWorkflowEntrySQL, 0), sqlPart(undecidedWorkerOverlaysSQL, recoveryStorageWriteBytes), workerOutcomeReceipts(), sqlPart(scanWorkerSourceSQL, 0), sqlPart(dropSessionTitleIndexesSQL, 0), sqlPart(landingUndoneSQL, 0), DocumentEntries(), QuestionLedgers(), RecordCommits(), WorkerStartSources(), ReservationRoots(), sqlPart(workerJobRootsSQL, 0), OwedResults(), InvocationReceiptInvoked(), sqlPart(scanRequestsSQL, 0), WorkerDeliveries(), ResultDecisions(),
		sqlPart(contentReviewSkipsSQL, recoveryStorageWriteBytes), CommandWindowStarts(),
		sqlPart(releasedFilesSQL, recoveryStorageWriteBytes), SessionIdleDisposition())
}

func composeStep(step Step, parts ...Part) Step {
	for _, part := range parts {
		step.Source = append(step.Source, part.Source...)
		step.RebuildTables = step.RebuildTables || part.RebuildTables
		if part.RetainedCopy != nil {
			step.RetainedCopy = part.RetainedCopy
		}
	}
	step.Apply = func(ctx context.Context, tx *sql.Tx) error {
		for _, part := range parts {
			if err := part.Apply(ctx, tx); err != nil {
				return err
			}
			if part.Validate != nil {
				if err := part.Validate(ctx, tx); err != nil {
					return err
				}
			}
		}
		return nil
	}
	step.Writes = func(ctx context.Context, store DBTX, storeBytes uint64) (uint64, error) {
		var total uint64
		for _, part := range parts {
			written := storeBytes
			if part.Writes != nil {
				var err error
				if written, err = part.Writes(ctx, store, storeBytes); err != nil {
					return 0, err
				}
			}
			if written > ^uint64(0)-total {
				return 0, fmt.Errorf("migration write estimate overflows")
			}
			total += written
		}
		return total, nil
	}
	return step
}

//go:embed briefings.sql
var briefingsSQL []byte

// Briefings adds content-addressed briefing results, records and targets.
func Briefings() Part {
	return Part{Source: briefingsSQL, Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, string(briefingsSQL))
		return err
	}}
}

//go:embed program_publications.sql
var programPublicationsSQL []byte

// ProgramPublications adds the journal for command evidence and output.
func ProgramPublications() Part {
	return Part{Source: programPublicationsSQL, Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, string(programPublicationsSQL))
		return err
	}, Writes: func(context.Context, DBTX, uint64) (uint64, error) {
		return 1 << 20, nil
	}}
}

//go:embed workflow_manifest_storage.sql
var workflowManifestStorageSQL []byte

func WorkflowManifestStorage() Part {
	// The added column uses a constant default and leaves existing rows in place.
	return Part{Source: workflowManifestStorageSQL, Writes: func(context.Context, DBTX, uint64) (uint64, error) { return 0, nil }, Apply: func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, string(workflowManifestStorageSQL))
		return err
	}}
}

//go:embed worker_job_roots.sql
var workerJobRootsSQL []byte

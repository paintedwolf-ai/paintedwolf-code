package portablepython

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// settleAll publishes what a program staged. Every root is checked and approved
// before the first is imported, so a refusal known in advance changes nothing.
// Intent is saved before each import and progress after each file, so a stop
// at any point can be finished or reported.
func (s *workspaceSession) settleAll(
	ctx context.Context,
	clean bool,
	overlay *pythondocuments.OverlayAdapter,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	execID := s.access.OperationID
	receipts := s.access.SettlementStore

	// Always close and discard staged images before returning.
	defer s.closeAllStages()

	// If a durable receipt already exists for this execution, verify scope and
	// reconcile/replay it instead of running settlement again. Fail closed on lookup error.
	if receipts != nil && execID != "" {
		prior, ok, err := receipts.Load(execID)
		if err != nil {
			if overlay != nil {
				overlay.ClearOverlay()
			}
			return nil, nil, err
		}
		if ok {
			if err := prior.Scope.VerifyReplay(s.access.SettlementScope); err != nil {
				if overlay != nil {
					overlay.ClearOverlay()
				}
				return nil, nil, err
			}
			var store pythondocuments.DocumentStore
			if overlay != nil {
				store = overlay.Store()
			}
			if prior.Decision == DatabaseCommitting {
				reconciled, recErr := reconcileInterruptedSettlement(ctx, receipts, prior, &s.access, store, overlay)
				if overlay != nil {
					overlay.ClearOverlay()
				}
				if reconciled != nil {
					return reconciled.ToDatabaseSettlement(), reconciled.FileReport, recErr
				}
				return nil, nil, recErr
			}
			if prior.OverlayPending {
				operand := s.access.Roots[prior.OutboxRoot]
				updated, retryErr := RetryPendingOverlay(ctx, receipts, execID, store, s.access.Broker, operand, s.access.Budget, s.access.validator(prior.OutboxRoot), overlay)
				if overlay != nil {
					overlay.ClearOverlay()
				}
				if updated != nil {
					return updated.ToDatabaseSettlement(), updated.FileReport, retryErr
				}
				return nil, nil, retryErr
			}
			if prior.OutboxCleanupPending && prior.OutboxID != "" {
				if err := deletePendingOutbox(ctx, receipts, prior, &s.access, execID); err != nil {
					if overlay != nil {
						overlay.ClearOverlay()
					}
					return prior.ToDatabaseSettlement(), prior.FileReport, err
				}
			}
			if overlay != nil {
				overlay.ClearOverlay()
			}
			return prior.ToDatabaseSettlement(), prior.FileReport, nil
		}
	}

	if !clean {
		return s.discardAll(ctx, overlay)
	}

	// Step 1: Revalidate authority, mode, and root visibility.
	if err := s.runStepHook(ctx, "revalidate"); err != nil {
		return s.recordRefusal(ctx, overlay, CommitKindMixed, err)
	}
	if err := s.validate(ctx); err != nil {
		return s.discardAllWithError(ctx, overlay, err)
	}

	// Step 2: Compute staged roots and file overlay mutations.
	if err := s.runStepHook(ctx, "compute"); err != nil {
		return s.recordRefusal(ctx, overlay, CommitKindMixed, err)
	}
	changedRoots, err := s.collectChangedRoots()
	if err != nil {
		return s.discardAllWithError(ctx, overlay, err)
	}
	var mutations []pythondocuments.StagedFileMutation
	if overlay != nil {
		mutations = overlay.SnapshotMutations()
	}

	if len(changedRoots) == 0 && len(mutations) == 0 {
		report := &pythonruntime.SettlementReport{CleanCompletion: true}
		if overlay != nil {
			overlay.ClearOverlay()
		}
		if s.discardedWrites > 0 {
			return &DatabaseSettlement{
				Outcome:             DatabaseDiscarded,
				ExecutionID:         execID,
				DiscardedStatements: s.discardedWrites,
			}, report, nil
		}
		return nil, report, nil
	}

	kind := classifyCommitKind(len(changedRoots), len(mutations))

	// Step 3 (file overlay): Preflight file-overlay conflicts before publishing anything.
	if err := s.runStepHook(ctx, "preflight"); err != nil {
		return s.recordRefusal(ctx, overlay, kind, err)
	}
	if overlay != nil && len(mutations) > 0 {
		if err := overlay.Preflight(ctx); err != nil {
			report := &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}
			var conflictErr *pythondocuments.RevisionConflictError
			if errors.As(err, &conflictErr) {
				report.Conflicts = append(report.Conflicts, conflictErr.Conflict)
				overlay.RecordPreflightConflict(conflictErr.Conflict)
			}
			overlay.ClearOverlay()
			dec := SettlementDecision{
				ExecutionID:         execID,
				Scope:               s.access.SettlementScope,
				Kind:                kind,
				Decision:            DatabaseRefused,
				Reason:              "file_conflict",
				DiscardedStatements: s.discardedWrites,
				FileReport:          report,
			}
			saveErr := saveIfStore(receipts, dec)
			return dec.ToDatabaseSettlement(), report, errors.Join(err, saveErr)
		}
	}

	if len(changedRoots) == 0 {
		return s.settleFileOnly(ctx, execID, overlay, mutations)
	}

	return s.settleDatabaseAndOverlay(ctx, execID, kind, changedRoots, overlay, mutations)
}

type stagedRootEntry struct {
	name    string
	operand string
	stage   shell.Staging
}

type preparedRootEntry struct {
	entry    stagedRootEntry
	opID     string
	req      shell.PublishStagedRequest
	prepared *shell.PreparedStagedPublish
}

func saveIfStore(store *SettlementReceiptStore, dec SettlementDecision) error {
	if store == nil {
		return nil
	}
	return store.Save(dec)
}

func (s *workspaceSession) collectChangedRoots() ([]stagedRootEntry, error) {
	var out []stagedRootEntry
	for _, name := range s.access.Order {
		operand := s.access.Roots[name]
		st, ok := s.stages[operand]
		if !ok || st == nil {
			continue
		}
		changes, err := st.Changes()
		if err != nil {
			return nil, err
		}
		if changes.Empty() {
			continue
		}
		out = append(out, stagedRootEntry{name: name, operand: operand, stage: st})
	}
	return out, nil
}

func classifyCommitKind(dbRoots, fileMutations int) CommitKind {
	switch {
	case dbRoots > 0 && fileMutations > 0:
		return CommitKindMixed
	case dbRoots > 0:
		return CommitKindRootOnly
	default:
		return CommitKindFileOnly
	}
}

func (s *workspaceSession) settleFileOnly(
	ctx context.Context,
	execID string,
	overlay *pythondocuments.OverlayAdapter,
	mutations []pythondocuments.StagedFileMutation,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	receipts := s.access.SettlementStore
	if err := s.runStepHook(ctx, "approve"); err != nil {
		return s.recordRefusal(ctx, overlay, CommitKindFileOnly, err)
	}
	if err := s.runStepHook(ctx, "import"); err != nil {
		return s.recordRefusal(ctx, overlay, CommitKindFileOnly, err)
	}
	dec := SettlementDecision{
		ExecutionID:         execID,
		Scope:               s.access.SettlementScope,
		Kind:                CommitKindFileOnly,
		Decision:            DatabaseOverlayPending,
		DiscardedStatements: s.discardedWrites,
		OverlayPending:      true,
		OverlayMutations:    mutations,
		CommittedSteps:      []string{"outbox_written"},
	}
	if err := saveIfStore(receipts, dec); err != nil {
		return s.discardAllWithError(ctx, overlay, err)
	}
	if err := s.runStepHook(ctx, "overlay_publish"); err != nil {
		overlay.ClearOverlay()
		report := &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}
		return dec.ToDatabaseSettlement(), report, err
	}
	report, pubErr := publishOverlayMutationsStepwise(ctx, receipts, &dec, overlay.Store(), overlay, mutations, s.access.StepHook)
	overlay.ClearOverlay()
	dec.FileReport = report
	if pubErr == nil {
		dec.Decision = DatabasePublished
		dec.OverlayPending = false
		dec.OverlayMutations = nil
		dec.CommittedSteps = appendUniqueStep(dec.CommittedSteps, "overlay_publish")
		if saveErr := saveIfStore(receipts, dec); saveErr != nil {
			return dec.ToDatabaseSettlement(), report, fmt.Errorf("save file-only published receipt: %w", saveErr)
		}
		if s.discardedWrites > 0 {
			return dec.ToDatabaseSettlement(), report, nil
		}
		return nil, report, nil
	}
	dec.endFileChanges(pubErr)
	saveErr := saveIfStore(receipts, dec)
	return dec.ToDatabaseSettlement(), report, errors.Join(pubErr, saveErr)
}

func (s *workspaceSession) settleDatabaseAndOverlay(
	ctx context.Context,
	execID string,
	kind CommitKind,
	roots []stagedRootEntry,
	overlay *pythondocuments.OverlayAdapter,
	mutations []pythondocuments.StagedFileMutation,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	receipts := s.access.SettlementStore

	// Whole-call preflight and approval across ALL changed roots before any import.
	prepared, failOutcome, preflightErr := s.preflightDatabaseRoots(ctx, execID, roots, mutations)
	defer func() {
		for _, p := range prepared {
			p.prepared.Release()
		}
	}()
	if preflightErr != nil {
		return s.handleRootCommitFailure(ctx, execID, kind, overlay, []DatabaseRootOutcome{failOutcome}, nil, failOutcome, preflightErr)
	}
	if len(prepared) == 0 {
		if len(mutations) > 0 {
			return s.settleFileOnly(ctx, execID, overlay, mutations)
		}
		if overlay != nil {
			overlay.ClearOverlay()
		}
		return nil, &pythonruntime.SettlementReport{CleanCompletion: true}, nil
	}

	var outboxEntry *shell.OverlayOutboxEntry
	var outboxRootName, outboxRootOperand string
	if len(mutations) > 0 {
		last := prepared[len(prepared)-1]
		outboxRootName = last.entry.name
		outboxRootOperand = last.entry.operand
		payload, err := json.Marshal(OverlayOutboxPayload{
			ExecutionID: execID,
			Root:        outboxRootName,
			Mutations:   mutations,
		})
		if err != nil {
			return s.discardAllWithError(ctx, overlay, err)
		}
		outboxEntry = &shell.OverlayOutboxEntry{
			ID:      shell.OverlayOutboxPrefix + execID,
			Payload: payload,
		}
		prepared[len(prepared)-1].req.OverlayOutbox = outboxEntry
	}

	// Persist durable intent BEFORE any destination database is mutated.
	planned := make([]PlannedRoot, 0, len(prepared))
	for _, p := range prepared {
		planned = append(planned, PlannedRoot{
			Root:            p.entry.name,
			OperationID:     p.opID,
			PriorGeneration: p.prepared.Summary.BaseGeneration,
			Objects:         p.prepared.Summary.AllObjects(),
			Destructive:     p.prepared.Summary.Destructive,
			Digest:          p.prepared.Summary.Digest,
		})
	}
	intent := SettlementDecision{
		ExecutionID:         execID,
		Scope:               s.access.SettlementScope,
		Kind:                kind,
		Decision:            DatabaseCommitting,
		DiscardedStatements: s.discardedWrites,
		PlannedRoots:        planned,
		OutboxRoot:          outboxRootName,
	}
	if outboxEntry != nil {
		intent.OutboxID = outboxEntry.ID
	}
	if err := saveIfStore(receipts, intent); err != nil {
		return s.discardAllWithError(ctx, overlay, fmt.Errorf("persist settlement intent: %w", err))
	}

	outcomes, committedSteps, failOutcome, firstErr := s.commitPreparedRoots(ctx, &intent, prepared)
	if firstErr != nil {
		return s.handleRootCommitFailure(ctx, execID, kind, overlay, outcomes, committedSteps, failOutcome, firstErr)
	}

	if len(mutations) == 0 {
		intent.Decision = DatabasePublished
		intent.RootOutcomes = outcomes
		intent.CommittedSteps = committedSteps
		if saveErr := saveIfStore(receipts, intent); saveErr != nil {
			return intent.ToDatabaseSettlement(), &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: saveErr, PartialFailureError: saveErr.Error()}, fmt.Errorf("save published settlement receipt: %w", saveErr)
		}
		return intent.ToDatabaseSettlement(), &pythonruntime.SettlementReport{CleanCompletion: true}, nil
	}

	return s.publishOverlayFromOutbox(ctx, execID, &intent, outcomes, committedSteps, outboxRootOperand, outboxEntry, overlay, mutations)
}

func (s *workspaceSession) preflightDatabaseRoots(
	ctx context.Context,
	execID string,
	roots []stagedRootEntry,
	mutations []pythondocuments.StagedFileMutation,
) ([]preparedRootEntry, DatabaseRootOutcome, error) {
	fileEffects := stagedFileEffectsFromMutations(mutations)
	invBases := make(map[string]int64, len(roots))
	invDigests := make(map[string]string, len(roots))
	for _, r := range roots {
		opID := rootOperationID(execID, r.name, len(roots))
		sum, empty, err := shell.InspectStagedSummary(ctx, shell.PublishStagedRequest{
			Invocation: shell.Invocation{Args: []string{r.operand}, Broker: s.access.Broker, Budget: s.access.Budget, OperationID: opID},
			Stage:      r.stage,
			Screen:     s.access.Screen,
			ScreenKey:  s.access.ScreenKey,
		})
		if err != nil {
			return nil, classifyRootFailure(r.name, opID, sum, err), err
		}
		if empty {
			continue
		}
		invBases[sum.RootID] = sum.BaseGeneration
		invDigests[sum.RootID] = sum.Digest
	}
	prepared := make([]preparedRootEntry, 0, len(roots))
	for _, r := range roots {
		opID := rootOperationID(execID, r.name, len(roots))
		var admitFn func(context.Context, shell.Write) error
		if s.access.AdmitWrite != nil {
			rootName := r.name
			admitFn = func(ctx context.Context, w shell.Write) error {
				return s.access.AdmitWrite(ctx, rootName, w)
			}
		}
		req := shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args:        []string{r.operand},
				Broker:      s.access.Broker,
				Budget:      s.access.Budget,
				OperationID: opID,
				AdmitWrite:  admitFn,
			},
			Stage:                 r.stage,
			FileEffects:           fileEffects,
			InvocationBases:       invBases,
			InvocationRootDigests: invDigests,
			Screen:                s.access.Screen,
			ScreenKey:             s.access.ScreenKey,
			BeforeStep:            s.access.StepHook,
		}
		prep, err := shell.PreflightStaged(ctx, req)
		if err != nil {
			for _, p := range prepared {
				p.prepared.Release()
			}
			var summary shell.StagedChangeSummary
			if prep != nil {
				summary = prep.Summary
			}
			return nil, classifyRootFailure(r.name, opID, summary, err), err
		}
		if prep.Empty {
			continue
		}
		prepared = append(prepared, preparedRootEntry{entry: r, opID: opID, req: req, prepared: prep})
	}
	return prepared, DatabaseRootOutcome{}, nil
}

func (s *workspaceSession) commitPreparedRoots(
	ctx context.Context,
	intent *SettlementDecision,
	prepared []preparedRootEntry,
) ([]DatabaseRootOutcome, []string, DatabaseRootOutcome, error) {
	receipts := s.access.SettlementStore
	var outcomes []DatabaseRootOutcome
	var committedSteps []string
	for _, p := range prepared {
		if err := s.validate(ctx); err != nil {
			ro := classifyRootFailure(p.entry.name, p.opID, p.prepared.Summary, err)
			outcomes = append(outcomes, ro)
			return outcomes, committedSteps, ro, err
		}
		res, summary, err := shell.CommitStaged(ctx, p.req, p.prepared)
		if err != nil && len(res.Commits) == 0 {
			ro := classifyRootFailure(p.entry.name, p.opID, summary, err)
			outcomes = append(outcomes, ro)
			return outcomes, committedSteps, ro, err
		}
		var gen int64
		if len(res.Commits) > 0 {
			gen = res.Commits[len(res.Commits)-1].Generation
		}
		// The changes are saved. What failed is the work that follows a commit,
		// which the database still holds for its next writer.
		reason := ""
		if err != nil {
			reason = string(shell.Kind(err))
			intent.Reason = reason
		}
		committedSteps = appendUniqueStep(committedSteps, "db_commit:"+p.entry.name)
		outcomes = append(outcomes, DatabaseRootOutcome{
			Root:              p.entry.name,
			Outcome:           DatabasePublished,
			Reason:            reason,
			OperationID:       p.opID,
			Generation:        gen,
			PriorGeneration:   summary.BaseGeneration,
			Objects:           summary.AllObjects(),
			Destructive:       summary.Destructive,
			Digest:            summary.Digest,
			RestoreAvailable:  summary.Destructive,
			RestoreGeneration: gen,
			Review:            copyReviewRecord(summary.Review),
		})
		if err := s.runStepHook(ctx, "after_db_commit:"+p.entry.name); err != nil {
			// Simulated crash strictly after CommitStaged and before receipts.Save.
			return outcomes, committedSteps, DatabaseRootOutcome{Root: p.entry.name, Outcome: DatabaseInterrupted, Reason: "interrupted"}, err
		}
		intent.RootOutcomes = append([]DatabaseRootOutcome(nil), outcomes...)
		intent.CommittedSteps = append([]string(nil), committedSteps...)
		if saveErr := saveIfStore(receipts, *intent); saveErr != nil {
			return outcomes, committedSteps, DatabaseRootOutcome{Root: p.entry.name, Outcome: DatabaseInterrupted, Reason: "receipt_save_failed"}, saveErr
		}
		if err := s.runStepHook(ctx, "after_db_save:"+p.entry.name); err != nil {
			return outcomes, committedSteps, DatabaseRootOutcome{Root: p.entry.name, Outcome: DatabaseInterrupted, Reason: "interrupted"}, err
		}
	}
	return outcomes, committedSteps, DatabaseRootOutcome{}, nil
}

func (s *workspaceSession) handleRootCommitFailure(
	ctx context.Context,
	execID string,
	kind CommitKind,
	overlay *pythondocuments.OverlayAdapter,
	outcomes []DatabaseRootOutcome,
	committedSteps []string,
	failOutcome DatabaseRootOutcome,
	firstErr error,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	decision := DatabaseRefused
	if len(committedSteps) > 0 {
		decision = DatabasePartialSettlement
	}
	restoreAvail := restoreOffered(outcomes)
	var report *pythonruntime.SettlementReport
	if overlay != nil {
		report, _ = overlay.Settle(context.WithoutCancel(ctx), false)
	}
	if failOutcome.Reason == "interrupted" && len(committedSteps) > 0 {
		// Leave the durable DatabaseCommitting intent intact so crash recovery reconciles it!
		return &DatabaseSettlement{
			Outcome:             DatabaseInterrupted,
			ExecutionID:         execID,
			Roots:               len(outcomes),
			DiscardedStatements: s.discardedWrites,
			RootOutcomes:        outcomes,
			RestoreAvailable:    restoreAvail,
			Reason:              "interrupted",
			CommittedSteps:      committedSteps,
		}, report, firstErr
	}
	dec := SettlementDecision{
		ExecutionID:         execID,
		Scope:               s.access.SettlementScope,
		Kind:                kind,
		Decision:            decision,
		Code:                failOutcome.Code,
		Reason:              failOutcome.Reason,
		Objects:             failOutcome.Objects,
		DiscardedStatements: s.discardedWrites,
		RootOutcomes:        outcomes,
		RestoreAvailable:    restoreAvail,
		FileReport:          report,
		CommittedSteps:      committedSteps,
	}
	saveErr := saveIfStore(s.access.SettlementStore, dec)
	return dec.ToDatabaseSettlement(), report, errors.Join(firstErr, saveErr)
}

func (s *workspaceSession) publishOverlayFromOutbox(
	ctx context.Context,
	execID string,
	intent *SettlementDecision,
	outcomes []DatabaseRootOutcome,
	committedSteps []string,
	outboxRootOperand string,
	outboxEntry *shell.OverlayOutboxEntry,
	overlay *pythondocuments.OverlayAdapter,
	mutations []pythondocuments.StagedFileMutation,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	receipts := s.access.SettlementStore
	dec := *intent
	dec.Decision = DatabaseOverlayPending
	dec.RootOutcomes = outcomes
	dec.OverlayPending = true
	dec.CommittedSteps = committedSteps
	if saveErr := saveIfStore(receipts, dec); saveErr != nil {
		if overlay != nil {
			overlay.ClearOverlay()
		}
		report := &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: saveErr, PartialFailureError: saveErr.Error()}
		return dec.ToDatabaseSettlement(), report, fmt.Errorf("save overlay-pending receipt: %w", saveErr)
	}

	if err := s.runStepHook(ctx, "overlay_publish"); err != nil {
		if overlay != nil {
			overlay.ClearOverlay()
		}
		report := &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}
		return dec.ToDatabaseSettlement(), report, err
	}

	pubCtx := context.WithoutCancel(ctx)
	report, pubErr := publishOverlayMutationsStepwise(ctx, receipts, &dec, overlay.Store(), overlay, mutations, s.access.StepHook)
	overlay.ClearOverlay()
	dec.FileReport = report
	if pubErr == nil {
		dec.Decision = DatabasePublished
		dec.OverlayPending = false
		dec.OutboxCleanupPending = true
		dec.CommittedSteps = appendUniqueStep(dec.CommittedSteps, "overlay_publish")
		if saveErr := saveIfStore(receipts, dec); saveErr != nil {
			return dec.ToDatabaseSettlement(), report, fmt.Errorf("save published settlement receipt: %w", saveErr)
		}
		if hookErr := s.runStepHook(ctx, "outbox_delete"); hookErr != nil {
			return dec.ToDatabaseSettlement(), report, hookErr
		}
		if delErr := shell.DeleteOverlayOutbox(pubCtx, shell.Invocation{
			Args:        []string{outboxRootOperand},
			Broker:      s.access.Broker,
			Budget:      s.access.Budget,
			OperationID: execID + ":outbox-del",
		}, outboxEntry.ID); delErr != nil {
			return dec.ToDatabaseSettlement(), report, fmt.Errorf("delete settled overlay outbox %q: %w", outboxEntry.ID, delErr)
		}
		dec.OutboxCleanupPending = false
		if saveErr := saveIfStore(receipts, dec); saveErr != nil {
			return dec.ToDatabaseSettlement(), report, fmt.Errorf("clear outbox cleanup flag: %w", saveErr)
		}
		return dec.ToDatabaseSettlement(), report, nil
	}

	if dec.endFileChanges(pubErr) {
		if saveErr := saveIfStore(receipts, dec); saveErr != nil {
			return dec.ToDatabaseSettlement(), report, errors.Join(pubErr, saveErr)
		}
		if hookErr := s.runStepHook(ctx, "outbox_delete"); hookErr != nil {
			return dec.ToDatabaseSettlement(), report, errors.Join(pubErr, hookErr)
		}
		delErr := shell.DeleteOverlayOutbox(pubCtx, shell.Invocation{
			Args:        []string{outboxRootOperand},
			Broker:      s.access.Broker,
			Budget:      s.access.Budget,
			OperationID: execID + ":outbox-del",
		}, outboxEntry.ID)
		if delErr != nil {
			return dec.ToDatabaseSettlement(), report, errors.Join(pubErr, delErr)
		}
		dec.OutboxCleanupPending = false
		saveErr := saveIfStore(receipts, dec)
		return dec.ToDatabaseSettlement(), report, errors.Join(pubErr, saveErr)
	}

	dec.Decision = DatabaseOverlayPending
	dec.OverlayPending = true
	saveErr := saveIfStore(receipts, dec)
	return dec.ToDatabaseSettlement(), report, errors.Join(pubErr, saveErr)
}

// FileChangeRefusedReason names a settlement that ended because a change to a
// project file was refused.
const FileChangeRefusedReason = "file_change_refused"

// endFileChanges ends the file half of a settlement when err is an answer about
// its next change, and reports whether it did. The program has that answer, so
// a later call must not make the change or ask again. Any other failure leaves
// the changes pending for a later call to finish.
func (d *SettlementDecision) endFileChanges(err error) bool {
	var conflict *pythondocuments.RevisionConflictError
	var refused *toolrejection.ChangeRefused
	switch {
	case errors.As(err, &conflict):
		d.Decision, d.Reason = DatabasePartialSettlement, "file_conflict"
	case errors.As(err, &refused):
		d.Decision, d.Reason = DatabasePartialSettlement, FileChangeRefusedReason
		if len(d.RootOutcomes) == 0 && len(d.AppliedMutations) == 0 {
			d.Decision = DatabaseRefused
		}
	default:
		return false
	}
	d.OverlayPending = false
	d.OverlayMutations = nil
	d.OutboxCleanupPending = d.OutboxID != ""
	d.RestoreAvailable = restoreOffered(d.RootOutcomes)
	return true
}

// restoreOffered reports whether a person can put back a database this
// program changed. Only a change that removed or replaced saved rows keeps
// the earlier rows to restore.
func restoreOffered(outcomes []DatabaseRootOutcome) bool {
	return slices.ContainsFunc(outcomes, func(ro DatabaseRootOutcome) bool {
		return ro.Outcome == DatabasePublished && ro.RestoreAvailable
	})
}

func classifyRootFailure(rootName, opID string, summary shell.StagedChangeSummary, err error) DatabaseRootOutcome {
	ro := DatabaseRootOutcome{
		Root:            rootName,
		Outcome:         DatabaseRefused,
		OperationID:     opID,
		PriorGeneration: summary.BaseGeneration,
		Objects:         summary.AllObjects(),
		Destructive:     summary.Destructive,
		Digest:          summary.Digest,
		Reason:          string(shell.Kind(err)),
		Review:          copyReviewRecord(summary.Review),
	}
	var shapeErr *shell.UnsupportedShapeError
	if errors.As(err, &shapeErr) {
		ro.Code = policycode.CommandDatabaseShapeUnsupported
		ro.Reason = string(shapeErr.Reason)
		ro.Objects = []string{shapeErr.Object}
		return ro
	}
	var conflictErr *shell.ConflictError
	if errors.As(err, &conflictErr) {
		ro.Code = policycode.CommandDatabaseStopped
		ro.Reason = conflictErr.Reason
		if len(conflictErr.Objects) > 0 {
			ro.Objects = slices.Clone(conflictErr.Objects)
		}
		return ro
	}
	ro.Code = policycode.CommandDatabaseStopped
	return ro
}

func (s *workspaceSession) runStepHook(ctx context.Context, step string) error {
	if s.access.StepHook == nil {
		return nil
	}
	return s.access.StepHook(ctx, step)
}

func (s *workspaceSession) recordRefusal(
	ctx context.Context,
	overlay *pythondocuments.OverlayAdapter,
	kind CommitKind,
	err error,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	var report *pythonruntime.SettlementReport
	if overlay != nil {
		report, _ = overlay.Settle(context.WithoutCancel(ctx), false)
	}
	dec := SettlementDecision{
		ExecutionID:         s.access.OperationID,
		Scope:               s.access.SettlementScope,
		Kind:                kind,
		Decision:            DatabaseRefused,
		Reason:              "interrupted",
		DiscardedStatements: s.discardedWrites,
		FileReport:          report,
	}
	saveErr := saveIfStore(s.access.SettlementStore, dec)
	return dec.ToDatabaseSettlement(), report, errors.Join(err, saveErr)
}

func (s *workspaceSession) discardAll(
	ctx context.Context,
	overlay *pythondocuments.OverlayAdapter,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	var changed int
	for _, name := range s.access.Order {
		operand := s.access.Roots[name]
		st, ok := s.stages[operand]
		if !ok || st == nil {
			continue
		}
		changes, err := st.Changes()
		if err != nil || !changes.Empty() {
			changed++
		}
	}
	var report *pythonruntime.SettlementReport
	if overlay != nil {
		report, _ = overlay.Settle(context.WithoutCancel(ctx), false)
	}
	if changed == 0 && s.discardedWrites == 0 {
		return nil, report, nil
	}
	return &DatabaseSettlement{
		Outcome:             DatabaseDiscarded,
		ExecutionID:         s.access.OperationID,
		Roots:               changed,
		DiscardedStatements: s.discardedWrites,
	}, report, nil
}

func (s *workspaceSession) discardAllWithError(
	ctx context.Context,
	overlay *pythondocuments.OverlayAdapter,
	err error,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	ds, report, _ := s.discardAll(ctx, overlay)
	if ds == nil {
		ds = &DatabaseSettlement{
			Outcome:             DatabaseDiscarded,
			ExecutionID:         s.access.OperationID,
			DiscardedStatements: s.discardedWrites,
		}
	}
	return ds, report, err
}

func (s *workspaceSession) closeAllStages() {
	for operand, st := range s.stages {
		if st != nil {
			_ = st.Close()
		}
		delete(s.stages, operand)
	}
	if s.access.Close != nil {
		s.access.Close()
	}
}

// fileOnlySettlement wraps OverlayAdapter when a Portable Python invocation has
// no database bindings but uses a durable SettlementReceiptStore for crash-safe
// file-only settlement.
type fileOnlySettlement struct {
	*pythondocuments.OverlayAdapter
	execID   string
	scope    SettlementScope
	receipts *SettlementReceiptStore
	stepHook func(context.Context, string) error
	decision *SettlementDecision
}

func (f *fileOnlySettlement) Settle(ctx context.Context, clean bool) (*pythonruntime.SettlementReport, error) {
	if !clean {
		return f.OverlayAdapter.Settle(context.WithoutCancel(ctx), false)
	}
	if f.stepHook != nil {
		if err := f.stepHook(ctx, "revalidate"); err != nil {
			report, _ := f.OverlayAdapter.Settle(context.WithoutCancel(ctx), false)
			dec := SettlementDecision{ExecutionID: f.execID, Scope: f.scope, Kind: CommitKindFileOnly, Decision: DatabaseRefused, Reason: "interrupted", FileReport: report}
			saveErr := saveIfStore(f.receipts, dec)
			f.decision = &dec
			return report, errors.Join(err, saveErr)
		}
	}
	mutations := f.SnapshotMutations()
	if len(mutations) == 0 {
		f.ClearOverlay()
		return &pythonruntime.SettlementReport{CleanCompletion: true}, nil
	}
	if f.stepHook != nil {
		if err := f.stepHook(ctx, "preflight"); err != nil {
			report, _ := f.OverlayAdapter.Settle(context.WithoutCancel(ctx), false)
			dec := SettlementDecision{ExecutionID: f.execID, Scope: f.scope, Kind: CommitKindFileOnly, Decision: DatabaseRefused, Reason: "interrupted", FileReport: report}
			saveErr := saveIfStore(f.receipts, dec)
			f.decision = &dec
			return report, errors.Join(err, saveErr)
		}
	}
	if err := f.Preflight(ctx); err != nil {
		report := &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}
		var conflictErr *pythondocuments.RevisionConflictError
		if errors.As(err, &conflictErr) {
			report.Conflicts = append(report.Conflicts, conflictErr.Conflict)
			f.RecordPreflightConflict(conflictErr.Conflict)
		}
		f.ClearOverlay()
		dec := SettlementDecision{ExecutionID: f.execID, Scope: f.scope, Kind: CommitKindFileOnly, Decision: DatabaseRefused, Reason: "file_conflict", FileReport: report}
		saveErr := saveIfStore(f.receipts, dec)
		f.decision = &dec
		return report, errors.Join(err, saveErr)
	}
	pending := SettlementDecision{
		ExecutionID:      f.execID,
		Scope:            f.scope,
		Kind:             CommitKindFileOnly,
		Decision:         DatabaseOverlayPending,
		OverlayPending:   true,
		OverlayMutations: mutations,
		CommittedSteps:   []string{"outbox_written"},
	}
	if err := saveIfStore(f.receipts, pending); err != nil {
		f.ClearOverlay()
		return &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}, err
	}
	if f.stepHook != nil {
		if err := f.stepHook(ctx, "overlay_publish"); err != nil {
			f.ClearOverlay()
			f.decision = &pending
			return &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}, err
		}
	}
	report, pubErr := publishOverlayMutationsStepwise(ctx, f.receipts, &pending, f.Store(), f.OverlayAdapter, mutations, f.stepHook)
	f.ClearOverlay()
	pending.FileReport = report
	if pubErr == nil {
		pending.Decision = DatabasePublished
		pending.OverlayPending = false
		pending.OverlayMutations = nil
		pending.CommittedSteps = appendUniqueStep(pending.CommittedSteps, "overlay_publish")
		if saveErr := saveIfStore(f.receipts, pending); saveErr != nil {
			f.decision = &pending
			return report, fmt.Errorf("save file-only published receipt: %w", saveErr)
		}
		f.decision = &pending
		return report, nil
	}
	pending.endFileChanges(pubErr)
	saveErr := saveIfStore(f.receipts, pending)
	f.decision = &pending
	return report, errors.Join(pubErr, saveErr)
}

// withRecords adds what became of the program's record commits. failed is why
// the changes that waited for its end did not all take effect.
func (d *DatabaseSettlement) withRecords(execution string, saved int, failed error) *DatabaseSettlement {
	if saved == 0 && failed == nil {
		return d
	}
	if d == nil {
		d = &DatabaseSettlement{Outcome: DatabasePublished, ExecutionID: execution}
		if failed != nil {
			d.Outcome = DatabaseRefused
		}
	}
	d.RecordCommits = saved
	if failed == nil {
		return d
	}
	if d.Reason == "" {
		d.Reason = string(shell.Kind(failed))
	}
	switch {
	case shell.Kind(failed) == shell.Uncertain:
		d.Outcome = DatabaseInterrupted
	case d.Outcome == DatabasePublished, d.Outcome == DatabaseOverlayPending, saved > 0 && d.Outcome == DatabaseRefused:
		d.Outcome = DatabasePartialSettlement
	}
	return d
}

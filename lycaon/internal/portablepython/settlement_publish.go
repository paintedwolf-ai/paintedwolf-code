package portablepython

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// settleAll executes the 6-step settlement contract across staged databases
// and the file overlay:
//  1. Revalidate authority, mode, and root visibility.
//  2. Compute the change set from each staged namespace against its base.
//  3. Preflight authority, quotas, generation, file-overlay conflicts, and supported shapes.
//  4. Approve where the mode requires it.
//  5. Import each changed root through shell.PublishStaged with one receipt and durable outbox.
//  6. Publish the file overlay from that outbox entry.
func (s *workspaceSession) settleAll(
	ctx context.Context,
	clean bool,
	overlay *pythondocuments.OverlayAdapter,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	execID := s.access.OperationID
	receipts := s.access.SettlementStore

	// Always close and discard staged images before returning.
	defer s.closeAllStages()

	// If a durable receipt already exists for this execution, read it instead
	// of running settlement again.
	if receipts != nil && execID != "" {
		if prior, ok, err := receipts.Load(execID); err == nil && ok {
			if prior.OverlayPending && overlay != nil && overlay.Store() != nil {
				operand := s.access.Roots[prior.OutboxRoot]
				updated, retryErr := RetryPendingOverlay(ctx, receipts, execID, overlay.Store(), s.access.Broker, operand, s.access.Budget)
				if updated != nil {
					prior = updated
				}
				overlay.ClearOverlay()
				return prior.ToDatabaseSettlement(), prior.FileReport, retryErr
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
	if err := s.access.Validate(ctx); err != nil {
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
		return nil, report, nil
	}

	kind := classifyCommitKind(len(changedRoots), len(mutations))

	// Step 3: Preflight file-overlay conflicts before publishing anything.
	if err := s.runStepHook(ctx, "preflight"); err != nil {
		return s.recordRefusal(ctx, overlay, kind, err)
	}
	if overlay != nil && len(mutations) > 0 {
		if err := overlay.Preflight(ctx); err != nil {
			report := &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}
			var conflictErr *pythondocuments.RevisionConflictError
			if errors.As(err, &conflictErr) {
				report.Conflicts = append(report.Conflicts, conflictErr.Conflict)
			}
			overlay.ClearOverlay()
			dec := SettlementDecision{
				ExecutionID: execID,
				Kind:        kind,
				Decision:    DatabaseRefused,
				Reason:      "file_conflict",
				FileReport:  report,
			}
			_ = receipts.Save(dec)
			return dec.ToDatabaseSettlement(), report, err
		}
	}

	// File-only path: no database root change, but still one durable receipt
	// and outbox so a crash at any step recovers cleanly.
	if len(changedRoots) == 0 {
		return s.settleFileOnly(ctx, execID, overlay, mutations)
	}

	// Steps 3-5 for each changed database root.
	return s.settleDatabaseAndOverlay(ctx, execID, kind, changedRoots, overlay, mutations)
}

type stagedRootEntry struct {
	name    string
	operand string
	stage   shell.Staging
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
	pending := SettlementDecision{
		ExecutionID:      execID,
		Kind:             CommitKindFileOnly,
		Decision:         DatabaseOverlayPending,
		OverlayPending:   true,
		OverlayMutations: mutations,
		CommittedSteps:   []string{"outbox_written"},
	}
	if err := receipts.Save(pending); err != nil {
		return s.discardAllWithError(ctx, overlay, err)
	}
	if err := s.runStepHook(ctx, "overlay_publish"); err != nil {
		// Crash or failure before overlay publish: durable pending outbox remains.
		overlay.ClearOverlay()
		report := &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}
		return pending.ToDatabaseSettlement(), report, err
	}
	report, pubErr := pythondocuments.PublishMutations(context.WithoutCancel(ctx), overlay.Store(), mutations)
	overlay.ClearOverlay()
	pending.FileReport = report
	if pubErr == nil {
		pending.Decision = DatabasePublished
		pending.OverlayPending = false
		pending.OverlayMutations = nil
		pending.CommittedSteps = appendUniqueStep(pending.CommittedSteps, "overlay_publish")
		_ = receipts.Save(pending)
		return nil, report, nil
	}
	var conflictErr *pythondocuments.RevisionConflictError
	if errors.As(pubErr, &conflictErr) {
		pending.Decision = DatabasePartialSettlement
		pending.OverlayPending = false
		pending.OverlayMutations = nil
		pending.Reason = "file_conflict"
		_ = receipts.Save(pending)
		return pending.ToDatabaseSettlement(), report, pubErr
	}
	// Transient error: keep OverlayPending=true for retry.
	_ = receipts.Save(pending)
	return pending.ToDatabaseSettlement(), report, pubErr
}

func (s *workspaceSession) settleDatabaseAndOverlay(
	ctx context.Context,
	execID string,
	kind CommitKind,
	roots []stagedRootEntry,
	overlay *pythondocuments.OverlayAdapter,
	mutations []pythondocuments.StagedFileMutation,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	var outboxEntry *shell.OverlayOutboxEntry
	var outboxRootName, outboxRootOperand string
	if len(mutations) > 0 {
		outboxRootName = roots[len(roots)-1].name
		outboxRootOperand = roots[len(roots)-1].operand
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
	}

	outcomes, committedSteps, failOutcome, firstErr := s.commitDatabaseRoots(ctx, execID, roots, outboxEntry)
	if firstErr != nil {
		return s.handleRootCommitFailure(ctx, execID, kind, overlay, outcomes, committedSteps, failOutcome, firstErr)
	}

	// Step 5 committed cleanly! From here on, cancellation must report the commit.
	if len(mutations) == 0 {
		dec := SettlementDecision{
			ExecutionID:    execID,
			Kind:           kind,
			Decision:       DatabasePublished,
			RootOutcomes:   outcomes,
			CommittedSteps: committedSteps,
		}
		_ = s.access.SettlementStore.Save(dec)
		return dec.ToDatabaseSettlement(), &pythonruntime.SettlementReport{CleanCompletion: true}, nil
	}

	return s.publishOverlayFromOutbox(ctx, execID, kind, outcomes, committedSteps, outboxRootName, outboxRootOperand, outboxEntry, overlay, mutations)
}

func (s *workspaceSession) commitDatabaseRoots(
	ctx context.Context,
	execID string,
	roots []stagedRootEntry,
	outboxEntry *shell.OverlayOutboxEntry,
) ([]DatabaseRootOutcome, []string, DatabaseRootOutcome, error) {
	var outcomes []DatabaseRootOutcome
	var committedSteps []string
	for i, r := range roots {
		opID := execID
		if len(roots) > 1 {
			opID = execID + ":" + r.name
		}
		admitFn := func(ctx context.Context, w shell.Write) error {
			if s.access.AdmitWrite != nil {
				return s.access.AdmitWrite(ctx, r.name, w)
			}
			return nil
		}
		req := shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args:        []string{r.operand},
				Broker:      s.access.Broker,
				Budget:      s.access.Budget,
				OperationID: opID,
				AdmitWrite:  admitFn,
			},
			Stage:      r.stage,
			BeforeStep: s.access.StepHook,
		}
		if i == len(roots)-1 && outboxEntry != nil {
			req.OverlayOutbox = outboxEntry
		}
		res, summary, err := shell.PublishStaged(ctx, req)
		if err != nil {
			ro := classifyRootFailure(r.name, opID, summary, err)
			outcomes = append(outcomes, ro)
			return outcomes, committedSteps, ro, err
		}
		var gen int64
		if len(res.Commits) > 0 {
			gen = res.Commits[len(res.Commits)-1].Generation
		}
		committedSteps = appendUniqueStep(committedSteps, "db_commit:"+r.name)
		outcomes = append(outcomes, DatabaseRootOutcome{
			Root:              r.name,
			Outcome:           DatabasePublished,
			OperationID:       opID,
			Generation:        gen,
			PriorGeneration:   summary.BaseGeneration,
			Objects:           summary.AllObjects(),
			Destructive:       summary.Destructive,
			Digest:            summary.Digest,
			RestoreAvailable:  summary.Destructive,
			RestoreGeneration: gen,
		})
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
	restoreAvail := false
	if len(committedSteps) > 0 {
		decision = DatabasePartialSettlement
		restoreAvail = true
		for i := range outcomes {
			if outcomes[i].Outcome == DatabasePublished {
				outcomes[i].RestoreAvailable = true
				outcomes[i].RestoreGeneration = outcomes[i].Generation
			}
		}
	}
	var report *pythonruntime.SettlementReport
	if overlay != nil {
		report, _ = overlay.Settle(context.WithoutCancel(ctx), false)
	}
	dec := SettlementDecision{
		ExecutionID:      execID,
		Kind:             kind,
		Decision:         decision,
		Code:             failOutcome.Code,
		Reason:           failOutcome.Reason,
		Objects:          failOutcome.Objects,
		RootOutcomes:     outcomes,
		RestoreAvailable: restoreAvail,
		FileReport:       report,
		CommittedSteps:   committedSteps,
	}
	_ = s.access.SettlementStore.Save(dec)
	return dec.ToDatabaseSettlement(), report, firstErr
}

func (s *workspaceSession) publishOverlayFromOutbox(
	ctx context.Context,
	execID string,
	kind CommitKind,
	outcomes []DatabaseRootOutcome,
	committedSteps []string,
	outboxRootName, outboxRootOperand string,
	outboxEntry *shell.OverlayOutboxEntry,
	overlay *pythondocuments.OverlayAdapter,
	mutations []pythondocuments.StagedFileMutation,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	receipts := s.access.SettlementStore
	dec := SettlementDecision{
		ExecutionID:    execID,
		Kind:           kind,
		Decision:       DatabaseOverlayPending,
		RootOutcomes:   outcomes,
		OverlayPending: true,
		OutboxRoot:     outboxRootName,
		OutboxID:       outboxEntry.ID,
		CommittedSteps: committedSteps,
	}
	_ = receipts.Save(dec)

	if err := s.runStepHook(ctx, "overlay_publish"); err != nil {
		if overlay != nil {
			overlay.ClearOverlay()
		}
		report := &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}
		return dec.ToDatabaseSettlement(), report, err
	}

	pubCtx := context.WithoutCancel(ctx)
	report, pubErr := pythondocuments.PublishMutations(pubCtx, overlay.Store(), mutations)
	overlay.ClearOverlay()
	dec.FileReport = report
	if pubErr == nil {
		_ = shell.DeleteOverlayOutbox(pubCtx, shell.Invocation{
			Args:        []string{outboxRootOperand},
			Broker:      s.access.Broker,
			Budget:      s.access.Budget,
			OperationID: execID + ":outbox-del",
		}, outboxEntry.ID)
		dec.Decision = DatabasePublished
		dec.OverlayPending = false
		dec.CommittedSteps = appendUniqueStep(dec.CommittedSteps, "overlay_publish")
		_ = receipts.Save(dec)
		return dec.ToDatabaseSettlement(), report, nil
	}

	var conflictErr *pythondocuments.RevisionConflictError
	if errors.As(pubErr, &conflictErr) {
		_ = shell.DeleteOverlayOutbox(pubCtx, shell.Invocation{
			Args:        []string{outboxRootOperand},
			Broker:      s.access.Broker,
			Budget:      s.access.Budget,
			OperationID: execID + ":outbox-del",
		}, outboxEntry.ID)
		dec.Decision = DatabasePartialSettlement
		dec.OverlayPending = false
		dec.Reason = "file_conflict"
		dec.RestoreAvailable = true
		for i := range dec.RootOutcomes {
			if dec.RootOutcomes[i].Outcome == DatabasePublished {
				dec.RootOutcomes[i].RestoreAvailable = true
				dec.RootOutcomes[i].RestoreGeneration = dec.RootOutcomes[i].Generation
			}
		}
		_ = receipts.Save(dec)
		return dec.ToDatabaseSettlement(), report, pubErr
	}

	dec.Decision = DatabaseOverlayPending
	dec.OverlayPending = true
	_ = receipts.Save(dec)
	return dec.ToDatabaseSettlement(), report, pubErr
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
	}
	var shapeErr *shell.UnsupportedShapeError
	if errors.As(err, &shapeErr) {
		ro.Code = shapeErr.Code
		ro.Reason = string(shapeErr.Reason)
		ro.Objects = []string{shapeErr.Object}
		return ro
	}
	var conflictErr *shell.ConflictError
	if errors.As(err, &conflictErr) {
		ro.Code = "COMMAND_DATABASE_STOPPED"
		ro.Reason = conflictErr.Reason
		if len(conflictErr.Objects) > 0 {
			ro.Objects = slices.Clone(conflictErr.Objects)
		}
		return ro
	}
	ro.Code = "COMMAND_DATABASE_STOPPED"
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
		ExecutionID: s.access.OperationID,
		Kind:        kind,
		Decision:    DatabaseRefused,
		Reason:      "interrupted",
		FileReport:  report,
	}
	_ = s.access.SettlementStore.Save(dec)
	return dec.ToDatabaseSettlement(), report, err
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
	if changed == 0 {
		return nil, report, nil
	}
	return &DatabaseSettlement{Outcome: DatabaseDiscarded, ExecutionID: s.access.OperationID, Roots: changed}, report, nil
}

func (s *workspaceSession) discardAllWithError(
	ctx context.Context,
	overlay *pythondocuments.OverlayAdapter,
	err error,
) (*DatabaseSettlement, *pythonruntime.SettlementReport, error) {
	ds, report, _ := s.discardAll(ctx, overlay)
	if ds == nil {
		ds = &DatabaseSettlement{Outcome: DatabaseDiscarded, ExecutionID: s.access.OperationID}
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
}

// fileOnlySettlement wraps OverlayAdapter when a Portable Python invocation has
// no database bindings but uses a durable SettlementReceiptStore for crash-safe
// file-only settlement.
type fileOnlySettlement struct {
	*pythondocuments.OverlayAdapter
	execID   string
	receipts *SettlementReceiptStore
	stepHook func(context.Context, string) error
	decision *SettlementDecision
}

func (f *fileOnlySettlement) Settle(ctx context.Context, clean bool) (*pythonruntime.SettlementReport, error) {
	if !clean {
		report, err := f.OverlayAdapter.Settle(context.WithoutCancel(ctx), false)
		return report, err
	}
	if f.stepHook != nil {
		if err := f.stepHook(ctx, "revalidate"); err != nil {
			report, _ := f.OverlayAdapter.Settle(context.WithoutCancel(ctx), false)
			dec := SettlementDecision{ExecutionID: f.execID, Kind: CommitKindFileOnly, Decision: DatabaseRefused, Reason: "interrupted", FileReport: report}
			_ = f.receipts.Save(dec)
			f.decision = &dec
			return report, err
		}
	}
	mutations := f.OverlayAdapter.SnapshotMutations()
	if len(mutations) == 0 {
		f.OverlayAdapter.ClearOverlay()
		return &pythonruntime.SettlementReport{CleanCompletion: true}, nil
	}
	if f.stepHook != nil {
		if err := f.stepHook(ctx, "preflight"); err != nil {
			report, _ := f.OverlayAdapter.Settle(context.WithoutCancel(ctx), false)
			dec := SettlementDecision{ExecutionID: f.execID, Kind: CommitKindFileOnly, Decision: DatabaseRefused, Reason: "interrupted", FileReport: report}
			_ = f.receipts.Save(dec)
			f.decision = &dec
			return report, err
		}
	}
	if err := f.OverlayAdapter.Preflight(ctx); err != nil {
		report := &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}
		var conflictErr *pythondocuments.RevisionConflictError
		if errors.As(err, &conflictErr) {
			report.Conflicts = append(report.Conflicts, conflictErr.Conflict)
		}
		f.OverlayAdapter.ClearOverlay()
		dec := SettlementDecision{ExecutionID: f.execID, Kind: CommitKindFileOnly, Decision: DatabaseRefused, Reason: "file_conflict", FileReport: report}
		_ = f.receipts.Save(dec)
		f.decision = &dec
		return report, err
	}
	pending := SettlementDecision{
		ExecutionID:      f.execID,
		Kind:             CommitKindFileOnly,
		Decision:         DatabaseOverlayPending,
		OverlayPending:   true,
		OverlayMutations: mutations,
		CommittedSteps:   []string{"outbox_written"},
	}
	if err := f.receipts.Save(pending); err != nil {
		f.OverlayAdapter.ClearOverlay()
		return &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}, err
	}
	if f.stepHook != nil {
		if err := f.stepHook(ctx, "overlay_publish"); err != nil {
			f.OverlayAdapter.ClearOverlay()
			f.decision = &pending
			return &pythonruntime.SettlementReport{CleanCompletion: false, PartialFailure: err, PartialFailureError: err.Error()}, err
		}
	}
	report, pubErr := pythondocuments.PublishMutations(context.WithoutCancel(ctx), f.OverlayAdapter.Store(), mutations)
	f.OverlayAdapter.ClearOverlay()
	pending.FileReport = report
	if pubErr == nil {
		pending.Decision = DatabasePublished
		pending.OverlayPending = false
		pending.OverlayMutations = nil
		pending.CommittedSteps = appendUniqueStep(pending.CommittedSteps, "overlay_publish")
		_ = f.receipts.Save(pending)
		f.decision = &pending
		return report, nil
	}
	var conflictErr *pythondocuments.RevisionConflictError
	if errors.As(pubErr, &conflictErr) {
		pending.Decision = DatabasePartialSettlement
		pending.OverlayPending = false
		pending.OverlayMutations = nil
		pending.Reason = "file_conflict"
		_ = f.receipts.Save(pending)
		f.decision = &pending
		return report, pubErr
	}
	_ = f.receipts.Save(pending)
	f.decision = &pending
	return report, pubErr
}

package portablepython

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// endedFileChangesError carries the conflict or refusal that ended a
// settlement, once that end is saved.
type endedFileChangesError struct {
	cause error
}

func (e *endedFileChangesError) Error() string { return e.cause.Error() }
func (e *endedFileChangesError) Unwrap() error { return e.cause }

// settlementPersistenceError reports that a result could not be saved. It never
// wraps a RevisionConflictError: callers treat that as a settled answer and
// would drop work that is still pending.
type settlementPersistenceError struct {
	op     string
	err    error
	during error
}

func (e *settlementPersistenceError) Error() string {
	if e.during != nil {
		return fmt.Sprintf("%s: %v (after: %v)", e.op, e.err, e.during)
	}
	return fmt.Sprintf("%s: %v", e.op, e.err)
}
func (e *settlementPersistenceError) Unwrap() error { return e.err }

func fileChangesEnded(prior *SettlementDecision, err error) bool {
	var ended *endedFileChangesError
	return prior != nil && !prior.unfinished() && errors.As(err, &ended)
}

func hookStepKey(m pythondocuments.StagedFileMutation) string {
	return fmt.Sprintf("%s/%s/%s", m.Target.Namespace, m.Target.RootID, m.Target.RelPath)
}

func appendUniqueStep(steps []string, step string) []string {
	if slices.Contains(steps, step) {
		return steps
	}
	return append(steps, step)
}

// FinishFileChanges makes the file changes a settlement left pending. Changes
// already made are not made again.
func FinishFileChanges(
	ctx context.Context,
	settlements *SettlementStore,
	executionID string,
	documents pythondocuments.DocumentStore,
	overlay *pythondocuments.OverlayAdapter,
) (*SettlementDecision, error) {
	dec, ok, err := settlements.Load(ctx, executionID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("settlement %q not found", executionID)
	}
	if dec.Decision != DatabaseOverlayPending {
		return dec, nil
	}
	steps, err := settlements.steps(ctx, executionID)
	if err != nil {
		return dec, err
	}
	files := fileSettlement{documents: documents, overlay: overlay, settlements: settlements}
	end, _, err := files.finish(ctx, dec, steps)
	if err != nil && !end.unfinished() {
		return end, &endedFileChangesError{cause: err}
	}
	return end, err
}

// reconcileInterruptedSettlement reconciles a DatabaseCommitting intent receipt
// against the commits its databases hold after a crash.
func reconcileInterruptedSettlement(
	ctx context.Context,
	settlements *SettlementStore,
	dec *SettlementDecision,
	access *Databases,
	overlayStore pythondocuments.DocumentStore,
	overlay *pythondocuments.OverlayAdapter,
) (*SettlementDecision, error) {
	if dec.Decision != DatabaseCommitting {
		return dec, nil
	}
	if access == nil || access.Broker == nil {
		return dec, errors.New("cannot reconcile interrupted database settlement without database broker")
	}
	if access.Validate != nil {
		var planned []string
		for _, root := range dec.PlannedRoots {
			planned = append(planned, root.Root)
		}
		if err := access.Validate(ctx, planned...); err != nil {
			return dec, fmt.Errorf("reconcile authority revoked: %w", err)
		}
	}

	outcomes := make([]DatabaseRootOutcome, 0, len(dec.PlannedRoots))
	committedCount := 0
	for _, pr := range dec.PlannedRoots {
		operand := access.Roots[pr.Root]
		if operand == "" {
			return dec, fmt.Errorf("cannot reconcile root %q: operand unavailable", pr.Root)
		}
		gen, found, err := shell.ReadCommitReceipt(ctx, shell.Invocation{
			Args:        []string{operand},
			Broker:      access.Broker,
			Budget:      access.Budget,
			Origin:      access.Origin,
			OperationID: pr.OperationID + ":reconcile",
		}, pr.OperationID)
		if err != nil {
			return dec, fmt.Errorf("reconcile root %q commit receipt: %w", pr.Root, err)
		}
		if found {
			committedCount++
			outcomes = append(outcomes, DatabaseRootOutcome{
				Root:              pr.Root,
				Outcome:           DatabasePublished,
				OperationID:       pr.OperationID,
				Generation:        gen,
				PriorGeneration:   pr.PriorGeneration,
				Objects:           pr.Objects,
				Destructive:       pr.Destructive,
				Digest:            pr.Digest,
				RestoreAvailable:  pr.Destructive,
				RestoreGeneration: gen,
			})
			dec.CommittedSteps = appendUniqueStep(dec.CommittedSteps, "db_commit:"+pr.Root)
		} else {
			outcomes = append(outcomes, DatabaseRootOutcome{
				Root:            pr.Root,
				Outcome:         DatabaseInterrupted,
				OperationID:     pr.OperationID,
				PriorGeneration: pr.PriorGeneration,
				Objects:         pr.Objects,
				Destructive:     pr.Destructive,
				Digest:          pr.Digest,
				Reason:          "interrupted",
			})
		}
	}
	dec.RootOutcomes = outcomes

	switch {
	case committedCount == 0:
		dec.Decision = DatabaseRefused
		dec.Reason = "interrupted"
		if err := settlements.Save(ctx, *dec); err != nil {
			return dec, fmt.Errorf("save reconciled interrupted refusal: %w", err)
		}
		return dec, nil
	case committedCount < len(dec.PlannedRoots):
		dec.Decision = DatabasePartialSettlement
		dec.Reason = "interrupted_between_roots"
		dec.RestoreAvailable = restoreOffered(dec.RootOutcomes)
		if err := settlements.Save(ctx, *dec); err != nil {
			return dec, fmt.Errorf("save reconciled partial settlement: %w", err)
		}
		return dec, nil
	}

	// Every planned database committed.
	if dec.Kind == CommitKindMixed {
		dec.Decision = DatabaseOverlayPending
		if err := settlements.Save(ctx, *dec); err != nil {
			return dec, fmt.Errorf("save reconciled overlay-pending settlement: %w", err)
		}
		return FinishFileChanges(ctx, settlements, dec.ExecutionID, overlayStore, overlay)
	}
	dec.Decision = DatabasePublished
	if err := settlements.Save(ctx, *dec); err != nil {
		return dec, fmt.Errorf("save reconciled published receipt: %w", err)
	}
	return dec, nil
}

func buildSettlementScope(req ToolRequest, rootSpecs []pythondocuments.RootSpec, dbRoots []string) SettlementScope {
	targets := make([]string, 0, len(rootSpecs)+len(dbRoots))
	for _, r := range rootSpecs {
		if r.ID != "" && !r.ReadOnly {
			targets = append(targets, "file:"+r.ID)
		}
	}
	for _, name := range dbRoots {
		if name != "" {
			targets = append(targets, "db:"+name)
		}
	}
	return SettlementScope{
		ProjectID: req.Settlement.ProjectID,
		SessionID: req.SessionID,
		Targets:   targets,
	}.Normalized()
}

// replayOrReconcileSettlement finishes or reports the settlement recorded for
// execID, and returns nil when there is none. On an error the program must not
// run again.
func replayOrReconcileSettlement(
	ctx context.Context,
	req ToolRequest,
	execID string,
	settlements *SettlementStore,
	store pythondocuments.DocumentStore,
	overlay *pythondocuments.OverlayAdapter,
	rootSpecs []pythondocuments.RootSpec,
) (*ToolResponse, error) {
	if settlements == nil || execID == "" {
		return nil, nil
	}
	prior, ok, err := settlements.Load(ctx, execID)
	if err != nil {
		return nil, fmt.Errorf("load settlement %q: %w", execID, err)
	}
	if !ok {
		return nil, nil
	}

	var access *Databases
	var dbRoots []string
	if req.Databases.Open != nil {
		a, accErr := req.Databases.Open(ctx, execID)
		if accErr != nil {
			if prior.Kind != CommitKindFileOnly || prior.unfinished() {
				return nil, fmt.Errorf("load database authority for settlement replay %q: %w", execID, accErr)
			}
		} else {
			access = &a
			dbRoots = a.Order
			if a.Close != nil {
				defer a.Close()
			}
		}
	}

	callerScope := buildSettlementScope(req, rootSpecs, dbRoots)
	if err := prior.Scope.VerifyReplay(callerScope); err != nil {
		return nil, err
	}

	switch prior.Decision {
	case DatabaseCommitting:
		reconciled, recErr := reconcileInterruptedSettlement(ctx, settlements, prior, access, store, overlay)
		if reconciled != nil {
			prior = reconciled
		}
		if recErr != nil && !fileChangesEnded(prior, recErr) {
			return nil, recErr
		}
	case DatabaseOverlayPending:
		updated, retryErr := FinishFileChanges(ctx, settlements, execID, store, overlay)
		if updated != nil {
			prior = updated
		}
		if retryErr != nil && !fileChangesEnded(prior, retryErr) {
			return nil, retryErr
		}
	case DatabasePublished, DatabaseRefused, DatabasePartialSettlement, DatabaseInterrupted, DatabaseDiscarded:
	}

	clean := prior.Decision == DatabasePublished
	exitCode := 0
	if !clean {
		exitCode = 1
	}
	return &ToolResponse{
		ExecutionID:     execID,
		ExitCode:        exitCode,
		CleanCompletion: clean,
		Settlement:      prior.FileReport,
		Databases:       prior.ToDatabaseSettlement(),
	}, nil
}

func (s *Service) resolveSettlementStore(req ToolRequest) *SettlementStore {
	if req.Settlement.Store != nil {
		return req.Settlement.Store
	}
	s.receiptStoreMu.RLock()
	defer s.receiptStoreMu.RUnlock()
	return s.settlementStore
}

func (s *Service) acquireAndReplaySettlement(
	ctx context.Context,
	req ToolRequest,
	execID string,
	settlements *SettlementStore,
	store pythondocuments.DocumentStore,
	overlay *pythondocuments.OverlayAdapter,
	rootSpecs []pythondocuments.RootSpec,
) (func(), *ToolResponse, error) {
	releaseExec, err := settlements.Acquire(ctx, execID)
	if err != nil {
		return nil, nil, err
	}
	prior, replayErr := replayOrReconcileSettlement(ctx, req, execID, settlements, store, overlay, rootSpecs)
	if replayErr != nil {
		releaseExec()
		return nil, nil, replayErr
	}
	if prior == nil {
		s.recoverAbandoned(ctx, req, execID, settlements, store, rootSpecs)
	}
	return releaseExec, prior, nil
}

// recoverAbandoned finishes settlements an earlier program in this session
// left undone, before a new program reads what they were about to change. It
// claims only work no running program holds, under this caller's authority. A
// settlement it cannot finish stays recorded for the next one.
func (s *Service) recoverAbandoned(
	ctx context.Context,
	req ToolRequest,
	execID string,
	settlements *SettlementStore,
	store pythondocuments.DocumentStore,
	rootSpecs []pythondocuments.RootSpec,
) {
	pending, err := settlements.unfinished(ctx, req.SessionID)
	if err != nil {
		slog.WarnContext(ctx, "list unfinished Python settlements", "error", err)
	}
	for _, id := range pending {
		if id == execID || ctx.Err() != nil {
			continue
		}
		release, claimed := settlements.claim(id)
		if !claimed {
			continue
		}
		_, err := replayOrReconcileSettlement(ctx, req, id, settlements, store, nil, rootSpecs)
		release()
		if err != nil {
			slog.WarnContext(ctx, "recover unfinished Python settlement", "execution_id", id, "error", err)
		}
	}
}

func (s *Service) attachWorkspaceSettlement(
	execCtx context.Context,
	req ToolRequest,
	execID string,
	settlements *SettlementStore,
	rootSpecs []pythondocuments.RootSpec,
	overlay *pythondocuments.OverlayAdapter,
	stopLatch *pythonruntime.StopLatch,
	observer *pythonadmission.AdmissionObserver,
	inv *pythonruntime.Invocation,
) (*workspaceDevice, *fileOnlySettlement, error) {
	if req.Databases.Open != nil && s.WorkspaceAvailable() && workspaceImportFree(execCtx, *inv) {
		access, err := req.Databases.Open(execCtx, execID)
		if err != nil {
			return nil, nil, fmt.Errorf("load database authority: %w", err)
		}
		if len(access.Order) > 0 {
			if access.OperationID == "" {
				access.OperationID = execID
			}
			if access.SettlementStore == nil {
				access.SettlementStore = settlements
			}
			access.SettlementScope = buildSettlementScope(req, rootSpecs, access.Order)
			if access.StepHook == nil {
				access.StepHook = req.Settlement.StepHook
			}
			if access.Screen == nil {
				screener := s.executionScreener(execCtx, req)
				access.Screen = screener.ScreenText
			}
			session := newWorkspaceSession(execCtx, access, stopLatch, observer)
			if session == nil {
				return nil, nil, errors.New("initialize database workspace session: invalid or unauthorized database configuration")
			}
			ws := &workspaceDevice{session: session}
			inv.ExtraSysMounts[pythonruntime.WorkspaceMount] = ws
			inv.DatabaseNamespace = session.access.Namespace
			inv.Workspace = workspaceSettlement{inv.Workspace, ws}
			return ws, nil, nil
		}
	}
	fo := &fileOnlySettlement{OverlayAdapter: overlay, files: fileSettlement{
		documents: overlay.Store(), overlay: overlay, execID: execID, scope: buildSettlementScope(req, rootSpecs, nil),
		settlements: settlements, stepHook: req.Settlement.StepHook,
	}}
	inv.Workspace = fo
	return nil, fo, nil
}

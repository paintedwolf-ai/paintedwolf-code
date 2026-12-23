package portablepython

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// durableConflictError marks a terminal file conflict whose settlement decision
// (and any associated mixed outbox acknowledgement) was durably persisted.
type durableConflictError struct {
	conflict *pythondocuments.RevisionConflictError
}

func (e *durableConflictError) Error() string { return e.conflict.Error() }
func (e *durableConflictError) Unwrap() error { return e.conflict }

// settlementPersistenceError reports a receipt persistence or outbox cleanup
// failure during recovery; it intentionally never wraps RevisionConflictError
// so replay callers cannot suppress persistence failures or delete an
// unacknowledged outbox.
type settlementPersistenceError struct {
	op  string
	err error
}

func (e *settlementPersistenceError) Error() string { return fmt.Sprintf("%s: %v", e.op, e.err) }
func (e *settlementPersistenceError) Unwrap() error { return e.err }

func isDurableTerminalConflict(prior *SettlementDecision, err error) bool {
	var dc *durableConflictError
	return prior != nil &&
		prior.Decision == DatabasePartialSettlement &&
		!prior.OutboxCleanupPending &&
		errors.As(err, &dc)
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

// publishOverlayMutationsStepwise applies file mutations one by one, skipping
// mutations already recorded in dec.AppliedMutations and persisting receipt
// progress after each applied file so a restart after file 1 never
// misclassifies our own first write as an external conflict.
func publishOverlayMutationsStepwise(
	ctx context.Context,
	receipts *SettlementReceiptStore,
	dec *SettlementDecision,
	store pythondocuments.DocumentStore,
	overlay *pythondocuments.OverlayAdapter,
	mutations []pythondocuments.StagedFileMutation,
	stepHook func(context.Context, string) error,
) (*pythonruntime.SettlementReport, error) {
	if store == nil {
		return &pythonruntime.SettlementReport{CleanCompletion: false}, errors.New("overlay document store is nil")
	}
	if len(mutations) == 0 {
		return &pythonruntime.SettlementReport{CleanCompletion: false}, errors.New("overlay mutation list is empty")
	}
	if dec.AppliedMutations == nil {
		dec.AppliedMutations = map[string]string{}
	}
	expected := pythondocuments.ExpectRevisions(store, overlay, mutations, dec.FileRevisions)
	dec.FileRevisions = expected.Known
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	for _, m := range mutations {
		key := pythondocuments.OperationIdentity(dec.ExecutionID, m.Operation, m.Target, m.Source)
		stepKey := hookStepKey(m)
		if prevRev, already := dec.AppliedMutations[key]; already {
			report.Published = append(report.Published, pythonruntime.PublishedChange{
				Target:            m.Target,
				Operation:         m.Operation,
				PreviousTarget:    m.Source,
				BaseRevision:      m.BaseRevision.Identity(),
				CommittedRevision: prevRev,
			})
			continue
		}
		m.OperationID = key
		if stepHook != nil {
			if err := stepHook(ctx, "overlay_mutation:"+stepKey); err != nil {
				report.CleanCompletion = false
				report.PartialFailure = err
				report.PartialFailureError = err.Error()
				return report, err
			}
		}
		next, landed := expected.Begin(ctx, m)
		singleReport, committed, pubErr := pythondocuments.PublishStagedMutation(context.WithoutCancel(ctx), store, overlay, next)
		if singleReport != nil {
			report.Published = append(report.Published, singleReport.Published...)
			report.Conflicts = append(report.Conflicts, singleReport.Conflicts...)
		}
		if pubErr != nil {
			report.CleanCompletion = false
			report.PartialFailure = pubErr
			report.PartialFailureError = pubErr.Error()
			return report, pubErr
		}
		if singleReport == nil || len(singleReport.Published) == 0 {
			err := fmt.Errorf("overlay mutation %s returned no committed revision", stepKey)
			report.CleanCompletion = false
			report.PartialFailure = err
			report.PartialFailureError = err.Error()
			return report, err
		}
		if stepHook != nil {
			if err := stepHook(ctx, "overlay_mutation_before_save:"+stepKey); err != nil {
				report.CleanCompletion = false
				report.PartialFailure = err
				report.PartialFailureError = err.Error()
				return report, err
			}
		}
		dec.AppliedMutations[key] = committed.Identity()
		landed(committed)
		dec.FileReport = report
		if receipts != nil {
			if saveErr := receipts.Save(*dec); saveErr != nil {
				report.CleanCompletion = false
				report.PartialFailure = saveErr
				report.PartialFailureError = saveErr.Error()
				return report, fmt.Errorf("persist overlay progress after %s: %w", stepKey, saveErr)
			}
		}
		if stepHook != nil {
			if err := stepHook(ctx, "overlay_mutation_after:"+stepKey); err != nil {
				report.CleanCompletion = false
				report.PartialFailure = err
				report.PartialFailureError = err.Error()
				return report, err
			}
		}
	}
	return report, nil
}

// RetryPendingOverlay drains a pending file-overlay outbox entry (either from
// main.howl_outbox for a mixed commit, or from the durable receipt for a
// file-only commit), failing closed if required state is missing or authority
// no longer holds, and persisting per-file progress and terminal state.
func RetryPendingOverlay(
	ctx context.Context,
	receipts *SettlementReceiptStore,
	executionID string,
	store pythondocuments.DocumentStore,
	dbBroker shell.Broker,
	dbOperand string,
	budget relation.Budget,
	validate func(context.Context) error,
	overlays ...*pythondocuments.OverlayAdapter,
) (*SettlementDecision, error) {
	var overlay *pythondocuments.OverlayAdapter
	if len(overlays) > 0 {
		overlay = overlays[0]
	}
	if receipts == nil {
		return nil, errors.New("settlement receipt store is nil")
	}
	if store == nil {
		return nil, errors.New("overlay document store is nil")
	}
	if validate != nil {
		if err := validate(ctx); err != nil {
			return nil, fmt.Errorf("overlay retry authority revoked: %w", err)
		}
	}
	dec, ok, err := receipts.Load(executionID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("settlement receipt %q not found", executionID)
	}
	if !dec.OverlayPending {
		return dec, nil
	}

	mutations, err := loadPendingOverlayMutations(ctx, dec, dbBroker, dbOperand, budget)
	if err != nil {
		return dec, err
	}
	outboxID := dec.OutboxID

	report, pubErr := publishOverlayMutationsStepwise(ctx, receipts, dec, store, overlay, mutations, nil)
	if pubErr == nil {
		terminal := dec.Clone()
		terminal.FileReport = report
		terminal.Decision = DatabasePublished
		terminal.OverlayPending = false
		terminal.OverlayMutations = nil
		terminal.OutboxCleanupPending = outboxID != ""
		terminal.CommittedSteps = appendUniqueStep(terminal.CommittedSteps, "overlay_publish")
		if saveErr := receipts.Save(terminal); saveErr != nil {
			return dec, fmt.Errorf("save published settlement receipt: %w", saveErr)
		}
		*dec = terminal
		if err := acknowledgeSettledOutbox(ctx, receipts, dec, dbBroker, dbOperand, budget, outboxID); err != nil {
			return dec, err
		}
		return dec, nil
	}

	var conflictErr *pythondocuments.RevisionConflictError
	if errors.As(pubErr, &conflictErr) {
		terminal := dec.Clone()
		terminal.FileReport = report
		terminal.Decision = DatabasePartialSettlement
		terminal.OverlayPending = false
		terminal.OverlayMutations = nil
		terminal.OutboxCleanupPending = outboxID != ""
		terminal.Reason = "file_conflict"
		terminal.RestoreAvailable = restoreOffered(terminal.RootOutcomes)
		if saveErr := receipts.Save(terminal); saveErr != nil {
			return dec, &settlementPersistenceError{op: "save partial settlement receipt", err: saveErr}
		}
		*dec = terminal
		if err := acknowledgeSettledOutbox(ctx, receipts, dec, dbBroker, dbOperand, budget, outboxID); err != nil {
			return dec, err
		}
		return dec, &durableConflictError{conflict: conflictErr}
	}

	pending := dec.Clone()
	pending.FileReport = report
	if saveErr := receipts.Save(pending); saveErr != nil {
		return dec, fmt.Errorf("save pending settlement receipt: %w", errors.Join(pubErr, saveErr))
	}
	*dec = pending
	return dec, pubErr
}

func loadPendingOverlayMutations(
	ctx context.Context,
	dec *SettlementDecision,
	dbBroker shell.Broker,
	dbOperand string,
	budget relation.Budget,
) ([]pythondocuments.StagedFileMutation, error) {
	if dec.OutboxID == "" {
		if len(dec.OverlayMutations) == 0 {
			return nil, fmt.Errorf("pending file-only receipt %q has zero mutations", dec.ExecutionID)
		}
		return dec.OverlayMutations, nil
	}
	if dbBroker == nil || dbOperand == "" || dec.OutboxRoot == "" {
		return nil, errors.New("cannot retry mixed overlay outbox without database broker, operand, and root")
	}
	entries, readErr := shell.ReadOverlayOutbox(ctx, shell.Invocation{
		Args:        []string{dbOperand},
		Broker:      dbBroker,
		Budget:      budget,
		OperationID: dec.ExecutionID + ":outbox-read",
	})
	if readErr != nil {
		return nil, fmt.Errorf("read overlay outbox: %w", readErr)
	}
	var matched *shell.OverlayOutboxEntry
	for i := range entries {
		if entries[i].ID == dec.OutboxID {
			matched = &entries[i]
			break
		}
	}
	if matched == nil {
		return nil, fmt.Errorf("overlay outbox entry %q missing for pending execution %q", dec.OutboxID, dec.ExecutionID)
	}
	var payload OverlayOutboxPayload
	if uErr := json.Unmarshal(matched.Payload, &payload); uErr != nil {
		return nil, fmt.Errorf("decode overlay outbox payload: %w", uErr)
	}
	if payload.ExecutionID != dec.ExecutionID || payload.Root != dec.OutboxRoot {
		return nil, fmt.Errorf("overlay outbox payload identity mismatch: got exec=%q root=%q want exec=%q root=%q", payload.ExecutionID, payload.Root, dec.ExecutionID, dec.OutboxRoot)
	}
	if len(payload.Mutations) == 0 {
		return nil, fmt.Errorf("overlay outbox entry %q has zero mutations", dec.OutboxID)
	}
	return payload.Mutations, nil
}

func acknowledgeSettledOutbox(
	ctx context.Context,
	receipts *SettlementReceiptStore,
	dec *SettlementDecision,
	dbBroker shell.Broker,
	dbOperand string,
	budget relation.Budget,
	outboxID string,
) error {
	if outboxID == "" {
		return nil
	}
	if delErr := shell.DeleteOverlayOutbox(context.WithoutCancel(ctx), shell.Invocation{
		Args:        []string{dbOperand},
		Broker:      dbBroker,
		Budget:      budget,
		OperationID: dec.ExecutionID + ":outbox-del",
	}, outboxID); delErr != nil {
		return &settlementPersistenceError{op: fmt.Sprintf("delete settled overlay outbox %q", outboxID), err: delErr}
	}
	cleared := dec.Clone()
	cleared.OutboxCleanupPending = false
	if saveErr := receipts.Save(cleared); saveErr != nil {
		return &settlementPersistenceError{op: "clear outbox cleanup flag", err: saveErr}
	}
	*dec = cleared
	return nil
}

// reconcileInterruptedSettlement reconciles a DatabaseCommitting intent receipt
// against actual per-root howl_commits rows and main.howl_outbox after a crash.
func reconcileInterruptedSettlement(
	ctx context.Context,
	receipts *SettlementReceiptStore,
	dec *SettlementDecision,
	access *Databases,
	overlayStore pythondocuments.DocumentStore,
	overlay *pythondocuments.OverlayAdapter,
) (*SettlementDecision, error) {
	if dec.Decision != DatabaseCommitting {
		return dec, nil
	}
	if dec.Kind == CommitKindFileOnly {
		dec.Decision = DatabaseOverlayPending
		dec.OverlayPending = true
		if err := receipts.Save(*dec); err != nil {
			return dec, fmt.Errorf("persist reconciled file-only intent: %w", err)
		}
		if overlayStore == nil {
			return dec, errors.New("cannot reconcile pending file-only settlement without document store")
		}
		return RetryPendingOverlay(ctx, receipts, dec.ExecutionID, overlayStore, nil, "", nil, nil, overlay)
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
		dec.OverlayPending = false
		if err := receipts.Save(*dec); err != nil {
			return dec, fmt.Errorf("save reconciled interrupted refusal: %w", err)
		}
		return dec, nil
	case committedCount < len(dec.PlannedRoots):
		dec.Decision = DatabasePartialSettlement
		dec.Reason = "interrupted_between_roots"
		dec.RestoreAvailable = restoreOffered(dec.RootOutcomes)
		dec.OverlayPending = false
		if err := receipts.Save(*dec); err != nil {
			return dec, fmt.Errorf("save reconciled partial settlement: %w", err)
		}
		return dec, nil
	}

	// All planned database roots committed!
	if dec.OutboxID != "" {
		dec.Decision = DatabaseOverlayPending
		dec.OverlayPending = true
		if err := receipts.Save(*dec); err != nil {
			return dec, fmt.Errorf("save reconciled overlay-pending receipt: %w", err)
		}
		if overlayStore == nil {
			return dec, errors.New("cannot resume pending overlay without document store")
		}
		return RetryPendingOverlay(ctx, receipts, dec.ExecutionID, overlayStore, access.Broker, access.Roots[dec.OutboxRoot], access.Budget, access.validator(dec.OutboxRoot), overlay)
	}
	dec.Decision = DatabasePublished
	dec.OverlayPending = false
	if err := receipts.Save(*dec); err != nil {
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

// replayOrReconcileSettlement checks for an existing durable receipt for
// execID. Missing returns (nil, nil); unreadable/corrupt data, scope mismatch,
// or failed recovery fails closed and never re-runs the program.
func replayOrReconcileSettlement(
	ctx context.Context,
	req ToolRequest,
	execID string,
	receipts *SettlementReceiptStore,
	store pythondocuments.DocumentStore,
	overlay *pythondocuments.OverlayAdapter,
	rootSpecs []pythondocuments.RootSpec,
) (*ToolResponse, error) {
	if receipts == nil || execID == "" {
		return nil, nil
	}
	prior, ok, err := receipts.Load(execID)
	if err != nil {
		return nil, fmt.Errorf("load durable settlement receipt %q: %w", execID, err)
	}
	if !ok {
		return nil, nil
	}

	var access *Databases
	var dbRoots []string
	if req.Databases.Open != nil {
		a, accErr := req.Databases.Open(ctx, execID)
		if accErr != nil {
			if prior.Kind != CommitKindFileOnly || prior.Decision == DatabaseCommitting || prior.OverlayPending || prior.OutboxCleanupPending {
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

	if prior.Decision == DatabaseCommitting {
		reconciled, recErr := reconcileInterruptedSettlement(ctx, receipts, prior, access, store, overlay)
		if reconciled != nil {
			prior = reconciled
		}
		if recErr != nil && !isDurableTerminalConflict(prior, recErr) {
			return nil, recErr
		}
	} else if prior.OverlayPending {
		var dbBroker shell.Broker
		var dbOperand string
		var dbBudget relation.Budget
		var validate func(context.Context) error
		if access != nil {
			dbBroker = access.Broker
			dbOperand = access.Roots[prior.OutboxRoot]
			dbBudget = access.Budget
			validate = access.validator(prior.OutboxRoot)
		}
		updated, retryErr := RetryPendingOverlay(ctx, receipts, execID, store, dbBroker, dbOperand, dbBudget, validate, overlay)
		if updated != nil {
			prior = updated
		}
		if retryErr != nil && !isDurableTerminalConflict(prior, retryErr) {
			return nil, retryErr
		}
	}

	if prior.OutboxCleanupPending && prior.OutboxID != "" {
		if err := deletePendingOutbox(ctx, receipts, prior, access, execID); err != nil {
			return nil, err
		}
	}

	clean := prior.Decision == DatabasePublished && !prior.OverlayPending && !prior.OutboxCleanupPending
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

func deletePendingOutbox(
	ctx context.Context,
	receipts *SettlementReceiptStore,
	prior *SettlementDecision,
	access *Databases,
	execID string,
) error {
	if access == nil || access.Broker == nil || access.Roots[prior.OutboxRoot] == "" {
		return fmt.Errorf("cannot delete settled overlay outbox %q without database authority", prior.OutboxID)
	}
	if access.Validate != nil {
		if err := access.Validate(ctx, prior.OutboxRoot); err != nil {
			return fmt.Errorf("outbox cleanup authority revoked: %w", err)
		}
	}
	if delErr := shell.DeleteOverlayOutbox(context.WithoutCancel(ctx), shell.Invocation{
		Args:        []string{access.Roots[prior.OutboxRoot]},
		Broker:      access.Broker,
		Budget:      access.Budget,
		Origin:      access.Origin,
		OperationID: execID + ":outbox-del",
	}, prior.OutboxID); delErr != nil {
		return fmt.Errorf("delete pending settled overlay outbox %q: %w", prior.OutboxID, delErr)
	}
	prior.OutboxCleanupPending = false
	if saveErr := receipts.Save(*prior); saveErr != nil {
		return fmt.Errorf("persist cleared outbox cleanup state: %w", saveErr)
	}
	return nil
}

func (s *Service) resolveSettlementStore(req ToolRequest) *SettlementReceiptStore {
	if req.Settlement.Store != nil {
		return req.Settlement.Store
	}
	return s.settlementStore
}

func (s *Service) acquireAndReplaySettlement(
	ctx context.Context,
	req ToolRequest,
	execID string,
	receiptStore *SettlementReceiptStore,
	store pythondocuments.DocumentStore,
	overlay *pythondocuments.OverlayAdapter,
	rootSpecs []pythondocuments.RootSpec,
) (func(), *ToolResponse, error) {
	releaseExec, err := receiptStore.Acquire(ctx, execID)
	if err != nil {
		return nil, nil, err
	}
	prior, replayErr := replayOrReconcileSettlement(ctx, req, execID, receiptStore, store, overlay, rootSpecs)
	if replayErr != nil {
		releaseExec()
		return nil, nil, replayErr
	}
	if prior == nil {
		s.recoverAbandoned(ctx, req, execID, receiptStore, store, rootSpecs)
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
	receipts *SettlementReceiptStore,
	store pythondocuments.DocumentStore,
	rootSpecs []pythondocuments.RootSpec,
) {
	pending, err := receipts.Unsettled(req.Settlement.ProjectID, req.SessionID)
	if err != nil {
		slog.WarnContext(ctx, "list unfinished Python settlements", "error", err)
	}
	for _, id := range pending {
		if id == execID || ctx.Err() != nil {
			continue
		}
		release, claimed, err := receipts.claim(id)
		if err == nil && claimed {
			_, err = replayOrReconcileSettlement(ctx, req, id, receipts, store, nil, rootSpecs)
			release()
		}
		if err != nil {
			slog.WarnContext(ctx, "recover unfinished Python settlement", "execution_id", id, "error", err)
		}
	}
}

func (s *Service) attachWorkspaceSettlement(
	execCtx context.Context,
	req ToolRequest,
	execID string,
	receiptStore *SettlementReceiptStore,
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
				access.SettlementStore = receiptStore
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
	if receiptStore != nil {
		fo := &fileOnlySettlement{
			OverlayAdapter: overlay,
			execID:         execID,
			scope:          buildSettlementScope(req, rootSpecs, nil),
			receipts:       receiptStore,
			stepHook:       req.Settlement.StepHook,
		}
		inv.Workspace = fo
		return nil, fo, nil
	}
	return nil, nil, nil
}

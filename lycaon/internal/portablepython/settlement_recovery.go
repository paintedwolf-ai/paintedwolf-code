package portablepython

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

func mutationKey(m pythondocuments.StagedFileMutation) string {
	return pythondocuments.CanonicalTargetKey(m.Target)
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
	report := &pythonruntime.SettlementReport{CleanCompletion: true}
	for _, m := range mutations {
		key := mutationKey(m)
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
		m.OperationID = pythondocuments.OperationIdentity(dec.ExecutionID, m.Operation, m.Target, m.Source)
		if stepHook != nil {
			if err := stepHook(ctx, "overlay_mutation:"+stepKey); err != nil {
				report.CleanCompletion = false
				report.PartialFailure = err
				report.PartialFailureError = err.Error()
				return report, err
			}
		}
		var singleReport *pythonruntime.SettlementReport
		var pubErr error
		if overlay != nil {
			singleReport, pubErr = overlay.PublishSingleMutation(context.WithoutCancel(ctx), m)
		} else {
			singleReport, pubErr = pythondocuments.PublishMutations(context.WithoutCancel(ctx), store, []pythondocuments.StagedFileMutation{m})
		}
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
		committedRev := singleReport.Published[len(singleReport.Published)-1].CommittedRevision
		if stepHook != nil {
			if err := stepHook(ctx, "overlay_mutation_before_save:"+stepKey); err != nil {
				report.CleanCompletion = false
				report.PartialFailure = err
				report.PartialFailureError = err.Error()
				return report, err
			}
		}
		dec.AppliedMutations[key] = committedRev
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

	var mutations []pythondocuments.StagedFileMutation
	outboxID := dec.OutboxID
	if outboxID != "" {
		if dbBroker == nil || dbOperand == "" || dec.OutboxRoot == "" {
			return dec, errors.New("cannot retry mixed overlay outbox without database broker, operand, and root")
		}
		entries, readErr := shell.ReadOverlayOutbox(ctx, shell.Invocation{
			Args:        []string{dbOperand},
			Broker:      dbBroker,
			Budget:      budget,
			OperationID: executionID + ":outbox-read",
		})
		if readErr != nil {
			return dec, fmt.Errorf("read overlay outbox: %w", readErr)
		}
		var matched *shell.OverlayOutboxEntry
		for i := range entries {
			if entries[i].ID == outboxID {
				matched = &entries[i]
				break
			}
		}
		if matched == nil {
			return dec, fmt.Errorf("overlay outbox entry %q missing for pending execution %q", outboxID, executionID)
		}
		var payload OverlayOutboxPayload
		if uErr := json.Unmarshal(matched.Payload, &payload); uErr != nil {
			return dec, fmt.Errorf("decode overlay outbox payload: %w", uErr)
		}
		if payload.ExecutionID != executionID || payload.Root != dec.OutboxRoot {
			return dec, fmt.Errorf("overlay outbox payload identity mismatch: got exec=%q root=%q want exec=%q root=%q", payload.ExecutionID, payload.Root, executionID, dec.OutboxRoot)
		}
		if len(payload.Mutations) == 0 {
			return dec, fmt.Errorf("overlay outbox entry %q has zero mutations", outboxID)
		}
		mutations = payload.Mutations
	} else {
		if len(dec.OverlayMutations) == 0 {
			return dec, fmt.Errorf("pending file-only receipt %q has zero mutations", executionID)
		}
		mutations = dec.OverlayMutations
	}

	report, pubErr := publishOverlayMutationsStepwise(ctx, receipts, dec, store, overlay, mutations, nil)
	dec.FileReport = report
	if pubErr == nil {
		dec.Decision = DatabasePublished
		dec.OverlayPending = false
		dec.OverlayMutations = nil
		dec.OutboxCleanupPending = outboxID != ""
		dec.CommittedSteps = appendUniqueStep(dec.CommittedSteps, "overlay_publish")
		if saveErr := receipts.Save(*dec); saveErr != nil {
			return dec, fmt.Errorf("save published settlement receipt: %w", saveErr)
		}
		if outboxID != "" {
			if delErr := shell.DeleteOverlayOutbox(context.WithoutCancel(ctx), shell.Invocation{
				Args:        []string{dbOperand},
				Broker:      dbBroker,
				Budget:      budget,
				OperationID: executionID + ":outbox-del",
			}, outboxID); delErr != nil {
				return dec, fmt.Errorf("delete settled overlay outbox %q: %w", outboxID, delErr)
			}
			dec.OutboxCleanupPending = false
			if saveErr := receipts.Save(*dec); saveErr != nil {
				return dec, fmt.Errorf("clear outbox cleanup flag: %w", saveErr)
			}
		}
		return dec, nil
	}

	var conflictErr *pythondocuments.RevisionConflictError
	if errors.As(pubErr, &conflictErr) {
		terminal := *dec
		terminal.Decision = DatabasePartialSettlement
		terminal.OverlayPending = false
		terminal.OverlayMutations = nil
		terminal.OutboxCleanupPending = outboxID != ""
		terminal.Reason = "file_conflict"
		if len(terminal.RootOutcomes) > 0 || (report != nil && len(report.Published) > 0) {
			terminal.RestoreAvailable = true
			for i := range terminal.RootOutcomes {
				if terminal.RootOutcomes[i].Outcome == DatabasePublished {
					terminal.RootOutcomes[i].RestoreAvailable = true
					terminal.RootOutcomes[i].RestoreGeneration = terminal.RootOutcomes[i].Generation
				}
			}
		}
		if saveErr := receipts.Save(terminal); saveErr != nil {
			return dec, &settlementPersistenceError{op: "save partial settlement receipt", err: saveErr}
		}
		*dec = terminal
		if outboxID != "" {
			if delErr := shell.DeleteOverlayOutbox(context.WithoutCancel(ctx), shell.Invocation{
				Args:        []string{dbOperand},
				Broker:      dbBroker,
				Budget:      budget,
				OperationID: executionID + ":outbox-del",
			}, outboxID); delErr != nil {
				return dec, &settlementPersistenceError{op: fmt.Sprintf("delete conflicted overlay outbox %q", outboxID), err: delErr}
			}
			dec.OutboxCleanupPending = false
			if saveErr := receipts.Save(*dec); saveErr != nil {
				return dec, &settlementPersistenceError{op: "clear conflicted outbox cleanup flag", err: saveErr}
			}
		}
		return dec, &durableConflictError{conflict: conflictErr}
	}

	if saveErr := receipts.Save(*dec); saveErr != nil {
		return dec, fmt.Errorf("save pending settlement receipt: %w", errors.Join(pubErr, saveErr))
	}
	return dec, pubErr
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
		if err := access.Validate(ctx); err != nil {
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
				RestoreAvailable:  true,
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
		dec.RestoreAvailable = true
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
		return RetryPendingOverlay(ctx, receipts, dec.ExecutionID, overlayStore, access.Broker, access.Roots[dec.OutboxRoot], access.Budget, access.Validate, overlay)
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
	if req.Databases != nil {
		a, accErr := req.Databases(ctx, execID)
		if accErr != nil {
			if prior.Kind != CommitKindFileOnly || prior.Decision == DatabaseCommitting || prior.OverlayPending || prior.OutboxCleanupPending {
				return nil, fmt.Errorf("load database authority for settlement replay %q: %w", execID, accErr)
			}
		} else {
			access = &a
			dbRoots = a.Order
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
			validate = access.Validate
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
		if err := access.Validate(ctx); err != nil {
			return fmt.Errorf("outbox cleanup authority revoked: %w", err)
		}
	}
	if delErr := shell.DeleteOverlayOutbox(context.WithoutCancel(ctx), shell.Invocation{
		Args:        []string{access.Roots[prior.OutboxRoot]},
		Broker:      access.Broker,
		Budget:      access.Budget,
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
	return releaseExec, prior, nil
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
	if req.Databases != nil && s.WorkspaceAvailable() && workspaceImportFree(execCtx, *inv) {
		access, err := req.Databases(execCtx, execID)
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

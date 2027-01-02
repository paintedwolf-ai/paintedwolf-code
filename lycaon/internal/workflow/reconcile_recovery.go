package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// AcknowledgePhaseEntry clears WakeOwed when runID is still on the matching
// committed (entryID, phase). A stale acknowledgement cannot clear newer work.
func (m *Children) AcknowledgePhaseEntry(ctx context.Context, runID string, entryID int64, phase string) error {
	if m == nil || m.Vars == nil || strings.TrimSpace(runID) == "" || entryID <= 0 {
		return nil
	}
	return m.Vars.AcknowledgePhaseWake(ctx, runID, entryID, phase)
}

type entryDeliveryDecision struct {
	wakeOwed bool
	hostHeld bool
}

// entryDelivery is the single common decision for whether run's committed
// phase entry still owes coordinator delivery (and is not turn-blocked) or is
// held by an open host obligation. WakePhase, reconcileRunning, and transcript
// orphan recovery all consult this decision.
func (m *Children) entryDelivery(ctx context.Context, run *api.WorkflowRun, vars map[string]any, allowLegacyWake bool) (entryDeliveryDecision, error) {
	if m == nil || run == nil || run.Status != api.WorkflowRunStatusRunning {
		return entryDeliveryDecision{}, nil
	}
	var dec entryDeliveryDecision
	if wake, hasCommitted := runstate.CommittedPhaseWakeFromVars(vars, run); hasCommitted {
		if wake.WakeOwed {
			blocked := false
			if m.HostTurnBlocked != nil {
				var err error
				if blocked, err = m.HostTurnBlocked(ctx, run.SessionID); err != nil {
					return entryDeliveryDecision{}, err
				}
			}
			dec.wakeOwed = !blocked
		}
	} else if !runstate.HasPhaseWakeVar(vars) && allowLegacyWake {
		// Genuine legacy rows predating phase_wake preserve caller wake intent.
		dec.wakeOwed = true
	}
	if m.HostObligationHeld != nil {
		held, err := m.HostObligationHeld(ctx, run.SessionID)
		if err != nil {
			return entryDeliveryDecision{}, err
		}
		dec.hostHeld = held
	}
	return dec, nil
}

// EntryOwesWork reports whether run's committed phase entry still owes
// coordinator delivery or is held by an open host obligation.
func (m *Children) EntryOwesWork(ctx context.Context, run *api.WorkflowRun) (bool, error) {
	if m == nil || m.Runs == nil || run == nil || run.Status != api.WorkflowRunStatusRunning {
		return false, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return false, err
	}
	dec, err := m.entryDelivery(ctx, run, vars, false)
	if err != nil {
		return false, err
	}
	return dec.wakeOwed || dec.hostHeld, nil
}

const (
	childReloadStartupRetries = 3
	childReloadInitialDelay   = 10 * time.Millisecond
	childReloadMaxBackoff     = time.Minute
)

// isPermanentRunReadError reports a read or decode error that cannot pass on
// retry (missing row, corrupt JSON, or corrupt timestamp).
func isPermanentRunReadError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, runstate.ErrNotFound) || errors.Is(err, runstate.ErrScaffoldUnavailable) {
		return true
	}
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	var timeErr *time.ParseError
	return errors.As(err, &syntaxErr) || errors.As(err, &typeErr) || errors.As(err, &timeErr)
}

func failingRunID(fallback string, err error) string {
	var recErr *reconcileRunError
	if errors.As(err, &recErr) && recErr.runID != "" {
		return recErr.runID
	}
	return fallback
}

type deferredChildRecovery struct {
	parent     api.WorkflowRun
	childID    string
	initialErr error
}

// tryReloadAndReconcileChild attempts one reload of childID; once readable it
// reconciles parent again and holds only what still fails. Permanent read
// errors hold parent immediately. Transient read errors return settled=false.
func (m *Children) tryReloadAndReconcileChild(ctx context.Context, parent *api.WorkflowRun, childID string, initialErr error, seen map[string]struct{}) bool {
	loaded, loadErr := m.Runs.Get(ctx, childID)
	if loadErr != nil {
		if isPermanentRunReadError(loadErr) {
			if seen != nil {
				seen[childID] = struct{}{}
				seen[parent.ID] = struct{}{}
			}
			m.holdUnrecoverableRun(ctx, parent, initialErr)
			return true
		}
		return false
	}
	// The child is readable now; reconcile again before holding anything.
	_, retryErr := m.reconcileRun(ctx, parent.ID, reconcileOptions{wakeUnchanged: false})
	if retryErr == nil {
		if seen != nil {
			seen[childID] = struct{}{}
		}
		return true
	}
	retryFailID := failingRunID(parent.ID, retryErr)
	target := parent
	if retryFailID == childID && loaded != nil {
		target = loaded
	} else if retryFailID != parent.ID {
		reloaded, reloadErr := m.Runs.Get(ctx, retryFailID)
		if reloadErr != nil {
			if isPermanentRunReadError(reloadErr) {
				if seen != nil {
					seen[retryFailID] = struct{}{}
					seen[parent.ID] = struct{}{}
				}
				m.holdUnrecoverableRun(ctx, parent, retryErr)
				return true
			}
			return false
		}
		if reloaded != nil {
			target = reloaded
		}
	}
	if seen != nil {
		seen[childID] = struct{}{}
		seen[target.ID] = struct{}{}
	}
	m.holdUnrecoverableRun(ctx, target, retryErr)
	return true
}

func waitRecoveryBackoff(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	select {
	case <-ctx.Done():
		timer.Stop()
		return false
	case <-timer.C:
		return true
	}
}

// RunDeferredRecoveries retries child recoveries deferred by RecoverOpenRuns
// with growing backoff up to one minute until every child settles or ctx ends.
func (m *Children) RunDeferredRecoveries(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.deferredRecoveryMu.Lock()
	pending := m.deferredRecovery
	m.deferredRecovery = nil
	m.deferredRecoveryMu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	delay := childReloadInitialDelay * (1 << childReloadStartupRetries)
	for len(pending) > 0 {
		if !waitRecoveryBackoff(ctx, delay) {
			return ctx.Err()
		}
		var remaining []deferredChildRecovery
		for i := range pending {
			if !m.tryReloadAndReconcileChild(ctx, &pending[i].parent, pending[i].childID, pending[i].initialErr, nil) {
				remaining = append(remaining, pending[i])
				continue
			}
			slog.InfoContext(ctx, "workflow recovery settled deferred child reload",
				"parent_run_id", pending[i].parent.ID, "child_run_id", pending[i].childID)
		}
		pending = remaining
		if delay < childReloadMaxBackoff {
			delay *= 2
			if delay > childReloadMaxBackoff {
				delay = childReloadMaxBackoff
			}
		}
	}
	return nil
}

// RecoverOpenRuns reconciles every open workflow run at startup, holding any
// run whose stored state cannot be read or resumed so startup continues. Runs
// blocked by transient child read errors retry in the background until readable
// or the host context ends.
func (m *Children) RecoverOpenRuns(ctx context.Context) error {
	if m == nil || m.Runs == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var deferred []deferredChildRecovery
	reconcileList := func(runs []api.WorkflowRun) {
		for i := range runs {
			if _, dup := seen[runs[i].ID]; dup {
				continue
			}
			seen[runs[i].ID] = struct{}{}
			_, err := m.reconcileRun(ctx, runs[i].ID, reconcileOptions{wakeUnchanged: false})
			if err == nil {
				continue
			}
			failID := failingRunID(runs[i].ID, err)
			if failID == runs[i].ID {
				m.holdUnrecoverableRun(ctx, &runs[i], err)
				continue
			}
			if isPermanentRunReadError(err) {
				target := &runs[i]
				loaded, loadErr := m.Runs.Get(ctx, failID)
				if loadErr != nil && !errors.Is(loadErr, runstate.ErrNotFound) && !isPermanentRunReadError(loadErr) {
					slog.WarnContext(ctx, "workflow recovery could not reload failing child run; preserving parent linkage",
						"parent_run_id", target.ID, "child_run_id", failID, "load_error", loadErr, "error", err)
					continue
				}
				if loaded != nil {
					target = loaded
				}
				seen[failID] = struct{}{}
				seen[target.ID] = struct{}{}
				m.holdUnrecoverableRun(ctx, target, err)
				continue
			}
			settled := false
			delay := childReloadInitialDelay
			for attempt := range childReloadStartupRetries + 1 {
				if attempt > 0 {
					if !waitRecoveryBackoff(ctx, delay) {
						return
					}
					delay *= 2
				}
				if m.tryReloadAndReconcileChild(ctx, &runs[i], failID, err, seen) {
					settled = true
					break
				}
			}
			if !settled {
				seen[failID] = struct{}{}
				slog.WarnContext(ctx, "workflow recovery deferring child reload after transient failure; retrying in background",
					"parent_run_id", runs[i].ID, "child_run_id", failID, "error", err)
				deferred = append(deferred, deferredChildRecovery{
					parent:     runs[i],
					childID:    failID,
					initialErr: err,
				})
			}
		}
	}
	var unread error
	for _, list := range []func(context.Context) ([]api.WorkflowRun, error){m.Runs.ListPausedOnChild, m.Runs.ListRunning} {
		runs, err := list(ctx)
		unread = errors.Join(unread, err)
		if _, fault := bootrecovery.SplitItems(err); fault != nil {
			return unread
		}
		reconcileList(runs)
	}
	if len(deferred) > 0 {
		m.deferredRecoveryMu.Lock()
		m.deferredRecovery = append(m.deferredRecovery, deferred...)
		m.deferredRecoveryMu.Unlock()
	}
	pausedHolding, err := m.Runs.ListPausedHoldingWorkers(ctx)
	unread = errors.Join(unread, err)
	if _, fault := bootrecovery.SplitItems(err); fault != nil {
		return unread
	}
	for i := range pausedHolding {
		if _, dup := seen[pausedHolding[i].ID]; dup {
			continue
		}
		seen[pausedHolding[i].ID] = struct{}{}
		if _, err := m.ReconcileRun(ctx, pausedHolding[i].ID); err != nil {
			slog.WarnContext(ctx, "workflow recovery could not report held workers for paused run",
				"run_id", pausedHolding[i].ID, "error", err)
		}
	}
	return unread
}

// HoldForRecovery places a recoverable pause hold on run when a required
// post-commit step (such as topology launch) fails, returning the updated run.
func (m *Children) HoldForRecovery(ctx context.Context, run *api.WorkflowRun, cause error) *api.WorkflowRun {
	return m.holdUnrecoverableRun(ctx, run, cause)
}

func (m *Children) holdUnrecoverableRun(ctx context.Context, run *api.WorkflowRun, cause error) *api.WorkflowRun {
	if m == nil || run == nil || cause == nil {
		return nil
	}
	slog.WarnContext(ctx, "workflow recovery held run",
		"run_id", run.ID, "phase", run.CurrentPhase, "status", run.Status, "error", cause)
	if m.Journal == nil {
		slog.WarnContext(ctx, "workflow recovery hold not saved: journal unavailable", "run_id", run.ID, "error", cause)
		return nil
	}
	unlockVars := m.Vars.Lock(run.ID)
	defer unlockVars()
	current, err := m.Runs.Get(ctx, run.ID)
	if err != nil {
		slog.WarnContext(ctx, "workflow recovery hold not saved: reload failed", "run_id", run.ID, "error", err)
		return nil
	}
	if current == nil || current.Status.IsTerminal() {
		return current
	}
	now := time.Now().UTC()
	reason := PauseReasonRecoveryHeld
	current.Status = api.WorkflowRunStatusPaused
	current.PauseReason = reason
	current.PausedAt = &now
	current.UpdatedAt = now
	boundary := runstate.NewCommandBoundary(current, current.Revision, "paused", current.CurrentPhase, reason)
	if err := m.Journal.Commit(ctx, current, "recovery_hold", struct{ Reason string }{Reason: reason}, nil, &boundary, "", runstate.WorkerMutation{HoldPending: true}, nil); err != nil {
		slog.WarnContext(ctx, "workflow recovery could not persist hold", "run_id", current.ID, "error", err)
		return nil
	}
	m.Publication.PublishSession(ctx, current)
	return current
}

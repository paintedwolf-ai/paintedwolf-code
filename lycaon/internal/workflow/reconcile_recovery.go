package workflow

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// AcknowledgePhaseEntry clears WakeOwed when runID is still on the matching
// committed (entryID, phase). A stale acknowledgement cannot clear newer work.
func (m *Children) AcknowledgePhaseEntry(ctx context.Context, runID string, entryID int64, phase string) error {
	if m == nil || m.Vars == nil || strings.TrimSpace(runID) == "" || entryID <= 0 {
		return nil
	}
	_, _, err := m.Vars.StampForPhaseEntry(ctx, runID, entryID, phase, func(_ context.Context, current *api.WorkflowRun, vars map[string]any) (map[string]any, bool, error) {
		updated, changed := runstate.ClearPhaseWakeOwed(vars, current, entryID, phase)
		return updated, changed, nil
	})
	return err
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
	childReloadRetryAttempts = 3
	childReloadRetryDelay    = 10 * time.Millisecond
)

// reloadFailingChild retries transient child-run read errors during startup
// recovery so a brief storage error does not leave a paused parent stalled
// until the next restart.
func (m *Children) reloadFailingChild(ctx context.Context, childID string) (*api.WorkflowRun, error) {
	var loaded *api.WorkflowRun
	var loadErr error
	for attempt := range childReloadRetryAttempts + 1 {
		if attempt > 0 {
			timer := time.NewTimer(childReloadRetryDelay * time.Duration(attempt))
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, loadErr
			case <-timer.C:
			}
		}
		loaded, loadErr = m.Runs.Get(ctx, childID)
		if loadErr == nil || errors.Is(loadErr, runstate.ErrNotFound) {
			return loaded, loadErr
		}
	}
	return nil, loadErr
}

// RecoverOpenRuns reconciles every open workflow run at startup, holding any
// run whose stored state cannot be read or resumed so startup continues.
func (m *Children) RecoverOpenRuns(ctx context.Context) error {
	if m == nil || m.Runs == nil {
		return nil
	}
	seen := make(map[string]struct{})
	reconcileList := func(runs []api.WorkflowRun) {
		for i := range runs {
			if _, dup := seen[runs[i].ID]; dup {
				continue
			}
			seen[runs[i].ID] = struct{}{}
			if _, err := m.reconcileRun(ctx, runs[i].ID, reconcileOptions{wakeUnchanged: false}); err != nil {
				target := &runs[i]
				var recErr *reconcileRunError
				if errors.As(err, &recErr) && recErr.runID != "" && recErr.runID != target.ID {
					loaded, loadErr := m.reloadFailingChild(ctx, recErr.runID)
					if loadErr != nil && !errors.Is(loadErr, runstate.ErrNotFound) {
						slog.WarnContext(ctx, "workflow recovery could not reload failing child run; preserving parent linkage",
							"parent_run_id", target.ID, "child_run_id", recErr.runID, "load_error", loadErr, "error", err)
						continue
					}
					if loaded != nil {
						target = loaded
					}
				}
				seen[target.ID] = struct{}{}
				m.holdUnrecoverableRun(ctx, target, err)
			}
		}
	}
	paused, err := m.Runs.ListPausedOnChild(ctx)
	if err != nil {
		return err
	}
	reconcileList(paused)
	running, err := m.Runs.ListRunning(ctx)
	if err != nil {
		return err
	}
	reconcileList(running)
	pausedHolding, err := m.Runs.ListPausedHoldingWorkers(ctx)
	if err != nil {
		return err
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
	return nil
}

func (m *Children) holdUnrecoverableRun(ctx context.Context, run *api.WorkflowRun, cause error) {
	if m == nil || run == nil || cause == nil {
		return
	}
	slog.WarnContext(ctx, "workflow recovery held run",
		"run_id", run.ID, "phase", run.CurrentPhase, "status", run.Status, "error", cause)
	if m.Journal == nil {
		return
	}
	unlockVars := m.Vars.Lock(run.ID)
	defer unlockVars()
	current, err := m.Runs.Get(ctx, run.ID)
	if err != nil || current == nil || current.Status.IsTerminal() {
		return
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
		return
	}
	m.Publication.PublishSession(ctx, current)
}

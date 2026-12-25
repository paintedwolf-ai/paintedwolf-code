package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/scaffoldvars"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Recovery ends the runs an earlier engine left running and nothing carries on.
type Recovery struct {
	Runs         RunReader
	SessionStore Sessions
	TurnStore    Turns
	Resolver     *workflowcatalog.Resolver
	Journal      *runstate.Journal
	Cleanup      *Cleanup
	Requests     RequestRecovery
	Approvals    Approvals
	Settlement   Settlement
	Reports      Reports
	Busy         func(context.Context, string) (bool, error)
	// Held reports a session whose current phase the host settles itself.
	Held   func(context.Context, string) (bool, error)
	Before time.Time

	mu sync.Mutex
	// undecided names the sessions whose runs could not be judged yet.
	undecided map[string]struct{}
	unlisted  bool
}

// SettleInterruptedRuns decides as the engine starts which runs of the earlier
// one are over. A run it cannot judge stays, and RecheckUndecided looks again.
func (m *Recovery) SettleInterruptedRuns(ctx context.Context) error {
	if m == nil || m.Runs == nil {
		return nil
	}
	runs, err := m.Runs.ListRunning(ctx)
	m.mu.Lock()
	m.unlisted = err != nil
	m.mu.Unlock()
	if err != nil {
		slog.WarnContext(ctx, "running workflows unreadable; leaving them intact", "component", "workflow", "error", err)
		return ctx.Err()
	}
	seen := make(map[string]struct{}, len(runs))
	for i := range runs {
		sessionID := runs[i].SessionID
		if _, done := seen[sessionID]; done {
			continue
		}
		seen[sessionID] = struct{}{}
		m.settleSession(ctx, sessionID)
	}
	return ctx.Err()
}

// RecheckUndecided judges the runs again that could not be judged before.
func (m *Recovery) RecheckUndecided(ctx context.Context) {
	if m == nil {
		return
	}
	m.mu.Lock()
	unlisted := m.unlisted
	sessions := make([]string, 0, len(m.undecided))
	for sessionID := range m.undecided {
		sessions = append(sessions, sessionID)
	}
	m.mu.Unlock()
	if unlisted {
		_ = m.SettleInterruptedRuns(ctx)
		return
	}
	for _, sessionID := range sessions {
		m.settleSession(ctx, sessionID)
	}
}

func (m *Recovery) settleSession(ctx context.Context, sessionID string) {
	err := m.ReconcileOrphanedRuns(ctx, sessionID)
	if err != nil {
		slog.WarnContext(ctx, "interrupted workflow not settled; leaving it intact",
			"component", "workflow", "session_id", sessionID, "error", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err == nil {
		delete(m.undecided, sessionID)
		return
	}
	if m.undecided == nil {
		m.undecided = make(map[string]struct{})
	}
	m.undecided[sessionID] = struct{}{}
}

// ReconcileOrphanedRuns ends the session's runs that nothing carries on. Its
// error names what could not be read; the runs concerned stay as they are.
func (m *Recovery) ReconcileOrphanedRuns(ctx context.Context, sessionID string) error {
	if m == nil || m.Runs == nil {
		return nil
	}
	for {
		// A parent runs again once its child ended, and may have work from that end.
		if goesOn, err := m.sessionGoesOn(ctx, sessionID); err != nil || goesOn {
			return err
		}
		runs, err := m.Runs.ListBySession(ctx, sessionID, 32, []api.WorkflowRunStatus{api.WorkflowRunStatusRunning})
		if err != nil {
			return err
		}
		ended := false
		var unsettled []error
		for i := range runs {
			over, err := m.reconcileRun(ctx, &runs[i])
			ended = ended || over
			if err != nil {
				unsettled = append(unsettled, fmt.Errorf("workflow run %s: %w", runs[i].ID, err))
			}
		}
		if !ended {
			return errors.Join(unsettled...)
		}
	}
}

// sessionGoesOn reports whether the session, and so its runs, carries on without recovery.
func (m *Recovery) sessionGoesOn(ctx context.Context, sessionID string) (bool, error) {
	if m.Busy != nil {
		if busy, err := m.Busy(ctx, sessionID); err != nil || busy {
			return busy, err
		}
	}
	// Turn progress since boot keeps the session's runs active.
	if !m.Before.IsZero() && m.TurnStore != nil {
		progressed, err := m.TurnStore.LatestTurnProgress(ctx, sessionID)
		if err != nil {
			return false, err
		}
		if !progressed.Before(m.Before) {
			return true, nil
		}
	}
	if left, err := m.Runs.WorkLeft(ctx, sessionID); err != nil || left {
		return left, err
	}
	if m.Held == nil {
		return false, nil
	}
	return m.Held(ctx, sessionID)
}

func (m *Recovery) reconcileRun(ctx context.Context, run *api.WorkflowRun) (ended bool, err error) {
	resumed, err := m.Requests.ResumeResolvedRequestPhase(ctx, run)
	if err != nil {
		return false, fmt.Errorf("read request: %w", err)
	}
	if resumed || runstate.IsAmbientRun(run) {
		return false, nil
	}
	if waiting, err := m.hasDurableHumanWait(ctx, run); err != nil {
		return false, fmt.Errorf("read what it waits for: %w", err)
	} else if waiting {
		return false, nil
	}
	if !m.Before.IsZero() && !run.CreatedAt.Before(m.Before) {
		return false, nil
	}
	if delivered, err := m.Reports.RecoverReportDelivery(ctx, run); err != nil || delivered {
		return false, err
	}
	if err := m.interruptRun(ctx, run); err != nil {
		return false, err
	}
	return true, nil
}

// hasDurableHumanWait distinguishes absent waits from unreadable state.
func (m *Recovery) hasDurableHumanWait(ctx context.Context, run *api.WorkflowRun) (bool, error) {
	if m == nil || m.Runs == nil || run == nil {
		return false, nil
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, run.ID)
	if err != nil {
		return false, err
	}
	if scaffoldvars.HasPendingUserInput(vars) {
		return true, nil
	}
	return m.Approvals.AwaitsHumanApproval(ctx, run, vars)
}

const interruptOrphanReason = "no active turn"

func (m *Recovery) interruptRun(ctx context.Context, run *api.WorkflowRun) error {
	if m == nil || run == nil {
		return nil
	}
	if run.Status != api.WorkflowRunStatusRunning {
		return nil
	}
	now := time.Now().UTC()
	run.Status = api.WorkflowRunStatusInterrupted
	run.CompletedAt = &now
	run.UpdatedAt = now
	boundary := runstate.NewCommandBoundary(run, run.Revision, "interrupted", run.CurrentPhase, interruptOrphanReason)
	run.EndMessageID = boundary.ID
	// Persist worker state and cleanup intent from one control.
	workers := runstate.WorkerMutation{CancelAll: true}
	abortDelegation := true
	if manifest, err := m.Resolver.ForRun(ctx, run); err == nil {
		if ctrl := manifest.Controls.OnStop; ctrl != nil {
			workers.CancelAll = ctrl.CancelWorkers
			abortDelegation = ctrl.AbortDelegation
		}
	}
	scope := runstate.WorkerCancelNone
	if workers.CancelAll {
		scope = runstate.WorkerCancelAll
	}
	teardown := runstate.NewTeardownIntent(run.ID, run.Revision, scope, abortDelegation, interruptOrphanReason)
	if err := m.Journal.Commit(ctx, run, "interrupt_orphan", struct{}{}, nil, &boundary, "", workers, teardown); err != nil {
		return err
	}
	m.Cleanup.Converge(ctx)
	return m.Settlement.ReconcileTerminalRun(ctx, run)
}

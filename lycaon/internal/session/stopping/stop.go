package stopping

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/pkg/api"
)

type WorkerAbort interface {
	AbortAllWorkers(ctx context.Context, sessionID, projectID, reason string) error
	AbortWorkersForRoot(ctx context.Context, projectID, rootID string, projectRoots []projectroot.RootRef, reason string) error
}

type WorkflowStop interface {
	StopSession(ctx context.Context, sessionID, reason string) error
}

type CheckpointStop interface {
	CancelPendingForSession(ctx context.Context, sessionID, reason string) error
}

type WatchStop interface {
	FenceWatches(ctx context.Context, sessionIDs []string) error
	ReconcileStoppedWatches(ctx context.Context, sessionIDs []string) (int, error)
}

// SetWorkflowStop wires workflow teardown.
func (m *Service) SetWorkflowStop(stop WorkflowStop) {
	if m != nil {
		m.workflowStop = stop
	}
}

// SetCheckpointStop wires checkpoint cancellation.
func (m *Service) SetCheckpointStop(stop CheckpointStop) {
	if m != nil {
		m.checkpointStop = stop
	}
}

// SetWatchStop wires durable watch stop fencing and reconciliation.
func (m *Service) SetWatchStop(stop WatchStop) {
	if m != nil {
		m.watchStop = stop
	}
}

// Abort stops a session tree and retains its queued turns.
func (m *Service) Abort(ctx context.Context, id, reason string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return fmt.Errorf("session id required")
	}
	if m == nil || (m.sessionStore == nil || m.submissionStore == nil) {
		return fmt.Errorf("session manager not configured")
	}
	stopCtx := context.WithoutCancel(ctx)
	if _, err := m.sessionStore.Get(stopCtx, id); err != nil {
		return err
	}
	preserveQueueSessionID, draftErr := m.sessionKeepingDrafts(stopCtx, id)
	rootID := m.gate.RootID(stopCtx, id)
	flight, leader := m.gate.Begin(rootID)
	if !leader {
		return flight.Wait(ctx)
	}
	return errors.Join(draftErr,
		m.runSessionStopLeader(stopCtx, rootID, flight, reason, sessionStopOptions{preserveQueueSessionID: preserveQueueSessionID}))
}

// sessionKeepingDrafts returns the session when its draft holds a waiting
// prompt, which outlives the stop. When a receipt cannot be read, the drafts
// are kept and the error is returned.
func (m *Service) sessionKeepingDrafts(ctx context.Context, sessionID string) (string, error) {
	if m.queue == nil {
		return "", nil
	}
	for _, item := range m.queue.Snapshot(sessionID).QueueItems {
		receipt, err := m.submissionStore.GetPromptSubmission(ctx, item.ID)
		if errors.Is(err, store.ErrPromptSubmissionNotFound) {
			continue
		}
		if err != nil {
			return sessionID, fmt.Errorf("read a waiting draft: %w", err)
		}
		if receipt.SessionID == sessionID && receipt.Status == store.PromptSubmissionQueued {
			return sessionID, nil
		}
	}
	return "", nil
}

type sessionStopOptions struct {
	preserveQueueSessionID        string
	transitionedWorkflowSessionID string
}

// runSessionStopLeader always releases the stop flight, including after a panic.
func (m *Service) runSessionStopLeader(ctx context.Context, rootID string, flight *lifecycle.Flight, reason string, options sessionStopOptions) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("session stop panicked for root %s: %v", rootID, r)
			slog.ErrorContext(ctx, "session stop panicked",
				"component", "session", "root_session_id", rootID,
				"panic", fmt.Sprintf("%v", r), "stack", string(debug.Stack()))
		}
		m.gate.Finish(rootID, flight, err)
	}()
	err = m.stopSessionTree(ctx, rootID, reason, options)
	return err
}

func (m *Service) stopSessionTree(ctx context.Context, rootID, reason string, options sessionStopOptions) error {
	if strings.TrimSpace(reason) == "" {
		reason = "user stopped"
	}
	tree, err := m.sessionStore.SessionTreeMembers(ctx, rootID)
	if err != nil {
		return err
	}
	var errs []error
	if m.watchStop != nil {
		errs = appendStopError(errs, "fence watches", rootID, m.watchStop.FenceWatches(ctx, treeSessionIDs(tree)))
	}
	m.cancelTreeTurns(ctx, tree)

	errs = m.stopTreeWorkers(ctx, tree, reason, errs)

	// Include children admitted before stop began.
	if refreshed, refreshErr := m.sessionStore.SessionTreeMembers(ctx, rootID); refreshErr != nil {
		errs = appendStopError(errs, "refresh session tree", rootID, refreshErr)
	} else {
		tree = refreshed
		if m.watchStop != nil {
			errs = appendStopError(errs, "fence refreshed watches", rootID, m.watchStop.FenceWatches(ctx, treeSessionIDs(tree)))
		}
		m.cancelTreeTurns(ctx, tree)
	}

	for _, sess := range tree {
		if m.checkpointStop != nil {
			errs = appendStopError(errs, "cancel checkpoints", sess.ID,
				m.checkpointStop.CancelPendingForSession(ctx, sess.ID, reason))
		}
	}
	for _, sess := range tree {
		errs = append(errs, m.StopRuntime(ctx, sess, options.preserveQueueSessionID))
	}
	// Preserve tool-result ordering before workflow boundaries.
	if m.workflowStop != nil {
		for _, sess := range tree {
			// The reviewed transition owns this session's final workflow state.
			if sess.ID == options.transitionedWorkflowSessionID {
				continue
			}
			errs = appendStopError(errs, "stop workflows", sess.ID,
				m.workflowStop.StopSession(ctx, sess.ID, reason))
		}
	}
	// Catch workers admitted by turns already draining.
	errs = m.stopTreeWorkers(ctx, tree, reason, errs)
	watchReconcileFailed := false
	if m.watchStop != nil {
		if _, wErr := m.watchStop.ReconcileStoppedWatches(ctx, treeSessionIDs(tree)); wErr != nil {
			watchReconcileFailed = true
			errs = appendStopError(errs, "reconcile stopped watches", rootID, wErr)
		}
	}
	if !watchReconcileFailed {
		for _, sess := range tree {
			if err := m.sessionStore.SetSessionStatus(ctx, sess.ID, api.SessionStatusIdle); err != nil {
				errs = appendStopError(errs, "mark session idle", sess.ID, err)
			}
		}
		m.status.PublishIdle(ctx, rootID, api.SessionIdleDispositionUserStopped)
	}
	m.QueueChecklistReconcileNudge(ctx, rootID)
	return errors.Join(errs...)
}

func treeSessionIDs(tree []store.SessionTreeMember) []string {
	ids := make([]string, 0, len(tree))
	for _, member := range tree {
		ids = append(ids, member.ID)
	}
	return ids
}

func (m *Service) workerReleaseContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := DefaultWorkerReleaseTimeout
	if m != nil && m.workerReleaseTimeout > 0 {
		timeout = m.workerReleaseTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

func (m *Service) cancelTreeTurns(ctx context.Context, tree []store.SessionTreeMember) {
	rt := m.runtime
	for _, sess := range tree {
		m.execution.CancelByUser(sess.ID)
		if rt == nil {
			continue
		}
		rt.CoordinatorLoop().Nudges.ClearPending(sess.ID, api.WakeReasonUserStopped)
		rt.Kicks().ClearPending(sess.ID)
		rt.CoordinatorLoop().Waits.StopSleep(ctx, sess.ID)
	}
}

func (m *Service) stopTreeWorkers(ctx context.Context, tree []store.SessionTreeMember, reason string, errs []error) []error {
	if m.Workers == nil {
		return errs
	}
	workerCtx, cancel := m.workerReleaseContext(ctx)
	defer cancel()
	for _, sess := range tree {
		errs = appendStopError(errs, "abort workers", sess.ID,
			m.Workers.AbortAllWorkers(workerCtx, sess.ID, sess.ProjectID, reason))
	}
	return errs
}

// DefaultTurnReleaseTimeout is how long a stop waits for the cancelled turn to
// unwind and release its session before recording the stop without it.
const DefaultTurnReleaseTimeout = 30 * time.Second

// DefaultWorkerReleaseTimeout bounds how long session stop waits for fenced
// workers to exit inline before leaving terminal cleanup to the worker poller.
const DefaultWorkerReleaseTimeout = 5 * time.Second

// stoppedTurnPoll is how often a stop re-tries the prompt lock while waiting.
const stoppedTurnPoll = 10 * time.Millisecond

// cancelHiddenPrompts cancels the waiting prompts that are not drafts. The
// person cannot take them back one by one, so a stop does.
func (m *Service) cancelHiddenPrompts(ctx context.Context, sessionID string) error {
	waiting, err := m.submissionStore.ListQueuedUserPromptSubmissions(ctx, sessionID)
	if err != nil {
		return err
	}
	var hidden []string
	for i := range waiting {
		draft, err := m.drafts.WaitsAsDraft(ctx, &waiting[i])
		if err != nil {
			return err
		}
		if !draft {
			hidden = append(hidden, waiting[i].ID)
		}
	}
	return m.submissionStore.CancelQueuedPromptSubmissions(ctx, hidden)
}

func (m *Service) StopRuntime(ctx context.Context, sess store.SessionTreeMember, preserveQueueSessionID string) error {
	var errs []error
	defer m.AcquireStoppedTurn(ctx, sess.ID)()
	isWorkerChild := strings.TrimSpace(sess.ParentSessionID) != ""
	fallback := bgprocess.TerminationStoppedByUser
	if isWorkerChild {
		fallback = bgprocess.TerminationWorkerCancelled
	}
	ctx = bgprocess.WithTerminationReason(ctx, fallback)
	preserveQueue := sess.ID == preserveQueueSessionID
	if m.sessionStore != nil && m.submissionStore != nil {
		if preserveQueue {
			errs = appendStopError(errs, "interrupt running prompt submissions", sess.ID,
				m.submissionStore.InterruptRunningPromptSubmissionsBySession(ctx, sess.ID))
			errs = appendStopError(errs, "cancel waiting prompts that are not drafts", sess.ID,
				m.cancelHiddenPrompts(ctx, sess.ID))
		} else {
			errs = appendStopError(errs, "interrupt prompt submissions", sess.ID,
				m.submissionStore.InterruptPromptSubmissionsBySession(ctx, sess.ID))
		}
	}
	if isWorkerChild {
		errs = appendStopError(errs, "dispose runtime", sess.ID, m.chats.DisposeRuntime(ctx, sess.ID))
	} else {
		errs = appendStopError(errs, "release runtime", sess.ID, m.chats.ReleaseRuntime(ctx, sess.ID))
	}
	if m.queue != nil && !preserveQueue {
		draft := m.queue.CancelAll(sess.ID)
		m.drafts.Publish(ctx, sess.ID, draft.Revision)
	}
	errs = append(errs, m.Recovery.InterruptTools(ctx, sess.ID))
	return errors.Join(errs...)
}

// AcquireStoppedTurn takes the session's prompt lock from the turn the stop
// already cancelled. A turn still inside a tool after turnReleaseTimeout is
// abandoned: its context is done, so the stop records the interruption and
// settles the session without waiting for it. The returned func releases the
// lock when it was taken.
func (m *Service) AcquireStoppedTurn(ctx context.Context, sessionID string) (release func()) {
	timeout := m.turnReleaseTimeout
	if timeout <= 0 {
		timeout = DefaultTurnReleaseTimeout
	}
	deadline := time.Now().Add(timeout)
	for {
		lock := m.execution.Prompt.Acquire(sessionID)
		if lock.TryLock() {
			return lock.Unlock
		}
		if time.Now().After(deadline) {
			break
		}
		workcount.Polled(ctx, "session/stopping.Service.AcquireStoppedTurn")
		time.Sleep(stoppedTurnPoll)
	}
	slog.WarnContext(ctx, "cancelled turn did not release its session; stopping without it",
		"component", "session", "session_id", sessionID, "waited", timeout)
	return func() {}
}

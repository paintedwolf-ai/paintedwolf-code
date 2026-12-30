package turnsettlement

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/usernotice"
	"github.com/lycaon/lycaon/pkg/api"
)

// Codes of the notices a settlement shows when it stops a coordinator. Their
// copy lives in the user notices of the same code.
const (
	ReadFailureCode           = "COORDINATOR_STATE_READ_UNKNOWN"
	ContinuationExhaustedCode = "COORDINATOR_CONTINUATION_EXHAUSTED"
	WorkflowUnreadCode        = "WORKFLOW_STATE_UNREAD"
)

// NoticeCodes lists every settlement notice code.
func NoticeCodes() []string {
	return []string{ReadFailureCode, ContinuationExhaustedCode, WorkflowUnreadCode}
}

// SetNotices binds the copy of every settlement notice and refuses a catalog
// that lacks a visible notice for any of them.
func (m *Service) SetNotices(catalog *usernotice.Catalog) error {
	notices := make(map[string]string, len(NoticeCodes()))
	for _, code := range NoticeCodes() {
		rendered, ok := catalog.Render(code, nil)
		if !ok {
			return fmt.Errorf("settlement notice %s has no visible user notice", code)
		}
		notices[code] = rendered.Message
	}
	m.notices = notices
	return nil
}

func (m *Service) blockedNotice(code string) *promptresult.CloseoutBlocked {
	return &promptresult.CloseoutBlocked{Code: code, Notice: m.notices[code]}
}

func (m *Service) readFailureSettlement() deferredTurnSettlement {
	return deferredTurnSettlement{
		disposition:     api.SessionIdleDispositionTurnError,
		closeoutBlocked: m.blockedNotice(ReadFailureCode),
	}
}

func (m *Service) exhaustedSettlement() deferredTurnSettlement {
	return deferredTurnSettlement{
		disposition:     api.SessionIdleDispositionCompleted,
		closeoutBlocked: m.blockedNotice(ContinuationExhaustedCode),
	}
}

// Hold settles a finished turn as held because its workflow could not be read.
// The session goes idle with the notice and stays open to its next wake.
func (m *Service) Hold(ctx context.Context, sessionID string) *promptresult.CloseoutBlocked {
	blocked := m.blockedNotice(WorkflowUnreadCode)
	stopping, err := m.gate.InProgress(ctx, sessionID)
	if err != nil {
		slog.ErrorContext(ctx, "read whether the chat of a held turn is stopping", "session_id", sessionID, "error", err)
	}
	if err != nil || !stopping {
		m.deferredTurnSettlement.putEntry(sessionID, deferredTurnSettlement{
			disposition:     api.SessionIdleDispositionCompleted,
			closeoutBlocked: blocked,
		})
	}
	return blocked
}

type deferredTurnSettlement struct {
	disposition        api.SessionIdleDisposition
	closeoutBlocked    *promptresult.CloseoutBlocked
	eligibility        *promptresult.EligibilityDisposition
	settleOnQuiescence bool
	hostTurn           bool
	turnID             string
	closeoutID         string
}

type deferredTurnSettlementStore struct {
	mu              sync.Mutex
	bySession       map[string]deferredTurnSettlement
	closeoutBlocked map[string]*promptresult.CloseoutBlocked
	eligibility     map[string]*promptresult.EligibilityDisposition
	retryRequested  map[string]bool
}

func (s *deferredTurnSettlementStore) noteEligibility(sessionID string, disp *promptresult.EligibilityDisposition) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.eligibility == nil {
		s.eligibility = make(map[string]*promptresult.EligibilityDisposition)
	}
	s.eligibility[sessionID] = disp
}

func (s *deferredTurnSettlementStore) peekEligibility(sessionID string) *promptresult.EligibilityDisposition {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eligibility[sessionID]
}

func (s *deferredTurnSettlementStore) clearEligibility(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.eligibility, sessionID)
}

func (s *deferredTurnSettlementStore) markRetry(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retryRequested == nil {
		s.retryRequested = make(map[string]bool)
	}
	s.retryRequested[sessionID] = true
}

func (s *deferredTurnSettlementStore) consumeRetry(sessionID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.retryRequested[sessionID] {
		return false
	}
	delete(s.retryRequested, sessionID)
	return true
}

func (s *deferredTurnSettlementStore) noteCloseoutBlocked(sessionID string, blocked *promptresult.CloseoutBlocked) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closeoutBlocked == nil {
		s.closeoutBlocked = make(map[string]*promptresult.CloseoutBlocked)
	}
	s.closeoutBlocked[sessionID] = blocked
}

func (s *deferredTurnSettlementStore) takeCloseoutBlocked(sessionID string) *promptresult.CloseoutBlocked {
	s.mu.Lock()
	defer s.mu.Unlock()
	blocked := s.closeoutBlocked[sessionID]
	delete(s.closeoutBlocked, sessionID)
	return blocked
}

func (s *deferredTurnSettlementStore) put(sessionID string, disposition api.SessionIdleDisposition) {
	s.putEntry(sessionID, deferredTurnSettlement{disposition: disposition})
}

func (s *deferredTurnSettlementStore) putEntry(sessionID string, entry deferredTurnSettlement) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bySession == nil {
		s.bySession = make(map[string]deferredTurnSettlement)
	}
	s.bySession[sessionID] = entry
}

func (s *deferredTurnSettlementStore) takeEntry(sessionID string) (deferredTurnSettlement, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, ok := s.bySession[sessionID]
	delete(s.bySession, sessionID)
	return entry, ok
}

func (s *deferredTurnSettlementStore) remove(sessionID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.bySession, sessionID)
	delete(s.closeoutBlocked, sessionID)
	delete(s.eligibility, sessionID)
	delete(s.retryRequested, sessionID)
}

// NoteEligibility records the turn's shared report eligibility disposition so
// Finish and SettlePending receive the exact same decision without
// reconstructing booleans.
//
// Deferred eligibility lifetime:
//   - Begin clears any prior turn's pending eligibility and closeoutBlocked state.
//   - NoteEligibility stores the versioned disposition produced at report
//     admission / durable promotion.
//   - Finish transfers eligibility into deferredTurnSettlement (readable via
//     Eligibility during OnTurnComplete and until SettlePending completes).
//   - SettlePending -> settleEntry consumes and clears the deferred entry.
//
// Publication / owed-delivery boundary:
//   - A CompletionReport is promoted to MessageVisibilityTranscript only if
//     CheckReportEligibility remains eligible and unstale immediately before
//     durable UpdateMessage. Any worker generation or progress mutation racing
//     before promotion aborts promotion and returns to work; any mutation after
//     promotion is independently owed through the durable outbox/wake path.
func (m *Service) NoteEligibility(sessionID string, disposition *promptresult.EligibilityDisposition) {
	if m != nil && disposition != nil {
		m.deferredTurnSettlement.noteEligibility(sessionID, disposition)
	}
}

// Eligibility returns the recorded eligibility disposition for sessionID, if any.
func (m *Service) Eligibility(sessionID string) *promptresult.EligibilityDisposition {
	if m == nil {
		return nil
	}
	m.deferredTurnSettlement.mu.Lock()
	defer m.deferredTurnSettlement.mu.Unlock()
	if disp := m.deferredTurnSettlement.eligibility[sessionID]; disp != nil {
		return disp
	}
	if entry, ok := m.deferredTurnSettlement.bySession[sessionID]; ok {
		return entry.eligibility
	}
	return nil
}

// NoteCloseoutBlocked records that the active turn settled as closeout_blocked
// so Finish and SettlePending keep the workflow resumable instead of failing the turn.
func (m *Service) NoteCloseoutBlocked(sessionID string, blocked *promptresult.CloseoutBlocked) {
	if m != nil && blocked != nil {
		m.deferredTurnSettlement.noteCloseoutBlocked(sessionID, blocked)
	}
}

func (m *Service) Begin(sessionID string, pendingKickIDs ...string) {
	if m != nil {
		m.deferredTurnSettlement.remove(sessionID)
		m.batch.BeginTurn(sessionID)
		m.runtime.BeginPromptTurn(sessionID, pendingKickIDs...)
	}
}

func (m *Service) End(sessionID string) {
	if m != nil {
		m.runtime.EndPromptTurn(sessionID)
	}
}

// Finish records the next visible-turn transition.
func (m *Service) Finish(ctx context.Context, sessionID string, promptFailed, hostTurn bool, closeoutID string) error {
	if m == nil {
		return nil
	}
	// Host cleanup ignores client cancellation.
	hostCtx := context.WithoutCancel(ctx)
	rt := m.runtime
	m.End(sessionID)
	closeoutBlocked := m.deferredTurnSettlement.takeCloseoutBlocked(sessionID)
	// Keep eligibility readable via m.Eligibility(sessionID) throughout
	// OnTurnComplete so wake/sleep admission observes the exact same
	// disposition without reconstructing booleans.
	eligibility := m.deferredTurnSettlement.peekEligibility(sessionID)
	stopping, err := m.gate.InProgress(hostCtx, sessionID)
	if err != nil {
		slog.ErrorContext(hostCtx, "read whether the chat of a finished turn is stopping", "session_id", sessionID, "error", err)
		m.deferredTurnSettlement.clearEligibility(sessionID)
		m.deferredTurnSettlement.putEntry(sessionID, m.readFailureSettlement())
		return nil
	}
	if stopping {
		m.deferredTurnSettlement.remove(sessionID)
		rt.CoordinatorLoop().Nudges.ClearPending(sessionID, api.WakeReasonTurnSettled)
		rt.Kicks().ClearPending(sessionID)
		return nil
	}
	if promptFailed {
		m.deferredTurnSettlement.clearEligibility(sessionID)
		m.deferredTurnSettlement.put(sessionID, m.Disposition(true))
		return nil
	}
	// A side reply answers a direct user question without settling the running
	// assignment: skip phase completion reconciliation, topology report delivery,
	// workflow disarm, and AssertSessionCompletion so the assignment's lease and
	// queued continuation remain intact.
	if eligibility.IsSideReply() {
		settlementFacts := m.buildTurnSettlementFacts(hostCtx, ctx, sessionID, hostTurn, closeoutID, eligibility)
		continuation := rt.CoordinatorLoop().Waits.OnTurnComplete(
			hostCtx, sessionID, settlementFacts,
		)
		m.deferredTurnSettlement.clearEligibility(sessionID)
		if continuation == loopwake.UserTurnContinues {
			m.deferredTurnSettlement.remove(sessionID)
			return nil
		}
		if continuation == loopwake.UserTurnContinuationExhausted {
			m.deferredTurnSettlement.putEntry(sessionID, m.exhaustedSettlement())
			return nil
		}
		// A side reply is never eligible for ordinary settlement, so it never
		// waits for quiescence.
		m.deferredTurnSettlement.putEntry(sessionID, deferredTurnSettlement{
			disposition: api.SessionIdleDispositionCompleted,
			eligibility: eligibility,
		})
		return nil
	}
	if m.workflows != nil {
		if err := m.workflows.Phases.ReconcileTurnCompletion(hostCtx, sessionID); err != nil {
			m.deferredTurnSettlement.clearEligibility(sessionID)
			return m.Failure(sessionID, fmt.Errorf("reconcile workflow turn completion: %w", err))
		}
	}
	if closeoutBlocked != nil {
		m.deferredTurnSettlement.clearEligibility(sessionID)
		m.batch.Reconcile(hostCtx, sessionID)
		m.batch.DisarmTerminal(hostCtx, sessionID)
		if m.workflows != nil {
			if err := m.workflows.Reports.MaybeDeliverTopologyReport(hostCtx, sessionID, closeoutID); err != nil {
				return m.Failure(sessionID, fmt.Errorf("deliver topology report: %w", err))
			}
			m.DisarmInactiveWorkflow(hostCtx, sessionID)
		}
		m.deferredTurnSettlement.putEntry(sessionID, deferredTurnSettlement{
			disposition:     api.SessionIdleDispositionCompleted,
			closeoutBlocked: closeoutBlocked,
			eligibility:     eligibility,
		})
		return nil
	}
	settlementFacts := m.buildTurnSettlementFacts(hostCtx, ctx, sessionID, hostTurn, closeoutID, eligibility)
	continuation := rt.CoordinatorLoop().Waits.OnTurnComplete(
		hostCtx, sessionID, settlementFacts,
	)
	m.deferredTurnSettlement.clearEligibility(sessionID)
	m.batch.Reconcile(hostCtx, sessionID)
	m.batch.DisarmTerminal(hostCtx, sessionID)
	if m.workflows != nil {
		if err := m.workflows.Reports.MaybeDeliverTopologyReport(hostCtx, sessionID, closeoutID); err != nil {
			return m.Failure(sessionID, fmt.Errorf("deliver topology report: %w", err))
		}
		m.DisarmInactiveWorkflow(hostCtx, sessionID)
	}
	if continuation == loopwake.UserTurnContinues {
		m.deferredTurnSettlement.remove(sessionID)
		return nil
	}
	if continuation == loopwake.UserTurnContinuationExhausted {
		m.deferredTurnSettlement.putEntry(sessionID, m.exhaustedSettlement())
		return nil
	}
	if continuation == loopwake.UserTurnReadFailed {
		m.deferredTurnSettlement.putEntry(sessionID, m.readFailureSettlement())
		return nil
	}
	if continuation == loopwake.UserTurnSettleOnQuiescence || continuation == loopwake.UserTurnStale || continuation == loopwake.UserTurnReportDelivered {
		m.deferredTurnSettlement.putEntry(sessionID, deferredTurnSettlement{
			disposition:        api.SessionIdleDispositionCompleted,
			eligibility:        eligibility,
			settleOnQuiescence: true,
			hostTurn:           hostTurn,
			turnID:             settlementFacts.TurnID,
			closeoutID:         closeoutID,
		})
		return nil
	}
	if m.workflows != nil {
		if err := m.workflows.Policy.AssertSessionCompletion(hostCtx, sessionID); err != nil {
			return m.Failure(sessionID, err)
		}
	}
	m.deferredTurnSettlement.putEntry(sessionID, deferredTurnSettlement{
		disposition: api.SessionIdleDispositionCompleted,
		eligibility: eligibility,
	})
	return nil
}

func (m *Service) Failure(sessionID string, turnErr error) error {
	m.deferredTurnSettlement.put(sessionID, m.Disposition(true))
	return turnErr
}

func (m *Service) Settle(ctx context.Context, sessionID string, disposition api.SessionIdleDisposition) error {
	return m.settleEntry(ctx, sessionID, deferredTurnSettlement{disposition: disposition})
}

// SettleBlocked reports exhausted read recovery unless a newer turn owns the session.
func (m *Service) SettleBlocked(ctx context.Context, sessionID string, disposition api.SessionIdleDisposition, code string) error {
	if m == nil || m.store == nil {
		return nil
	}
	entry := deferredTurnSettlement{disposition: disposition, closeoutBlocked: m.blockedNotice(code)}
	lock := m.prompt.Acquire(sessionID)
	if !lock.TryLock() {
		return nil
	}
	waits, err := m.settleBlockedLocked(ctx, sessionID, entry)
	lock.Unlock()
	if waits {
		return m.SettlePending(ctx, sessionID)
	}
	return err
}

// settleBlockedLocked leaves the settlement pending while it is not known
// whether the chat is stopping.
func (m *Service) settleBlockedLocked(ctx context.Context, sessionID string, entry deferredTurnSettlement) (waits bool, err error) {
	loop := m.runtime.CoordinatorLoop()
	if loop.Admission.PromptExecutionActive(sessionID) || loop.Turns.Active(sessionID) {
		return false, nil
	}
	stopping, err := m.gate.InProgress(ctx, sessionID)
	if err != nil {
		m.deferredTurnSettlement.putEntry(sessionID, entry)
		return true, err
	}
	if stopping {
		return false, nil
	}
	return false, m.settleEntry(ctx, sessionID, entry)
}

func (m *Service) settleEntry(ctx context.Context, sessionID string, entry deferredTurnSettlement) error {
	if m == nil || m.store == nil {
		return nil
	}
	disposition := entry.disposition
	if entry.closeoutBlocked == nil && !entry.eligibility.IsSideReply() && disposition == api.SessionIdleDispositionCompleted && m.workflows != nil {
		if err := m.workflows.Policy.AssertSessionCompletion(ctx, sessionID); err != nil {
			disposition = m.Disposition(true)
		}
	}
	if err := m.store.SetSessionStatus(ctx, sessionID, api.SessionStatusIdle); err != nil {
		return fmt.Errorf("mark user turn idle: %w", err)
	}
	m.publishIdle(ctx, sessionID, disposition, entry.closeoutBlocked)
	return nil
}

func (m *Service) publishIdle(ctx context.Context, sessionID string, disposition api.SessionIdleDisposition, blocked *promptresult.CloseoutBlocked) {
	m.deferredTurnSettlement.remove(sessionID)
	m.Clocks.SessionIdle(ctx, sessionID)
	messageOverride := ""
	if blocked != nil {
		messageOverride = blocked.Notice
	}
	m.status.PublishIdleWithMessage(ctx, sessionID, disposition, messageOverride)
	m.ReconcileSandbox(ctx, sessionID)
}

func (m *Service) SettlePending(ctx context.Context, sessionID string) error {
	if m == nil || m.store == nil {
		return nil
	}
	// Publish the settlement request before attempting acquisition so a concurrent
	// lock holder that is about to unlock cannot miss a quiescence notification.
	m.deferredTurnSettlement.markRetry(sessionID)
	return m.settlePendingLoop(ctx, sessionID)
}

// SettleAfterStop settles what waited because it was not known whether its own
// chat was the one stopping.
func (m *Service) SettleAfterStop(ctx context.Context) {
	m.awaitingStopEnd.Range(func(key, _ any) bool {
		sessionID := key.(string)
		if err := m.SettlePending(ctx, sessionID); err != nil {
			slog.ErrorContext(ctx, "settle a turn after a stop ended", "session_id", sessionID, "error", err)
		}
		return true
	})
}

func (m *Service) settlePendingLoop(ctx context.Context, sessionID string) error {
	lock := m.prompt.Acquire(sessionID)
	if !lock.TryLock() {
		return nil
	}
	err, keepChecking := m.settlePendingLocked(ctx, sessionID)
	lock.Unlock()
	return m.settlePendingAfterUnlock(ctx, sessionID, err, keepChecking)
}

func (m *Service) settlePendingAfterUnlock(ctx context.Context, sessionID string, err error, keepChecking bool) error {
	for {
		if !keepChecking || !m.deferredTurnSettlement.consumeRetry(sessionID) {
			return err
		}
		lock := m.prompt.Acquire(sessionID)
		if !lock.TryLock() {
			return nil
		}
		err, keepChecking = m.settlePendingLocked(ctx, sessionID)
		lock.Unlock()
	}
}

func (m *Service) settlePendingLocked(ctx context.Context, sessionID string) (err error, keepChecking bool) {
	m.deferredTurnSettlement.consumeRetry(sessionID)
	// Recorded before asking, so a stop that ends meanwhile settles this too.
	m.awaitingStopEnd.Store(sessionID, struct{}{})
	stopping, err := m.gate.InProgress(ctx, sessionID)
	if err != nil {
		return fmt.Errorf("read whether the chat is stopping: %w", err), true
	}
	m.awaitingStopEnd.Delete(sessionID)
	if stopping {
		m.deferredTurnSettlement.remove(sessionID)
		m.deferredWorkflowCompletions.Delete(sessionID)
		return nil, false
	}
	completedRun, completed, err := m.completedWorkflow(ctx, sessionID)
	if err != nil {
		return err, false
	}
	entry, ok := m.deferredTurnSettlement.takeEntry(sessionID)
	hadDeferred := ok
	if completed && !ok {
		entry, ok = deferredTurnSettlement{disposition: api.SessionIdleDispositionCompleted}, true
	}
	if !ok {
		return nil, false
	}
	loop := m.runtime.CoordinatorLoop()
	release, claimed := loop.Turns.BeginUserTurnSettlement(ctx, sessionID)
	if !claimed {
		if hadDeferred {
			m.deferredTurnSettlement.putEntry(sessionID, entry)
		}
		return nil, true
	}
	if completed {
		ready, err := loop.Subscriptions.CloseCompletedWorkflowWait(ctx, sessionID)
		if err != nil || !ready {
			release()
			if hadDeferred {
				m.deferredTurnSettlement.putEntry(sessionID, entry)
			}
			return err, false
		}
	}
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil {
		release()
		if hadDeferred {
			m.deferredTurnSettlement.putEntry(sessionID, entry)
		}
		return fmt.Errorf("read deferred user turn: %w", err), false
	}
	if sess.Status != api.SessionStatusBusy {
		if completed {
			m.deferredWorkflowCompletions.CompareAndDelete(sessionID, completedRun)
		}
		release()
		return nil, false
	}
	if entry.settleOnQuiescence {
		facts := m.buildTurnSettlementFacts(ctx, ctx, sessionID, entry.hostTurn, entry.closeoutID, entry.eligibility)
		facts.TurnID = entry.turnID
		if entry.eligibility != nil {
			m.deferredTurnSettlement.noteEligibility(sessionID, entry.eligibility)
		}
		continuation := loop.Waits.OnTurnComplete(ctx, sessionID, facts)
		m.deferredTurnSettlement.clearEligibility(sessionID)
		if continuation == loopwake.UserTurnReportDelivered {
			continuation = m.settleReport(ctx, sess, &entry, facts)
		}
		switch continuation {
		case loopwake.UserTurnReportDelivered:
			release()
			return nil, false
		case loopwake.UserTurnSettled:
		case loopwake.UserTurnContinuationExhausted:
			entry = m.exhaustedSettlement()
		case loopwake.UserTurnReadFailed:
			entry = m.readFailureSettlement()
		case loopwake.UserTurnStale:
			// The locked recheck could not establish completion.
			entry.disposition = m.Disposition(true)
		case loopwake.UserTurnSettleOnQuiescence:
			if hadDeferred {
				m.deferredTurnSettlement.putEntry(sessionID, entry)
			}
			release()
			return nil, true
		case loopwake.UserTurnContinues:
			release()
			return nil, false
		}
	}
	err = m.settleEntry(ctx, sessionID, entry)
	if err == nil && completed {
		m.deferredWorkflowCompletions.CompareAndDelete(sessionID, completedRun)
	}
	release()
	if err != nil {
		if hadDeferred {
			m.deferredTurnSettlement.putEntry(sessionID, entry)
		}
	}
	return err, false
}

// DisarmInactiveWorkflow drops the timer backstop of a session known to have no
// active workflow phase.
func (m *Service) DisarmInactiveWorkflow(ctx context.Context, sessionID string) {
	if m == nil || m.workflows == nil {
		return
	}
	if phase, err := m.workflows.Policy.CurrentPhase(ctx, sessionID); err != nil || phase != "" {
		return
	}
	m.runtime.CoordinatorLoop().Waits.DisarmTimerBackstop(ctx, sessionID)
}

// Drain re-enters prompts after releasing the session lock.
func (m *Service) Drain(ctx context.Context, sessionID string) error {
	if m == nil {
		return nil
	}
	hostCtx := context.WithoutCancel(ctx)
	m.runtime.DrainLoopPending(hostCtx, sessionID)
	return m.SettlePending(hostCtx, sessionID)
}

// BeginShutdown marks torn-down turns as interrupted.
func (m *Service) BeginShutdown() {
	if m == nil {
		return
	}
	m.engineStopping.Store(true)
}

func (m *Service) Disposition(promptFailed bool) api.SessionIdleDisposition {
	if !promptFailed {
		return api.SessionIdleDispositionCompleted
	}
	if m != nil && m.engineStopping.Load() {
		return api.SessionIdleDispositionInterrupted
	}
	return api.SessionIdleDispositionTurnError
}

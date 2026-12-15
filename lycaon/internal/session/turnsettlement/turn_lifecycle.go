package turnsettlement

import (
	"context"
	"fmt"
	"math"
	"sync"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/promptresult"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	ReadFailureCode   = "COORDINATOR_STATE_READ_UNKNOWN"
	ReadFailureNotice = "Coordinator state recovery failed after bounded retries; retry when storage is available."
)

func readFailureSettlement() deferredTurnSettlement {
	return deferredTurnSettlement{
		disposition:     api.SessionIdleDispositionTurnError,
		closeoutBlocked: &promptresult.CloseoutBlocked{Code: ReadFailureCode, Notice: ReadFailureNotice},
	}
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
	if m.gate.InProgress(hostCtx, sessionID) {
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
		entry := deferredTurnSettlement{
			disposition: api.SessionIdleDispositionCompleted,
			eligibility: eligibility,
		}
		if continuation == loopwake.UserTurnSettleOnQuiescence {
			entry.settleOnQuiescence = true
			entry.hostTurn = hostTurn
			entry.turnID = settlementFacts.TurnID
			entry.closeoutID = closeoutID
		}
		m.deferredTurnSettlement.putEntry(sessionID, entry)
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
	if continuation == loopwake.UserTurnReadFailed {
		m.deferredTurnSettlement.putEntry(sessionID, readFailureSettlement())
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

// SettleBlocked settles a session idle with a visible host notice when bounded
// continuation or read-recovery exhausts so the session never strands busy.
// If a newer turn is already active on the session, it leaves that turn intact.
func (m *Service) SettleBlocked(ctx context.Context, sessionID string, disposition api.SessionIdleDisposition, code, notice string) error {
	if m == nil || m.store == nil {
		return nil
	}
	if m.prompt != nil {
		lock := m.prompt.Acquire(sessionID)
		if !lock.TryLock() {
			return nil
		}
		defer lock.Unlock()
	}
	if m.gate != nil && m.gate.InProgress(ctx, sessionID) {
		return nil
	}
	if m.runtime != nil {
		loop := m.runtime.CoordinatorLoop()
		if loop.Admission.PromptExecutionActive(sessionID) || loop.Turns.Active(sessionID) {
			return nil
		}
	}
	return m.settleEntry(ctx, sessionID, deferredTurnSettlement{
		disposition: disposition,
		closeoutBlocked: &promptresult.CloseoutBlocked{
			Code:   code,
			Notice: notice,
		},
	})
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
		if err != nil || !keepChecking || !m.deferredTurnSettlement.consumeRetry(sessionID) {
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
	if m.gate.InProgress(ctx, sessionID) {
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
			continuation = m.settleReport(ctx, sess, entry, facts)
		}
		switch continuation {
		case loopwake.UserTurnReportDelivered:
			release()
			return nil, false
		case loopwake.UserTurnSettled:
		case loopwake.UserTurnReadFailed:
			entry = readFailureSettlement()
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

// Active workflow phases keep the timer backstop armed.
func (m *Service) DisarmInactiveWorkflow(ctx context.Context, sessionID string) {
	if m == nil || m.workflows == nil {
		return
	}
	if m.workflows.Policy.CurrentPhase(ctx, sessionID) != "" {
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

func (m *Service) buildTurnSettlementFacts(
	hostCtx, turnCtx context.Context,
	sessionID string,
	hostTurn bool,
	closeoutID string,
	eligibility *promptresult.EligibilityDisposition,
) loopwake.TurnSettlementFacts {
	origin := loopwake.TurnOriginUser
	if hostTurn {
		origin = loopwake.TurnOriginHost
	}
	facts := loopwake.TurnSettlementFacts{
		Origin:     origin,
		TurnID:     actionoutcome.CurrentTurn(turnCtx).ID(),
		CloseoutID: closeoutID,
	}
	if eligibility != nil {
		settled := eligibility.AllowsOrdinaryCompletion()
		facts.OrdinarySettled = &settled
		facts.SideReply = eligibility.IsSideReply()
		facts.ReportedBlocker = closeoutID != "" && eligibility.AllowsBlockedReport()
		facts.HasLiveDependency = eligibility.HasLiveDependency()
		if eligibility.PendingProgressCount > 0 {
			facts.OpenRequiredProgress = true
		}
		if eligibility.RunID != "" {
			facts.RunID = eligibility.RunID
		}
		if eligibility.IntentID != "" {
			facts.IntentID = eligibility.IntentID
		}
		if eligibility.Status == promptresult.EligibilityStatusUnknown &&
			eligibility.BlockReason == string(workeroutcomes.EligibilityBlockUnknownProgressRead) {
			facts.ProgressReadUnknown = true
		}
		if eligibility.Status != promptresult.EligibilityStatusUnspecified {
			facts.ObservedWorkerGeneration = eligibility.WorkerGeneration
			facts.HasObservedWorkerGeneration = true
		}
	}
	if m == nil || m.progress == nil {
		return facts
	}
	rootID := sessionID
	if m.store != nil {
		rootID = sessiontree.RootID(hostCtx, m.store, sessionID)
	}
	snap, err := m.progress.Snapshot(hostCtx, rootID)
	if err != nil {
		facts.ProgressReadUnknown = true
		return facts
	}
	facts.ProgressSessionID = rootID
	v := snap.DocumentVersion()
	if v > math.MaxInt64 {
		facts.ProgressReadUnknown = true
		return facts
	}
	snapVer := int64(v)
	facts.ProgressVersion = snapVer
	facts.HasProgressVersion = true
	facts.ReportedBlocker = facts.ReportedBlocker && eligibility.ProgressVersion == snapVer && snap.HasOpenSteps()
	if snap.HasOpenSteps() {
		facts.OpenRequiredProgress = true
	}
	if snap.RunID != "" && facts.RunID == "" {
		facts.RunID = snap.RunID
	}
	if eligibility != nil && eligibility.Status != promptresult.EligibilityStatusUnspecified &&
		eligibility.AllowsOrdinaryCompletion() && eligibility.ProgressVersion != snapVer {
		facts.ProgressVersion = eligibility.ProgressVersion
		notSettled := false
		facts.OrdinarySettled = &notSettled
	}
	return facts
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

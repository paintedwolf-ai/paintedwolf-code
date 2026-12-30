package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
)

// Registration already committed. A failed second read cannot revoke that
// receipt. Retry through the deadline heap with fresh cursors and backoff.
func replayAfterSubscription(ctx context.Context, s *Store, reg Registration) {
	if err := replayProducerFacts(ctx, s, reg); err != nil {
		s.scheduleWatchReplay(ctx, reg.WatchID, err)
	}
}

func (s *Store) scheduleWatchReplay(ctx context.Context, watchID string, err error) {
	if !s.Configured() || strings.TrimSpace(watchID) == "" || err == nil || isNonRetryableError(err) {
		return
	}
	s.scheduleDeadlineRetry(ctx, DeadlineEntry{Key: DeadlineKey{Kind: KindProducerReplay, ID: watchID}}, err)
}

// ScheduleSessionReplay schedules producer-fact replay for every live watch in
// sessionID when reading live facts or watch registrations failed.
func (s *Store) ScheduleSessionReplay(ctx context.Context, sessionID string, err error) {
	if !s.Configured() || strings.TrimSpace(sessionID) == "" || err == nil || isNonRetryableError(err) {
		return
	}
	s.scheduleDeadlineRetry(ctx, DeadlineEntry{Key: DeadlineKey{Kind: KindSessionReplay, ID: strings.TrimSpace(sessionID)}}, err)
}

func retrySessionProducerFacts(ctx context.Context, s *Store, sessionID string) error {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+registrationColumns+` FROM watch_registrations WHERE session_id=? AND (state='live' OR (state='terminal' AND slot_released=0 AND cursors_json LIKE '%decision_status:%')) ORDER BY seq ASC`,
		sessionID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var regs []Registration
	for rows.Next() {
		reg, sErr := scanRegistration(rows)
		if sErr != nil {
			return sErr
		}
		regs = append(regs, reg)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	for _, reg := range regs {
		replayAfterSubscription(ctx, s, reg)
	}
	return nil
}

func (s *Store) markPlainWokenJob(jobID string) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return
	}
	s.plainWokenJobsMu.Lock()
	if s.plainWokenJobs == nil {
		s.plainWokenJobs = make(map[string]struct{})
	}
	s.plainWokenJobs[jobID] = struct{}{}
	s.plainWokenJobsMu.Unlock()
}

func (s *Store) isPlainWokenJob(jobID string) bool {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return false
	}
	s.plainWokenJobsMu.Lock()
	_, ok := s.plainWokenJobs[jobID]
	s.plainWokenJobsMu.Unlock()
	return ok
}

func retryProducerFacts(ctx context.Context, s *Store, watchID string) error {
	reg, err := scanRegistration(s.db.QueryRowContext(ctx, `SELECT `+registrationColumns+` FROM watch_registrations WHERE watch_id=? AND slot_released=0`, watchID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return replayProducerFacts(ctx, s, reg)
}

// Subscribe first, then replay producer facts through the same deduplication
// and presentation boundary that accepts live notifications.
func replayProducerFacts(ctx context.Context, s *Store, reg Registration) error {
	if reg.Lifecycle.State != StateLive {
		if len(extractDecisionStatusMap(reg.Cursors)) == 0 {
			return nil
		}
		snap, ok, err := lookupCoordinatorState(s, ctx, reg.Owner.SessionID)
		if err != nil || !ok {
			return err
		}
		return reconcileDecisionStatus(ctx, s, reg, snap)
	}
	if expiredAgent(reg, s.clock.Now()) {
		return expireWatch(ctx, s, reg.WatchID, s.clock.Now())
	}
	req := RegisterRequest{Owner: reg.Owner, Conditions: reg.Conditions, Cursors: reg.Cursors, Repeat: reg.Lifecycle.Repeat}
	facts, err := collectInitialProcessMatches(ctx, s, req)
	if err != nil {
		return err
	}
	for _, fact := range facts {
		handle, _ := fact.Evidence["handle"].(string)
		var decision PresentationDecision
		_, matched, err := recordObservation(ctx, s, reg.WatchID, fact, map[string]string{"process_done:" + handle: fact.OccurrenceID}, &decision)
		if err != nil {
			return err
		}
		if matched {
			if decision.TransferredKick {
				notifyProcessKickTransfer(s, reg.Owner.SessionID, handle)
			}
			notifyProcessObserve(s, reg.Owner.SessionID, handle)
			if !req.Repeat {
				return nil
			}
		}
	}
	for _, condition := range reg.Conditions {
		if condition.Kind == "process_output" {
			if err := reconcileOutput(ctx, s, reg, strings.TrimSpace(condition.Handle)); err != nil {
				return err
			}
		}
	}
	if reg.Owner.Kind == OwnerSession && needsCoordinatorFacts(reg.Conditions) {
		snap, ok, err := lookupCoordinatorState(s, ctx, reg.Owner.SessionID)
		if err != nil {
			return err
		}
		if ok {
			if err := replayCoordinatorFacts(ctx, s, reg, snap); err != nil {
				return err
			}
		}
	}
	if hasStandingSourceCondition(reg.Conditions) {
		_, err = reconcileSourceWatchByID(s, ctx, reg.WatchID)
	}
	return err
}

func replayCoordinatorFacts(ctx context.Context, s *Store, reg Registration, snap WorkerWatchStateSnapshot) error {
	filteredSnap := snap
	if len(snap.SettledWorkers) > 0 {
		kept := make([]SettledWorkerFact, 0, len(snap.SettledWorkers))
		for _, w := range snap.SettledWorkers {
			if !s.isPlainWokenJob(w.JobID) {
				kept = append(kept, w)
			}
		}
		filteredSnap.SettledWorkers = kept
	}
	req := RegisterRequest{Owner: reg.Owner, Conditions: reg.Conditions, Cursors: reg.Cursors, Repeat: true}
	facts, _ := coordinatorSnapshotMatches(req, filteredSnap, true)
	for _, fact := range facts {
		var cursors map[string]string
		if fact.Outcome == WorkerOutcomeNeedsDecision {
			handle, _ := fact.Evidence["worker"].(string)
			cursors = map[string]string{decisionStatusCursorKey(handle): decisionStatusOpen}
		}
		if _, matched, err := recordObservation(ctx, s, reg.WatchID, fact, cursors, &PresentationDecision{}); err != nil || (matched && !reg.Lifecycle.Repeat) {
			return err
		}
	}
	stateEvent := WorkerWatchEvent{
		Kind:                     "state",
		AllWorkersIdle:           snap.HasWorkerCycle && snap.AllWorkersIdle,
		OverlayPromotePending:    snap.OverlayPromotePending,
		WholeSetUnknown:          snap.WholeSetInterruptReason == workeroutcomes.WaitInterruptUnknown,
		WholeSetInterruptReason:  snap.WholeSetInterruptReason,
		WholeSetInterruptHandles: snap.WholeSetInterruptHandles,
		ParentGeneration:         snap.ParentGeneration,
		HasParentGeneration:      snap.HasParentGeneration,
	}
	for i, cond := range reg.Conditions {
		switch cond.Kind {
		case awaitstore.AllWorkersIdle:
			matched, err := evaluateAllWorkersIdleEvent(s, ctx, reg, i, stateEvent)
			if err != nil || (matched && !reg.Lifecycle.Repeat) {
				return err
			}
		case awaitstore.OverlayPromotePending:
			if _, err := evaluateLevelCondition(s, ctx, reg, i, cond.Kind, stateEvent.OverlayPromotePending); err != nil {
				return err
			}
		}
	}
	return reconcileDecisionStatus(ctx, s, reg, snap)
}

func reconcileDecisionStatus(ctx context.Context, s *Store, reg Registration, snap WorkerWatchStateSnapshot) error {
	open := make(map[string]bool)
	for _, decision := range snap.OpenDecisions {
		open[nonEmptyHandle(decision.WorkerHandle, decision.JobID)] = true
	}
	for handle, status := range extractDecisionStatusMap(reg.Cursors) {
		if status == decisionStatusOpen && !open[handle] {
			if err := closeDecisionStatus(ctx, s, reg.Owner.SessionID, reg.WatchID, handle, decisionStatusClosed); err != nil {
				return err
			}
		}
	}
	return nil
}

func readRegistrationReceipt(ctx context.Context, s *Store, watchID string) (RegisterReceipt, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RegisterReceipt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	reg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	if err != nil {
		return RegisterReceipt{}, fmt.Errorf("read subscribed watch: %w", err)
	}
	pending, err := countPendingMatchesTx(ctx, tx, watchID)
	if err != nil {
		return RegisterReceipt{}, err
	}
	receipt := buildRegisterReceipt(reg, pending)
	if reg.Lifecycle.State == StateTerminal && pending == 0 {
		receipt.State = string(StateTerminal)
	}
	return receipt, nil
}

func hasReplaySource(conditions []awaitstore.Condition) bool {
	for _, c := range conditions {
		if c.Kind == ConditionProcessDone || c.Kind == "process_output" {
			return true
		}
	}
	return needsCoordinatorFacts(conditions) || hasStandingSourceCondition(conditions)
}

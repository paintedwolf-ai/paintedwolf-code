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
		_ = s.retryDeadline(ctx, DeadlineEntry{Key: DeadlineKey{Kind: KindProducerReplay, ID: reg.WatchID}}, err)
	}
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
		return closeAnsweredDecisions(ctx, s, reg.Owner.SessionID, reg.WatchID)
	}
	if expiredAgent(reg, s.clock.Now()) {
		return expireWatch(ctx, s, reg.WatchID, s.clock.Now())
	}
	req := RegisterRequest{Owner: reg.Owner, Conditions: reg.Conditions, Cursors: reg.Cursors, Repeat: reg.Lifecycle.Repeat}
	// A producer that cannot answer keeps nothing from the others.
	var failed []error
	facts, err := collectInitialProcessMatches(ctx, s, req)
	failed = append(failed, err)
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
			failed = append(failed, reconcileOutput(ctx, s, reg, strings.TrimSpace(condition.Handle)))
		}
	}
	if reg.Owner.Kind == OwnerSession && needsCoordinatorFacts(reg.Conditions) {
		snap, ok, err := lookupCoordinatorState(s, ctx, reg.Owner.SessionID)
		if err == nil && ok {
			err = replayCoordinatorFacts(ctx, s, reg, snap)
		}
		failed = append(failed, err)
	}
	if hasStandingSourceCondition(reg.Conditions) {
		_, err := reconcileSourceWatchByID(s, ctx, reg.WatchID)
		failed = append(failed, err)
	}
	return errors.Join(failed...)
}

func replayCoordinatorFacts(ctx context.Context, s *Store, reg Registration, snap WorkerWatchStateSnapshot) error {
	req := RegisterRequest{Owner: reg.Owner, Conditions: reg.Conditions, Cursors: reg.Cursors, Repeat: true}
	facts, _ := coordinatorSnapshotMatches(req, snap, true)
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
	return closeAnsweredDecisions(ctx, s, reg.Owner.SessionID, reg.WatchID)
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

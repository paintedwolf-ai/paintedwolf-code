package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

const (
	wholeSetInterruptUnknown            = "unknown"
	wholeSetInterruptDecision           = "decision_pending"
	wholeSetInterruptPrerequisiteAction = "prerequisite_action_required"
	maxWatchGenerationAttempts          = 4
)

func verifyWatchParentGenerationTx(ctx context.Context, tx *sql.Tx, guard *awaitstore.ParentGenerationGuard) error {
	if guard == nil || strings.TrimSpace(guard.ParentSessionID) == "" {
		return nil
	}
	current, err := workerrecords.ParentGenerationFromTx(ctx, tx, guard.ParentSessionID)
	if err != nil {
		return err
	}
	if current != guard.Expected {
		return awaitstore.ErrGenerationMismatch
	}
	return nil
}

func commitRegisteredWatchTx(
	ctx context.Context,
	s *Store,
	normalized RegisterRequest,
	now time.Time,
	initialMatches []MatchInput,
) (RegisterReceipt, Registration, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if stopped, err := isStoppedTx(ctx, tx, normalized.Owner.SessionID); err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	} else if stopped {
		return RegisterReceipt{}, Registration{}, false, ErrSessionStopped
	}
	for _, m := range initialMatches {
		if err := verifyWatchParentGenerationTx(ctx, tx, m.ParentGenerationGuard); err != nil {
			return RegisterReceipt{}, Registration{}, false, err
		}
	}
	receipt, reg, replayed, err := registerWatchTx(ctx, tx, normalized, now, initialMatches)
	if err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	if !replayed {
		publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision)
	}
	if err := tx.Commit(); err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	return receipt, reg, replayed, nil
}

func initialAllWorkersIdleMatch(sessionID string, snap WorkerWatchStateSnapshot, altIdx int) (MatchInput, map[string]string, bool) {
	var guard *awaitstore.ParentGenerationGuard
	if snap.HasParentGeneration && strings.TrimSpace(sessionID) != "" {
		guard = &awaitstore.ParentGenerationGuard{
			ParentSessionID: strings.TrimSpace(sessionID),
			Expected:        snap.ParentGeneration,
		}
	}
	switch strings.TrimSpace(snap.WholeSetInterruptReason) {
	case wholeSetInterruptUnknown:
		return MatchInput{}, nil, false
	case wholeSetInterruptDecision:
		return MatchInput{
			SourceKind:            "worker_decision_needed",
			OccurrenceID:          fmt.Sprintf("all_workers_idle_interrupt:%d:decision:%s", altIdx, strings.Join(snap.WholeSetInterruptHandles, ",")),
			Outcome:               wholeSetInterruptDecision,
			ParentGenerationGuard: guard,
			Evidence: map[string]any{
				"kind":    "worker_decision_needed",
				"outcome": wholeSetInterruptDecision,
				"workers": snap.WholeSetInterruptHandles,
			},
		}, nil, true
	case wholeSetInterruptPrerequisiteAction:
		return MatchInput{
			SourceKind:            wholeSetInterruptPrerequisiteAction,
			OccurrenceID:          fmt.Sprintf("all_workers_idle_interrupt:%d:prerequisite:%s", altIdx, strings.Join(snap.WholeSetInterruptHandles, ",")),
			Outcome:               wholeSetInterruptPrerequisiteAction,
			ParentGenerationGuard: guard,
			Evidence: map[string]any{
				"kind":    wholeSetInterruptPrerequisiteAction,
				"outcome": wholeSetInterruptPrerequisiteAction,
				"workers": snap.WholeSetInterruptHandles,
			},
		}, nil, true
	}
	if !snap.HasWorkerCycle || !snap.AllWorkersIdle {
		return MatchInput{}, nil, false
	}
	return MatchInput{
			SourceKind:            "all_workers_idle",
			OccurrenceID:          fmt.Sprintf("all_workers_idle:%d:ep1", altIdx),
			Outcome:               "satisfied",
			ParentGenerationGuard: guard,
			Evidence:              map[string]any{"kind": "all_workers_idle"},
		}, map[string]string{
			levelArmedCursorKey("all_workers_idle", altIdx):   "false",
			levelEpisodeCursorKey("all_workers_idle", altIdx): "1",
		}, true
}

func evaluateAllWorkersIdleEvent(s *Store, ctx context.Context, owner Owner, reg Registration, altIdx int, ev WorkerWatchEvent) (bool, error) {
	reason := strings.TrimSpace(ev.WholeSetInterruptReason)
	if ev.WholeSetUnknown || reason == wholeSetInterruptUnknown {
		return false, nil
	}
	var guard *awaitstore.ParentGenerationGuard
	if ev.HasParentGeneration && strings.TrimSpace(owner.SessionID) != "" {
		guard = &awaitstore.ParentGenerationGuard{
			ParentSessionID: strings.TrimSpace(owner.SessionID),
			Expected:        ev.ParentGeneration,
		}
	}
	if reason == wholeSetInterruptDecision || reason == wholeSetInterruptPrerequisiteAction {
		// Whole-set is not satisfied; re-arm the idle level cursor if disarmed
		// and surface the priority interrupt reason instead of fabricating idle.
		if _, err := evaluateLevelCondition(s, ctx, reg, altIdx, "all_workers_idle", false); err != nil {
			return false, err
		}
		sourceKind := wholeSetInterruptPrerequisiteAction
		if reason == wholeSetInterruptDecision {
			sourceKind = "worker_decision_needed"
		}
		occID := fmt.Sprintf("all_workers_idle_interrupt:%s:%s:%s", reason, strings.TrimSpace(ev.JobID), strings.Join(ev.WholeSetInterruptHandles, ","))
		ok, err := claimAndRecordSessionWatch(s, ctx, owner, reg.WatchID, occID, MatchInput{
			SourceKind:            sourceKind,
			OccurrenceID:          occID,
			Outcome:               reason,
			ParentGenerationGuard: guard,
			Evidence: map[string]any{
				"kind":    sourceKind,
				"outcome": reason,
				"workers": ev.WholeSetInterruptHandles,
			},
		})
		if errors.Is(err, awaitstore.ErrGenerationMismatch) {
			return false, nil
		}
		return ok, err
	}
	if !ev.AllWorkersIdle {
		return evaluateLevelCondition(s, ctx, reg, altIdx, "all_workers_idle", false)
	}
	armedKey := levelArmedCursorKey("all_workers_idle", altIdx)
	epKey := levelEpisodeCursorKey("all_workers_idle", altIdx)
	if reg.Cursors[armedKey] == "false" {
		return false, nil
	}
	ep, _ := strconv.Atoi(reg.Cursors[epKey])
	ep++
	occID := fmt.Sprintf("all_workers_idle:%d:ep%d", altIdx, ep)
	_, ok, err := s.RecordMatch(ctx, reg.WatchID, MatchInput{
		SourceKind:            "all_workers_idle",
		OccurrenceID:          occID,
		Outcome:               "satisfied",
		ParentGenerationGuard: guard,
		Evidence:              map[string]any{"kind": "all_workers_idle"},
	}, map[string]string{
		armedKey: "false",
		epKey:    strconv.Itoa(ep),
	})
	if errors.Is(err, awaitstore.ErrGenerationMismatch) {
		return false, nil
	}
	return ok, err
}

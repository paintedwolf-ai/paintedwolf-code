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
	current, err := awaitstore.ParentGenerationFromTx(ctx, tx, guard.ParentSessionID)
	if err != nil {
		return err
	}
	if current != guard.Expected {
		return awaitstore.ErrGenerationMismatch
	}
	return nil
}

func updateWatchCursorIfGeneration(
	s *Store,
	ctx context.Context,
	watchID, key, val string,
	guard *awaitstore.ParentGenerationGuard,
) error {
	if guard == nil || strings.TrimSpace(guard.ParentSessionID) == "" {
		return updateWatchCursor(s, ctx, watchID, key, val)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyWatchParentGenerationTx(ctx, tx, guard); err != nil {
		return err
	}
	nowStr := s.clock.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_registrations SET cursors_json = json_set(cursors_json, ?, ?), updated_at = ? WHERE watch_id = ? AND state IN ('live', 'enabled')`,
		"$."+key, val, nowStr, watchID); err != nil {
		return err
	}
	return tx.Commit()
}

func currentParentGenerationMatches(s *Store, ctx context.Context, guard *awaitstore.ParentGenerationGuard) (bool, error) {
	if guard == nil || strings.TrimSpace(guard.ParentSessionID) == "" {
		return true, nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := awaitstore.ParentGenerationFromTx(ctx, tx, guard.ParentSessionID)
	if err != nil {
		return false, err
	}
	return current == guard.Expected, nil
}

func commitRegisteredWatchTx(
	ctx context.Context,
	s *Store,
	normalized RegisterRequest,
	now time.Time,
	initialMatches []MatchInput,
	coordGuard *awaitstore.ParentGenerationGuard,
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
	if err := verifyWatchParentGenerationTx(ctx, tx, coordGuard); err != nil {
		return RegisterReceipt{}, Registration{}, false, err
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
		if err := reserveSampledAlternatives(ctx, tx, reg.Conditions); err != nil {
			return RegisterReceipt{}, Registration{}, false, err
		}
		if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision); err != nil {
			return RegisterReceipt{}, Registration{}, false, err
		}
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
	match := MatchInput{
		SourceKind:            "all_workers_idle",
		OccurrenceID:          fmt.Sprintf("all_workers_idle:%d:ep1", altIdx),
		Outcome:               "satisfied",
		ParentGenerationGuard: guard,
		Evidence:              map[string]any{"kind": "all_workers_idle"},
	}
	cursors := map[string]string{
		levelArmedCursorKey("all_workers_idle", altIdx):   "false",
		levelEpisodeCursorKey("all_workers_idle", altIdx): "1",
	}
	return match, cursors, true
}

func claimAndRecordGuardedWatch(
	s *Store,
	ctx context.Context,
	owner Owner,
	watchID, occ string,
	input MatchInput,
	cursorUpdates map[string]string,
) (bool, error) {
	if matches, err := currentParentGenerationMatches(s, ctx, input.ParentGenerationGuard); err != nil {
		return false, err
	} else if !matches {
		return false, awaitstore.ErrGenerationMismatch
	}
	if occ != "" {
		dec, err := ClaimPresentation(ctx, s, owner, occ, ClaimWatchEvidence, false, "")
		if err != nil {
			return false, err
		}
		if dec.AlreadyAdmitted {
			input.RetainedRef = dec.ExistingReceiptID
			return recordAlreadyAdmittedMatch(s, ctx, watchID, input, cursorUpdates, dec.ExistingReceiptID)
		}
		if !dec.Granted {
			return false, nil
		}
	}
	_, ok, err := s.RecordMatch(ctx, watchID, input, cursorUpdates)
	return ok, err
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
	armedKey := levelArmedCursorKey("all_workers_idle", altIdx)
	if reason == wholeSetInterruptDecision || reason == wholeSetInterruptPrerequisiteAction {
		// Rearm the idle level cursor atomically inside the generation-guarded
		// interrupt match transaction so a delayed stale interrupt can neither
		// rearm the cursor nor emit a stale match.
		var cursorUpdates map[string]string
		if reg.Cursors[armedKey] == "false" {
			cursorUpdates = map[string]string{armedKey: "true"}
		}
		sourceKind := wholeSetInterruptPrerequisiteAction
		if reason == wholeSetInterruptDecision {
			sourceKind = "worker_decision_needed"
		}
		occID := fmt.Sprintf("all_workers_idle_interrupt:%s:%s:%s", reason, strings.TrimSpace(ev.JobID), strings.Join(ev.WholeSetInterruptHandles, ","))
		ok, err := claimAndRecordGuardedWatch(s, ctx, owner, reg.WatchID, occID, MatchInput{
			SourceKind:            sourceKind,
			OccurrenceID:          occID,
			Outcome:               reason,
			ParentGenerationGuard: guard,
			Evidence: map[string]any{
				"kind":    sourceKind,
				"outcome": reason,
				"workers": ev.WholeSetInterruptHandles,
			},
		}, cursorUpdates)
		if errors.Is(err, awaitstore.ErrGenerationMismatch) {
			return false, nil
		}
		return ok, err
	}
	if !ev.AllWorkersIdle {
		if reg.Cursors[armedKey] == "false" {
			if err := updateWatchCursorIfGeneration(s, ctx, reg.WatchID, armedKey, "true", guard); err != nil {
				if errors.Is(err, awaitstore.ErrGenerationMismatch) {
					return false, nil
				}
				return false, err
			}
		}
		return false, nil
	}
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

package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
)

const maxWatchGenerationAttempts = 4

// wholeSetInterruptSourceKind names the match a whole-set interrupt records.
func wholeSetInterruptSourceKind(reason workeroutcomes.WaitInterruptReason) string {
	if reason == workeroutcomes.WaitInterruptDecision {
		return "worker_decision_needed"
	}
	return string(reason)
}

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

func levelInterruptSigCursorKey(altIdx int) string {
	return fmt.Sprintf("level:all_workers_idle:int_sig:%d", altIdx)
}

func levelInterruptEpCursorKey(altIdx int) string {
	return fmt.Sprintf("level:all_workers_idle:int_ep:%d", altIdx)
}

func wholeSetInterruptSignature(reason workeroutcomes.WaitInterruptReason, handles []string) string {
	clean := make([]string, 0, len(handles))
	for _, h := range handles {
		if trimmed := strings.TrimSpace(h); trimmed != "" {
			clean = append(clean, trimmed)
		}
	}
	slices.Sort(clean)
	clean = slices.Compact(clean)
	return string(reason) + ":" + strings.Join(clean, ",")
}

const wholeSetInterruptPrefix = "all_workers_idle_interrupt:"

// wholeSetInterruptOccurrenceID counts the interrupts of one watch; two watches
// can give different interrupts the same id.
func wholeSetInterruptOccurrenceID(altIdx, ep int, sig string) string {
	return fmt.Sprintf("%s%d:ep%d:%s", wholeSetInterruptPrefix, altIdx, ep, sig)
}

func isWholeSetInterrupt(occurrenceID string) bool {
	return strings.HasPrefix(occurrenceID, wholeSetInterruptPrefix)
}

func updateWatchCursorsIfGeneration(
	s *Store,
	ctx context.Context,
	watchID string,
	updates map[string]string,
	guard *awaitstore.ParentGenerationGuard,
) error {
	if len(updates) == 0 {
		return nil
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
	for key, val := range updates {
		if _, err := tx.ExecContext(ctx, updateWatchCursorSQL, "$."+key, val, nowStr, watchID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func commitRegisteredWatchTx(
	ctx context.Context,
	s *Store,
	normalized RegisterRequest,
	now time.Time,
	initialMatches []MatchInput,
	coordGuard *awaitstore.ParentGenerationGuard,
	sourceLostOnInit bool,
) (RegisterReceipt, Registration, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if stopped, err := SessionStoppedTx(ctx, tx, normalized.Owner.SessionID); err != nil {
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
	receipt, reg, replayed, err := registerWatchTx(ctx, tx, normalized, now, initialMatches, sourceLostOnInit)
	if err != nil {
		return RegisterReceipt{}, Registration{}, false, err
	}
	if !replayed {
		if reg.Lifecycle.State == StateLive {
			if err := reserveSampledAlternatives(ctx, tx, reg.Conditions); err != nil {
				return RegisterReceipt{}, Registration{}, false, err
			}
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
	switch reason := snap.WholeSetInterruptReason; reason {
	case workeroutcomes.WaitInterruptNone:
	case workeroutcomes.WaitInterruptDecision, workeroutcomes.WaitInterruptPrerequisiteAction:
		sourceKind := wholeSetInterruptSourceKind(reason)
		sig := wholeSetInterruptSignature(reason, snap.WholeSetInterruptHandles)
		return MatchInput{
				SourceKind:            sourceKind,
				OccurrenceID:          wholeSetInterruptOccurrenceID(altIdx, 1, sig),
				Outcome:               awaitstore.Outcome(reason),
				ParentGenerationGuard: guard,
				Evidence: map[string]any{
					"kind":    sourceKind,
					"outcome": string(reason),
					"workers": snap.WholeSetInterruptHandles,
				},
			}, map[string]string{
				levelInterruptSigCursorKey(altIdx): sig,
				levelInterruptEpCursorKey(altIdx):  "1",
			}, true
	default:
		// Unknown and undeclared reasons never certify the set.
		return MatchInput{}, nil, false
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

func evaluateAllWorkersIdleEvent(s *Store, ctx context.Context, reg Registration, altIdx int, ev WorkerWatchEvent) (bool, error) {
	reason := ev.WholeSetInterruptReason
	if ev.WholeSetUnknown {
		return false, nil
	}
	switch reason {
	case workeroutcomes.WaitInterruptNone, workeroutcomes.WaitInterruptDecision, workeroutcomes.WaitInterruptPrerequisiteAction:
	default:
		// Unknown and undeclared reasons never certify the set.
		return false, nil
	}
	var guard *awaitstore.ParentGenerationGuard
	if ev.HasParentGeneration && strings.TrimSpace(reg.Owner.SessionID) != "" {
		guard = &awaitstore.ParentGenerationGuard{
			ParentSessionID: strings.TrimSpace(reg.Owner.SessionID),
			Expected:        ev.ParentGeneration,
		}
	}
	armedKey := levelArmedCursorKey("all_workers_idle", altIdx)
	intSigKey := levelInterruptSigCursorKey(altIdx)
	intEpKey := levelInterruptEpCursorKey(altIdx)
	if reason != workeroutcomes.WaitInterruptNone {
		sig := wholeSetInterruptSignature(reason, ev.WholeSetInterruptHandles)
		if reg.Cursors[intSigKey] == sig {
			return false, nil
		}
		intEp, _ := strconv.Atoi(reg.Cursors[intEpKey])
		intEp++
		// Rearm the idle level cursor atomically inside the generation-guarded
		// interrupt match transaction so a delayed stale interrupt can neither
		// rearm the cursor nor emit a stale match.
		cursorUpdates := map[string]string{
			intSigKey: sig,
			intEpKey:  strconv.Itoa(intEp),
		}
		if reg.Cursors[armedKey] == "false" {
			cursorUpdates[armedKey] = "true"
		}
		sourceKind := wholeSetInterruptSourceKind(reason)
		occID := wholeSetInterruptOccurrenceID(altIdx, intEp, sig)
		_, ok, err := s.RecordMatch(ctx, reg.WatchID, MatchInput{
			SourceKind:            sourceKind,
			OccurrenceID:          occID,
			Outcome:               awaitstore.Outcome(reason),
			ParentGenerationGuard: guard,
			Evidence: map[string]any{
				"kind":    sourceKind,
				"outcome": string(reason),
				"workers": ev.WholeSetInterruptHandles,
			},
		}, cursorUpdates)
		if errors.Is(err, awaitstore.ErrGenerationMismatch) {
			return false, nil
		}
		return ok, err
	}
	if !ev.AllWorkersIdle {
		cursorUpdates := map[string]string{}
		if reg.Cursors[armedKey] == "false" {
			cursorUpdates[armedKey] = "true"
		}
		if reg.Cursors[intSigKey] != "" {
			cursorUpdates[intSigKey] = ""
		}
		if len(cursorUpdates) > 0 {
			if err := updateWatchCursorsIfGeneration(s, ctx, reg.WatchID, cursorUpdates, guard); err != nil {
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
		if reg.Cursors[intSigKey] != "" {
			if err := updateWatchCursorsIfGeneration(s, ctx, reg.WatchID, map[string]string{intSigKey: ""}, guard); err != nil {
				if errors.Is(err, awaitstore.ErrGenerationMismatch) {
					return false, nil
				}
				return false, err
			}
		}
		return false, nil
	}
	ep, _ := strconv.Atoi(reg.Cursors[epKey])
	ep++
	occID := fmt.Sprintf("all_workers_idle:%d:ep%d", altIdx, ep)
	cursorUpdates := map[string]string{
		armedKey: "false",
		epKey:    strconv.Itoa(ep),
	}
	if reg.Cursors[intSigKey] != "" {
		cursorUpdates[intSigKey] = ""
	}
	_, ok, err := s.RecordMatch(ctx, reg.WatchID, MatchInput{
		SourceKind:            "all_workers_idle",
		OccurrenceID:          occID,
		Outcome:               "satisfied",
		ParentGenerationGuard: guard,
		Evidence:              map[string]any{"kind": "all_workers_idle"},
	}, cursorUpdates)
	if errors.Is(err, awaitstore.ErrGenerationMismatch) {
		return false, nil
	}
	return ok, err
}

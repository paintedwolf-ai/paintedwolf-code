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

func wholeSetInterruptOccurrenceID(altIdx, ep int, sig string) string {
	return fmt.Sprintf("all_workers_idle_interrupt:%d:ep%d:%s", altIdx, ep, sig)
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

func evaluateAllWorkersIdleEvent(s *Store, ctx context.Context, watchID string, altIdx int, ev WorkerWatchEvent) (bool, error) {
	if ev.WholeSetUnknown {
		return false, nil
	}
	switch ev.WholeSetInterruptReason {
	case workeroutcomes.WaitInterruptNone, workeroutcomes.WaitInterruptDecision, workeroutcomes.WaitInterruptPrerequisiteAction:
	default:
		// Unknown and undeclared reasons never certify the set.
		return false, nil
	}
	_, ok, err := observe(ctx, s, watchID, func(stored Registration) observation {
		seen := observeWholeSet(stored, altIdx, ev)
		if parent := strings.TrimSpace(stored.Owner.SessionID); ev.HasParentGeneration && parent != "" {
			seen.generation = &awaitstore.ParentGenerationGuard{ParentSessionID: parent, Expected: ev.ParentGeneration}
		}
		return seen
	}, nil)
	if errors.Is(err, awaitstore.ErrGenerationMismatch) {
		return false, nil
	}
	return ok, err
}

// An interrupt of the set arms the idle state again, so that the idle set after
// it is reported.
func observeWholeSet(stored Registration, altIdx int, ev WorkerWatchEvent) observation {
	idle := levelCursorsOf("all_workers_idle", altIdx)
	intSigKey := levelInterruptSigCursorKey(altIdx)
	intEpKey := levelInterruptEpCursorKey(altIdx)
	if reason := ev.WholeSetInterruptReason; reason != workeroutcomes.WaitInterruptNone {
		sig := wholeSetInterruptSignature(reason, ev.WholeSetInterruptHandles)
		if stored.Cursors[intSigKey] == sig {
			return observation{}
		}
		intEp, _ := strconv.Atoi(stored.Cursors[intEpKey])
		intEp++
		sourceKind := wholeSetInterruptSourceKind(reason)
		return observation{
			match: &MatchInput{
				SourceKind:   sourceKind,
				OccurrenceID: wholeSetInterruptOccurrenceID(altIdx, intEp, sig),
				Outcome:      awaitstore.Outcome(reason),
				Evidence: map[string]any{
					"kind":    sourceKind,
					"outcome": string(reason),
					"workers": ev.WholeSetInterruptHandles,
				},
			},
			cursors: map[string]string{intSigKey: sig, intEpKey: strconv.Itoa(intEp), idle.armed: "true"},
		}
	}
	seen := idle.observe(stored, ev.AllWorkersIdle, "all_workers_idle", altIdx, nil)
	if stored.Cursors[intSigKey] != "" {
		if seen.cursors == nil {
			seen.cursors = map[string]string{}
		}
		seen.cursors[intSigKey] = ""
	}
	return seen
}

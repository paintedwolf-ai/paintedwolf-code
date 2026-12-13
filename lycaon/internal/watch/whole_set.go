package watch

import (
	"context"
	"fmt"
	"strings"
)

const (
	wholeSetInterruptUnknown            = "unknown"
	wholeSetInterruptDecision           = "decision_pending"
	wholeSetInterruptPrerequisiteAction = "prerequisite_action_required"
)

func initialAllWorkersIdleMatch(snap WorkerWatchStateSnapshot, altIdx int) (MatchInput, map[string]string, bool) {
	switch strings.TrimSpace(snap.WholeSetInterruptReason) {
	case wholeSetInterruptUnknown:
		return MatchInput{}, nil, false
	case wholeSetInterruptDecision:
		return MatchInput{
			SourceKind:   "worker_decision_needed",
			OccurrenceID: fmt.Sprintf("all_workers_idle_interrupt:%d:decision:%s", altIdx, strings.Join(snap.WholeSetInterruptHandles, ",")),
			Outcome:      wholeSetInterruptDecision,
			Evidence: map[string]any{
				"kind":    "worker_decision_needed",
				"outcome": wholeSetInterruptDecision,
				"workers": snap.WholeSetInterruptHandles,
			},
		}, nil, true
	case wholeSetInterruptPrerequisiteAction:
		return MatchInput{
			SourceKind:   wholeSetInterruptPrerequisiteAction,
			OccurrenceID: fmt.Sprintf("all_workers_idle_interrupt:%d:prerequisite:%s", altIdx, strings.Join(snap.WholeSetInterruptHandles, ",")),
			Outcome:      wholeSetInterruptPrerequisiteAction,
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
			SourceKind:   "all_workers_idle",
			OccurrenceID: fmt.Sprintf("all_workers_idle:%d:ep1", altIdx),
			Outcome:      "satisfied",
			Evidence:     map[string]any{"kind": "all_workers_idle"},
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
		return claimAndRecordSessionWatch(s, ctx, owner, reg.WatchID, occID, MatchInput{
			SourceKind:   sourceKind,
			OccurrenceID: occID,
			Outcome:      reason,
			Evidence: map[string]any{
				"kind":    sourceKind,
				"outcome": reason,
				"workers": ev.WholeSetInterruptHandles,
			},
		})
	}
	return evaluateLevelCondition(s, ctx, reg, altIdx, "all_workers_idle", ev.AllWorkersIdle)
}

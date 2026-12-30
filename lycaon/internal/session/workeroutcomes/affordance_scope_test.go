package workeroutcomes

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubCycleLedger struct {
	tasks map[string]*api.WorkerTask
}

func (s stubCycleLedger) ListBySession(context.Context, string, string, ...api.WorkerStatus) ([]api.WorkerTask, error) {
	return nil, nil
}
func (stubCycleLedger) ListPendingOutcomesForParent(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, nil
}

func (stubCycleLedger) ListPendingOverlaysForParent(context.Context, string, string) ([]api.WorkerTask, error) {
	return nil, nil
}

func (stubCycleLedger) ParentGeneration(context.Context, string) (int64, error) { return 0, nil }

func (s stubCycleLedger) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := s.Get(id)
	return task, found, nil
}

func (s stubCycleLedger) Get(id string) (*api.WorkerTask, bool) {
	t, ok := s.tasks[id]
	return t, ok
}

func (s stubCycleLedger) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, ok := s.Get(id)
	return task, ok, nil
}

type stubProgressReader struct {
	snap progress.Snapshot
}

func (s stubProgressReader) Snapshot(context.Context, string) (progress.Snapshot, error) {
	return s.snap, nil
}

func TestAffordancesForSessionHistoryProvenanceCompactionAndFailures(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sess := &api.Session{ID: "coord-1"}
	t1 := time.Date(2026, 12, 12, 20, 0, 0, 0, time.UTC)
	t2 := t1.Add(5 * time.Minute)
	t3 := t2.Add(2 * time.Minute)

	t.Run("superseded intent followed by late partial delivery and unrelated pending plan does not revive old job", func(t *testing.T) {
		t.Parallel()
		var gotScope AffordanceScope
		st := NewState(StatePorts{
			Workers: stubCycleLedger{tasks: map[string]*api.WorkerTask{
				"job-old": {ID: "job-old", CreatedAt: t1, Status: api.WorkerStatusComplete},
			}},
			Progress: stubProgressReader{snap: progress.NewSnapshot("run-2", progress.Row{ID: "p-new", Label: "unrelated task", State: progress.ProgressStatePending})},
		})
		st.SetWorkerAffordances(func(_ context.Context, _ string, scope AffordanceScope) (AffordanceSnapshot, error) {
			gotScope = scope
			return AffordanceSnapshot{ObservedKnown: true}, nil
		})
		history := []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "first task", CreatedAt: t1},
			{ID: "t1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
				Tool:     "task",
				Dispatch: &api.WorkerDispatch{WorkerID: "job-old"},
			}},
			{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "unrelated second task", CreatedAt: t2},
			// Late partial delivery from job-old arrives AFTER u2.
			{ID: "w-late", Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Visibility: api.MessageVisibilityInternal, CreatedAt: t3, WorkerSummary: &api.WorkerSummaryMeta{
				WorkerID: "job-old",
				Status:   api.WorkerSummaryStatusPartial,
			}},
		}
		snap := st.AffordancesForSession(ctx, sess, history)
		if !snap.ObservedKnown || snap.ObservationFailed {
			t.Fatalf("unexpected observation flags: %+v", snap)
		}
		if gotScope.ResumedAssignment {
			t.Fatal("superseded user intent must not set ResumedAssignment")
		}
		if slices.Contains(gotScope.ActiveIntentJobIDs, "job-old") {
			t.Fatalf("late summary for superseded job-old leaked into ActiveIntentJobIDs: %+v", gotScope.ActiveIntentJobIDs)
		}
		if !gotScope.ActiveIntentSince.Equal(t2) {
			t.Fatalf("ActiveIntentSince = %v, want %v", gotScope.ActiveIntentSince, t2)
		}
	})

	t.Run("compacted history recovers canonical intent and does not blanket-adopt without provenance", func(t *testing.T) {
		t.Parallel()
		var gotScope AffordanceScope
		st := NewState(StatePorts{
			Progress: stubProgressReader{snap: progress.NewSnapshot("run-1", progress.Row{ID: "p2", Label: "remaining", State: progress.ProgressStatePending})},
		})
		st.SetWorkerAffordances(func(_ context.Context, _ string, scope AffordanceScope) (AffordanceSnapshot, error) {
			gotScope = scope
			return AffordanceSnapshot{ObservedKnown: true}, nil
		})
		// Without canonical transcript, a bare compaction checkpoint must NOT set ResumedAssignment.
		compacted := []api.Message{
			{ID: "c1", Role: api.MessageRoleAssistant, CompactionCheckpoint: true, Content: "compacted summary"},
		}
		st.AffordancesForSession(ctx, sess, compacted)
		if gotScope.ResumedAssignment {
			t.Fatalf("bare compaction checkpoint must not blanket-set ResumedAssignment: %+v", gotScope)
		}
	})

	t.Run("genuine adoption in active intent records active job provenance", func(t *testing.T) {
		t.Parallel()
		var gotScope AffordanceScope
		st := NewState(StatePorts{
			Workers: stubCycleLedger{tasks: map[string]*api.WorkerTask{
				"job-adopted": {ID: "job-adopted", CreatedAt: t3, Status: api.WorkerStatusComplete},
			}},
		})
		st.SetWorkerAffordances(func(_ context.Context, _ string, scope AffordanceScope) (AffordanceSnapshot, error) {
			gotScope = scope
			return AffordanceSnapshot{ObservedKnown: true}, nil
		})
		history := []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "old task", CreatedAt: t1},
			{ID: "u2", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "continue with worker", CreatedAt: t2},
			{ID: "t2", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
				Tool:     "instruct_worker",
				Dispatch: &api.WorkerDispatch{WorkerID: "job-adopted"},
			}},
		}
		st.AffordancesForSession(ctx, sess, history)
		if !slices.Contains(gotScope.ActiveIntentJobIDs, "job-adopted") {
			t.Fatalf("adopted job missing from ActiveIntentJobIDs: %+v", gotScope.ActiveIntentJobIDs)
		}
	})

	t.Run("failed affordance read marks ObservationFailed and leaves ObservedKnown false", func(t *testing.T) {
		t.Parallel()
		st := NewState(StatePorts{})
		st.SetWorkerAffordances(func(context.Context, string, AffordanceScope) (AffordanceSnapshot, error) {
			return AffordanceSnapshot{}, errors.New("db unavailable")
		})
		snap := st.AffordancesForSession(ctx, sess, nil)
		if !snap.ObservationFailed || snap.ObservedKnown || len(snap.Tools) != 0 {
			t.Fatalf("failed read snapshot = %+v, want ObservationFailed=true ObservedKnown=false", snap)
		}
	})
}

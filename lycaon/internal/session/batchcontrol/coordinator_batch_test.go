package batchcontrol

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type reconcileFixture struct {
	t        *testing.T
	state    surface.ImplementSessionState
	workers  []workeroutcomes.WorkerReading
	events   []batch.Event
	anchors  []anchor.ID
	disarmed bool
}

func (f *reconcileFixture) Get(context.Context, string) (*api.Session, error) {
	return &api.Session{ID: "session", ProjectID: "project"}, nil
}
func (f *reconcileFixture) GetMessages(context.Context, string) ([]api.Message, error) {
	return nil, nil
}
func (f *reconcileFixture) ForSessionWithReading(context.Context, *api.Session) workeroutcomes.SessionReading {
	return workeroutcomes.SessionReading{
		State:  f.state,
		Parent: workeroutcomes.ParentReading{Known: f.state.WorkersUnread == nil, Workers: f.workers},
	}
}
func (f *reconcileFixture) ApplyCoordinatorBatchEvent(_ context.Context, id string, event batch.Event, seq int) error {
	if id != "session" || seq != 7 {
		f.t.Fatalf("batch association %q/%d", id, seq)
	}
	f.events = append(f.events, event)
	return nil
}
func (f *reconcileFixture) WorkflowGateState(context.Context, *api.Session, []api.Message) (bool, bool, bool, bool) {
	return true, true, false, false
}
func (f *reconcileFixture) Emit(_ context.Context, id string, event anchor.ID, _ anchor.Envelope) {
	if id != "session" {
		f.t.Fatalf("guidance session=%q", id)
	}
	f.anchors = append(f.anchors, event)
}
func (f *reconcileFixture) DisarmTimerBackstop(context.Context, string) { f.disarmed = true }

type completedProgress struct{}

func (completedProgress) Snapshot(context.Context, string) (progress.Snapshot, error) {
	return progress.Snapshot{
		Rows: []progress.Row{{ID: "p1", State: progress.ProgressStateDone, Label: "work"}},
	}, nil
}

// A batch whose phase cannot be read stays where it is until it can.
func TestReconcileLeavesAnUnreadBatchAlone(t *testing.T) {
	f := &reconcileFixture{t: t, state: surface.ImplementSessionState{
		PendingOverlayIDs: []string{"overlay"}, WorkflowUnread: errors.New("run cannot be read"),
	}}
	s := New(f, f, f, f, f)
	s.SetWorkflow(f)
	s.SetProgress(completedProgress{})
	s.SetLoop(f)
	s.Reconcile(t.Context(), "session")
	if len(f.events) != 0 || len(f.anchors) != 0 {
		t.Fatalf("unread batch moved: %v %v", f.events, f.anchors)
	}
}

func TestReconcileHonorsPendingOverlaysAndInFlightWorkers(t *testing.T) {
	f := &reconcileFixture{t: t, state: surface.ImplementSessionState{BatchSeq: 7, BatchPhase: batch.PhaseIntegrate, PendingOverlayIDs: []string{"overlay"}}}
	s := New(f, f, f, f, f)
	s.SetWorkflow(f)
	s.SetProgress(completedProgress{})
	s.SetLoop(f)
	s.Reconcile(t.Context(), "session")
	if !reflect.DeepEqual(f.events, []batch.Event{batch.EventOverlaysPendingIdle}) || len(f.anchors) != 0 {
		t.Fatalf("unintegrated overlay advanced synthesis: %v %v", f.events, f.anchors)
	}
	f.events = nil
	f.state.PendingOverlayIDs = nil
	f.state.WorkersInFlight = 1
	f.workers = []workeroutcomes.WorkerReading{{Key: workeroutcomes.WorkerRoundKey{WorkerName: "fixer", JobID: "job"}, State: api.WorkerStateWorking}}
	s.Reconcile(t.Context(), "session")
	if len(f.events) != 0 {
		t.Fatalf("active worker advanced synthesis: %v", f.events)
	}
	f.state.WorkersInFlight = 0
	f.workers[0].State = api.WorkerStateIdle
	f.workers[0].Need = workeroutcomes.CoordinatorNeed{Standing: workerstate.StandingComplete}
	s.Reconcile(t.Context(), "session")
	if !reflect.DeepEqual(f.events, []batch.Event{batch.EventSynthesisReady}) || !reflect.DeepEqual(f.anchors, []anchor.ID{anchor.OverlayPromoteComplete}) {
		t.Fatalf("completed integration=%v %v", f.events, f.anchors)
	}
	f.state.BatchPhase = batch.PhaseSynthesize
	s.DisarmTerminal(t.Context(), "session")
	if !f.disarmed {
		t.Fatal("synthesizing batch retained timer backstop")
	}
}

func TestUnknownWorkerReadNeverDisarmsOrTransitionsBatch(t *testing.T) {
	f := &reconcileFixture{
		t: t,
		state: surface.ImplementSessionState{
			BatchSeq:      7,
			BatchPhase:    batch.PhaseSynthesize,
			WorkersUnread: errors.New("workers cannot be read"),
		},
	}
	s := New(f, f, f, f, f)
	s.SetWorkflow(f)
	s.SetProgress(completedProgress{})
	s.SetLoop(f)

	s.Reconcile(t.Context(), "session")
	s.DisarmTerminal(t.Context(), "session")
	s.AcceptSynthesis(t.Context(), "session")
	if f.disarmed {
		t.Fatal("DisarmTerminal must not disarm timer backstop when worker state is unknown")
	}
	if len(f.events) != 0 {
		t.Fatalf("batch transitioned on unknown worker read: %v", f.events)
	}
}

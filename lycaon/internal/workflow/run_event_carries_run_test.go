package workflow

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func newRunManagerForEvents(t *testing.T, name string) (*RunManager, *events.MemoryHub, *store.Repositories, db.Handle) {
	t.Helper()
	sqlDB := testdbfixture.Open(t, name)

	sessions := store.NewSQL(sqlDB)
	hub := events.NewMemoryHub()
	reg, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	return NewManager(workflowpersistence.New(sqlDB), sessions, reg, &events.Publisher{Hub: hub}), hub, sessions, sqlDB
}

// Transcript rows patch a client's store on arrival and each names its run, so
// an event carrying only an id leaves the span unresolvable for a round trip.
func TestAmbientStartPublishesTheEnrichedRun(t *testing.T) {
	mgr, hub, sessions, sqlDB := newRunManagerForEvents(t, "run-event.db")

	ctx := context.Background()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch, unsub, err := hub.Subscribe(subCtx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer unsub()

	run, err := mgr.Ambient.StartAmbient(ctx, sess.ID, "implement", "1.0.0")
	testutil.FailErr(t, "StartAmbient", err)

	var event *api.WorkflowEvent
	for event == nil {
		select {
		case env, ok := <-ch:
			if !ok {
				t.Fatal("hub closed before the run transition arrived")
			}
			if env.Topic != api.EventTopicWorkflow {
				continue
			}
			var ev api.WorkflowEvent
			testutil.FailErr(t, "unmarshal workflow event", json.Unmarshal(env.Data, &ev))
			if ev.WorkflowRunID == run.ID {
				event = &ev
			}
		case <-t.Context().Done():
			t.Fatalf("timeout waiting for the workflow event for run %s", run.ID)
		}
	}

	if event.Run == nil {
		t.Fatalf("workflow event for run %s carried no run — a client cannot span the transcript without a refetch", run.ID)
	}
	if event.Run.ID != run.ID {
		t.Fatalf("event run id = %q want %q", event.Run.ID, run.ID)
	}
	if event.Run.Status != run.Status {
		t.Fatalf("event run status = %q want %q", event.Run.Status, run.Status)
	}
	if event.Run.Revision != run.Revision {
		t.Fatalf("event run revision = %d want %d — a client orders streamed and refetched state by it",
			event.Run.Revision, run.Revision)
	}
	// Ambient chrome is decided from attach_policy; a stripped copy renders the
	// session's implicit workflow as an explicitly started one.
	if event.Run.AttachPolicy != run.AttachPolicy {
		t.Fatalf("event run attach_policy = %q want %q", event.Run.AttachPolicy, run.AttachPolicy)
	}
	if event.Run.UI == nil {
		t.Fatal("event run has no ui — the stream projection must match what REST returns")
	}
}

// The stream, the run a client loads and the agent's workflow context tell the
// same state of a run that waits, and all of them drop it when the wait ends.
func TestAWaitForUnreadDataIsOneStateForEveryReader(t *testing.T) {
	mgr, hub, sessions, sqlDB := newRunManagerForEvents(t, "run-waits.db")
	ctx := t.Context()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	run, err := mgr.Ambient.StartAmbient(ctx, sess.ID, "implement", "1.0.0")
	testutil.FailErr(t, "start run", err)
	manifest, err := mgr.Resolver.ForRun(ctx, run)
	testutil.FailErr(t, "read workflow", err)
	ch, unsub, err := hub.Subscribe(ctx, events.Subscription{Project: sess.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer unsub()

	same := func(want runstate.UnreadFact) {
		t.Helper()
		mgr.UnreadWaits.Show(ctx, run.ID)
		if ev := nextWorkflowEvent(t, ch); ev.Run == nil || ev.Run.UI == nil || ev.Run.UI.WaitsForUnread != string(want) {
			t.Fatalf("event of a run that waits for %q = %+v", want, ev)
		}
		loaded, err := mgr.Presentation.ComputeRunUI(ctx, run)
		testutil.FailErr(t, "load run", err)
		agent := mgr.Snapshots.Project(ctx, run, manifest, nil)
		if loaded.WaitsForUnread != string(want) || agent.WaitsForUnread != string(want) {
			t.Fatalf("loaded run waits for %q and the agent's for %q, want %q", loaded.WaitsForUnread, agent.WaitsForUnread, want)
		}
	}
	end := mgr.UnreadWaits.Begin(run.ID, runstate.UnreadWorkers)
	same(runstate.UnreadWorkers)
	end()
	same("")

	// Without the record nothing of the run can be shown, and that is told once.
	release := mgr.UnreadWaits.Follow(runstate.RunRef{ID: run.ID, SessionID: run.SessionID, ProjectID: run.ProjectID})
	defer release()
	end = mgr.UnreadWaits.Begin(run.ID, runstate.UnreadRun)
	_, err = sqlDB.ExecContext(ctx, "ALTER TABLE workflow_runs RENAME TO unreadable_runs")
	testutil.FailErr(t, "make the record unreadable", err)
	mgr.UnreadWaits.Show(ctx, run.ID)
	mgr.UnreadWaits.Show(ctx, run.ID)
	end()
	_, err = sqlDB.ExecContext(ctx, "ALTER TABLE unreadable_runs RENAME TO workflow_runs")
	testutil.FailErr(t, "make the record readable", err)
	event := nextWorkflowEvent(t, ch)
	if !event.RunUnread || event.WorkflowRunID != run.ID || event.Run != nil {
		t.Fatalf("event of an unreadable record = %+v", event)
	}
	same("")
}

func nextWorkflowEvent(t *testing.T, ch <-chan api.EventEnvelope) (ev api.WorkflowEvent) {
	t.Helper()
	for {
		select {
		case env := <-ch:
			if env.Topic != api.EventTopicWorkflow {
				continue
			}
			testutil.FailErr(t, "read event", json.Unmarshal(env.Data, &ev))
			return ev
		case <-t.Context().Done():
			t.Fatal("no workflow event")
		}
	}
}

package publication

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkflowRunPublicationFollowsTheCommittedWrite(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	sessions := store.NewSQL(database)
	testdbseed.InsertSession(t, database, "chat", testdbseed.DefaultProjectID)
	hub := events.NewMemoryHub()
	ch, unsubscribe, err := hub.Subscribe(ctx, events.Subscription{Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	t.Cleanup(unsubscribe)
	runs := workflowpersistence.New(database)
	publisher := &Runs{
		Sessions: sessions.Sessions, Transactions: runs.Transactions,
		Events: &events.Publisher{Hub: hub}, Projector: mutatingRunProjector{},
	}
	run := &api.WorkflowRun{
		ID: "run", SessionID: "chat", WorkflowID: "plan", CurrentPhase: "work",
		Status: api.WorkflowRunStatusRunning, Revision: 7,
	}
	expect := func(step string, want int) {
		t.Helper()
		hub.FlushDebounced()
		count := 0
		for {
			select {
			case envelope, open := <-ch:
				if !open {
					t.Fatal("workflow subscription closed")
				}
				if envelope.Topic != api.EventTopicWorkflow {
					continue
				}
				count++
				var event api.WorkflowEvent
				testutil.FailErr(t, "read workflow event", json.Unmarshal(envelope.Data, &event))
				if envelope.Scope.ProjectID != testdbseed.DefaultProjectID || envelope.Scope.SessionID != run.SessionID ||
					envelope.EntityRevision != 7 || event.Event != api.WorkflowEventKindRunUpdated ||
					event.WorkflowRunID != run.ID || event.Phase != run.CurrentPhase || event.Run == nil ||
					event.Run.UI == nil || event.Run.UI.CurrentPhaseLabel != "Work" || run.UI != nil {
					t.Fatalf("%s: scope %+v, event %+v, live UI %+v", step, envelope.Scope, event, run.UI)
				}
			default:
				if count != want {
					t.Fatalf("%s: got %d workflow events, want %d", step, count, want)
				}
				return
			}
		}
	}

	publisher.PublishSession(ctx, run)
	expect("direct write", 1)
	runs.Transactions.SetEventOutbox(eventoutbox.New(database, hub))
	publisher.PublishSession(ctx, run)
	expect("write already in outbox", 0)
	publisher.PublishView(ctx, run)
	expect("changed blueprint without a run write", 1)

	run.SessionID = "missing"
	publisher.PublishView(ctx, run)
	expect("unknown project", 0)
	run.ProjectID = testdbseed.DefaultProjectID
	publisher.PublishView(ctx, run)
	expect("project recorded on run", 1)
}

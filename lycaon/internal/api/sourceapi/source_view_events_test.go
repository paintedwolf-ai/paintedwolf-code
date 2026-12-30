package sourceapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Progress that leaves the snapshot unchanged announces nothing; an intent change does.
func TestSourceViewNotificationsAnnounceOnlyObservableChanges(t *testing.T) {
	hub := events.NewMemoryHub()
	server := newSourceHandlerFixture(t, func(d *Deps) { d.Events = hub })
	proj := sourceViewFixtureProjectIn(t, server, "src")
	server.Watch.ensureWorkspaceWatch(t.Context(), proj)
	stream, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Project: proj.ID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe to project events", err)
	defer unsubscribe()

	request := wire.SourceTreeViewCreate{Kind: "tree", ClientID: "window:main", OperationID: uuid.NewString(), WorkspaceID: proj.WorkspaceID()}
	created := readSourceViewResponse(t, callSourceViewHandler(t, server.Views.HandleCreateSourceView, proj.ID, "", request), http.StatusCreated).Tree
	ready := func() *wire.SourceTreeView {
		t.Helper()
		var state *wire.SourceTreeView
		testutil.WaitFor(t, "the source view tree settles", func() bool {
			state = readSourceViewResponse(t, callSourceViewHandler(t, server.Views.HandleGetSourceView, proj.ID, created.ID, nil), http.StatusOK).Tree
			return state.State == "ready"
		})
		return state
	}
	awaitEvent := func(wantProjection string) wire.SourceViewEvent {
		t.Helper()
		for {
			select {
			case envelope := <-stream:
				if envelope.Topic != wire.EventTopicSourceView {
					continue
				}
				var event wire.SourceViewEvent
				testutil.FailErr(t, "decode source view event", json.Unmarshal(envelope.Data, &event))
				if event.ViewID != created.ID {
					continue
				}
				if wantProjection != "" && event.ProjectionRevision != wantProjection {
					continue
				}
				return event
			case <-t.Context().Done():
				t.Fatal("timed out waiting for source view event")
				return wire.SourceViewEvent{}
			}
		}
	}
	settled := ready()
	awaitEvent(settled.ProjectionRevision)
drainSettled:
	for {
		select {
		case <-stream:
		default:
			break drainSettled
		}
	}

	view, release, err := server.Views.sourceViewRegistry().registry.Acquire(pagedview.Scope{Person: testutil.HostOwner().ID, Project: proj.ID}, created.ID)
	testutil.FailErr(t, "pin tree view", err)
	defer release()
	for range 5 {
		server.Views.publishSourceView(view)
		view.notifier.Notify(true)
	}
checkUnchanged:
	for {
		select {
		case envelope := <-stream:
			if envelope.Topic != wire.EventTopicSourceView {
				continue
			}
			var event wire.SourceViewEvent
			testutil.FailErr(t, "decode source view event", json.Unmarshal(envelope.Data, &event))
			if event.ViewID == created.ID {
				view.mu.Lock()
				states, err := json.Marshal(view.announced)
				view.mu.Unlock()
				testutil.FailErr(t, "marshal announced snapshots", err)
				t.Fatalf("unchanged snapshot announced: %+v, states %s", event, states)
			}
		default:
			break checkUnchanged
		}
	}

	update := wire.SourceTreeViewUpdate{Kind: "tree", OperationID: uuid.NewString(), ExpectedIntentRevision: settled.IntentRevision,
		Command: wire.SourceTreeCommand{Disclose: &wire.SourceTreeDisclose{Kind: "disclose", Disclosures: []wire.SourceTreeDisclosure{{Address: wire.SourceTreeAddress{RootID: proj.Roots[0].ID, Path: "src"}, Open: true}}}}}
	readSourceViewResponse(t, callSourceViewHandler(t, server.Trees.HandleApplySourceViewIntent, proj.ID, created.ID, update), http.StatusOK)
	event := awaitEvent("")
	if event.IntentRevision == settled.IntentRevision {
		t.Fatalf("intent change event=%+v", event)
	}
}

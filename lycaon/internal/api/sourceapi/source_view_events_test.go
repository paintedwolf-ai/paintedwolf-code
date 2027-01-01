package sourceapi

import (
	"crypto/sha256"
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
	view, release, err := server.Views.sourceViewRegistry().registry.Acquire(pagedview.Scope{Person: testutil.HostOwner().ID, Project: proj.ID}, created.ID)
	testutil.FailErr(t, "pin tree view", err)
	defer release()
	announced := func() bool {
		t.Helper()
		found := false
		for {
			select {
			case envelope := <-stream:
				if envelope.Topic != wire.EventTopicSourceView {
					continue
				}
				var event wire.SourceViewEvent
				testutil.FailErr(t, "decode source view event", json.Unmarshal(envelope.Data, &event))
				found = found || event.ViewID == created.ID
			default:
				return found
			}
		}
	}
	// The source inventory can still change a tree that is ready, and that is announced.
	testutil.WaitFor(t, "repeated progress announces nothing", func() bool {
		announced()
		for range 5 {
			server.Views.publishSourceView(view)
			view.notifier.Notify(true)
		}
		return !announced()
	})

	update := wire.SourceTreeViewUpdate{Kind: "tree", OperationID: uuid.NewString(), ExpectedIntentRevision: settled.IntentRevision,
		Command: wire.SourceTreeCommand{Disclose: &wire.SourceTreeDisclose{Kind: "disclose", Disclosures: []wire.SourceTreeDisclosure{{Address: wire.SourceTreeAddress{RootID: proj.Roots[0].ID, Path: "src"}, Open: true}}}}}
	readSourceViewResponse(t, callSourceViewHandler(t, server.Trees.HandleApplySourceViewIntent, proj.ID, created.ID, update), http.StatusOK)
	for event := awaitEvent(""); event.IntentRevision == settled.IntentRevision; {
		event = awaitEvent("")
	}
}

// A refresh can be in flight while the same complete tree still serves frames.
func TestTreePublicationTracksThePresentedTreeDuringRefresh(t *testing.T) {
	ready := wire.SourceTreeView{
		Kind: "tree", State: wire.SourceViewStateReady, IntentRevision: "first", ProjectionRevision: "visible",
		Extent: wire.SourceViewExtent{Rows: 2, Complete: true},
	}
	key := func(tree wire.SourceTreeView) [sha256.Size]byte {
		t.Helper()
		id, err := sourceViewPublication(wire.SourceView{Tree: &tree})
		testutil.FailErr(t, "capture publication", err)
		return id
	}
	current := key(ready)
	refresh := ready
	refresh.LoadingDirectories = 1
	if key(refresh) != current {
		t.Fatal("a directory read announced the same complete tree again")
	}
	for name, change := range map[string]func(*wire.SourceTreeView){
		"projection": func(tree *wire.SourceTreeView) { tree.ProjectionRevision = "changed" },
		"extent":     func(tree *wire.SourceTreeView) { tree.Extent.Rows++ },
		"state":      func(tree *wire.SourceTreeView) { tree.State = wire.SourceViewStatePreparing },
		"intent":     func(tree *wire.SourceTreeView) { tree.IntentRevision = "second" },
	} {
		next := refresh
		change(&next)
		if key(next) == current {
			t.Errorf("a changed %s was hidden by the directory read", name)
		}
	}
}

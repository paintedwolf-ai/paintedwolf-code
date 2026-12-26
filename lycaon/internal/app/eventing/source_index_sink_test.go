package eventing

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceIndexCoverageBecomesOneProjectEvent(t *testing.T) {
	const project = "54f6d2ef-89c3-56e9-9a76-f6b1a2a54476"
	const root = "0b7c2c1e-3f4a-4f53-9d55-2f1f1c8b9a10"
	hub := events.NewMemoryHub()
	stream, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer unsubscribe()

	observe := sourceIndexCoverageObserver(t.Context(), hub)
	// A catalog keyed by a folder or surrogate root has no wire subscriber to tell.
	observe(sourcecatalog.CoverageChange{ProjectID: "/work/folder", RootID: root,
		Status: sourcecatalog.TreeStatus{State: sourcecatalog.StateWarming, Refreshing: true}})
	observe(sourcecatalog.CoverageChange{ProjectID: project, RootID: "/private/tmp/config/drafts/" + project,
		Status: sourcecatalog.TreeStatus{State: sourcecatalog.StateWarming, Refreshing: true}})
	observe(sourcecatalog.CoverageChange{ProjectID: project, RootID: root,
		Status: sourcecatalog.TreeStatus{State: sourcecatalog.StateReady, Revision: 7, Complete: true}})

	if len(stream) != 1 {
		t.Fatalf("delivered %d events, want 1", len(stream))
	}
	env := <-stream
	if env.Topic != api.EventTopicSourceIndex || env.Scope.Kind != api.EventScopeProject || env.Scope.ProjectID != project || env.EntityRevision != 7 {
		t.Fatalf("envelope = %s scoped %+v revision %d", env.Topic, env.Scope, env.EntityRevision)
	}
	var payload api.SourceIndexCoverageEvent
	testutil.FailErr(t, "decode payload", json.Unmarshal(env.Data, &payload))
	want := api.SourceIndexCoverageEvent{ProjectID: project, RootID: root, State: api.SourceIndexStateReady,
		DiscoveryComplete: true, Refreshing: false, Revision: 7}
	if payload != want {
		t.Fatalf("payload = %+v, want %+v", payload, want)
	}
}

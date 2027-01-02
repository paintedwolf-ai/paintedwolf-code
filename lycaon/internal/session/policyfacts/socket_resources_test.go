package policyfacts

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/pkg/api"
)

// A refused socket that is a host resource's local service names that resource.
func TestRefusedSocketsNameTheirHostResources(t *testing.T) {
	m := New(nil)
	var asked []string
	m.SetSocketResources(func(_ context.Context, projectID string, paths []string) []string {
		asked = append([]string{projectID}, paths...)
		return []string{"docker"}
	})
	gc := oar.NewGuardContext()
	m.observeSocketResources(t.Context(), gc, "project")
	if asked != nil || gc.Refusals.RefusedSocketHostResources != nil {
		t.Fatal("resources looked up without a refused socket")
	}
	gc.Refusals.RefusedSocketPaths = []string{"/run/engine.sock"}
	m.observeSocketResources(t.Context(), gc, "project")
	if !slices.Equal(asked, []string{"project", "/run/engine.sock"}) || !slices.Equal(gc.Refusals.RefusedSocketHostResources, []string{"docker"}) {
		t.Fatalf("asked %v, published %v", asked, gc.Refusals.RefusedSocketHostResources)
	}
}

// A refused socket is named as approved only for the chat that holds the
// approval, which a worker shares.
func TestRefusedSocketsNameTheirLiveApprovals(t *testing.T) {
	const approved, second = "/run/engine.sock", "/run/other.sock"
	m := New(nil)
	m.SetApprovedSockets(func(chatSessionID, projectID string, paths []string) []string {
		if chatSessionID != "chat" || projectID != "project" {
			return nil
		}
		return slices.DeleteFunc(slices.Clone(paths), func(path string) bool { return path != approved })
	})
	for _, tc := range []struct {
		name string
		sess api.Session
		want []string
	}{
		{"the chat", api.Session{ID: "chat", RootSessionID: "chat", ProjectID: "project"}, []string{approved}},
		{"its worker", api.Session{ID: "worker", ParentSessionID: "chat", RootSessionID: "chat", ProjectID: "project"}, []string{approved}},
		{"another chat", api.Session{ID: "other", RootSessionID: "other", ProjectID: "project"}, nil},
	} {
		gc := oar.NewGuardContext()
		gc.Refusals.RefusedSocketPaths = []string{approved, second}
		m.observeApprovedSockets(gc, &tc.sess)
		if !slices.Equal(gc.Refusals.ApprovedSocketPaths, tc.want) {
			t.Errorf("%s: approved %v, want %v", tc.name, gc.Refusals.ApprovedSocketPaths, tc.want)
		}
	}
}

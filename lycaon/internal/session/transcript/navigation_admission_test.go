package transcript

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSessions struct{ sess *api.Session }

func (s stubSessions) Get(context.Context, string) (*api.Session, error) { return s.sess, nil }
func (s stubSessions) SessionTreeIDs(context.Context, string) ([]string, error) {
	return []string{s.sess.ID}, nil
}

type stubProjects struct{ p *project.Project }

func (s stubProjects) Get(context.Context, string) (*project.Project, error) { return s.p, nil }

type stubWorkspace struct{}

func (stubWorkspace) Roots(context.Context, *api.Session) ([]projectroot.RootRef, error) {
	return nil, nil
}
func (stubWorkspace) Binding(context.Context, *api.Session) (project.Binding, bool, error) {
	return project.Binding{}, false, nil
}

type stubTranscript struct {
	Transcript
	msg    api.Message
	patched bool
}

func (s *stubTranscript) GetMessage(context.Context, string, string) (api.Message, error) {
	return s.msg, nil
}
func (s *stubTranscript) PatchMessageNavigation(_ context.Context, _, _, _ string, _, refs []api.NavigationReference) (api.Message, error) {
	s.patched = true
	s.msg.NavigationRefs = refs
	return s.msg, nil
}

func TestResolveNavigationPreservesUnboundFileIDOnVisibilityCheck(t *testing.T) {
	content := "Check `/tmp/scratch/a.yml` and `/tmp/scratch/b.yml`."
	hash := store.NavigationContentHash(content)
	st := &stubTranscript{
		msg: api.Message{
			ID:      "m1",
			Role:    api.MessageRoleAssistant,
			Content: content,
			NavigationRefs: []api.NavigationReference{
				{ID: "ref-0", ProjectID: "p1", RootID: "outside", Path: "tmp/scratch/a.yml", Status: api.NavigationPending},
				{ID: "ref-1", ProjectID: "p1", RootID: "outside", Path: "tmp/scratch/b.yml", FileID: "bound-id", Status: api.NavigationPending},
			},
		},
	}
	svc := New(
		stubSessions{sess: &api.Session{ID: "chat-1", ProjectID: "p1"}},
		st, nil, nil, stubWorkspace{},
	)
	svc.SetProjects(stubProjects{p: &project.Project{ID: "p1", Outside: project.Root{ID: "outside"}}})

	resolver := func(_ context.Context, _ *project.Project, _ api.Message, refs []api.NavigationReference) []api.NavigationReference {
		out := append([]api.NavigationReference{}, refs...)
		for i := range out {
			out[i].Status = api.NavigationResolved
			out[i].EntryKind = api.NavigationEntryKindFile
			if out[i].FileID == "" {
				out[i].FileID = "minted-on-open"
			}
		}
		return out
	}

	// Visibility check (ReferenceID == ""): location-only ref must NOT persist minted FileID.
	vis, err := svc.ResolveNavigation(t.Context(), "chat-1", api.ResolveMessageNavigationRequest{
		MessageID:     "m1",
		ContentSHA256: hash,
	}, resolver)
	if err != nil {
		t.Fatalf("visibility resolve failed: %v", err)
	}
	if !st.patched {
		t.Fatal("visibility check did not patch message navigation")
	}
	if vis.References[0].Status != api.NavigationResolved || vis.References[0].FileID != "" {
		t.Fatalf("location-only ref persisted FileID on visibility check: %+v", vis.References[0])
	}
	if vis.References[1].Status != api.NavigationResolved || vis.References[1].FileID != "bound-id" {
		t.Fatalf("file-ID-bound ref lost FileID: %+v", vis.References[1])
	}

	// Click check (ReferenceID != ""): returns live minted FileID without patching DB.
	st.patched = false
	click, err := svc.ResolveNavigation(t.Context(), "chat-1", api.ResolveMessageNavigationRequest{
		MessageID:     "m1",
		ContentSHA256: hash,
		ReferenceID:   "ref-0",
	}, resolver)
	if err != nil {
		t.Fatalf("click resolve failed: %v", err)
	}
	if st.patched {
		t.Fatal("click check must not patch stored navigation")
	}
	if len(click.References) != 1 || click.References[0].FileID != "minted-on-open" {
		t.Fatalf("click check did not return live FileID: %+v", click.References)
	}
}

func TestNavigationRefsUsesVisibleLocationProvider(t *testing.T) {
	svc := &Service{
		sessionStore:    stubSessions{sess: &api.Session{ID: "chat-1", ProjectID: "p1"}},
		transcriptStore: &stubTranscript{},
		turnStore:       struct{ Turns }{},
		people:          struct{ People }{},
		projects:        stubProjects{p: &project.Project{ID: "p1", Outside: project.Root{ID: "outside"}}},
		Workspace:       stubWorkspace{},
	}
	svc.SetVisibleLocations(func(_ context.Context, sessionID string) ([]navigationref.VisibleLocation, error) {
		if sessionID != "chat-1" {
			t.Fatalf("unexpected sessionID %q", sessionID)
		}
		return []navigationref.VisibleLocation{{Anchor: "var/scratch/chat-1", HideDirs: []string{".tmp"}}}, nil
	})
	msgs := []api.Message{{
		ID:      "m1",
		Role:    api.MessageRoleAssistant,
		Content: "Check `/var/scratch/chat-1/app.yml`, `/etc/hosts`, and [hosts](/etc/hosts).",
	}}
	svc.NavigationRefs(t.Context(), "chat-1", msgs)
	if len(msgs[0].NavigationRefs) != 2 {
		t.Fatalf("refs = %+v", msgs[0].NavigationRefs)
	}
	if msgs[0].NavigationRefs[0].Path != "var/scratch/chat-1/app.yml" || msgs[0].NavigationRefs[0].Status != api.NavigationPending {
		t.Fatalf("first ref = %+v", msgs[0].NavigationRefs[0])
	}
	if msgs[0].NavigationRefs[1].Path != "etc/hosts" || msgs[0].NavigationRefs[1].Status != api.NavigationUnavailable {
		t.Fatalf("second ref = %+v", msgs[0].NavigationRefs[1])
	}
}

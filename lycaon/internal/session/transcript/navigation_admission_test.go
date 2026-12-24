package transcript

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/navigationref"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubSessions struct{ sess *api.Session }

func (s stubSessions) Get(context.Context, string) (*api.Session, error) { return s.sess, nil }
func (s stubSessions) SessionTreeIDs(context.Context, string) ([]string, error) {
	return []string{s.sess.ID}, nil
}

type admissionStubProjects struct{ p *project.Project }

func (s admissionStubProjects) Get(context.Context, string) (*project.Project, error) {
	return s.p, nil
}

type admissionStubWorkspace struct{}

func (admissionStubWorkspace) Roots(context.Context, *api.Session) ([]projectroot.RootRef, error) {
	return nil, nil
}
func (admissionStubWorkspace) Binding(context.Context, *api.Session) (project.Binding, bool, error) {
	return project.Binding{}, false, nil
}

type stubTranscript struct {
	Transcript
	msg     api.Message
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
		st, nil, nil, admissionStubWorkspace{},
	)
	svc.SetProjects(admissionStubProjects{p: &project.Project{ID: "p1", Outside: project.Root{ID: "outside"}}})

	resolver := func(_ context.Context, _ *project.Project, _ api.Message, refs []api.NavigationReference) ([]api.NavigationReference, error) {
		out := append([]api.NavigationReference{}, refs...)
		for i := range out {
			out[i].Status = api.NavigationResolved
			out[i].EntryKind = api.NavigationEntryKindFile
			if out[i].FileID == "" {
				out[i].FileID = "minted-on-open"
			}
		}
		return out, nil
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
		projects:        admissionStubProjects{p: &project.Project{ID: "p1", Outside: project.Root{ID: "outside"}}},
		Workspace:       admissionStubWorkspace{},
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

func TestResolveNavigationReverifiesOutsideRefsOnVisibilityAndPropagatesCandidateLocationID(t *testing.T) {
	content := "Check `/tmp/scratch/a.yml`, `/tmp/scratch/b.yml`, [hosts](/etc/hosts), and `shared.yml`."
	hash := store.NavigationContentHash(content)
	st := &stubTranscript{
		msg: api.Message{
			ID:      "m1",
			Role:    api.MessageRoleAssistant,
			Content: content,
			NavigationRefs: []api.NavigationReference{
				{ID: "ref-0", ProjectID: "p1", RootID: "outside", Path: "tmp/scratch/a.yml", LocationID: "loc-a", Status: api.NavigationResolved, EntryKind: api.NavigationEntryKindFile},
				{ID: "ref-1", ProjectID: "p1", RootID: "outside", Path: "tmp/scratch/b.yml", FileID: "bound-b", LocationID: "loc-a", Status: api.NavigationResolved, EntryKind: api.NavigationEntryKindFile},
				{ID: "ref-2", ProjectID: "p1", RootID: "outside", Path: "etc/hosts", Explicit: true, Status: api.NavigationUnavailable},
				{
					ID: "ref-3", ProjectID: "p1", Path: "shared.yml", Status: api.NavigationAmbiguous,
					Candidates: []api.NavigationTarget{
						{ProjectID: "p1", RootID: "outside", Path: "tmp/scratch/a/shared.yml", FileID: "file-a", LocationID: "loc-a", EntryKind: api.NavigationEntryKindFile},
					},
				},
			},
		},
	}
	svc := New(
		stubSessions{sess: &api.Session{ID: "chat-1", ProjectID: "p1"}},
		st, nil, nil, admissionStubWorkspace{},
	)
	svc.SetProjects(admissionStubProjects{p: &project.Project{ID: "p1", Outside: project.Root{ID: "outside"}}})

	hidden := true
	seenIDs := []string{}
	resolver := func(_ context.Context, _ *project.Project, _ api.Message, refs []api.NavigationReference) ([]api.NavigationReference, error) {
		out := append([]api.NavigationReference{}, refs...)
		for i := range out {
			seenIDs = append(seenIDs, out[i].ID)
			if hidden {
				out[i].Status = api.NavigationUnavailable
			} else {
				out[i].Status = api.NavigationResolved
				out[i].EntryKind = api.NavigationEntryKindFile
			}
		}
		return out, nil
	}

	// Pass 1 (hidden): re-verifies ref-0 and ref-1; skips explicit no-anchor ref-2 and ambiguous ref-3.
	vis1, err := svc.ResolveNavigation(t.Context(), "chat-1", api.ResolveMessageNavigationRequest{MessageID: "m1", ContentSHA256: hash}, resolver)
	if err != nil {
		t.Fatalf("visibility pass 1: %v", err)
	}
	if len(seenIDs) != 2 || seenIDs[0] != "ref-0" || seenIDs[1] != "ref-1" {
		t.Fatalf("expected only ref-0 and ref-1 to be re-verified, saw %v", seenIDs)
	}
	if vis1.References[0].Status != api.NavigationUnavailable || vis1.References[1].Status != api.NavigationUnavailable {
		t.Fatalf("hidden refs must become unavailable on visibility check: %+v", vis1.References)
	}

	// Pass 2 (location restored): next visibility check restores both ref-0 and ref-1 to resolved.
	hidden = false
	seenIDs = nil
	vis2, err := svc.ResolveNavigation(t.Context(), "chat-1", api.ResolveMessageNavigationRequest{MessageID: "m1", ContentSHA256: hash}, resolver)
	if err != nil {
		t.Fatalf("visibility pass 2: %v", err)
	}
	if vis2.References[0].Status != api.NavigationResolved || vis2.References[0].FileID != "" || vis2.References[1].Status != api.NavigationResolved || vis2.References[1].FileID != "bound-b" {
		t.Fatalf("restored visibility check = %+v", vis2.References)
	}

	// Candidate selection propagates candidate.LocationID to resolver.
	idx := 0
	var selectedLocID string
	clickRes, err := svc.ResolveNavigation(t.Context(), "chat-1", api.ResolveMessageNavigationRequest{
		MessageID: "m1", ContentSHA256: hash, ReferenceID: "ref-3", CandidateIndex: &idx,
	}, func(_ context.Context, _ *project.Project, _ api.Message, refs []api.NavigationReference) ([]api.NavigationReference, error) {
		selectedLocID = refs[0].LocationID
		return refs, nil
	})
	if err != nil {
		t.Fatalf("candidate click: %v", err)
	}
	if selectedLocID != "loc-a" || len(clickRes.References) != 1 || clickRes.References[0].LocationID != "loc-a" {
		t.Fatalf("candidate LocationID was not propagated: selected=%q res=%+v", selectedLocID, clickRes.References)
	}
}

func TestNavigationRefsFailsClosedOnVisibleLocationLookupError(t *testing.T) {
	svc := &Service{
		sessionStore:    stubSessions{sess: &api.Session{ID: "chat-1", ProjectID: "p1"}},
		transcriptStore: &stubTranscript{},
		turnStore:       struct{ Turns }{},
		people:          struct{ People }{},
		projects:        admissionStubProjects{p: &project.Project{ID: "p1", Outside: project.Root{ID: "outside"}}},
		Workspace:       admissionStubWorkspace{},
	}
	svc.SetVisibleLocations(func(context.Context, string) ([]navigationref.VisibleLocation, error) {
		return nil, errors.New("db unavailable")
	})
	msgs := []api.Message{{
		ID:      "m1",
		Role:    api.MessageRoleAssistant,
		Content: "Inferred `secret.yml` and [explicit](/var/scratch/chat-1/secret.yml).",
		SourceContext: &api.SourceContext{
			Locations: []api.NavigationTarget{{
				ProjectID: "p1", RootID: "outside", Path: "var/scratch/chat-1/secret.yml",
				EntryKind: api.NavigationEntryKindFile, FileID: "file-secret",
			}},
		},
	}}
	svc.NavigationRefs(t.Context(), "chat-1", msgs)
	if len(msgs[0].NavigationRefs) != 1 {
		t.Fatalf("lookup error must fail closed (drop inferred, keep explicit unavailable): %+v", msgs[0].NavigationRefs)
	}
	ref := msgs[0].NavigationRefs[0]
	if !ref.Explicit || ref.Status != api.NavigationUnavailable || ref.FileID != "" || ref.LocationID != "" {
		t.Fatalf("explicit ref on lookup error must fail closed: %+v", ref)
	}
}

// A link that could not be checked is never stored as refused, and opening it
// reports the failure.
func TestUncheckedReferenceStaysOpenForTheNextRequest(t *testing.T) {
	const content = "See `a.yml` and `b.yml`."
	hash := store.NavigationContentHash(content)
	st := &stubTranscript{msg: api.Message{
		ID: "m1", Role: api.MessageRoleAssistant, Content: content,
		NavigationRefs: []api.NavigationReference{
			{ID: "unread", ProjectID: "p1", RootID: "r", Path: "a.yml", Status: api.NavigationPending},
			{ID: "read", ProjectID: "p1", RootID: "r", Path: "b.yml", Status: api.NavigationPending},
		},
	}}
	svc := New(stubSessions{sess: &api.Session{ID: "chat-1", ProjectID: "p1"}}, st, nil, nil, admissionStubWorkspace{})
	svc.SetProjects(admissionStubProjects{p: &project.Project{ID: "p1"}})
	failure := errors.New("volume did not answer")
	resolver := func(_ context.Context, _ *project.Project, _ api.Message, refs []api.NavigationReference) ([]api.NavigationReference, error) {
		out := append([]api.NavigationReference{}, refs...)
		var err error
		for i := range out {
			if out[i].ID == "unread" {
				err = failure
				continue
			}
			out[i].Status = api.NavigationResolved
		}
		return out, err
	}

	req := api.ResolveMessageNavigationRequest{MessageID: "m1", ContentSHA256: hash}
	checked, err := svc.ResolveNavigation(t.Context(), "chat-1", req, resolver)
	testutil.FailErr(t, "check the message's links", err)
	if checked.References[0].Status != api.NavigationPending || checked.References[1].Status != api.NavigationResolved {
		t.Fatalf("stored links = %+v, want the unread one pending and the other resolved", checked.References)
	}
	req.ReferenceID = "unread"
	if _, err := svc.ResolveNavigation(t.Context(), "chat-1", req, resolver); !errors.Is(err, ErrNavigationUnchecked) || !errors.Is(err, failure) {
		t.Fatalf("opened link = %v, want the unchecked failure", err)
	}
}

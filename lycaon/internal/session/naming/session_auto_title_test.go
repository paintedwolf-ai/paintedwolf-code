package naming

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/pkg/api"
)

type titleReadStore struct {
	Sessions
	session      *api.Session
	err          error
	reads        int
	updatedTitle string
}

func (s *titleReadStore) Get(context.Context, string) (*api.Session, error) {
	s.reads++
	return s.session, s.err
}

func (s *titleReadStore) UpdateTitleIfUnset(_ context.Context, _ string, title string) (bool, error) {
	s.updatedTitle = title
	return true, nil
}

type staticTitleRoots struct {
	path string
}

func (r staticTitleRoots) SettingsPath(context.Context, *api.Session) (string, error) {
	return r.path, nil
}

type captureTitleNamer struct {
	got   curationctx.Session
	calls int
	title string
}

func (n *captureTitleNamer) Namer(_, _, _, _ string) llm.UtilityNamer {
	return n
}

func (n *captureTitleNamer) Name(ctx context.Context, _, _ string) (string, error) {
	n.calls++
	n.got = curationctx.SessionFrom(ctx)
	return n.title, nil
}

func TestExistingTitleSkipsInferenceFromStaleSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session *api.Session
		err     error
	}{
		{name: "named", session: &api.Session{ID: "s", Title: "Existing title"}},
		{name: "deleted"},
		{name: "unavailable", err: errors.New("store unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &titleReadStore{session: tc.session, err: tc.err}
			service := New(store, nil, nil, nil)
			service.SessionFromPrompt(t.Context(), &api.Session{ID: "s"}, "A follow-up request")
			if store.reads != 1 {
				t.Fatalf("store reads = %d, want one current title lookup", store.reads)
			}
		})
	}
}

func TestSessionFromPromptPreservesOwnerIdentityInCurationContext(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "")
	sess := &api.Session{
		ID:            "sess-owner-title",
		OwnerPersonID: "person-owner-42",
		ProjectID:     "proj-cache-9",
	}
	store := &titleReadStore{session: &api.Session{ID: sess.ID, OwnerPersonID: sess.OwnerPersonID}}
	namer := &captureTitleNamer{title: "Prompt cache drift"}
	service := New(store, staticTitleRoots{path: "/tmp/proj-cache-9"}, namer, nil)

	service.SessionFromPrompt(t.Context(), sess, "Investigate prompt cache drift")

	if namer.calls != 1 {
		t.Fatalf("namer calls = %d, want 1", namer.calls)
	}
	if namer.got.OwnerPersonID != sess.OwnerPersonID {
		t.Fatalf("curationctx OwnerPersonID = %q, want %q", namer.got.OwnerPersonID, sess.OwnerPersonID)
	}
	if namer.got.SessionID != sess.ID || namer.got.ParentSessionID != "" ||
		namer.got.ProjectID != sess.ProjectID || namer.got.ProjectDir != "/tmp/proj-cache-9" {
		t.Fatalf("curationctx session = %+v, want top-level session ids and project dir preserved", namer.got)
	}
	if store.updatedTitle != "Prompt cache drift" {
		t.Fatalf("updated title = %q, want %q", store.updatedTitle, "Prompt cache drift")
	}
}

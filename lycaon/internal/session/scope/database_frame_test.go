package scope

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// frameStore is the session store with some of its reads failing.
type frameStore struct {
	Store
	scratch.Names
	modes interface {
		ResolveEffectiveMode(context.Context, string) (store.RootAuthority, error)
	}
	failMode, failBinding, failName error
	binding                         *store.WorktreeBinding
}

func (s *frameStore) ResolveEffectiveMode(ctx context.Context, id string) (store.RootAuthority, error) {
	if s.failMode != nil {
		return store.RootAuthority{}, s.failMode
	}
	return s.modes.ResolveEffectiveMode(ctx, id)
}

func (s *frameStore) GetWorktreeBinding(ctx context.Context, id string) (*store.WorktreeBinding, bool, error) {
	if s.failBinding != nil || s.binding != nil {
		return s.binding, s.binding != nil, s.failBinding
	}
	return s.Store.GetWorktreeBinding(ctx, id)
}

func (s *frameStore) NameFor(ctx context.Context, id string) (string, bool, error) {
	if s.failName != nil {
		return "", false, s.failName
	}
	return s.Names.NameFor(ctx, id)
}

// A session or profile without databases has no frame. Whatever keeps the frame
// of any other from being made is an error, never the same answer.
func TestReadDatabaseFrameTellsFailureFromNone(t *testing.T) {
	const querying, reading = "querying", "reading"
	refused := errors.New("read refused")
	for _, tc := range []struct {
		name     string
		profile  string
		change   func(*Service, *frameStore, *api.Session)
		has, err bool
	}{
		{name: "attached folder", has: true},
		{name: "profile without commands", profile: reading},
		{name: "session without a project", change: func(_ *Service, _ *frameStore, s *api.Session) { s.ProjectID = "" }},
		{name: "host without databases", change: func(m *Service, _ *frameStore, _ *api.Session) { m.databases = nil }},
		{name: "projects without a registry", change: func(m *Service, _ *frameStore, _ *api.Session) { m.projects = fakeProjects{} }},
		{name: "mode unreadable", err: true, change: func(_ *Service, s *frameStore, _ *api.Session) { s.failMode = refused }},
		{name: "folder name unreadable", err: true, change: func(_ *Service, s *frameStore, _ *api.Session) { s.failName = refused }},
		{name: "worktree unreadable", err: true, change: func(_ *Service, s *frameStore, _ *api.Session) { s.failBinding = refused }},
		{name: "worktree removed", err: true, change: func(_ *Service, s *frameStore, _ *api.Session) {
			s.binding = &store.WorktreeBinding{WorktreeID: "tree", SessionID: "chat", Toplevel: "/removed", WorktreePath: "/removed/tree", Branch: "work"}
		}},
		{name: "databases closed", err: true, change: func(m *Service, _ *frameStore, _ *api.Session) {
			testutil.FailErr(t, "close databases", m.CloseDatabases())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := testdbfixture.Open(t, "frame.db")
			testdbseed.InsertSession(t, database, "chat", "project")
			testdbseed.InsertProjectRootWithID(t, database, "project", "root", t.TempDir())
			_, err := database.ExecContext(t.Context(), "UPDATE sessions SET scratch_name = 'abcdefghij' WHERE id = 'chat'")
			testutil.FailErr(t, "name the session's folder", err)
			sessions := store.NewSQL(database).Sessions
			source := &frameStore{Store: sessions, Names: sessions, modes: sessions}
			service := New(source)
			service.SetProjects(project.NewSQLRegistry(database))
			folders := scratch.New(filepath.Join(t.TempDir(), "state"))
			folders.BindNames(source)
			boundary := sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
				{ID: querying, Tools: map[string]bool{"command": true}, CommandEffects: toolcontract.AllCommandEffects()},
				{ID: reading, Tools: map[string]bool{"read": true}},
			})
			testutil.FailErr(t, "bind databases", service.BindDatabases(t.Context(), folders, boundary))
			t.Cleanup(func() { testutil.FailErr(t, "close databases", service.CloseDatabases()) })
			sess, err := sessions.Get(t.Context(), "chat")
			testutil.FailErr(t, "read session", err)
			if tc.change != nil {
				tc.change(service, source, sess)
			}
			profile := tc.profile
			if profile == "" {
				profile = querying
			}

			frame, err := service.ReadDatabaseFrame(t.Context(), sess, profile)
			if (frame != nil) != tc.has || (err != nil) != tc.err {
				t.Errorf("read a frame %t with error %v, want %t and an error %t", frame != nil, err, tc.has, tc.err)
			}
			if frame.ListsFolder() != tc.has {
				t.Errorf("the frame lists the folder %t, want %t", !tc.has, tc.has)
			}
			if known := service.DatabaseFrame(t.Context(), sess, profile); (known != nil) != tc.has {
				t.Errorf("a caller without errors gets a frame %t, want %t", known != nil, tc.has)
			}
			foreign := &api.WorkerTask{ID: "foreign", Attempt: 1, Status: api.WorkerStatusRunning}
			if service.InvestigationFrame(t.Context(), sess, profile, foreign) != nil {
				t.Error("a job that this session does not hold gets a frame")
			}
		})
	}
}

package database

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// registrySession runs tools in one chat whose folders and databases come from
// the production registry, scratch owner and context builder.
type registrySession struct {
	// owner outlives the subtests that restart the databases.
	owner      *testing.T
	f          *databaseFixture
	home, peer string
	sessions   sessionstore.SessionRepository
	sess       *api.Session
	registry   *project.SQLRegistry
	service    *sessionscope.Service
	folders    *scratch.Folders
	restricted bool
	latest     tools.ToolContext
	// extend adds what one test needs to each call's context.
	extend func(*tools.ToolContext)
}

func newRegistrySession(t *testing.T, peerFirst bool) *registrySession {
	t.Helper()
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	r := &registrySession{owner: t, f: newComposedProgramFixture(t), home: t.TempDir(), peer: t.TempDir()}
	f, ctx := r.f, t.Context()
	testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, "root", f.Dir)
	testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, "peer", r.peer)
	_, err := f.Database.ExecContext(ctx, "UPDATE project_roots SET variable=label WHERE project_id=? AND kind!='outside'", testdbseed.DefaultProjectID)
	testutil.FailErr(t, "assign project variables", err)
	if peerFirst {
		_, err = f.Database.ExecContext(ctx, "UPDATE project_roots SET added_at='2001-01-01T00:00:00Z' WHERE project_id=? AND id='peer'", testdbseed.DefaultProjectID)
		testutil.FailErr(t, "place peer before primary", err)
	}
	_, err = f.Database.ExecContext(ctx, "UPDATE sessions SET scratch_name='abcdefghij' WHERE id=?", f.Session)
	testutil.FailErr(t, "folder assignment", err)
	r.sessions = sessionstore.NewSQL(f.Database).Sessions
	r.setMode(t, api.SessionModeAsk)
	r.registry = project.NewSQLRegistry(f.Database)
	testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(f.Dir, "source.go"), []byte("package src\nfunc Caller(){ Callee() }\nfunc Callee(){}\n"), 0600))
	r.start()
	t.Cleanup(func() { testutil.FailErr(t, "close database views", r.service.CloseDatabases()) })
	return r
}

// start opens the chat's databases as a new host does.
func (r *registrySession) start() {
	t := r.owner
	t.Helper()
	ctx := t.Context()
	r.service = sessionscope.New(r.sessions)
	r.service.SetProjects(r.registry)
	r.folders = scratch.New(r.home)
	r.folders.BindNames(r.sessions)
	testutil.FailErr(t, "install namespace", r.service.BindDatabases(ctx, r.folders, r.f.Boundary))
	life := new(execution.Lifetime)
	life.SetScratch(r.folders)
	contexts := toolcontext.New(r.sessions, nil, r.service, limits.New(settings.SessionLimits{}, r.service), profiles.New(r.sessions, nil, r.service), nil, life)
	contexts.SetProjects(r.registry)
	r.f.Configure = func(tc *tools.ToolContext) {
		live, err := contexts.Build(ctx, r.sess, tc.ProfileID(), inject.Machine{ProfileID: tc.ProfileID()})
		testutil.FailErr(t, "tool context", err)
		tc.Source.Roots = live.Source.Roots
		tc.Source.ActiveRootID = live.Source.ActiveRootID
		tc.Source.ReadOnly = r.restricted
		tc.Source.AskMode = r.sess.Mode == api.SessionModeAsk
		tc.Host.Databases = live.Host.Databases
		if r.extend != nil {
			r.extend(tc)
		}
		r.latest = *tc
		if tc.Host.Databases == nil {
			t.Fatal("database runtime missing")
		}
	}
}

// restart ends the host's databases and opens them again from what is saved.
func (r *registrySession) restart(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "stop databases", r.service.CloseDatabases())
	r.start()
}

func (r *registrySession) setMode(t *testing.T, mode api.SessionMode) {
	t.Helper()
	sess, err := r.sessions.SetMode(t.Context(), r.f.Session, mode)
	testutil.FailErr(t, "set session mode", err)
	r.sess = sess
}

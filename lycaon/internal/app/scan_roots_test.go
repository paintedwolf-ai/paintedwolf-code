package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	sessioncatalog "github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type staticAgentProfiles map[string]agentdef.Profile

func (s staticAgentProfiles) Get(id string) (agentdef.Profile, error) {
	p, ok := s[id]
	if !ok {
		return agentdef.Profile{}, errors.New("unknown agent")
	}
	return p, nil
}

type failingProjectRegistry struct {
	project.Registry
	err error
}

func (r failingProjectRegistry) Get(context.Context, string) (*project.Project, error) {
	return nil, r.err
}

// Scan records follow files: whoever may read a folder's files sees its scans
// through proof readers, scan tools and the session's scan summary.
func TestScanReadersAgreeOnTheFoldersASessionSees(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	t.Setenv("HOME", home)
	protected := filepath.Join(home, ".ssh")
	testutil.FailErr(t, "create protected folder", os.Mkdir(protected, 0o700))
	previous := confine.SetKeyMaterialSource(func() confine.KeyMaterial { return confine.KeyMaterial{Paths: []string{"~/.ssh"}} })
	t.Cleanup(func() { confine.SetKeyMaterialSource(previous) })
	sqlDB := testdbfixture.Open(t, "scan-folders")
	projects := project.NewSQLRegistry(sqlDB)
	proj, err := projects.Create(ctx, project.CreateParams{Name: "folders", Roots: []project.AttachRootParams{{Path: t.TempDir()}, {Path: t.TempDir()}, {Path: protected}}})
	testutil.FailErr(t, "create project", err)
	other, err := projects.Create(ctx, project.CreateParams{Name: "other", Roots: []project.AttachRootParams{{Path: t.TempDir()}}})
	testutil.FailErr(t, "create other project", err)
	repos := sessionstore.NewSQL(sqlDB)
	workspace := sessionscope.New(repos.Sessions)
	workspace.SetProjects(projects)
	refs := proj.SourceRoots()
	r := scanRoots{
		projects: projects, sessions: repos.Sessions,
		manager: &session.Host{Workspace: workspace},
		host: &toolhost.Runtime{Boundary: sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{
			{ID: "coordinator", ReadGlobs: []string{"**"}},
		})},
	}
	chat, err := repos.Sessions.Create(ctx, wire.CreateSessionRequest{ProjectID: proj.ID, Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "create chat", err)
	want := []string{scanRootPath(refs[0].Path), scanRootPath(refs[1].Path)}
	for _, c := range []struct{ name, parent, active string }{
		{"chat", "", refs[0].ID},
		{"worker in the first folder", chat.ID, refs[0].ID},
		{"worker in the second folder", chat.ID, refs[1].ID},
	} {
		sessionID := chat.ID
		if c.parent != "" {
			sessionID = c.name
			testdbseed.InsertChildSession(t, sqlDB, sessionID, c.parent)
		}
		_, err = sqlDB.ExecContext(ctx, `UPDATE sessions SET workspace_root_id = ? WHERE id = ?`, c.active, sessionID)
		testutil.FailErr(t, "choose folder", err)
		sess, err := repos.Sessions.Get(ctx, sessionID)
		testutil.FailErr(t, "read session", err)
		roots, err := workspace.Roots(ctx, sess)
		testutil.FailErr(t, "session folders", err)
		call := tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: proj.ID, SessionID: sessionID, ParentSessionID: c.parent, Agent: "coordinator"},
			Source:   tools.InvocationSource{Roots: roots, ActiveRootID: c.active},
		}
		var files, proofs, summary, scanTools []string
		for _, ref := range append(refs, other.SourceRoots()...) {
			if file, err := projectpaths.ResolveRead(ctx, r.host.Boundary, call, filepath.Join(ref.Path, "main.go")); err == nil && !file.External {
				files = append(files, scanRootPath(ref.Path))
			}
			ok, err := r.visible(ctx, sessionID, ref.ID)
			testutil.FailErr(t, "visible", err)
			if ok {
				proofs = append(proofs, scanRootPath(ref.Path))
			}
		}
		status, err := r.sessionScope(ctx, call)
		testutil.FailErr(t, "session scope", err)
		for _, folder := range status.Folders {
			summary = append(summary, folder.RootPath)
		}
		caller, err := r.toolScope(ctx, call)
		testutil.FailErr(t, "tool scope", err)
		for _, folder := range caller.Folders {
			scanTools = append(scanTools, folder.CanonicalPath)
		}
		if !slices.Equal(files, want) || !slices.Equal(proofs, want) || !slices.Equal(summary, want) || !slices.Equal(scanTools, want) {
			t.Errorf("%s: files %v, proofs %v, summary %v, tools %v; want %v", c.name, files, proofs, summary, scanTools, want)
		}
	}
}

func TestScanRootsVisibleUsesSessionToolProfile(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "scan-roots")
	projects := project.NewSQLRegistry(sqlDB)
	rootDir := t.TempDir()
	proj, err := projects.Create(ctx, project.CreateParams{
		Name:  "scan-roots-profile",
		Roots: []project.AttachRootParams{{Path: rootDir}},
	})
	testutil.FailErr(t, "create project", err)
	rootID := proj.Roots[0].ID

	repos := sessionstore.NewSQL(sqlDB)
	workspace := sessionscope.New(repos.Sessions)
	workspace.SetProjects(projects)

	coordSess, err := repos.Sessions.Create(ctx, wire.CreateSessionRequest{
		ProjectID: proj.ID,
		Posture:   wire.SessionPostureBuild,
	}, proj.ID)
	testutil.FailErr(t, "create coordinator session", err)

	workerSess, err := repos.Sessions.Create(ctx, wire.CreateSessionRequest{
		ProjectID: proj.ID,
		Posture:   wire.SessionPostureBuild,
	}, proj.ID)
	testutil.FailErr(t, "create worker session", err)
	testutil.FailErr(t, "configure worker session", repos.Sessions.UpdateSession(ctx, workerSess.ID, func(s *wire.Session) {
		s.ParentSessionID = coordSess.ID
		s.AgentType = "implementer"
		s.WorkspaceRootID = rootID
	}))

	newBoundary := func(profileID string) *toolhost.Runtime {
		return &toolhost.Runtime{
			Boundary: sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{
				ID:        profileID,
				ReadGlobs: []string{"**"},
			}}),
		}
	}

	t.Run("coordinator defaults to coordinator profile", func(t *testing.T) {
		profSvc := profiles.New(repos.Sessions, nil, workspace)
		r := scanRoots{
			projects: projects,
			sessions: repos.Sessions,
			manager:  &session.Host{Workspace: workspace, Profiles: profSvc},
			host:     newBoundary("coordinator"),
		}
		ok, err := r.visible(ctx, coordSess.ID, rootID)
		testutil.FailErr(t, "coordinator visible", err)
		if !ok {
			t.Fatal("coordinator visible = false, want true")
		}
		r.host = newBoundary("worker_profile")
		if ok, err := r.visible(ctx, coordSess.ID, rootID); err == nil || ok {
			t.Fatalf("coordinator with wrong boundary = (%v, %v), want error", ok, err)
		}
	})

	t.Run("coordinator uses active workflow profile", func(t *testing.T) {
		profSvc := profiles.New(repos.Sessions, nil, workspace)
		profSvc.SetCoordinatorProfile(func(context.Context, string) (string, error) { return "workflow_coord", nil })
		r := scanRoots{
			projects: projects,
			sessions: repos.Sessions,
			manager:  &session.Host{Workspace: workspace, Profiles: profSvc},
			host:     newBoundary("workflow_coord"),
		}
		ok, err := r.visible(ctx, coordSess.ID, rootID)
		testutil.FailErr(t, "workflow coordinator visible", err)
		if !ok {
			t.Fatal("workflow coordinator visible = false, want true")
		}
		r.host = newBoundary("coordinator")
		if ok, err := r.visible(ctx, coordSess.ID, rootID); err == nil || ok {
			t.Fatalf("workflow coordinator with default boundary = (%v, %v), want error", ok, err)
		}
	})

	t.Run("worker uses agent tool profile", func(t *testing.T) {
		profSvc := profiles.New(repos.Sessions, nil, workspace)
		profSvc.SetAgentRegistry(staticAgentProfiles{
			"implementer": {ID: "implementer", ToolProfile: "worker_profile"},
		})
		r := scanRoots{
			projects: projects,
			sessions: repos.Sessions,
			manager:  &session.Host{Workspace: workspace, Profiles: profSvc},
			host:     newBoundary("worker_profile"),
		}
		ok, err := r.visible(ctx, workerSess.ID, rootID)
		testutil.FailErr(t, "worker visible", err)
		if !ok {
			t.Fatal("worker visible = false, want true")
		}
		r.host = newBoundary("coordinator")
		if ok, err := r.visible(ctx, workerSess.ID, rootID); err == nil || ok {
			t.Fatalf("worker with coordinator-only boundary = (%v, %v), want error", ok, err)
		}
	})

	t.Run("closed catalog session fails closed", func(t *testing.T) {
		catalogErr := errors.New("project catalog offline")
		cat := sessioncatalog.New(nil)
		cat.SetCatalogViewCache(catalogview.NewCache(t.TempDir(), nil))
		cat.SetProjects(failingProjectRegistry{err: catalogErr})
		profSvc := profiles.New(repos.Sessions, &cat, workspace)
		r := scanRoots{
			projects: projects,
			sessions: repos.Sessions,
			manager:  &session.Host{Workspace: workspace, Profiles: profSvc},
			host:     newBoundary("coordinator"),
		}
		ok, err := r.visible(ctx, coordSess.ID, rootID)
		if ok || !errors.Is(err, catalogErr) {
			t.Fatalf("closed catalog session visible = (%v, %v), want (false, %v)", ok, err, catalogErr)
		}
	})
}

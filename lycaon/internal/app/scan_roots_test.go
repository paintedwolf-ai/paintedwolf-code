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
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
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

// A session without authority over the project it names learns that the scan
// summary is withheld; no rows alone would read as no scans.
func TestScanSummaryWithoutAuthorityIsWithheld(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "scan-authority")
	projects := project.NewSQLRegistry(sqlDB)
	proj, err := projects.Create(t.Context(), project.CreateParams{Name: "named", Roots: []project.AttachRootParams{{Path: t.TempDir()}}})
	testutil.FailErr(t, "create project", err)
	other, err := projects.Create(t.Context(), project.CreateParams{Name: "other", Roots: []project.AttachRootParams{{Path: t.TempDir()}}})
	testutil.FailErr(t, "create other project", err)
	sessions := sessionstore.NewSQL(sqlDB).Sessions
	chat, err := sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: proj.ID, Posture: wire.SessionPostureBuild}, proj.ID)
	testutil.FailErr(t, "create chat", err)
	provider := &scanrecords.Provider{Passes: scanbase.NewSQLStore(sqlDB).FullPasses}
	for _, c := range []struct {
		name, project, session string
		projects               *project.SQLRegistry
		withheld               bool
	}{
		{"its own project", proj.ID, chat.ID, projects, false},
		{"no project", "", chat.ID, projects, true},
		{"no session", proj.ID, "", projects, true},
		{"session gone", proj.ID, "gone", projects, true},
		{"another project", other.ID, chat.ID, projects, true},
		{"project gone", proj.ID, chat.ID, project.NewSQLRegistry(testdbfixture.Open(t, "without-projects")), true},
	} {
		roots := scanRoots{projects: c.projects, sessions: sessions}
		call := tools.ToolContext{Identity: tools.InvocationIdentity{ProjectID: c.project, SessionID: c.session}}
		readers := &recordrelations.Readers{}
		provider.BindSession(readers, func(ctx context.Context) (scanrecords.SessionSummaryScope, error) {
			return roots.sessionScope(ctx, call)
		})
		status, statusGaps, err := readers.ScanStatus(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, c.name+": scan_status", err)
		details, detailGaps, err := readers.ScanDetails(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, c.name+": scan_details", err)
		isWithheld := func(gap recordrelations.Incomplete) bool { return gap.Reason == recordrelations.ReasonWithheld }
		if len(status) != 0 || len(details) != 0 || slices.ContainsFunc(statusGaps, isWithheld) != c.withheld || slices.ContainsFunc(detailGaps, isWithheld) != c.withheld {
			t.Errorf("%s: status %v with gaps %v, details %v with gaps %v; want withheld %v", c.name, status, statusGaps, details, detailGaps, c.withheld)
		}
	}
}

// A project that cannot be read fails every scan reader. Its folders are never
// left out, because the remaining counts would look complete. A project that is
// gone, or whose folders changed since, has no folder to read.
func TestScanScopeReportsAFailedProjectRead(t *testing.T) {
	projects := project.NewSQLRegistry(testdbfixture.Open(t, "scan-unread-project"))
	proj, err := projects.Create(t.Context(), project.CreateParams{Name: "unread", Roots: []project.AttachRootParams{{Path: t.TempDir()}}})
	testutil.FailErr(t, "create project", err)
	refs := proj.SourceRoots()
	roots := scanRoots{projects: projects}
	callFor := func(projectID string) tools.ToolContext {
		return tools.ToolContext{
			Identity: tools.InvocationIdentity{ProjectID: projectID, SessionID: "chat", Agent: "coordinator"},
			Source:   tools.InvocationSource{Roots: refs, ActiveRootID: refs[0].ID},
		}
	}

	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	_, failure := projects.Get(stopped, proj.ID)
	if failure == nil {
		t.Fatal("the project was read after its context ended")
	}
	if _, ok, err := roots.scope(stopped, callFor(proj.ID), refs[0].ID, ""); ok || !errors.Is(err, failure) {
		t.Errorf("failed read: folder admitted %v with error %v, want %v", ok, err, failure)
	}
	if caller, err := roots.toolScope(stopped, callFor(proj.ID)); !errors.Is(err, failure) {
		t.Errorf("failed read: scan tools got folders %v with error %v, want %v", caller.Folders, err, failure)
	}
	for name, c := range map[string]struct{ project, epoch string }{
		"project gone":    {"gone", ""},
		"folders changed": {proj.ID, "another"},
	} {
		if _, ok, err := roots.scope(t.Context(), callFor(c.project), refs[0].ID, c.epoch); ok || err != nil {
			t.Errorf("%s: folder admitted %v with error %v, want no folder", name, ok, err)
		}
	}

	readers := &recordrelations.Readers{}
	(&scanrecords.Provider{}).BindUnreadRoot(readers, failure)
	for _, rel := range recordrelations.All() {
		if rel.Database != recordrelations.RootDatabase || rel.Owner != "scans" {
			continue
		}
		if _, _, err := readers.ReadRows(t.Context(), rel.Name, recordrelations.Request{}); !errors.Is(err, failure) {
			t.Errorf("%s: error %v, want the failed read", rel.Name, err)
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
		unread := errors.New("workflow state unavailable")
		profSvc.SetCoordinatorProfile(func(context.Context, string) (string, error) { return "", unread })
		if ok, err := r.visible(ctx, coordSess.ID, rootID); ok || !errors.Is(err, unread) {
			t.Fatalf("unread workflow with a usable default profile = (%v, %v)", ok, err)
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

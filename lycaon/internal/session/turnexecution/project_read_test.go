package turnexecution

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/session/workerexecution"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type projectReader struct {
	reads int
	err   error
	dir   string
}

func (r *projectReader) Get(_ context.Context, id string) (*project.Project, error) {
	r.reads++
	if r.reads == 1 {
		return nil, r.err
	}
	return &project.Project{
		ID:    id,
		Roots: []project.Root{{ID: "root", ProjectID: id, Path: r.dir, IsPrimary: true}},
		TrustEnabled: map[string]bool{
			projectcontrib.SurfaceProjectSettings: true,
			projectcontrib.SurfacePromptOverrides: true,
		},
	}, nil
}

func TestUnreadSettingsStopBeforeTheTurnBegins(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	trust, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "trust.yaml"))
	testutil.FailErr(t, "create trust", err)
	workspace := scope.New(nil)
	projects := &projectReader{err: errors.New("project unavailable"), dir: t.TempDir()}
	workspace.SetProjects(projects)
	workspace.SetTrust(trust)
	svc := &Service{
		Workspace:    workspace,
		sessionStore: st.Sessions,
		Execution:    execution.NewLifetime(lifecycle.New(st.Sessions)),
		Turns:        execution.NewJournal(st.Turns),
	}
	input := promptinput.Input{TurnKind: turnkind.User, Text: "Review the project."}
	if _, err := svc.Run(ctx, sess.ID, input); !errors.Is(err, projects.err) {
		t.Fatalf("turn error = %v, want the project error", err)
	}
	var turns int
	err = st.DB().QueryRowContext(ctx, "SELECT count(*) FROM turns WHERE session_id = ?", sess.ID).Scan(&turns)
	testutil.FailErr(t, "read turns", err)
	if turns != 0 || projects.reads != 1 {
		t.Fatalf("%d turns after %d project reads, want none after the first failure", turns, projects.reads)
	}

	// Workers must resolve their model policy before a child or its initial
	// assignment can be stored, even if cleanup would normally remove both.
	_, err = st.DB().ExecContext(ctx, `CREATE TRIGGER reject_child BEFORE INSERT ON sessions
		BEGIN SELECT RAISE(ABORT, 'child inserted before settings'); END`)
	testutil.FailErr(t, "reject a premature child insert", err)
	projects.reads = 0
	workers := workerexecution.New(st.Sessions, st.Evidence, workspace, svc.Execution.Gate, nil, nil, &llm.StaticModelRouter{}, workerexecution.PeerServices{})
	child, err := workers.SpawnChild(ctx, sess.ID, api.SpawnChildRequest{AgentType: "implementer", Prompt: "Review the change."})
	if child != nil || !errors.Is(err, projects.err) || projects.reads != 1 {
		t.Fatalf("worker %v after %d project reads, error %v", child, projects.reads, err)
	}

	// A later move belongs to the following request, even when the model
	// and prompt read separately.
	sess.WorkspaceRootID = "root"
	for i := range 2 {
		want := projects.dir
		turn, err := workspace.WithOverlays(ctx, sess)
		testutil.FailErr(t, "resolve turn settings", err)
		projects.dir = t.TempDir()
		path, err := workspace.SettingsPath(turn, sess)
		testutil.FailErr(t, "resolve settings path", err)
		roots, err := workspace.PromptRoots(turn, sess)
		testutil.FailErr(t, "resolve prompt roots", err)
		if path != want || len(roots) != 1 || roots[0] != want || projects.reads != i+2 {
			t.Fatalf("settings %q, prompt %v, reads %d, want %q after %d reads", path, roots, projects.reads, want, i+2)
		}
	}
}

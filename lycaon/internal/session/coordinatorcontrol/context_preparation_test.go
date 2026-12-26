package coordinatorcontrol

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/session/promptsource"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPopulatePreparationFrameProjectsAuthoritativeRootCount(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "prep-frame.db")
	projects := project.NewSQLRegistry(sqlDB)
	sessions := store.NewSQL(sqlDB).Sessions

	rootDir := t.TempDir()
	rootedProj, err := projecttest.CreateWithRoot(ctx, projects, rootDir)
	testutil.FailErr(t, "create rooted project", err)

	rootlessProj, err := projects.Create(ctx, project.CreateParams{
		Name: "Rootless Project",
	})
	testutil.FailErr(t, "create rootless project", err)

	workspace := sessionscope.New(sessions)
	workspace.SetProjects(projects)

	svc := &Service{
		Context: &promptsource.Context{Workspace: workspace},
		Model:   &promptsource.Model{Workspace: workspace},
	}

	cases := []struct {
		name           string
		projectID      string
		overlayRoots   []string
		wantRootCount  int
		wantOverlayLen int
	}{
		{
			name:           "rooted_project",
			projectID:      rootedProj.ID,
			overlayRoots:   []string{rootDir},
			wantRootCount:  1,
			wantOverlayLen: 1,
		},
		{
			name:           "rootless_draft",
			projectID:      rootlessProj.ID,
			overlayRoots:   nil,
			wantRootCount:  0,
			wantOverlayLen: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sess := &api.Session{
				ID:        "sess-" + tc.name,
				ProjectID: tc.projectID,
				Posture:   api.SessionPostureBuild,
			}
			frame := inject.CoordinatorTurnFrame{}
			testutil.FailErr(t, "populatePreparationFrame", svc.populatePreparationFrame(ctx, sess, tc.overlayRoots, &frame))
			if frame.ProjectRootCount != tc.wantRootCount {
				t.Fatalf("frame.ProjectRootCount = %d, want %d", frame.ProjectRootCount, tc.wantRootCount)
			}
			if len(frame.OverlayRootPaths) != tc.wantOverlayLen {
				t.Fatalf("len(frame.OverlayRootPaths) = %d, want %d", len(frame.OverlayRootPaths), tc.wantOverlayLen)
			}
			if !slices.Equal(frame.OverlayRootPaths, tc.overlayRoots) {
				t.Fatalf("frame.OverlayRootPaths = %v, want %v", frame.OverlayRootPaths, tc.overlayRoots)
			}
		})
	}
}

type failOnceProjectReader struct {
	base    *project.SQLRegistry
	failErr error
	failed  bool
}

func (f *failOnceProjectReader) Get(ctx context.Context, id string) (*project.Project, error) {
	if !f.failed {
		f.failed = true
		return nil, f.failErr
	}
	return f.base.Get(ctx, id)
}

func TestPopulatePreparationFrameFailsWhenProjectUnreadableOnceAndRecovers(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "prep-frame-fail-once.db")
	projects := project.NewSQLRegistry(sqlDB)
	sessions := store.NewSQL(sqlDB).Sessions

	rootDir := t.TempDir()
	rootedProj, err := projecttest.CreateWithRoot(ctx, projects, rootDir)
	testutil.FailErr(t, "create rooted project", err)

	readErr := errors.New("temporary project store outage")
	workspace := sessionscope.New(sessions)
	workspace.SetProjects(&failOnceProjectReader{base: projects, failErr: readErr})

	svc := &Service{
		Context: &promptsource.Context{Workspace: workspace},
		Model:   &promptsource.Model{Workspace: workspace},
	}

	sess := &api.Session{
		ID:        "sess-fail-once",
		ProjectID: rootedProj.ID,
		Posture:   api.SessionPostureBuild,
	}
	var first inject.CoordinatorTurnFrame
	if err := svc.populatePreparationFrame(ctx, sess, []string{rootDir}, &first); !errors.Is(err, readErr) {
		t.Fatalf("first populatePreparationFrame err = %v, want %v", err, readErr)
	}
	var second inject.CoordinatorTurnFrame
	testutil.FailErr(t, "second populatePreparationFrame", svc.populatePreparationFrame(ctx, sess, []string{rootDir}, &second))
	if second.ProjectRootCount != 1 {
		t.Fatalf("second frame.ProjectRootCount = %d, want 1", second.ProjectRootCount)
	}

	// A chat that genuinely has no project still prepares with zero roots.
	noProjectSess := &api.Session{
		ID:      "sess-no-project",
		Posture: api.SessionPostureBuild,
	}
	var noProjectFrame inject.CoordinatorTurnFrame
	testutil.FailErr(t, "no-project populatePreparationFrame", svc.populatePreparationFrame(ctx, noProjectSess, nil, &noProjectFrame))
	if noProjectFrame.ProjectRootCount != 0 {
		t.Fatalf("no-project frame.ProjectRootCount = %d, want 0", noProjectFrame.ProjectRootCount)
	}
}

func TestPreparationProjectsOnlyTheMissingAgentRun(t *testing.T) {
	service := &Service{}
	for _, tc := range []struct {
		mode   api.SessionMode
		status string
		want   string
	}{
		{api.SessionModeAgent, "", "running"},
		{api.SessionModeAsk, "", ""},
		{api.SessionModeAgent, "paused", "paused"},
		{api.SessionModeAsk, "running", "running"},
	} {
		sess := &api.Session{Mode: tc.mode}
		frame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{RunStatus: tc.status}}
		if err := service.populatePreparationFrame(t.Context(), sess, nil, &frame); err != nil || frame.RunContext.RunStatus != tc.want || frame.RunContext.RunID != "" {
			t.Fatalf("mode %s, status %q: run %q/%q, error %v", tc.mode, tc.status, frame.RunContext.RunID, frame.RunContext.RunStatus, err)
		}
	}
}

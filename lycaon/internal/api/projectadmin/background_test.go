package projectadmin

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/lycaon/lycaon/internal/api/gitadmin"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/api/sourceapi"
	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type backgroundRegistry struct {
	project.Registry
	err error
}

func (r backgroundRegistry) Get(_ context.Context, id string) (*project.Project, error) {
	return &project.Project{ID: id}, r.err
}

func backgroundRequest(id, process string) *http.Request {
	route := chi.NewRouteContext()
	route.URLParams.Add("id", id)
	route.URLParams.Add("process_id", process)
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	return req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
}

func TestBackgroundHandlersRefuseBeforeReachingProcesses(t *testing.T) {
	t.Parallel()
	missing := &Projects{Registry: backgroundRegistry{err: project.ErrNotFound}, responses: &httpio.Responder{}}
	for name, handle := range map[string]http.HandlerFunc{
		"list": missing.HandleListProjectBackgroundProcesses,
		"stop": missing.HandleStopProjectBackgroundProcess,
	} {
		rec := httptest.NewRecorder()
		handle(rec, backgroundRequest("p", "job"))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s on a missing project = %d", name, rec.Code)
		}
	}
	present := &Projects{Registry: backgroundRegistry{}, responses: &httpio.Responder{}}
	rec := httptest.NewRecorder()
	present.HandleStopProjectBackgroundProcess(rec, backgroundRequest("p", " "))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("stop without a process id = %d", rec.Code)
	}
}

type failingDeleteRegistry struct {
	project.Registry
	deleteErr error
}

func (r failingDeleteRegistry) Delete(_ context.Context, _ string) error {
	return r.deleteErr
}

func TestRootAttachWarmAndFailedDeleteDoNotWakeParkedProjectWatch(t *testing.T) {
	releaseWatchers := repochange.AcquireWatcherLifetime()
	t.Cleanup(func() {
		testutil.FailErr(t, "release watcher lifetime", releaseWatchers(context.Background()))
	})

	for _, tc := range []struct {
		name   string
		parked bool
	}{
		{"parked", true},
		{"active", false},
	} {
		t.Run("root_attach_background_warm/"+tc.name, func(t *testing.T) {
			roots, _, p := newProjectWatchFixture(t, tc.parked)
			// Catalog and Git warming can watch the new root independently.
			// Only the project watch should also subscribe to the original root.
			attached, err := roots.Registry.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: t.TempDir(), Label: "Second"})
			testutil.FailErr(t, "attach second folder", err)
			roots.attachRootBackgroundWarm(t.Context(), p.ID, attached.After.Roots[1].Path)
			assertProjectWatchState(t, roots, p, tc.parked)
		})

		t.Run("failed_delete_after_suspend/"+tc.name, func(t *testing.T) {
			roots, removal, p := newProjectWatchFixture(t, tc.parked)
			deleteErr := errors.New("injected registry delete failure")
			removal.Registry = failingDeleteRegistry{Registry: roots.Registry, deleteErr: deleteErr}
			err := deleteOnce(t, removal, p.ID)
			if !errors.Is(err, deleteErr) {
				t.Fatalf("deleteProject returned %v, want injected registry failure", err)
			}
			assertProjectWatchState(t, roots, p, tc.parked)
		})
	}
}

// deleteOnce runs a deletion as its record does, with what it releases at the end.
func deleteOnce(t *testing.T, removal *Removal, projectID string) error {
	t.Helper()
	drained, release, err := removal.hold(t.Context(), projectID)
	testutil.FailErr(t, "hold the project", err)
	var released []func()
	err = removal.deleteProject(t.Context(), projectremoval.Removal{
		ProjectID: projectID, Drained: drained, Released: func(then func()) { released = append(released, then) },
		Progress: func(wire.ProjectRemovalProgress) {}, LeavesChanged: func([]string) error { return nil },
		Owes: func(projectremoval.FollowUp) error { return nil },
	})
	release()
	for _, then := range released {
		then()
	}
	return err
}

func newProjectWatchFixture(t *testing.T, parked bool) (*Roots, *Removal, *project.Project) {
	t.Helper()
	var d apitestdeps.Deps
	apitestdeps.Fill(t, &d)
	p, err := projecttest.CreateWithRoot(t.Context(), d.Projects, t.TempDir())
	testutil.FailErr(t, "create project", err)
	bg := &taskgroup.Group{}
	deps := sourceapi.Deps{
		ProjectRegistry: d.Projects,
		SessionStore:    d.Store,
		EditorDocuments: d.EditorDocuments,
		FileOperations:  d.FileOperations,
		ManagedSecrets:  d.ManagedSecrets,
		MutationGate:    d.MutationGate,
		SourceLedger:    d.SourceLedger,
		SourceMutations: d.SourceMutations,
		Tasks:           d.Tasks,
		Branches:        d.Branches,
		WatchNeedsSeed:  func(string) bool { return false },
	}
	deps.Briefings.Files = d.FileBriefings
	h := sourceapi.New(&httpio.Responder{Logger: slog.Default()}, bg, sourceapi.Operations{}, deps)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		bg.Stop()
		h.Watch.Stop(ctx)
		bg.Wait(ctx)
		testutil.FailErr(t, "drain project watch", h.Watch.Wait(ctx))
		testutil.FailErr(t, "drain background work", ctx.Err())
	})
	if parked {
		testutil.FailErr(t, "park project watch", h.Watch.StopProjectWatch(t.Context(), p.ID))
	}
	roots := &Roots{
		Registry:     d.Projects,
		Sandboxes:    &Sandboxes{},
		Git:          &gitadmin.Handler{Board: d.Board},
		background:   bg,
		sourceEditor: h.Editor,
		sourceWatch:  h.Watch,
	}
	removal := &Removal{
		Roots:          roots,
		Registry:       d.Projects,
		MutationGate:   d.MutationGate,
		Sessions:       d.Sessions,
		ManagedSecrets: d.ManagedSecrets,
		sourceWatch:    h.Watch,
	}
	return roots, removal, p
}

func assertProjectWatchState(t *testing.T, roots *Roots, p *project.Project, parked bool) {
	t.Helper()
	roots.background.Wait(t.Context())
	testutil.FailErr(t, "drain watch work", roots.sourceWatch.Wait(t.Context()))
	if watching := repochange.Coverage(p.Roots[0].Path).Watching; watching != !parked {
		t.Fatalf("watching = %v, want %v after background work", watching, !parked)
	}
	if _, active := roots.sourceWatch.EnsureSourceWatch(t.Context(), p.ID); active != !parked {
		t.Fatalf("watch admission = %v, want %v", active, !parked)
	}
}

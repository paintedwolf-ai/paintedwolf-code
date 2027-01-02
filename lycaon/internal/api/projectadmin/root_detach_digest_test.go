package projectadmin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/editoradmin"
	"github.com/lycaon/lycaon/internal/api/sourceapi"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectremoval"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/projectcontrol"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubRootWorkers struct {
	tasks []wire.WorkerTask
}

func (s *stubRootWorkers) List(_ context.Context, _ string, _ ...wire.WorkerStatus) ([]wire.WorkerTask, error) {
	return append([]wire.WorkerTask(nil), s.tasks...), nil
}

func TestNamesDigestOrOmitsIt(t *testing.T) {
	if !namesDigestOrOmitsIt(map[string]json.RawMessage{}, "") {
		t.Fatal("omitted dependents_digest should be accepted")
	}
	if !namesDigestOrOmitsIt(map[string]json.RawMessage{"dependents_digest": json.RawMessage(`"abc123"`)}, "abc123") {
		t.Fatal("non-empty dependents_digest should be accepted")
	}
	if namesDigestOrOmitsIt(map[string]json.RawMessage{"dependents_digest": json.RawMessage(`"  "`)}, "  ") {
		t.Fatal("blank dependents_digest should be rejected")
	}
}

func TestRemovalDependentsDigestGuardPaths(t *testing.T) {
	registry := projecttest.NewRegistry(t)
	rootDir := t.TempDir()
	created, err := registry.Create(t.Context(), project.CreateParams{
		Roots: []project.AttachRootParams{{Path: rootDir, Label: "Work"}},
	})
	testutil.FailErr(t, "create project", err)
	rootID := created.Roots[0].ID

	workers := &stubRootWorkers{
		tasks: []wire.WorkerTask{{
			ID:              "job-1",
			ParentSessionID: "sess-1",
			ProjectID:       created.ID,
			WorkspaceRootID: rootID,
			WorkspacePath:   rootDir,
			Status:          wire.WorkerStatusRunning,
		}},
	}
	pc := projectcontrol.New(nil, nil, nil, nil, nil, nil, nil)
	pc.SetProjects(registry)
	pc.SetWorkers(workers)

	removal := &Removal{
		Registry: registry,
		Roots: &Roots{
			sourceEditor: &editoradmin.Handler{},
			sourceWatch:  &sourceapi.Watch{},
		},
		Sessions: &session.Host{ProjectControl: pc},
	}

	// 1. Non-forced removal returns root_busy with dependents_digest.
	_, err = removal.dependents(t.Context(), projectremoval.Removal{
		ProjectID: created.ID,
		RootID:    rootID,
		Force:     false,
	})
	var failure *projectremoval.Failure
	if !errors.As(err, &failure) || failure.Code != wire.ApiErrorCodeRootBusy || failure.DependentsDigest == "" {
		t.Fatalf("guarded dependents err = %v, want root_busy failure with non-empty digest", err)
	}
	digest1 := failure.DependentsDigest

	// 2. Stale digest returns root_busy with refreshed digest when a second worker arrives.
	workers.tasks = append(workers.tasks, wire.WorkerTask{
		ID:              "job-2",
		ParentSessionID: "sess-1",
		ProjectID:       created.ID,
		WorkspaceRootID: rootID,
		WorkspacePath:   rootDir,
		Status:          wire.WorkerStatusRunning,
	})
	_, err = removal.dependents(t.Context(), projectremoval.Removal{
		ProjectID:        created.ID,
		RootID:           rootID,
		Force:            true,
		DependentsDigest: digest1,
	})
	var staleFailure *projectremoval.Failure
	if !errors.As(err, &staleFailure) || staleFailure.Code != wire.ApiErrorCodeRootBusy || staleFailure.DependentsDigest == "" || staleFailure.DependentsDigest == digest1 {
		t.Fatalf("stale digest err = %v, want root_busy failure with refreshed digest != %q", err, digest1)
	}
	digest2 := staleFailure.DependentsDigest
	if _, err = removal.dependents(t.Context(), projectremoval.Removal{ProjectID: created.ID, RootID: rootID, Force: true}); !errors.As(err, &staleFailure) || staleFailure.DependentsDigest != digest2 {
		t.Fatalf("force without a digest = %v; want root_busy with the digest to confirm", err)
	}

	// 3. Matching digest passes the guard.
	found, err := removal.dependents(t.Context(), projectremoval.Removal{
		ProjectID:        created.ID,
		RootID:           rootID,
		Force:            true,
		DependentsDigest: digest2,
	})
	if err != nil {
		t.Fatalf("matching digest err = %v, want nil", err)
	}
	if len(found.Workers) != 2 {
		t.Fatalf("workers = %d, want 2", len(found.Workers))
	}
}

type probeWorkersOnList struct {
	onList func()
	stubRootWorkers
}

func (p *probeWorkersOnList) List(ctx context.Context, project string, statuses ...wire.WorkerStatus) ([]wire.WorkerTask, error) {
	p.onList()
	return p.stubRootWorkers.List(ctx, project, statuses...)
}

func TestARemovalKeepsCommandsOutOfItsFolder(t *testing.T) {
	registry := projecttest.NewRegistry(t)
	rootDir, otherDir := t.TempDir(), t.TempDir()
	created, err := registry.Create(t.Context(), project.CreateParams{
		Roots: []project.AttachRootParams{{Path: rootDir, Label: "Work"}, {Path: otherDir, Label: "Other"}},
	})
	testutil.FailErr(t, "create project", err)
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() {
		testutil.FailErr(t, "close process registry", bg.Lifecycle.Close(context.WithoutCancel(t.Context())))
	})
	start := func(dir string) error {
		_, err := bg.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
			SessionID: "chat", ProjectID: created.ID, Cwd: dir, Folder: bgprocess.Folder{Dir: dir}, CommandLine: "watch",
			Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
				<-ctx.Done()
				return bgprocess.ProgramJobResult{}, ctx.Err()
			},
		})
		return err
	}
	var inFolder, elsewhere error
	var probe sync.Once
	workers := &probeWorkersOnList{onList: func() {
		probe.Do(func() { inFolder, elsewhere = start(rootDir), start(otherDir) })
	}}
	workers.tasks = []wire.WorkerTask{{ID: "job", ProjectID: created.ID, WorkspaceRootID: created.Roots[0].ID, Status: wire.WorkerStatusRunning}}
	pc := projectcontrol.New(nil, nil, nil, nil, nil, nil, nil)
	pc.SetProjects(registry)
	pc.SetWorkers(workers)
	pc.SetProcesses(bg)
	removal := &Removal{Registry: registry, Roots: &Roots{sourceEditor: &editoradmin.Handler{}}, Sessions: &session.Host{ProjectControl: pc}}
	err = removal.removeRoot(t.Context(), projectremoval.Removal{ProjectID: created.ID, RootID: created.Roots[0].ID})
	if failure, ok := errors.AsType[*projectremoval.Failure](err); !ok || failure.Code != wire.ApiErrorCodeRootBusy {
		t.Fatalf("removal = %v; want root_busy", err)
	}
	if !errors.Is(inFolder, bgprocess.ErrTeardownInProgress) || elsewhere != nil {
		t.Errorf("start in the folder = %v, in another = %v; want only the first refused", inFolder, elsewhere)
	}
	testutil.FailErr(t, "start after the refusal", start(rootDir))
}

type stubbornWorkers struct{ asked chan struct{} }

func (a *stubbornWorkers) AbortWorkerJobs(context.Context, string, []string, string) error {
	close(a.asked)
	return errors.New("refused")
}

// A cancel does not wait for work that will not stop, and says what may have ended.
func TestACancelEndsTheWaitForWorkThatDoesNotStop(t *testing.T) {
	registry := projecttest.NewRegistry(t)
	created, err := registry.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{{Path: t.TempDir(), Label: "Work"}, {Path: t.TempDir(), Label: "Other"}}})
	testutil.FailErr(t, "create project", err)
	for subject, rootID := range map[string]string{"project": "", "folder": created.Roots[0].ID} {
		t.Run(subject, func(t *testing.T) {
			abort := &stubbornWorkers{asked: make(chan struct{})}
			pc := projectcontrol.New(nil, nil, nil, nil, nil, nil, nil)
			pc.SetProjects(registry)
			pc.SetWorkers(&stubRootWorkers{tasks: []wire.WorkerTask{{ID: "job", ProjectID: created.ID, WorkspaceRootID: created.Roots[0].ID, Status: wire.WorkerStatusRunning}}})
			pc.SetWorkerAbort(abort)
			removal := &Removal{
				Registry: registry, MutationGate: project.NewMutationGate(), Sessions: &session.Host{ProjectControl: pc},
				Roots: &Roots{sourceEditor: &editoradmin.Handler{}}, sourceWatch: &sourceapi.Watch{},
			}
			var stopped bool
			done := make(chan struct{})
			owner := &projectremoval.Owner{
				Projects: registry, Store: projectremoval.NewStore(testdbfixture.Open(t, "removal-cancel.db")), Hold: removal.hold,
				Run: func(_ context.Context, work func(context.Context)) {
					go func() { defer close(done); work(context.WithoutCancel(t.Context())) }()
				},
				Delete: func(ctx context.Context, r projectremoval.Removal) error {
					err := removal.remove(ctx, r)
					stopped = r.Gate.WorkMayHaveBeenStopped()
					return err
				},
			}
			found, err := pc.CurrentDependents(t.Context(), created.ID, rootID, nil)
			testutil.FailErr(t, "list the work", err)
			digest, err := found.Digest()
			testutil.FailErr(t, "digest", err)
			req := wire.ProjectRemovalRequest{OperationID: uuid.NewString(), RootID: rootID, Force: true, DependentsDigest: digest}
			_, err = owner.Remove(t.Context(), created.ID, req)
			testutil.FailErr(t, "accept removal", err)
			<-abort.asked
			_, err = owner.Cancel(t.Context(), created.ID, req.OperationID)
			testutil.FailErr(t, "cancel", err)
			<-done
			result, err := owner.Result(t.Context(), created.ID, req.OperationID)
			testutil.FailErr(t, "read the outcome", err)
			if result.FailureCode != string(wire.ApiErrorCodeProjectRemovalCanceled) || result.ProjectState != "retained" || !stopped {
				t.Errorf("result = %+v, stopped %v; want a cancel after work was asked to stop", result, stopped)
			}
		})
	}
}

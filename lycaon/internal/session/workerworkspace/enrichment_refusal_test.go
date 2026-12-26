package workerworkspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type enrichmentJobs struct {
	task      *api.WorkerTask
	readErr   error
	claimErr  error
	claimTask *api.WorkerTask
	claims    int
}

func (q *enrichmentJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := q.Get(id)
	return task, found, q.readErr
}

func (j *enrichmentJobs) Get(id string) (*api.WorkerTask, bool) {
	return j.task, j.task != nil && id == j.task.ID
}
func (j *enrichmentJobs) ReviewsWorker(context.Context, *api.WorkerTask) bool { return false }

func (j *enrichmentJobs) ClaimWorkerBranch(context.Context, string) (*api.WorkerTask, error) {
	j.claims++
	return j.claimTask, j.claimErr
}

func TestReadWorkerEnrichmentKeepsProjectSourcesAndContextIdentity(t *testing.T) {
	service := New(nil, nil, nil)
	jobs := &enrichmentJobs{task: &api.WorkerTask{ID: "read-job"}}
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	input := tools.ToolContext{Identity: tools.InvocationIdentity{RootSessionID: "retained-root"}}
	child := &api.Session{ID: "child", ParentSessionID: " parent "}
	out, err := service.Enrich(workercontext.WithJob(t.Context(), "read-job"), child, input)
	testutil.FailErr(t, "enrich read worker", err)
	if out.Identity.WorkerJobID != "read-job" || out.Identity.ParentSessionID != "parent" || out.Identity.HandoffSessionID != "parent" || out.Identity.HandoffAgentID != "read-job" || out.Identity.RootSessionID != "retained-root" || out.Source.SourceWorkspaceKind != api.SourceWorkspaceKindProject || !out.Source.ReadOnly || out.Source.WorkerCoord != service || jobs.claims != 0 {
		t.Fatalf("enriched=%+v claims=%d", out, jobs.claims)
	}
	input.Identity.RootSessionID = ""
	out, err = service.Enrich(workercontext.WithJob(t.Context(), "read-job"), child, input)
	testutil.FailErr(t, "enrich without root repository", err)
	if out.Identity.RootSessionID != "parent" {
		t.Fatalf("fallback root=%q", out.Identity.RootSessionID)
	}
	_, err = service.Enrich(t.Context(), child, input)
	if err == nil {
		t.Fatal("child worker accepted missing job identity")
	}
}

func TestWorkerWorkspaceUnavailableForKnownJob(t *testing.T) {
	ctx := workercontext.WithJob(t.Context(), "read-job")
	service := New(nil, nil, nil)
	t.Cleanup(service.Close)
	input := tools.ToolContext{Identity: tools.InvocationIdentity{RootSessionID: "root"}}
	child := &api.Session{ParentSessionID: "parent"}
	unbound, err := service.Enrich(t.Context(), child, input)
	if err != nil || !reflect.DeepEqual(unbound, input) {
		t.Fatalf("unbound child context=%+v err=%v", unbound, err)
	}
	for _, tasks := range []Tasks{nil, &enrichmentJobs{}} {
		service.SetTasks(tasks)
		out, err := service.Enrich(ctx, child, input)
		if !errors.Is(err, ErrTaskUnavailable) || !reflect.DeepEqual(out, input) {
			t.Fatalf("unavailable worker task: context=%+v err=%v", out, err)
		}
	}
	root, err := service.Enrich(ctx, &api.Session{ID: "parent"}, input)
	if err != nil || !reflect.DeepEqual(root, input) {
		t.Fatalf("coordinator context=%+v err=%v", root, err)
	}
}

func TestWorkerBranchClaimFailurePreservesInvocation(t *testing.T) {
	cause := errors.New("branch allocation failed")
	jobs := &enrichmentJobs{task: &api.WorkerTask{ID: "write-job", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}, claimErr: cause}
	service := New(nil, nil, nil)
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	input := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "write-job", RootSessionID: "root"}}
	child := &api.Session{ID: "child", ParentSessionID: "parent"}
	out, err := service.Enrich(t.Context(), child, input)
	if !errors.Is(err, cause) || !reflect.DeepEqual(out, input) || jobs.claims != 1 {
		t.Fatalf("enrichment=%+v error=%v claims=%d", out, err, jobs.claims)
	}
}

type writeReservations struct {
	Calls
	paths          []string
	session, agent string
}

func (c *writeReservations) Reserve(_ context.Context, session string, paths []string, agent string) (*call.ReservationResult, error) {
	c.session = session
	c.agent = agent
	c.paths = append(c.paths, paths...)
	return &call.ReservationResult{}, nil
}

func TestWorkerWriteNeedsReadableJob(t *testing.T) {
	cause := errors.New("unreadable job")
	write := &api.WorkerTask{ID: "job", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
	for _, tc := range []struct {
		name, job string
		tasks     Tasks
		cause     error
	}{
		{"no reader", "job", nil, nil},
		{"no identity", "", &enrichmentJobs{task: write}, nil},
		{"unknown job", "job", &enrichmentJobs{}, nil},
		{"failed read", "job", &enrichmentJobs{task: write, readErr: cause}, cause},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := New(nil, nil, nil)
			t.Cleanup(service.Close)
			service.SetTasks(tc.tasks)
			calls := &writeReservations{}
			service.calls = calls
			ctx := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: tc.job, HandoffSessionID: "parent", HandoffAgentID: "job"}}
			err := service.BeforeWorkerWrite(t.Context(), ctx, projectpaths.WorkerWrite(t.Context(), ctx, "item.txt"))
			if !errors.Is(err, ErrTaskUnavailable) || (tc.cause != nil && !errors.Is(err, tc.cause)) {
				t.Errorf("write without a readable job returned %v", err)
			}
			if touches := service.Touches.Paths(tc.job); len(touches) != 0 || calls.session != "" || service.TrackerFor(tc.job) != nil {
				t.Fatalf("changed touches %q or reservations %+v", touches, calls)
			}
		})
	}
}

func TestWorkerWriteRequiresScopeBeforePath(t *testing.T) {
	service := New(nil, nil, nil)
	t.Cleanup(service.Close)
	calls := &writeReservations{}
	service.calls = calls
	service.SetTasks(&enrichmentJobs{task: &api.WorkerTask{ID: "job", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}})
	ctx := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job", HandoffSessionID: "parent", HandoffAgentID: "job"}}
	for _, path := range []string{"item.txt", " ", "", ".", "../x", "folder/../item.txt"} {
		err := service.BeforeWorkerWrite(t.Context(), ctx, projectpaths.WorkerWrite(t.Context(), ctx, path))
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.TaskScopeReadMutationDenied || reject.Data["path"] != path {
			t.Errorf("read worker writing %q got %v", path, err)
		}
		if touches := service.Touches.Paths("job"); len(touches) != 0 || calls.session != "" || service.TrackerFor("job") != nil {
			t.Fatalf("refused %q changed touches %q or reservations %+v", path, touches, calls)
		}
	}
}

func TestWorkerWriteReservesOnlyValidPaths(t *testing.T) {
	service := New(nil, nil, nil)
	t.Cleanup(service.Close)
	calls := &writeReservations{}
	service.calls = calls
	service.SetTasks(&enrichmentJobs{task: &api.WorkerTask{ID: "job", Status: api.WorkerStatusRunning, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}})
	ctx := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job", HandoffSessionID: "parent", HandoffAgentID: "job"}}
	ctx.Source.Roots = []projectroot.RootRef{
		{ID: "main", IsPrimary: true, Path: t.TempDir()},
		{ID: "other", Label: "lib", Path: t.TempDir()},
	}
	ctx.Source.ActiveRootID = "main"
	ctx.Source.WorkerBranchRoot = t.TempDir()
	ctx.Source.BranchWorkspace = &boundBranch{}
	ctx.Host.SessionScratchDir = t.TempDir()
	outside := filepath.Join(filepath.Dir(ctx.Source.WorkerBranchRoot), "outside.go")
	for _, path := range []string{"", ".", "../x", outside, "bad\x00name", "@lib", "@lib/.", "@none/item.txt", "@scratch", "$scratch/."} {
		if err := service.BeforeWorkerWrite(t.Context(), ctx, projectpaths.WorkerWrite(t.Context(), ctx, path)); err == nil {
			t.Errorf("accepted invalid name %q", path)
		}
	}
	if touches := service.Touches.Paths("job"); len(touches) != 0 || calls.session != "" || service.TrackerFor("job") != nil {
		t.Fatalf("invalid names changed touches %q or reservations %+v", touches, calls)
	}
	dir, err := projectroot.BranchDirForID("other")
	testutil.FailErr(t, "derive worker branch directory", err)
	abs := filepath.Join(ctx.Source.WorkerBranchRoot, dir, "item.txt")
	paths := []string{"@lib/item.txt", "@scratch/note", "item.txt"}
	for _, path := range []string{abs, "@scratch/note", "folder/../item.txt"} {
		testutil.FailErr(t, "reserve write", service.BeforeWorkerWrite(t.Context(), ctx, projectpaths.WorkerWrite(t.Context(), ctx, path)))
	}
	if calls.session != "parent" || calls.agent != "job" || !reflect.DeepEqual(calls.paths, paths) || !reflect.DeepEqual(service.Touches.Paths("job"), paths) {
		t.Fatalf("reservation=%+v touches=%v", calls, service.Touches.Paths("job"))
	}
}

func TestReadBranchClaimKeepsProjectSourceRouting(t *testing.T) {
	service := New(nil, nil, nil)
	jobs := &enrichmentJobs{claimTask: &api.WorkerTask{ID: "read-job", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}}
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	input := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "read-job"}, Source: tools.InvocationSource{SourceWorkspaceKind: api.SourceWorkspaceKindWorker}}
	out, err := service.EnsureBranch(t.Context(), input)
	testutil.FailErr(t, "resolve read worker branch", err)
	if jobs.claims != 1 || out.Identity.WorkerJobID != "read-job" || out.Source.SourceWorkspaceKind != api.SourceWorkspaceKindProject || out.Source.WorkerBranchRoot != "" {
		t.Fatalf("read branch claim=%+v claims=%d", out, jobs.claims)
	}
}

type boundBranch struct{}

func (*boundBranch) ValidateMeta(context.Context) error          { return nil }
func (*boundBranch) EnsureParents(context.Context, string) error { return nil }
func TestWriteWorkerEnrichmentBindsPersistedBranchRoots(t *testing.T) {
	root := t.TempDir()
	meta := enginepaths.MetaDirForBranchRoot(root)
	testutil.FailErr(t, "create branch metadata directory", os.MkdirAll(meta, 0700))
	testutil.FailErr(t, "persist complete branch layout", workspace.WriteJobMeta(meta, workspace.JobMeta{SnapshotComplete: true, Roots: []workspace.JobMetaRoot{{ID: "root", Label: "root", Path: root, IsPrimary: true}}}))
	branch := &boundBranch{}
	service := New(nil, nil, func(path string) (tools.BranchWorkspace, error) {
		if path != root {
			t.Fatalf("branch lookup=%q", path)
		}
		return branch, nil
	})
	service.SetTasks(&enrichmentJobs{task: &api.WorkerTask{ID: "write-job", WorkspaceRoot: root, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}})
	out, err := service.Enrich(t.Context(), &api.Session{ID: "child", ParentSessionID: "parent"}, tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "write-job"}})
	testutil.FailErr(t, "bind write branch invocation", err)
	if out.Source.RecordViewProcess == nil {
		t.Fatal("a write worker's launches record nothing")
	}
	testutil.FailErr(t, "a branch with no mounted view has nothing to record", out.Source.RecordViewProcess(os.Getpid()))
	if out.Source.WorkerBranchRoot != root || out.Source.BranchWorkspace != branch || out.Source.SourceWorkspaceKind != api.SourceWorkspaceKindWorker || len(out.Source.Roots) != 1 || out.Source.Roots[0].ID != "root" || !reflect.DeepEqual(out.Source.WorkerSourceRoots, []string{root}) {
		t.Fatalf("write branch context=%+v", out.Source)
	}
}

func TestEnsureBranchClaimsAndBindsWriteBranch(t *testing.T) {
	root := t.TempDir()
	meta := enginepaths.MetaDirForBranchRoot(root)
	testutil.FailErr(t, "create branch metadata directory", os.MkdirAll(meta, 0o700))
	testutil.FailErr(t, "persist complete branch layout", workspace.WriteJobMeta(meta, workspace.JobMeta{SnapshotComplete: true, Roots: []workspace.JobMetaRoot{{ID: "root", Label: "root", Path: root, IsPrimary: true}}}))
	branch := &boundBranch{}
	service := New(nil, nil, func(path string) (tools.BranchWorkspace, error) {
		if path != root {
			t.Fatalf("branch lookup=%q", path)
		}
		return branch, nil
	})
	defer service.Close()
	jobs := &enrichmentJobs{claimTask: &api.WorkerTask{ID: "write-job", WorkspaceRoot: root, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}}
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	out, err := service.EnsureBranch(t.Context(), tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "write-job"}})
	testutil.FailErr(t, "ensure write worker branch", err)
	if jobs.claims != 1 || out.Source.SourceWorkspaceKind != api.SourceWorkspaceKindWorker || out.Source.WorkerBranchRoot != root || out.Source.BranchWorkspace != branch || len(out.Source.Roots) != 1 || out.Source.Roots[0].ID != "root" {
		t.Fatalf("ensured branch context=%+v claims=%d", out.Source, jobs.claims)
	}
}

func TestWorkerBranchProviderRequiredBeforeMutation(t *testing.T) {
	service := New(nil, nil, nil)
	defer service.Close()
	jobs := &enrichmentJobs{task: &api.WorkerTask{ID: "write-job", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}}
	service.SetTasks(jobs)
	input := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "write-job", RootSessionID: "root"}}
	out, err := service.Enrich(t.Context(), &api.Session{ID: "child", ParentSessionID: "parent"}, input)
	if err == nil || !reflect.DeepEqual(out, input) || jobs.claims != 0 {
		t.Fatalf("missing branch provider: context=%+v error=%v claims=%d", out, err, jobs.claims)
	}
}

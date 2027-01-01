package workerworkspace

import (
	"context"
	"errors"
	"maps"
	"os"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/call"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type enrichmentJobs struct {
	task      *api.WorkerTask
	claimErr  error
	claimTask *api.WorkerTask
	claims    int
	readErr   error
}

func (q *enrichmentJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	if q.readErr != nil {
		return nil, false, q.readErr
	}
	task, found := q.Get(id)
	return task, found, nil
}

func (j *enrichmentJobs) Get(id string) (*api.WorkerTask, bool) {
	return j.task, j.task != nil && id == j.task.ID
}
func (*enrichmentJobs) CheckFolder(context.Context, string) error { return nil }

func (j *enrichmentJobs) ClaimWorkerBranch(context.Context, string) (*api.WorkerTask, error) {
	j.claims++
	return j.claimTask, j.claimErr
}

func TestReadWorkerEnrichmentKeepsProjectSourcesAndContextIdentity(t *testing.T) {
	service := New(nil, nil, nil)
	jobs := &enrichmentJobs{task: &api.WorkerTask{ID: "read-job", WorkspaceKind: api.WorkerWorkspaceKindProject}}
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	input := tools.ToolContext{Identity: tools.InvocationIdentity{RootSessionID: "retained-root"}}
	child := &api.Session{ID: "child", ParentSessionID: " parent ", RootSessionID: "chat"}
	out, err := service.Enrich(workercontext.WithJob(t.Context(), "read-job"), child, input)
	testutil.FailErr(t, "enrich read worker", err)
	if out.Identity.WorkerJobID != "read-job" || out.Identity.ParentSessionID != "parent" || out.Identity.HandoffSessionID != "parent" || out.Identity.HandoffAgentID != "read-job" || out.Identity.RootSessionID != "retained-root" || out.Source.SourceWorkspaceKind != api.SourceWorkspaceKindProject || !out.Source.ReadOnly || out.Source.WorkerCoord != service || jobs.claims != 0 {
		t.Fatalf("enriched=%+v claims=%d", out, jobs.claims)
	}
	input.Identity.RootSessionID = ""
	out, err = service.Enrich(workercontext.WithJob(t.Context(), "read-job"), child, input)
	testutil.FailErr(t, "enrich without root repository", err)
	if out.Identity.RootSessionID != "chat" {
		t.Fatalf("stored chat=%q, want chat", out.Identity.RootSessionID)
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

func TestReviewRequiresItsSealedFolder(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "save layout", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), workspace.JobMeta{
		SnapshotComplete: true, Roots: []workspace.JobMetaRoot{{ID: "root", Label: "root", Path: root, IsPrimary: true}},
	}))
	branch := &boundBranch{}
	service := New(nil, nil, func(path string) (tools.BranchWorkspace, error) {
		if path != root {
			t.Fatalf("review opened %s", path)
		}
		return branch, nil
	})
	t.Cleanup(service.Close)
	child := &api.Session{ID: "child", ParentSessionID: "parent"}
	input := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "review"}}
	task := api.WorkerTask{ID: "review", ParentSessionID: "parent", ChildSessionID: "child", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkspaceKind: api.WorkerWorkspaceKindUnreadable}
	jobs := &enrichmentJobs{task: &task}
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	if out, err := service.Enrich(t.Context(), child, input); !errors.Is(err, ErrTaskUnavailable) || !reflect.DeepEqual(out, input) || jobs.claims != 0 {
		t.Fatalf("unreadable round: %+v %v, claims %d", out, err, jobs.claims)
	}
	task.WorkspaceKind = api.WorkerWorkspaceKindReviewedState
	task.ReviewOf = "result"
	claimed := task
	jobs.claimTask = &claimed
	for _, withRoot := range []bool{false, true} {
		if withRoot {
			claimed.WorkspaceRoot = root
		}
		enriched, first := service.Enrich(t.Context(), child, input)
		ensured, second := service.EnsureBranch(t.Context(), input)
		if !withRoot {
			if first == nil || second == nil {
				t.Fatalf("missing folder admitted: %v, %v", first, second)
			}
			continue
		}
		testutil.FailErr(t, "enrich reviewer", first)
		testutil.FailErr(t, "ensure reviewer", second)
		for _, out := range []tools.ToolContext{enriched, ensured} {
			if !out.Source.ReadOnly || out.Source.WorkerBranchRoot != root || out.Source.BranchWorkspace != branch || out.Source.SourceWorkspaceKind != api.SourceWorkspaceKindWorker {
				t.Fatalf("review routed to %+v", out.Source)
			}
		}
	}
}

func TestIsolatedReadOnlyAndUnreadableNeverFallBackToProject(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "save layout", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), workspace.JobMeta{
		SnapshotComplete: true, Roots: []workspace.JobMetaRoot{{ID: "root", Label: "root", Path: root, IsPrimary: true}},
	}))
	branch := &boundBranch{}
	service := New(nil, nil, func(path string) (tools.BranchWorkspace, error) {
		if path != root {
			t.Fatalf("opened unexpected root %s", path)
		}
		return branch, nil
	})
	t.Cleanup(service.Close)
	child := &api.Session{ID: "child", ParentSessionID: "parent"}
	input := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "iso-read"}}

	// Isolated read-only job with empty root from ClaimWorkerBranch must fail both Enrich and EnsureBranch.
	task := api.WorkerTask{
		ID: "iso-read", ParentSessionID: "parent", ChildSessionID: "child",
		Scope:         &api.TaskScope{Mode: api.TaskScopeModeRead},
		WorkerFolders: api.WorkerFolders{IsolatedWorkspace: true},
		WorkspaceKind: api.WorkerWorkspaceKindOwnFolder,
	}
	claimed := task
	jobs := &enrichmentJobs{task: &task, claimTask: &claimed}
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	if _, err := service.Enrich(t.Context(), child, input); err == nil {
		t.Fatal("Enrich accepted isolated read-only job with empty claimed root")
	}
	if _, err := service.EnsureBranch(t.Context(), input); err == nil {
		t.Fatal("EnsureBranch fell back to project for isolated read-only job with empty root")
	}

	// Once ClaimWorkerBranch provides the folder, both Enrich and EnsureBranch bind it read-only.
	claimed.WorkspaceRoot = root
	enriched, err := service.Enrich(t.Context(), child, input)
	testutil.FailErr(t, "enrich isolated read-only", err)
	ensured, err := service.EnsureBranch(t.Context(), input)
	testutil.FailErr(t, "ensure isolated read-only", err)
	for _, out := range []tools.ToolContext{enriched, ensured} {
		if !out.Source.ReadOnly || out.Source.WorkerBranchRoot != root || out.Source.BranchWorkspace != branch || out.Source.SourceWorkspaceKind != api.SourceWorkspaceKindWorker {
			t.Fatalf("isolated read-only routed to %+v", out.Source)
		}
	}

	// Unreadable or empty WorkspaceKind must fail closed on both Enrich and EnsureBranch.
	for _, badKind := range []api.WorkerWorkspaceKind{api.WorkerWorkspaceKindUnreadable, ""} {
		bad := api.WorkerTask{ID: "iso-read", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkspaceKind: badKind}
		jobs.task = &bad
		jobs.claimTask = &bad
		if _, err := service.Enrich(t.Context(), child, input); !errors.Is(err, ErrTaskUnavailable) {
			t.Fatalf("Enrich(%q) err = %v, want ErrTaskUnavailable", badKind, err)
		}
		if _, err := service.EnsureBranch(t.Context(), input); err == nil {
			t.Fatalf("EnsureBranch(%q) fell back to project, want error", badKind)
		}
	}
}

func TestWorkerBranchClaimFailurePreservesInvocation(t *testing.T) {
	cause := errors.New("branch allocation failed")
	jobs := &enrichmentJobs{task: &api.WorkerTask{ID: "write-job", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder}, claimErr: cause}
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

// A host read on a worker's behalf uses the branch the worker already has. It
// neither claims one nor keeps a finished worker's authority.
func TestObservingAWorkerNeverClaimsItsBranch(t *testing.T) {
	jobs := &enrichmentJobs{task: &api.WorkerTask{ID: "job", ParentSessionID: "parent", ChildSessionID: "child", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder}}
	service := New(nil, nil, nil)
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	input := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job", RootSessionID: "root"}}
	child := &api.Session{ID: "child", ParentSessionID: "parent"}
	if _, err := service.Observe(t.Context(), child, input); !errors.Is(err, ErrBranchUnclaimed) || jobs.claims != 0 {
		t.Fatalf("unclaimed branch: err=%v claims=%d", err, jobs.claims)
	}
	jobs.task.Scope = &api.TaskScope{Mode: api.TaskScopeModeRead}
	jobs.task.WorkspaceKind = api.WorkerWorkspaceKindProject
	observed, err := service.Observe(t.Context(), child, input)
	testutil.FailErr(t, "observe read worker", err)
	enriched, err := service.Enrich(t.Context(), child, input)
	testutil.FailErr(t, "enrich read worker", err)
	for _, bound := range []*tools.ToolContext{&observed, &enriched} {
		open, err := bound.Host.CoordinationOpen(t.Context())
		if err != nil || !open {
			t.Fatalf("coordination of a running worker: open=%t err=%v", open, err)
		}
		bound.Host.CoordinationOpen = nil
	}
	if !reflect.DeepEqual(observed, enriched) {
		t.Fatalf("observed %+v, enriched %+v", observed, enriched)
	}
	jobs.task.Status = api.WorkerStatusComplete
	if _, err := service.Observe(t.Context(), child, input); !errors.Is(err, ErrWorkerFinished) {
		t.Fatalf("finished worker: %v", err)
	}
}

type writeReservations struct {
	Calls
	paths          []string
	session, agent string
	err            error
}

func (c *writeReservations) Reserve(_ context.Context, session string, paths []string, agent string) (*call.ReservationResult, error) {
	c.session = session
	c.agent = agent
	c.paths = append(c.paths, paths...)
	return &call.ReservationResult{}, c.err
}
func TestWorkerWriteReservesThePathAsWrittenAndRefusesReadScopedMutation(t *testing.T) {
	service := New(nil, nil, nil)
	calls := &writeReservations{}
	service.calls = calls
	jobs := &enrichmentJobs{task: &api.WorkerTask{ID: "job", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}}
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	ctx := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job", HandoffSessionID: "parent", HandoffAgentID: "job"}}
	testutil.FailErr(t, "reserve write", service.BeforeWorkerWrite(t.Context(), ctx, tools.WorkerWriteTarget{RootID: "root", Path: "./@item.txt"}))
	if calls.session != "parent" || calls.agent != "job" || !reflect.DeepEqual(calls.paths, []string{"./@item.txt"}) || len(service.Touches.Paths("job")) != 0 {
		t.Fatalf("reservation=%+v touches=%v", calls, service.Touches.Paths("job"))
	}
	service.AfterWorkerWrite(t.Context(), ctx, tools.WorkerFileObservationFacts{RelPath: "item.txt"})
	calls.err = errors.New("reservation failed")
	if err := service.BeforeWorkerWrite(t.Context(), ctx, tools.WorkerWriteTarget{RootID: "root", Path: "failed.txt"}); !errors.Is(err, calls.err) || !reflect.DeepEqual(service.Touches.Paths("job"), []string{"item.txt"}) {
		t.Fatalf("failed reservation changed touches: err=%v paths=%v", err, service.Touches.Paths("job"))
	}
	jobs.task.Scope = &api.TaskScope{Mode: api.TaskScopeModeRead}
	err := service.CheckWorkerScope(t.Context(), ctx, "other.txt")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.TaskScopeReadMutationDenied || len(calls.paths) != 2 || len(service.Touches.Paths("job")) != 1 {
		t.Fatalf("read worker changed touch/reservation err=%v calls=%+v", err, calls)
	}
	jobs.readErr = errors.New("job unreadable")
	if err := service.CheckWorkerScope(t.Context(), ctx, "other.txt"); !errors.Is(err, jobs.readErr) || errors.Is(err, ErrTaskUnavailable) || len(calls.paths) != 2 || len(service.Touches.Paths("job")) != 1 {
		t.Fatalf("a worker of unknown scope wrote: err=%v calls=%+v", err, calls)
	}
	jobs.task, jobs.readErr = nil, nil
	if err := service.CheckWorkerScope(t.Context(), ctx, "other.txt"); !errors.Is(err, ErrTaskUnavailable) {
		t.Fatalf("a worker without a job wrote: %v", err)
	}
}

func TestReadBranchClaimKeepsProjectSourceRouting(t *testing.T) {
	service := New(nil, nil, nil)
	jobs := &enrichmentJobs{claimTask: &api.WorkerTask{ID: "read-job", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkspaceKind: api.WorkerWorkspaceKindProject}}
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
	defer service.Close()
	jobs := &enrichmentJobs{task: &api.WorkerTask{ID: "write-job", ParentSessionID: "parent", ChildSessionID: "child", WorkerFolders: api.WorkerFolders{WorkspaceRoot: root}, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder}}
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	out, err := service.Enrich(t.Context(), &api.Session{ID: "child", ParentSessionID: "parent"}, tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "write-job"}})
	testutil.FailErr(t, "bind write branch invocation", err)
	if out.Source.RecordViewProcess == nil {
		t.Fatal("a write worker's launches record nothing")
	}
	self, known := osprocess.IncarnationOf(os.Getpid())
	if !known {
		t.Fatal("this process has no identity")
	}
	testutil.FailErr(t, "record a launch", out.Source.RecordViewProcess(self))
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
	jobs := &enrichmentJobs{claimTask: &api.WorkerTask{ID: "write-job", WorkerFolders: api.WorkerFolders{WorkspaceRoot: root}, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder}}
	service.SetTasks(jobs)
	service.SetBranches(jobs)
	out, err := service.EnsureBranch(t.Context(), tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "write-job"}})
	testutil.FailErr(t, "ensure write worker branch", err)
	if jobs.claims != 1 || out.Source.SourceWorkspaceKind != api.SourceWorkspaceKindWorker || out.Source.WorkerBranchRoot != root || out.Source.BranchWorkspace != branch || len(out.Source.Roots) != 1 || out.Source.Roots[0].ID != "root" {
		t.Fatalf("ensured branch context=%+v claims=%d", out.Source, jobs.claims)
	}
}

func TestEnrichClaimsARecordedFolderThatLostItsContents(t *testing.T) {
	folder := func(state workspace.JobMeta) string {
		root := t.TempDir()
		state.Roots = []workspace.JobMetaRoot{{ID: "root", Label: "root", Path: root, IsPrimary: true}}
		meta := enginepaths.MetaDirForBranchRoot(root)
		testutil.FailErr(t, "create branch metadata directory", os.MkdirAll(meta, 0o700))
		testutil.FailErr(t, "persist branch state", workspace.WriteJobMeta(meta, state))
		return root
	}
	complete := folder(workspace.JobMeta{SnapshotComplete: true})
	task := func(root string) *api.WorkerTask {
		return &api.WorkerTask{ID: "write-job", ParentSessionID: "parent", ChildSessionID: "child", WorkerFolders: api.WorkerFolders{WorkspaceRoot: root}, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder}
	}
	for _, row := range []struct {
		root   string
		claims int
	}{
		{complete, 0},
		{folder(workspace.JobMeta{Settled: true}), 1},
	} {
		// Whoever only looks at the folders leaves them as they are.
		looking := New(nil, reservationRoots{{ID: "root", Path: complete}}, func(string) (tools.BranchWorkspace, error) { return &boundBranch{}, nil })
		looked := &enrichmentJobs{task: task(row.root), claimTask: task(complete)}
		looking.SetTasks(looked)
		looking.SetBranches(looked)
		ctx := workercontext.WithJob(t.Context(), "write-job")
		roots, err := looking.BoardRoots(ctx, &api.Session{ID: "child", ParentSessionID: "parent"})
		looking.Close()
		if looked.claims != 0 || (err == nil) != (row.claims == 0) || err == nil && len(roots) != 1 {
			t.Fatalf("looking: claims=%d roots=%+v err=%v", looked.claims, roots, err)
		}
		service := New(nil, nil, func(string) (tools.BranchWorkspace, error) { return &boundBranch{}, nil })
		jobs := &enrichmentJobs{task: task(row.root), claimTask: task(complete)}
		service.SetTasks(jobs)
		service.SetBranches(jobs)
		out, err := service.Enrich(t.Context(), &api.Session{ID: "child", ParentSessionID: "parent"}, tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "write-job"}})
		service.Close()
		if err != nil || jobs.claims != row.claims || out.Source.WorkerBranchRoot != complete {
			t.Fatalf("claims=%d want %d, folder %q: %v", jobs.claims, row.claims, out.Source.WorkerBranchRoot, err)
		}
	}
}

func TestWorkerBranchProviderRequiredBeforeMutation(t *testing.T) {
	service := New(nil, nil, nil)
	defer service.Close()
	jobs := &enrichmentJobs{task: &api.WorkerTask{ID: "write-job", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}, WorkspaceKind: api.WorkerWorkspaceKindOwnFolder}}
	service.SetTasks(jobs)
	input := tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "write-job", RootSessionID: "root"}}
	out, err := service.Enrich(t.Context(), &api.Session{ID: "child", ParentSessionID: "parent"}, input)
	if err == nil || !reflect.DeepEqual(out, input) || jobs.claims != 0 {
		t.Fatalf("missing branch provider: context=%+v error=%v claims=%d", out, err, jobs.claims)
	}
}

type stubReviewAssignments struct {
	bindings map[string]*reviewcoverage.Binding
	err      error
}

func (s stubReviewAssignments) ReviewBinding(_ context.Context, id string) (*reviewcoverage.Binding, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.bindings[id], nil
}

func TestWorkerEnrichBindsAuthoritativeRecordsTopology(t *testing.T) {
	service := New(nil, nil, nil)
	defer service.Close()
	// Two independent worker principals scheduled on the SAME runner must never
	// receive SandboxID from task.RunnerID (runner equality != sandbox ownership).
	service.SetTasks(&enrichmentJobs{task: &api.WorkerTask{
		ID:             "rev-job-1",
		WorkerRecordID: "worker-1",
		LegID:          "leg-review-1",
		RunnerID:       "shared-runner-1",
		Scope:          &api.TaskScope{Mode: api.TaskScopeModeRead},
		WorkspaceKind:  api.WorkerWorkspaceKindProject,
	}})
	service.SetReviewAssignments(stubReviewAssignments{
		bindings: map[string]*reviewcoverage.Binding{
			"rev-job-1": {ID: "assign-1"},
		},
	})
	out1, err := service.Enrich(t.Context(), &api.Session{ID: "sess-rev-1", ParentSessionID: "sess-root"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "rev-job-1"},
	})
	testutil.FailErr(t, "enrich worker 1 topology", err)
	turn, err := service.RecordTopology(workercontext.WithJob(t.Context(), "rev-job-1"), &api.Session{ID: "sess-rev-1", ParentSessionID: "sess-root"})
	testutil.FailErr(t, "topology of the turn", err)
	if !turn.IsWorker || !maps.Equal(turn.ReviewAssignments, out1.Host.ReviewAssignments) {
		t.Fatalf("turn topology %+v differs from the call's review assignments %v", turn, out1.Host.ReviewAssignments)
	}
	if out1.Identity.WorkerJobID != "rev-job-1" || out1.Identity.WorkerRecordID != "worker-1" || out1.Identity.WorkerLegID != "leg-review-1" || out1.Host.SandboxID != "" || !out1.Host.ReviewAssignments["assign-1"] || len(out1.Host.ReviewAssignments) != 1 {
		t.Fatalf("authoritative worker 1 bindings = id:%+v host:%+v", out1.Identity, out1.Host)
	}

	service.SetTasks(&enrichmentJobs{task: &api.WorkerTask{
		ID:             "rev-job-2",
		WorkerRecordID: "worker-2",
		LegID:          "leg-review-2",
		RunnerID:       "shared-runner-1",
		Scope:          &api.TaskScope{Mode: api.TaskScopeModeRead},
		WorkspaceKind:  api.WorkerWorkspaceKindProject,
	}})
	service.SetReviewAssignments(stubReviewAssignments{
		bindings: map[string]*reviewcoverage.Binding{
			"rev-job-2": {ID: "assign-2"},
		},
	})
	out2, err := service.Enrich(t.Context(), &api.Session{ID: "sess-rev-2", ParentSessionID: "sess-root"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "rev-job-2"},
	})
	testutil.FailErr(t, "enrich worker 2 topology", err)
	if out2.Identity.WorkerJobID != "rev-job-2" || out2.Identity.WorkerRecordID != "worker-2" || out2.Identity.WorkerLegID != "leg-review-2" || out2.Host.SandboxID != "" || !out2.Host.ReviewAssignments["assign-2"] || len(out2.Host.ReviewAssignments) != 1 {
		t.Fatalf("authoritative worker 2 bindings = id:%+v host:%+v", out2.Identity, out2.Host)
	}

	// Review assignment lookup error fails closed with the underlying refusal.
	lookupErr := errors.New("db unavailable")
	service.SetReviewAssignments(stubReviewAssignments{err: lookupErr})
	if _, err := service.Enrich(t.Context(), &api.Session{ID: "sess-rev-2", ParentSessionID: "sess-root"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{WorkerJobID: "rev-job-2"},
	}); !errors.Is(err, lookupErr) {
		t.Fatalf("review assignment lookup error = %v, want %v", err, lookupErr)
	}
	if _, err := service.RecordTopology(workercontext.WithJob(t.Context(), "rev-job-1"), &api.Session{ID: "sess-rev-1", ParentSessionID: "sess-root"}); err == nil {
		t.Fatal("a turn must not lose its review assignment lookup error")
	}
}

func TestWorkerCannotUseAnotherJobsBranch(t *testing.T) {
	for _, tc := range []struct {
		name, active, child, parent string
	}{
		{"job", "other-job", "child", "parent"},
		{"child", "job", "other-child", "parent"},
		{"parent", "job", "child", "other-parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := New(nil, nil, func(string) (tools.BranchWorkspace, error) {
				t.Fatal("reached the other branch")
				return nil, nil
			})
			service.SetTasks(&enrichmentJobs{task: &api.WorkerTask{
				ID: "job", ParentSessionID: "parent", ChildSessionID: "child", WorkspaceRoot: t.TempDir(),
				Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			}})
			ctx := workercontext.WithJob(t.Context(), tc.active)
			got, err := service.Enrich(ctx, &api.Session{ID: tc.child, ParentSessionID: tc.parent},
				tools.ToolContext{Identity: tools.InvocationIdentity{WorkerJobID: "job"}})
			if !errors.Is(err, ErrTaskUnavailable) || got.Source.WorkerBranchID != "" || got.Source.WorkerBranchRoot != "" {
				t.Fatalf("other branch = %q, %q, %v", got.Source.WorkerBranchID, got.Source.WorkerBranchRoot, err)
			}
		})
	}
}

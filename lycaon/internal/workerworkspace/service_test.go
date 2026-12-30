package workerworkspace_test

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type countingBranches struct {
	inner     worker.WorkerBranches
	calls     atomic.Int32
	gate      chan struct{}
	entered   chan struct{}
	enterOnce sync.Once
	exited    atomic.Bool
}

func (c *countingBranches) Lineage(ctx context.Context, projectID, sessionID string) (*resultlineage.Lineage, error) {
	return c.inner.Lineage(ctx, projectID, sessionID)
}

func (c *countingBranches) EnsureWorkerBranch(ctx context.Context, jobID string) (*wire.WorkerTask, *worker.BranchLease, worker.BranchEnsureReport, error) {
	defer c.exited.Store(true)
	c.calls.Add(1)
	if c.entered != nil {
		c.enterOnce.Do(func() { close(c.entered) })
	}
	if c.gate != nil {
		select {
		case <-c.gate:
		case <-ctx.Done():
			return nil, nil, worker.BranchEnsureReport{}, ctx.Err()
		}
	}
	return c.inner.EnsureWorkerBranch(ctx, jobID)
}

func newTestEnv(t *testing.T) (db.Handle, *store.Repositories, project.Registry, *worker.SQLQueue, *worker.TaskReads, *project.Project, string, *wire.Session) {
	t.Helper()
	database := testdbfixture.Open(t, "worker_workspace.db")
	repos := store.NewSQL(database)
	projects := project.NewSQLRegistry(database)
	primary := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), projects, primary)
	testutil.FailErr(t, "create project", err)
	sess, err := repos.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)
	services := worker.NewSQLServices(database, 1)
	return database, repos, projects, services.Queue, services.Tasks, p, primary, sess
}

func writeBranchMeta(t *testing.T, branchRoot string, p *project.Project, complete bool) {
	t.Helper()
	testutil.FailErr(t, "write job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: p.Roots[0].ID, Label: p.Roots[0].Label, Path: p.Roots[0].Path, IsPrimary: true}},
		SnapshotComplete: complete,
	}))
}

func TestDescriptorsMembershipAndExclusions(t *testing.T) {
	database, repos, projects, q, tasks, p, primary, sess := newTestEnv(t)
	otherSess, err := repos.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create other session", err)

	branchA := workertest.NewBranch(t, database)
	writeBranchMeta(t, branchA, p, true)
	jobA, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "a", Brief: "a", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue A", err)
	workertest.BindBranch(t, database, jobA, branchA)

	// Shared-scope job: must be excluded.
	sharedJob, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "repo-researcher",
		Prompt:    "shared", Brief: "shared", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue shared", err)

	// Reviewer job (linked via worker_rounds.review_subject_json): must be excluded.
	records := workerrecords.New(database)
	actor := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	revRec, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "cw-rev"}, workerrecords.WorkerSpec{
		Name: "reviewer", AgentType: "reviewer", ScopeMode: workerrecords.ScopeRead, Charter: wire.WorkerTaskCharter{Goal: "review A"},
	})
	testutil.FailErr(t, "create reviewer record", err)
	revJob, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "reviewer",
		Prompt:    "rev", Brief: "rev", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue reviewer", err)
	_, err = records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "admit-rev"}, revRec.WorkerID, workerrecords.RoundSpec{
		JobID: revJob, ExecutionTarget: "local",
		ReviewSubject: json.RawMessage(`{"result_id":"result-` + jobA + `","checkpoint_id":"checkpoint"}`),
	})
	testutil.FailErr(t, "admit reviewer round", err)

	// Other chat's write worker in the same project: must be excluded (H1).
	branchOther := workertest.NewBranch(t, database)
	writeBranchMeta(t, branchOther, p, true)
	jobOther, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "other", Brief: "other", ProjectID: p.ID, ParentSessionID: otherSess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue other", err)
	workertest.BindBranch(t, database, jobOther, branchOther)

	reg := branchgen.New()
	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: q.Branches, Projects: projects, Incarnations: reg,
	})
	descs, err := svc.Descriptors(t.Context(), people.Person{ID: sess.OwnerPersonID}, p.ID, sess.ID)
	testutil.FailErr(t, "descriptors", err)
	if len(descs) != 1 || descs[0].BindingJobID != jobA || descs[0].State != workerworkspace.StateReady {
		t.Fatalf("descriptors = %+v, want only jobA ready", descs)
	}

	// Every job's own lookup agrees with the family listing: the listed
	// descriptor for a job that has one, FaultNotFound for every other job.
	owner := people.Person{ID: sess.OwnerPersonID}
	for _, jobID := range []string{jobA, sharedJob, revJob, jobOther, uuid.NewString()} {
		got, err := svc.DescriptorForJob(t.Context(), owner, p.ID, sess.ID, jobID)
		var want *workerworkspace.Descriptor
		for i := range descs {
			if descs[i].BindingJobID == jobID {
				want = &descs[i]
			}
		}
		var fault *workerworkspace.Fault
		switch {
		case want != nil && (err != nil || got.WorkspaceKey != want.WorkspaceKey || got.Incarnation != want.Incarnation):
			t.Fatalf("DescriptorForJob(%s) = %+v, %v; want %+v", jobID, got, err, *want)
		case want == nil && (!errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound):
			t.Fatalf("DescriptorForJob(%s) = %+v, %v; want FaultNotFound", jobID, got, err)
		}
	}

	// Resolving otherSess's key under sess must return FaultNotFound.
	otherKey := workeridentity.WorkspaceKey(p.ID, "", jobOther)
	_, err = svc.Resolve(t.Context(), people.Person{ID: sess.OwnerPersonID}, p.ID, sess.ID, otherKey, "", workerworkspace.IntentLive)
	var fault *workerworkspace.Fault
	if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound {
		t.Fatalf("cross-chat resolve = %v, want FaultNotFound", err)
	}
}

func TestLiveReadsDoNotRenewRetentionAfter50Reads(t *testing.T) {
	database, repos, projects, q, tasks, p, primary, sess := newTestEnv(t)
	branch := workertest.NewBranch(t, database)
	writeBranchMeta(t, branch, p, true)
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(branch, "a.txt"), []byte("hello"), 0o600))
	jobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "a", Brief: "a", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	workertest.BindBranch(t, database, jobID, branch)

	workspace.TouchBranchUse("", branch)
	oldStamp := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	lastUsedPath := filepath.Join(enginepaths.MetaDirForBranchRoot(branch), "LAST_USED")
	testutil.FailErr(t, "backdate LAST_USED", os.Chtimes(lastUsedPath, oldStamp, oldStamp))
	before, err := os.Stat(lastUsedPath)
	testutil.FailErr(t, "read use stamp before access", err)

	reg := branchgen.New()
	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: q.Branches, Projects: projects, Incarnations: reg,
	})
	key := workeridentity.WorkspaceKey(p.ID, "", jobID)
	for i := range 50 {
		resolved, err := svc.Resolve(t.Context(), people.Person{ID: sess.OwnerPersonID}, p.ID, sess.ID, key, "", workerworkspace.IntentLive)
		testutil.FailErr(t, "resolve live", err)
		if resolved.Incarnation == "" {
			t.Fatalf("read %d missing incarnation", i)
		}
		resolved.Release()
	}
	after, err := os.Stat(lastUsedPath)
	testutil.FailErr(t, "read use stamp after access", err)
	if !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("retention last-use changed after 50 live reads: before=%v after=%v", before.ModTime(), after.ModTime())
	}
}

func TestRestoreSingleFlightNoOpAndCancellation(t *testing.T) {
	database, repos, projects, q, tasks, p, primary, sess := newTestEnv(t)
	testutil.FailErr(t, "write primary file", os.WriteFile(filepath.Join(primary, "a.go"), []byte("package primary\n"), 0o600))

	reg := branchgen.New()
	branchesDir := enginepaths.WorkerBranchesRootUnder(db.DataDir(database))
	mgr := workspace.NewManager(branchesDir, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithIncarnations(reg)
	q.Branches.SetWorkerWorkspaceManager(mgr)
	roots := []projectroot.RootRef{{ID: p.Roots[0].ID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}}

	b, _, err := mgr.CreateWorkerBranch(t.Context(), roots, p.Roots[0].ID, "job-sf")
	testutil.FailErr(t, "create branch", err)
	testutil.FailErr(t, "write worker edit", os.WriteFile(filepath.Join(b.Root, "a.go"), []byte("package worker\n"), 0o600))
	publishedID, err := workspace.PublishBranchCheckpoint(t.Context(), db.DataDir(database), b.Root)
	testutil.FailErr(t, "publish checkpoint", err)
	if publishedID == "" {
		t.Fatal("expected PublishBranchCheckpoint to handle materialized branch")
	}

	jobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		ID:        "job-sf", Prompt: "a", Brief: "a", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkerFolders: wire.WorkerFolders{WorkspaceRoot: b.Root},
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	workertest.BindBranch(t, database, jobID, b.Root)
	key := workeridentity.WorkspaceKey(p.ID, "", jobID)
	owner := people.Person{ID: sess.OwnerPersonID}

	// 1. Concurrent Restores on an EVICTED, RECOVERABLE tree share one
	// EnsureWorkerBranch call (synchronized via join hook, no sleeps),
	// both return restored=true with the same incarnation differing from before eviction.
	beforeEvictTok := reg.Token(b.Root)
	testbaseline.StageCopyEviction(t, mgr, b.Root)
	testutil.FailErr(t, "evict before concurrent restore", mgr.EvictWorkerBranch(t.Context(), b.Root, nil))

	counter1 := &countingBranches{inner: q.Branches, gate: make(chan struct{}), entered: make(chan struct{})}
	svc1 := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: counter1, Projects: projects, Incarnations: reg,
	})
	joined1 := make(chan struct{}, 1)
	svc1.SetRestoreJoinHookForTest(func() { joined1 <- struct{}{} })

	results := make([]*workerworkspace.Resolved, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		results[0], errs[0] = svc1.Resolve(t.Context(), owner, p.ID, sess.ID, key, "", workerworkspace.IntentRestore)
	}()
	<-counter1.entered
	go func() {
		defer wg.Done()
		results[1], errs[1] = svc1.Resolve(t.Context(), owner, p.ID, sess.ID, key, "", workerworkspace.IntentRestore)
	}()
	<-joined1
	close(counter1.gate)
	wg.Wait()

	if got := counter1.calls.Load(); got != 1 {
		t.Fatalf("concurrent restores called EnsureWorkerBranch %d times, want 1", got)
	}
	for i := range 2 {
		testutil.FailErr(t, "concurrent restore", errs[i])
		if results[i].Restore == nil || !results[i].Restore.Restored {
			t.Fatalf("evicted-tree restore[%d] = %+v, want restored=true", i, results[i].Restore)
		}
		if results[i].Incarnation == "" || results[i].Incarnation == beforeEvictTok {
			t.Fatalf("restore[%d] incarnation = %q, want distinct from pre-eviction %q", i, results[i].Incarnation, beforeEvictTok)
		}
	}
	if results[0].Incarnation != results[1].Incarnation {
		t.Fatalf("concurrent restores returned different incarnations: %q vs %q", results[0].Incarnation, results[1].Incarnation)
	}
	tokAfterRestore := results[0].Incarnation
	results[0].Release()
	results[1].Release()

	// 2. Restore on the now-present tree is a no-op with unchanged incarnation.
	noop, err := svc1.Resolve(t.Context(), owner, p.ID, sess.ID, key, "", workerworkspace.IntentRestore)
	testutil.FailErr(t, "no-op restore", err)
	if noop.Restore == nil || noop.Restore.Restored || noop.Incarnation != tokAfterRestore {
		t.Fatalf("present-tree restore = %+v, want restored=false inc=%q", noop.Restore, tokAfterRestore)
	}
	noop.Release()

	// 3. Cancellation while EnsureWorkerBranch is actively blocked:
	// the canceled caller returns context.Canceled, the concurrent waiter
	// still succeeds, and no lease is left behind once the waiter releases.
	bCancel, _, err := mgr.CreateWorkerBranch(t.Context(), roots, p.Roots[0].ID, "job-sf-cancel")
	testutil.FailErr(t, "create cancel branch", err)
	testutil.FailErr(t, "write cancel edit", os.WriteFile(filepath.Join(bCancel.Root, "a.go"), []byte("package cancel\n"), 0o600))
	publishedID, err = workspace.PublishBranchCheckpoint(t.Context(), db.DataDir(database), bCancel.Root)
	testutil.FailErr(t, "publish cancel checkpoint", err)
	if publishedID == "" {
		t.Fatal("expected PublishBranchCheckpoint to handle cancel branch")
	}
	cancelJobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		ID:        "job-sf-cancel", Prompt: "c", Brief: "c", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkerFolders: wire.WorkerFolders{WorkspaceRoot: bCancel.Root},
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue cancel job", err)
	workertest.BindBranch(t, database, cancelJobID, bCancel.Root)
	cancelKey := workeridentity.WorkspaceKey(p.ID, "", cancelJobID)
	testbaseline.StageCopyEviction(t, mgr, bCancel.Root)
	testutil.FailErr(t, "evict before cancel test", mgr.EvictWorkerBranch(t.Context(), bCancel.Root, nil))

	counter2 := &countingBranches{inner: q.Branches, gate: make(chan struct{}), entered: make(chan struct{})}
	svc2 := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: counter2, Projects: projects, Incarnations: reg,
	})
	joined2 := make(chan struct{}, 1)
	svc2.SetRestoreJoinHookForTest(func() { joined2 <- struct{}{} })

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()

	caller1Done := make(chan error, 1)
	go func() {
		res, rErr := svc2.Resolve(ctx1, owner, p.ID, sess.ID, cancelKey, "", workerworkspace.IntentRestore)
		if res != nil {
			res.Release()
		}
		caller1Done <- rErr
	}()
	<-counter2.entered

	type waiterOutcome struct {
		res *workerworkspace.Resolved
		err error
	}
	waiterDone := make(chan waiterOutcome, 1)
	go func() {
		res, rErr := svc2.Resolve(t.Context(), owner, p.ID, sess.ID, cancelKey, "", workerworkspace.IntentRestore)
		waiterDone <- waiterOutcome{res: res, err: rErr}
	}()
	<-joined2

	// Cancel caller 1 WHILE EnsureWorkerBranch is still blocked on counter2.gate.
	cancel1()
	err1 := <-caller1Done
	if !errors.Is(err1, context.Canceled) {
		t.Fatalf("canceled caller err = %v, want context.Canceled", err1)
	}

	// Open the gate; caller 2 must still succeed.
	close(counter2.gate)
	w := <-waiterDone
	testutil.FailErr(t, "waiter after caller1 cancel", w.err)
	if w.res == nil || w.res.Restore == nil || !w.res.Restore.Restored {
		t.Fatalf("waiter restore = %+v, want restored=true", w.res)
	}
	w.res.Release()

	if got := counter2.calls.Load(); got != 1 {
		t.Fatalf("cancel+waiter restore called EnsureWorkerBranch %d times, want 1", got)
	}
	// Neither caller still holds a lease.
	testutil.FailErr(t, "exclusive use after waiter release", workspace.WithExclusiveBranch(db.DataDir(database), bCancel.Root, func() error { return nil }))
}

func TestAllIncarnationCommitPoints(t *testing.T) {
	database, repos, projects, q, tasks, p, primary, sess := newTestEnv(t)
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(primary, "a.go"), []byte("package a\n"), 0o600))

	reg := branchgen.New()
	branchesDir := enginepaths.WorkerBranchesRootUnder(db.DataDir(database))
	mgr := workspace.NewManager(branchesDir, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithIncarnations(reg)
	q.Branches.SetWorkerWorkspaceManager(mgr)
	roots := []projectroot.RootRef{{ID: p.Roots[0].ID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}}

	// 1. Create advances incarnation.
	b, _, err := mgr.CreateWorkerBranch(t.Context(), roots, p.Roots[0].ID, "job-inc")
	testutil.FailErr(t, "create branch", err)
	tokCreate := reg.Token(b.Root)
	if tokCreate == "" {
		t.Fatal("create did not produce incarnation token")
	}

	// Publish a checkpoint so we can test stacked create, recovered rebuild, and Restore.
	testutil.FailErr(t, "write worker edit", os.WriteFile(filepath.Join(b.Root, "a.go"), []byte("package worker\n"), 0o600))
	publishedID, err := workspace.PublishBranchCheckpoint(t.Context(), db.DataDir(database), b.Root)
	testutil.FailErr(t, "publish checkpoint", err)
	if publishedID == "" {
		t.Fatal("expected PublishBranchCheckpoint to handle materialized branch")
	}
	_, cpID, hasCP := workspace.BranchCheckpoint(b.Root)
	if !hasCP || cpID == "" {
		t.Fatal("expected published checkpoint ID")
	}

	// 2. Stacked create advances incarnation with a distinct token from parent.
	stacked, _, err := mgr.CreateStackedWorkerBranch(t.Context(), roots, p.Roots[0].ID, "job-stacked", cpID)
	testutil.FailErr(t, "stacked create", err)
	tokStacked := reg.Token(stacked.Root)
	if tokStacked == "" || tokStacked == tokCreate {
		t.Fatalf("stacked create token = %q, parent = %q", tokStacked, tokCreate)
	}

	// 3. Evict advances incarnation.
	testbaseline.StageCopyEviction(t, mgr, b.Root)
	testutil.FailErr(t, "evict", mgr.EvictWorkerBranch(t.Context(), b.Root, nil))
	tokEvict := reg.Token(b.Root)
	if tokEvict == tokCreate {
		t.Fatalf("evict did not advance incarnation: %q", tokEvict)
	}

	rebuilt, err := mgr.RebuildRecoveredBranch(t.Context(), b.Root)
	testutil.FailErr(t, "recovered rebuild", err)
	if !rebuilt {
		t.Fatal("expected RebuildRecoveredBranch to rebuild from checkpoint")
	}
	tokRecovered := reg.Token(b.Root)
	if tokRecovered == tokEvict {
		t.Fatalf("recovered rebuild did not advance incarnation: %q", tokRecovered)
	}

	testbaseline.StageCopyEviction(t, mgr, b.Root)
	testutil.FailErr(t, "evict before direct rebuild", mgr.EvictWorkerBranch(t.Context(), b.Root, nil))
	tokEvict2 := reg.Token(b.Root)
	if tokEvict2 == tokRecovered {
		t.Fatalf("second evict did not advance incarnation: %q", tokEvict2)
	}

	// A failed restore must leave the eviction token intact.
	_, err = mgr.RebuildWorkerWorkspace(t.Context(), b.Root, func(context.Context, workspace.SandboxLayout, string) error {
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("expected rebuild error")
	}
	if tokAfterFail := reg.Token(b.Root); tokAfterFail != tokEvict2 {
		t.Fatalf("failed rebuild advanced incarnation: %q != %q", tokAfterFail, tokEvict2)
	}

	_, err = mgr.RebuildWorkerWorkspace(t.Context(), b.Root, func(_ context.Context, _ workspace.SandboxLayout, root string) error {
		return os.WriteFile(filepath.Join(root, "a.go"), []byte("rebuilt\n"), 0o600)
	})
	testutil.FailErr(t, "rebuild", err)
	tokRebuild := reg.Token(b.Root)
	if tokRebuild == tokEvict2 {
		t.Fatalf("successful rebuild did not advance incarnation: %q", tokRebuild)
	}

	if err := mgr.EvictWorkerBranch(t.Context(), b.Root, nil); !errors.Is(err, workspace.ErrBranchRetained) || reg.Token(b.Root) != tokRebuild {
		t.Fatalf("evict unaccounted edit: %v, token %q", err, reg.Token(b.Root))
	}

	// Restore that produces a tree advances incarnation; no-op Restore does not.
	bRestore, _, err := mgr.CreateWorkerBranch(t.Context(), roots, p.Roots[0].ID, "job-restore")
	testutil.FailErr(t, "create restore branch", err)
	testutil.FailErr(t, "write restore edit", os.WriteFile(filepath.Join(bRestore.Root, "a.go"), []byte("package restored\n"), 0o600))
	_, err = workspace.PublishBranchCheckpoint(t.Context(), db.DataDir(database), bRestore.Root)
	testutil.FailErr(t, "publish restore checkpoint", err)

	jobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		ID:        "job-restore", Prompt: "r", Brief: "r", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkerFolders: wire.WorkerFolders{WorkspaceRoot: bRestore.Root},
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue restore job", err)
	workertest.BindBranch(t, database, jobID, bRestore.Root)

	testbaseline.StageCopyEviction(t, mgr, bRestore.Root)
	testutil.FailErr(t, "evict before restore", mgr.EvictWorkerBranch(t.Context(), bRestore.Root, nil))
	tokEvict3 := reg.Token(bRestore.Root)
	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: q.Branches, Projects: projects, Incarnations: reg,
	})
	key := workeridentity.WorkspaceKey(p.ID, "", jobID)
	restored, err := svc.Resolve(t.Context(), people.Person{ID: sess.OwnerPersonID}, p.ID, sess.ID, key, "", workerworkspace.IntentRestore)
	testutil.FailErr(t, "restore evicted tree", err)
	if restored.Restore == nil || !restored.Restore.Restored {
		t.Fatalf("expected restored=true, got %+v", restored.Restore)
	}
	if restored.Incarnation == tokEvict3 {
		t.Fatalf("restore producing a tree did not advance incarnation: %q", restored.Incarnation)
	}
	tokRestored := restored.Incarnation
	restored.Release()

	noopRestore, err := svc.Resolve(t.Context(), people.Person{ID: sess.OwnerPersonID}, p.ID, sess.ID, key, "", workerworkspace.IntentRestore)
	testutil.FailErr(t, "no-op restore", err)
	if noopRestore.Restore == nil || noopRestore.Restore.Restored {
		t.Fatalf("expected restored=false on present tree, got %+v", noopRestore.Restore)
	}
	if noopRestore.Incarnation != tokRestored {
		t.Fatalf("no-op restore changed incarnation: %q != %q", noopRestore.Incarnation, tokRestored)
	}
	noopRestore.Release()

	// Lane switch through workerlane advances incarnation.
	records := workerrecords.New(database)
	actor := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	wRec, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "cw-1"}, workerrecords.WorkerSpec{
		Name: "w-lane", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, Charter: wire.WorkerTaskCharter{Goal: "lane test"},
	})
	testutil.FailErr(t, "create worker record", err)
	lanes := workerlane.New(mgr, records)
	b1, err := lanes.Admit(t.Context(), workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "admit-1"}, WorkerID: wRec.WorkerID,
		Facts: workerlane.Facts{Write: true}, Roots: roots, ActiveRootID: p.Roots[0].ID,
	})
	testutil.FailErr(t, "admit gen 1", err)
	inc1 := reg.TokenForLane(b1.Root, b1.Generation)

	b2, err := lanes.Admit(t.Context(), workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "admit-2"}, WorkerID: wRec.WorkerID,
		Facts: workerlane.Facts{Write: true, HasLane: true, LaneLanded: true, Generation: b1.Generation},
		Roots: roots, ActiveRootID: p.Roots[0].ID,
	})
	testutil.FailErr(t, "admit gen 2", err)
	inc2 := reg.TokenForLane(b2.Root, b2.Generation)
	if inc2 == inc1 {
		t.Fatalf("lane switch did not advance incarnation: %q == %q", inc1, inc2)
	}
}

type stubSessionReader struct {
	get func(ctx context.Context, id string) (*wire.Session, error)
}

func (s stubSessionReader) Get(ctx context.Context, id string) (*wire.Session, error) {
	return s.get(ctx, id)
}

type failingFamilyStore struct {
	inner    workerworkspace.FamilyStore
	failRoot error
	failTree error
	failJobs error
	failPrep error
}

func (f failingFamilyStore) GetRootSessionID(ctx context.Context, id string) (string, error) {
	if f.failRoot != nil {
		return "", f.failRoot
	}
	return f.inner.GetRootSessionID(ctx, id)
}

func (f failingFamilyStore) ListSessionTreeIDs(ctx context.Context, rootSessionID string) ([]string, error) {
	if f.failTree != nil {
		return nil, f.failTree
	}
	return f.inner.ListSessionTreeIDs(ctx, rootSessionID)
}

func (f failingFamilyStore) ListWorkerJobIDsInSessionFamily(ctx context.Context, arg db.ListWorkerJobIDsInSessionFamilyParams) ([]string, error) {
	if f.failJobs != nil {
		return nil, f.failJobs
	}
	return f.inner.ListWorkerJobIDsInSessionFamily(ctx, arg)
}

func (f failingFamilyStore) GetLatestWorkerWorkspacePreparation(ctx context.Context, workerID string) (db.WorkerWorkspacePreparations, error) {
	if f.failPrep != nil {
		return db.WorkerWorkspacePreparations{}, f.failPrep
	}
	return f.inner.GetLatestWorkerWorkspacePreparation(ctx, workerID)
}

type countingQueue struct {
	worker.WorkerTasks
	listCalls atomic.Int64
	getCalls  atomic.Int64
}

func (c *countingQueue) List(ctx context.Context, projectID string, statuses ...wire.WorkerStatus) ([]wire.WorkerTask, error) {
	c.listCalls.Add(1)
	return c.WorkerTasks.List(ctx, projectID, statuses...)
}

func (c *countingQueue) Get(id string) (*wire.WorkerTask, bool) {
	c.getCalls.Add(1)
	return c.WorkerTasks.Get(id)
}

func TestMembershipFailsClosedOnPerson(t *testing.T) {
	database, repos, projects, q, tasks, p, primary, sess := newTestEnv(t)
	branch := workertest.NewBranch(t, database)
	writeBranchMeta(t, branch, p, true)
	jobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "a", Brief: "secret-brief", WorkerName: "secret-worker",
		ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	workertest.BindBranch(t, database, jobID, branch)
	key := workeridentity.WorkspaceKey(p.ID, "", jobID)

	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: q.Branches, Projects: projects, Incarnations: branchgen.New(),
	})

	// 1. A second person gets no descriptors and FaultNotFound on Resolve.
	otherPerson := people.Person{ID: "00000000-0000-4000-8000-0000000000b2"}
	descs, err := svc.Descriptors(t.Context(), otherPerson, p.ID, sess.ID)
	testutil.FailErr(t, "descriptors other person", err)
	if len(descs) != 0 {
		t.Fatalf("second person descriptors = %+v, want empty", descs)
	}
	_, err = svc.Resolve(t.Context(), otherPerson, p.ID, sess.ID, key, "", workerworkspace.IntentLive)
	var fault *workerworkspace.Fault
	if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound {
		t.Fatalf("second person resolve = %v, want FaultNotFound", err)
	}

	// 2. Empty caller on an owned chat fails closed.
	descs, err = svc.Descriptors(t.Context(), people.Person{}, p.ID, sess.ID)
	testutil.FailErr(t, "descriptors empty caller", err)
	if len(descs) != 0 {
		t.Fatalf("empty caller descriptors = %+v, want empty", descs)
	}
	_, err = svc.Resolve(t.Context(), people.Person{}, p.ID, sess.ID, key, "", workerworkspace.IntentLive)
	if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound {
		t.Fatalf("empty caller resolve = %v, want FaultNotFound", err)
	}

	// 3. A chat with no recorded owner fails closed for both real and empty callers.
	unownedSessions := stubSessionReader{
		get: func(ctx context.Context, id string) (*wire.Session, error) {
			s, gErr := repos.Sessions.Get(ctx, id)
			if gErr != nil || s == nil {
				return s, gErr
			}
			cp := *s
			cp.OwnerPersonID = ""
			return &cp, nil
		},
	}
	unownedSvc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: unownedSessions, Tasks: tasks, Branches: q.Branches, Projects: projects, Incarnations: branchgen.New(),
	})
	for _, caller := range []people.Person{{ID: sess.OwnerPersonID}, {}} {
		descs, err = unownedSvc.Descriptors(t.Context(), caller, p.ID, sess.ID)
		testutil.FailErr(t, "descriptors unowned", err)
		if len(descs) != 0 {
			t.Fatalf("unowned chat descriptors(%q) = %+v, want empty", caller.ID, descs)
		}
		_, err = unownedSvc.Resolve(t.Context(), caller, p.ID, sess.ID, key, "", workerworkspace.IntentLive)
		if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound {
			t.Fatalf("unowned chat resolve(%q) = %v, want FaultNotFound", caller.ID, err)
		}
	}
}

func TestStoreFailuresReturnUnavailableNotNotFound(t *testing.T) {
	database, repos, projects, q, tasks, p, primary, sess := newTestEnv(t)
	records := workerrecords.New(database)
	actor := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	wRec, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "cw-store-err"}, workerrecords.WorkerSpec{
		Name: "w1", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, Charter: wire.WorkerTaskCharter{Goal: "store err test"},
	})
	testutil.FailErr(t, "create worker record", err)

	branch := workertest.NewBranch(t, database)
	writeBranchMeta(t, branch, p, true)
	jobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "a", Brief: "a", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	_, err = records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "admit-store-err"}, wRec.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round", err)
	workertest.BindBranch(t, database, jobID, branch)
	key := workeridentity.WorkspaceKey(p.ID, wRec.WorkerID, jobID)
	owner := people.Person{ID: sess.OwnerPersonID}
	dbErr := errors.New("sqlite busy")
	realStore := db.New(database)

	assertUnavailable := func(t *testing.T, svc *workerworkspace.Service) {
		t.Helper()
		var fault *workerworkspace.Fault
		if _, err := svc.Descriptors(t.Context(), owner, p.ID, sess.ID); !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultUnavailable {
			t.Fatalf("Descriptors err = %v, want FaultUnavailable", err)
		}
		if _, err := svc.Resolve(t.Context(), owner, p.ID, sess.ID, key, "", workerworkspace.IntentLive); !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultUnavailable {
			t.Fatalf("Resolve err = %v, want FaultUnavailable", err)
		}
	}

	t.Run("sessions.Get error returns FaultUnavailable", func(t *testing.T) {
		svc := workerworkspace.New(workerworkspace.Dependencies{
			Database:     database,
			Sessions:     stubSessionReader{get: func(context.Context, string) (*wire.Session, error) { return nil, dbErr }},
			Tasks:        tasks,
			Branches:     q.Branches,
			Projects:     projects,
			Incarnations: branchgen.New(),
		})
		assertUnavailable(t, svc)
	})

	t.Run("sessions.Get ErrSessionNotFound stays FaultNotFound", func(t *testing.T) {
		svc := workerworkspace.New(workerworkspace.Dependencies{
			Database:     database,
			Sessions:     stubSessionReader{get: func(context.Context, string) (*wire.Session, error) { return nil, store.ErrSessionNotFound }},
			Tasks:        tasks,
			Branches:     q.Branches,
			Projects:     projects,
			Incarnations: branchgen.New(),
		})
		var fault *workerworkspace.Fault
		if _, err := svc.Resolve(t.Context(), owner, p.ID, sess.ID, key, "", workerworkspace.IntentLive); !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound {
			t.Fatalf("Resolve missing session = %v, want FaultNotFound", err)
		}
	})

	t.Run("ListSessionTreeIDs error returns FaultUnavailable", func(t *testing.T) {
		svc := workerworkspace.New(workerworkspace.Dependencies{
			FamilyStore:  failingFamilyStore{inner: realStore, failTree: dbErr},
			Sessions:     repos.Sessions,
			Tasks:        tasks,
			Branches:     q.Branches,
			Projects:     projects,
			Incarnations: branchgen.New(),
		})
		assertUnavailable(t, svc)
	})

	t.Run("ListWorkerJobIDsInSessionFamily error returns FaultUnavailable", func(t *testing.T) {
		svc := workerworkspace.New(workerworkspace.Dependencies{
			FamilyStore:  failingFamilyStore{inner: realStore, failJobs: dbErr},
			Sessions:     repos.Sessions,
			Tasks:        tasks,
			Branches:     q.Branches,
			Projects:     projects,
			Incarnations: branchgen.New(),
		})
		assertUnavailable(t, svc)
	})

	t.Run("GetLatestWorkerWorkspacePreparation error returns FaultUnavailable without fallback", func(t *testing.T) {
		svc := workerworkspace.New(workerworkspace.Dependencies{
			FamilyStore:  failingFamilyStore{inner: realStore, failPrep: dbErr},
			Sessions:     repos.Sessions,
			Tasks:        tasks,
			Branches:     q.Branches,
			Projects:     projects,
			Incarnations: branchgen.New(),
		})
		assertUnavailable(t, svc)
	})
}

func TestFamilyReadScansOnlyFamilyJobsV2(t *testing.T) {
	database, repos, projects, q, tasks, p, primary, sess := newTestEnv(t)
	otherSess, err := repos.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create other session", err)

	// 3 workers in the target family.
	var targetJobID string
	for i := range 3 {
		branch := workertest.NewBranch(t, database)
		writeBranchMeta(t, branch, p, true)
		jobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
			AgentType: "implementer",
			Prompt:    "fam", Brief: "fam", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
			Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
		})
		testutil.FailErr(t, "enqueue family job", err)
		workertest.BindBranch(t, database, jobID, branch)
		if i == 0 {
			targetJobID = jobID
		}
	}

	// 497 jobs in another chat of the same project (500 total project jobs).
	for range 497 {
		_, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
			AgentType: "implementer",
			Prompt:    "other", Brief: "other", ProjectID: p.ID, ParentSessionID: otherSess.ID, WorkspacePath: primary,
			Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
		})
		testutil.FailErr(t, "enqueue background project job", err)
	}

	cq := &countingQueue{WorkerTasks: tasks}
	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: cq, Branches: q.Branches, Projects: projects, Incarnations: branchgen.New(),
	})
	owner := people.Person{ID: sess.OwnerPersonID}
	key := workeridentity.WorkspaceKey(p.ID, "", targetJobID)

	resolved, err := svc.Resolve(t.Context(), owner, p.ID, sess.ID, key, "", workerworkspace.IntentLive)
	testutil.FailErr(t, "resolve family worker", err)
	resolved.Release()

	if got := cq.listCalls.Load(); got != 0 {
		t.Fatalf("project-wide workers.List called %d times, want 0", got)
	}
	if got := cq.getCalls.Load(); got != 3 {
		t.Fatalf("workers.Get called %d times, want 3 (only family jobs)", got)
	}
	stats := svc.Stats()
	if stats.FamilyLookups != 1 || stats.FamilyJobsRead != 3 {
		t.Fatalf("V2 stats = %+v, want FamilyLookups=1 FamilyJobsRead=3", stats)
	}
}

type testBackgroundRunner struct {
	ctx context.Context
	wg  sync.WaitGroup
}

func (r *testBackgroundRunner) Go(_ context.Context, fn func(ctx context.Context)) {
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		fn(r.ctx)
	}()
}

func TestRestoreCloseCancelsFlightAndLeavesNoLease(t *testing.T) {
	database, repos, projects, q, tasks, p, primary, sess := newTestEnv(t)
	testutil.FailErr(t, "write primary file", os.WriteFile(filepath.Join(primary, "a.go"), []byte("package primary\n"), 0o600))

	reg := branchgen.New()
	branchesDir := enginepaths.WorkerBranchesRootUnder(db.DataDir(database))
	mgr := workspace.NewManager(branchesDir, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithIncarnations(reg)
	q.Branches.SetWorkerWorkspaceManager(mgr)
	roots := []projectroot.RootRef{{ID: p.Roots[0].ID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}}

	b, _, err := mgr.CreateWorkerBranch(t.Context(), roots, p.Roots[0].ID, "job-close")
	testutil.FailErr(t, "create branch", err)
	testutil.FailErr(t, "write edit", os.WriteFile(filepath.Join(b.Root, "a.go"), []byte("package close\n"), 0o600))
	publishedID, err := workspace.PublishBranchCheckpoint(t.Context(), db.DataDir(database), b.Root)
	testutil.FailErr(t, "publish checkpoint", err)
	if publishedID == "" {
		t.Fatal("expected PublishBranchCheckpoint to handle materialized branch")
	}

	jobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer",
		ID:        "job-close", Prompt: "c", Brief: "c", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkerFolders: wire.WorkerFolders{WorkspaceRoot: b.Root},
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	workertest.BindBranch(t, database, jobID, b.Root)
	key := workeridentity.WorkspaceKey(p.ID, "", jobID)
	owner := people.Person{ID: sess.OwnerPersonID}
	testbaseline.StageCopyEviction(t, mgr, b.Root)
	testutil.FailErr(t, "evict branch", mgr.EvictWorkerBranch(t.Context(), b.Root, nil))

	// 1. Closing the service while a gated Restore flight is blocked cancels
	// the flight, returns context.Canceled to all waiters, waits for exit,
	// and leaves no lease.
	bgCtx, bgCancel := context.WithCancel(t.Context())
	defer bgCancel()
	bg := &testBackgroundRunner{ctx: bgCtx}
	counter := &countingBranches{inner: q.Branches, gate: make(chan struct{}), entered: make(chan struct{})}
	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: counter,
		Projects: projects, Incarnations: reg, Background: bg,
	})
	joined := make(chan struct{}, 1)
	svc.SetRestoreJoinHookForTest(func() { joined <- struct{}{} })

	errs := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		res, rErr := svc.Resolve(t.Context(), owner, p.ID, sess.ID, key, "", workerworkspace.IntentRestore)
		if res != nil {
			res.Release()
		}
		errs[0] = rErr
	}()
	<-counter.entered
	go func() {
		defer wg.Done()
		res, rErr := svc.Resolve(t.Context(), owner, p.ID, sess.ID, key, "", workerworkspace.IntentRestore)
		if res != nil {
			res.Release()
		}
		errs[1] = rErr
	}()
	<-joined

	svc.Close()
	if !counter.exited.Load() {
		t.Fatal("Close returned before in-flight EnsureWorkerBranch exited")
	}
	wg.Wait()
	bg.wg.Wait()

	for i, rErr := range errs {
		if !errors.Is(rErr, context.Canceled) {
			t.Fatalf("waiter[%d] err = %v, want context.Canceled", i, rErr)
		}
	}
	// Restore after Close fails immediately without starting a new flight.
	if res, rErr := svc.Resolve(t.Context(), owner, p.ID, sess.ID, key, "", workerworkspace.IntentRestore); !errors.Is(rErr, context.Canceled) {
		if res != nil {
			res.Release()
		}
		t.Fatalf("post-Close Resolve = %v, want context.Canceled", rErr)
	}
	if got := counter.calls.Load(); got != 1 {
		t.Fatalf("EnsureWorkerBranch calls = %d, want 1", got)
	}
	testutil.FailErr(t, "exclusive use after Close proves zero leaked leases", workspace.WithExclusiveBranch(db.DataDir(database), b.Root, func() error { return nil }))
}

func TestDescriptorAndResolveForJobRequireOwnFolderKind(t *testing.T) {
	database, repos, projects, q, tasks, p, primary, sess := newTestEnv(t)
	mgr := workspace.NewManager(filepath.Join(db.DataDir(database), "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetWorkerWorkspaceManager(mgr)
	roots := []projectroot.RootRef{{ID: p.Roots[0].ID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}}
	b, _, err := mgr.CreateWorkerBranch(t.Context(), roots, p.Roots[0].ID, "job-write-round")
	testutil.FailErr(t, "create branch", err)

	// Round 1 wrote in its own folder; Round 2 of the same worker reads the project.
	writeJobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "implementer", ID: "job-write-round", Prompt: "w", Brief: "w", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary, WorkerFolders: wire.WorkerFolders{WorkspaceRoot: b.Root},
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue write", err)
	workertest.BindBranch(t, database, writeJobID, b.Root)

	readJobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		AgentType: "explorer", ID: "job-project-round", Prompt: "r", Brief: "r", ProjectID: p.ID, ParentSessionID: sess.ID,
		WorkspacePath: primary,
		Scope:         &wire.TaskScope{Mode: wire.TaskScopeModeRead, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue read", err)

	// Bind both jobs under the same worker record so they share a WorkspaceKey.
	records := workerrecords.New(database)
	coord := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	child := "child-shared-rec"
	now := timelayout.Format(time.Now().UTC())
	_, err = database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, 'implementer', ?, ?, ?, ?, NULL)`, child, p.ID, sess.ID, now, now, now, sess.ID)
	testutil.FailErr(t, "insert child", err)
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "w-shared"}, workerrecords.WorkerSpec{
		Name: "shared-rec", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, Charter: wire.WorkerTaskCharter{Goal: "g"}, ChildSessionID: child,
	})
	testutil.FailErr(t, "create worker", err)
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "r1"}, w.WorkerID, workerrecords.RoundSpec{JobID: writeJobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit r1", err)
	_, err = db.New(database).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(now), JobID: writeJobID})
	testutil.FailErr(t, "settle r1", err)
	_, err = records.StartRound(t.Context(), coord, workerrecords.Op{ID: "r2"}, w.WorkerID, workerrecords.RoundStart{JobID: readJobID, ExecutionTarget: "local", Instruction: "read"})
	testutil.FailErr(t, "start r2", err)

	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: q.Branches, Projects: projects,
	})
	person := people.Person{ID: sess.OwnerPersonID}

	var fault *workerworkspace.Fault
	if _, err := svc.DescriptorForJob(t.Context(), person, p.ID, sess.ID, readJobID); !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound {
		t.Fatalf("DescriptorForJob(project round) err = %v, want FaultNotFound", err)
	}
	fault = nil
	if res, _, err := svc.ResolveForJob(t.Context(), person, p.ID, sess.ID, readJobID); !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound {
		if res != nil {
			res.Release()
		}
		t.Fatalf("ResolveForJob(project round) err = %v, want FaultNotFound", err)
	}
}

func TestDescriptorLabelNamesTheWorkspaceForPeople(t *testing.T) {
	cases := []struct {
		desc workerworkspace.Descriptor
		want string
	}{
		{workerworkspace.Descriptor{WorkerName: " alpha ", AgentType: "reviewer"}, "alpha"},
		{workerworkspace.Descriptor{AgentType: " reviewer ", WorkspaceKey: "12345678-aaaa"}, "reviewer"},
		{workerworkspace.Descriptor{WorkspaceKey: "12345678-aaaa"}, "worker-12345678"},
		{workerworkspace.Descriptor{WorkspaceKey: "short"}, "worker"},
	}
	for _, tc := range cases {
		if got := tc.desc.Label(); got != tc.want {
			t.Fatalf("%+v.Label() = %q, want %q", tc.desc, got, tc.want)
		}
	}
}

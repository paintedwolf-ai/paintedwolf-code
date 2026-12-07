package workerworkspace_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type countingBranches struct {
	inner     worker.WorkerBranches
	calls     atomic.Int32
	gate      chan struct{}
	entered   chan struct{}
	enterOnce sync.Once
}

func (c *countingBranches) EnsureWorkerBranch(ctx context.Context, jobID string) (*wire.WorkerTask, *worker.BranchLease, worker.BranchEnsureReport, error) {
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

func newTestEnv(t *testing.T) (db.Handle, *store.Repositories, project.Registry, *worker.SQLQueue, *project.Project, string, *wire.Session) {
	t.Helper()
	database := testdbfixture.Open(t, "ww04.db")
	repos := store.NewRepositories(database)
	projects := project.NewSQLRegistry(database)
	primary := t.TempDir()
	p, err := projecttest.CreateWithRoot(t.Context(), projects, primary)
	testutil.FailErr(t, "create project", err)
	sess, err := repos.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session", err)
	q := worker.NewSQLServices(database, 1).Queue
	return database, repos, projects, q, p, primary, sess
}

func writeBranchMeta(t *testing.T, branchRoot string, p *project.Project, complete bool) {
	t.Helper()
	testutil.FailErr(t, "write job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot), workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: p.Roots[0].ID, Label: p.Roots[0].Label, Path: p.Roots[0].Path, IsPrimary: true}},
		SnapshotComplete: complete,
	}))
}

func TestDescriptorsMembershipAndExclusions(t *testing.T) {
	database, repos, projects, q, p, primary, sess := newTestEnv(t)
	otherSess, err := repos.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create other session", err)

	branchA := workertest.NewBranch(t, database)
	writeBranchMeta(t, branchA, p, true)
	jobA, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		Prompt: "a", Brief: "a", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue A", err)
	workertest.BindBranch(t, database, jobA, branchA)

	// Shared-scope job: must be excluded (D7).
	_, err = q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		Prompt: "shared", Brief: "shared", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue shared", err)

	// Reviewer job (even if write-scoped): must be excluded (D7).
	_, err = q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		Prompt: "rev", Brief: "rev", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		ReviewOf: jobA,
		Scope:    &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue reviewer", err)

	// Other chat's write worker in the same project: must be excluded (H1).
	branchOther := workertest.NewBranch(t, database)
	writeBranchMeta(t, branchOther, p, true)
	jobOther, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		Prompt: "other", Brief: "other", ProjectID: p.ID, ParentSessionID: otherSess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue other", err)
	workertest.BindBranch(t, database, jobOther, branchOther)

	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Workers: q, Branches: q.Branches, Projects: projects,
	})
	descs, err := svc.Descriptors(t.Context(), people.Person{ID: sess.OwnerPersonID}, p.ID, sess.ID)
	testutil.FailErr(t, "descriptors", err)
	if len(descs) != 1 || descs[0].BindingJobID != jobA || descs[0].State != workerworkspace.StateReady {
		t.Fatalf("descriptors = %+v, want only jobA ready", descs)
	}

	// Resolving otherSess's key under sess must return FaultNotFound.
	otherKey := workerworkspace.Key(p.ID, "", jobOther)
	_, err = svc.Resolve(t.Context(), people.Person{ID: sess.OwnerPersonID}, p.ID, sess.ID, otherKey, "", workerworkspace.IntentLive)
	var fault *workerworkspace.Fault
	if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound {
		t.Fatalf("cross-chat resolve = %v, want FaultNotFound", err)
	}
}

func TestLiveReadsDoNotRenewRetentionAfter50Reads(t *testing.T) {
	database, repos, projects, q, p, primary, sess := newTestEnv(t)
	branch := workertest.NewBranch(t, database)
	writeBranchMeta(t, branch, p, true)
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(branch, "a.txt"), []byte("hello"), 0o600))
	jobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		Prompt: "a", Brief: "a", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	workertest.BindBranch(t, database, jobID, branch)

	workspace.TouchBranchUse(branch)
	oldStamp := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	lastUsedPath := filepath.Join(enginepaths.MetaDirForBranchRoot(branch), "LAST_USED")
	testutil.FailErr(t, "backdate LAST_USED", os.Chtimes(lastUsedPath, oldStamp, oldStamp))
	before := workspace.BranchLastUsed(branch)

	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Workers: q, Branches: q.Branches, Projects: projects,
	})
	key := workerworkspace.Key(p.ID, "", jobID)
	for i := range 50 {
		resolved, err := svc.Resolve(t.Context(), people.Person{ID: sess.OwnerPersonID}, p.ID, sess.ID, key, "", workerworkspace.IntentLive)
		testutil.FailErr(t, "resolve live", err)
		if resolved.Incarnation == "" {
			t.Fatalf("read %d missing incarnation", i)
		}
		resolved.Release()
	}
	after := workspace.BranchLastUsed(branch)
	if !after.Equal(before) {
		t.Fatalf("retention last-use changed after 50 live reads: before=%v after=%v", before, after)
	}
}

func TestRestoreSingleFlightAndNoOpAndCancellation(t *testing.T) {
	database, repos, projects, q, p, primary, sess := newTestEnv(t)
	branch := workertest.NewBranch(t, database)
	writeBranchMeta(t, branch, p, true)
	jobID, err := q.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
		Prompt: "a", Brief: "a", ProjectID: p.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	workertest.BindBranch(t, database, jobID, branch)

	counter := &countingBranches{inner: q.Branches, gate: make(chan struct{}), entered: make(chan struct{})}
	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Workers: q, Branches: counter, Projects: projects,
	})
	key := workerworkspace.Key(p.ID, "", jobID)
	beforeTok := branchgen.Process().Token(branch)

	// Two concurrent Restores on a present tree share one EnsureWorkerBranch call and are a no-op.
	var wg sync.WaitGroup
	results := make([]*workerworkspace.Resolved, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = svc.Resolve(t.Context(), people.Person{ID: sess.OwnerPersonID}, p.ID, sess.ID, key, "", workerworkspace.IntentRestore)
		}(i)
	}
	<-counter.entered
	// Give the second goroutine a brief moment to join the in-flight restore.
	time.Sleep(25 * time.Millisecond)
	close(counter.gate)
	wg.Wait()

	for i := range 2 {
		testutil.FailErr(t, "restore", errs[i])
		if results[i].Restore == nil || results[i].Restore.Restored {
			t.Fatalf("present-tree restore[%d] = %+v, want restored=false", i, results[i].Restore)
		}
		if results[i].Incarnation != beforeTok {
			t.Fatalf("no-op restore changed incarnation: got %q want %q", results[i].Incarnation, beforeTok)
		}
		results[i].Release()
	}
	if got := counter.calls.Load(); got != 1 {
		t.Fatalf("concurrent restores called EnsureWorkerBranch %d times, want 1", got)
	}

	// Cancellation during acquisition releases the lease (eviction succeeds afterward).
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if res, err := svc.Resolve(canceledCtx, people.Person{ID: sess.OwnerPersonID}, p.ID, sess.ID, key, "", workerworkspace.IntentLive); err == nil {
		res.Release()
		t.Fatal("expected canceled context error")
	}
	testutil.FailErr(t, "evict after canceled acquisition", workspace.EvictJobTree(t.Context(), branch))
}

func TestEvictionRebuildAndLaneSwitchAdvanceIncarnation(t *testing.T) {
	database, repos, projects, q, p, primary, sess := newTestEnv(t)
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(primary, "a.go"), []byte("package a\n"), 0o600))

	branchesDir := filepath.Join(t.TempDir(), enginepaths.WorkerBranchesDirName)
	mgr := workspace.NewManager(branchesDir, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	roots := []projectroot.RootRef{{ID: p.Roots[0].ID, Label: p.Roots[0].Label, Path: primary, IsPrimary: true}}

	// 1. Create advances incarnation.
	b, _, err := mgr.CreateWorkerBranch(t.Context(), roots, p.Roots[0].ID, "job-inc")
	testutil.FailErr(t, "create branch", err)
	tokCreate := branchgen.Process().Token(b.Root)

	// 2. Evict advances incarnation.
	testutil.FailErr(t, "evict", mgr.EvictWorkerBranch(t.Context(), b.Root))
	tokEvict := branchgen.Process().Token(b.Root)
	if tokEvict == tokCreate {
		t.Fatalf("evict did not advance incarnation: %q", tokEvict)
	}

	// 3. Failed rebuild does NOT advance incarnation.
	_, err = mgr.RebuildWorkerWorkspace(t.Context(), b.Root, func(context.Context, workspace.SandboxLayout, string) error {
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("expected rebuild error")
	}
	if tokAfterFail := branchgen.Process().Token(b.Root); tokAfterFail != tokEvict {
		t.Fatalf("failed rebuild advanced incarnation: %q != %q", tokAfterFail, tokEvict)
	}

	// 4. Successful rebuild at the same path advances incarnation.
	_, err = mgr.RebuildWorkerWorkspace(t.Context(), b.Root, func(_ context.Context, _ workspace.SandboxLayout, root string) error {
		return os.WriteFile(filepath.Join(root, "a.go"), []byte("rebuilt\n"), 0o600)
	})
	testutil.FailErr(t, "rebuild", err)
	tokRebuild := branchgen.Process().Token(b.Root)
	if tokRebuild == tokEvict {
		t.Fatalf("successful rebuild did not advance incarnation: %q", tokRebuild)
	}

	// 5. Lane switch through workerlane advances incarnation.
	records := workerrecords.New(database)
	actor := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	wRec, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "cw-1"}, workerrecords.WorkerSpec{
		Name: "w-lane", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, Brief: "lane test",
	})
	testutil.FailErr(t, "create worker record", err)
	lanes := workerlane.New(mgr, records)
	b1, err := lanes.Admit(t.Context(), workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "admit-1"}, WorkerID: wRec.WorkerID,
		Facts: workerlane.Facts{Write: true}, Roots: roots, ActiveRootID: p.Roots[0].ID,
	})
	testutil.FailErr(t, "admit gen 1", err)
	inc1 := branchgen.Process().TokenForLane(b1.Root, b1.Generation)

	b2, err := lanes.Admit(t.Context(), workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "admit-2"}, WorkerID: wRec.WorkerID,
		Facts: workerlane.Facts{Write: true, HasLane: true, LastChange: workerrecords.ChangeLanded, LastResultID: ""},
		Roots: roots, ActiveRootID: p.Roots[0].ID,
	})
	testutil.FailErr(t, "admit gen 2", err)
	inc2 := branchgen.Process().TokenForLane(b2.Root, b2.Generation)
	if inc2 == inc1 {
		t.Fatalf("lane switch did not advance incarnation: %q == %q", inc1, inc2)
	}

	_ = projects
	_ = q
	_ = workspacebaseline.MaterializeReport{}
}

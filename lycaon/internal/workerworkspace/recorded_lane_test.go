package workerworkspace_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/people"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type heldPreparation struct {
	*countingBranches
	entered chan struct{}
	release chan struct{}
}

func (b *heldPreparation) LeasePreparedBranch(ctx context.Context, id string, generation int64, restore bool) (*worker.BranchLease, bool, error) {
	if restore && b.entered != nil {
		select {
		case <-b.entered:
		default:
			close(b.entered)
			select {
			case <-b.release:
			case <-ctx.Done():
				return nil, false, ctx.Err()
			}
		}
	}
	return b.countingBranches.LeasePreparedBranch(ctx, id, generation, restore)
}

func TestMissingRecordedLaneCannotRestoreAnOlderJob(t *testing.T) {
	database, repos, projects, q, tasks, project, primary, sess := newTestEnv(t)
	records := workerrecords.New(database)
	actor := workerrecords.Actor{SessionID: sess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: sess.ID}
	w, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
	})
	testutil.FailErr(t, "create worker", err)
	id, err := q.EnqueueWithProjectID(t.Context(), project.ID, api.WorkerTask{
		AgentType: "implementer", Prompt: "edit", Brief: "edit", ProjectID: project.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue", err)
	_, err = records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "admit"}, w.WorkerID, workerrecords.RoundSpec{
		JobID: id, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round", err)
	previous := workertest.NewBranch(t, database)
	writeBranchMeta(t, previous, project, true)
	workertest.BindBranch(t, database, id, previous)
	branches := &heldPreparation{countingBranches: &countingBranches{Branches: q.Branches}}
	reg := branchgen.New()
	svc := workerworkspace.New(workerworkspace.Dependencies{
		Database: database, Sessions: repos.Sessions, Tasks: tasks, Branches: branches, Projects: projects, Incarnations: reg,
	})
	owner := people.Person{ID: sess.OwnerPersonID}
	defer svc.Close()
	record := func(op, root string, generation int64) int64 {
		t.Helper()
		receipt, err := records.RecordPreparation(t.Context(), actor, workerrecords.Op{ID: op}, w.WorkerID, workerrecords.Preparation{
			PreparationRef: root, BindingGeneration: generation,
		})
		testutil.FailErr(t, "record lane", err)
		return receipt.Generation
	}
	original := record("original", previous, 10)
	first, err := svc.DescriptorForJob(t.Context(), owner, project.ID, sess.ID, id)
	testutil.FailErr(t, "read first lane", err)
	if first.Preparation != original || first.BindingJobID != id || first.BranchRoot != previous {
		t.Fatalf("job binding = %+v", first)
	}
	root := filepath.Join(filepath.Dir(previous), "new-lane")
	prepared := record("prepare", root, 20)
	desc := listedWorkspace(t, svc, sess, first.WorkspaceKey)
	if desc.BindingJobID != "" || desc.State != workerworkspace.StateRecovering || desc.Incarnation != "" || desc.BranchRoot != root {
		t.Errorf("missing lane = %+v", desc)
	}
	res, err := svc.Resolve(t.Context(), owner, project.ID, sess.ID, desc.WorkspaceKey, "", workerworkspace.IntentRestore)
	defer res.Release()
	var fault *workerworkspace.Fault
	if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultUnavailable || branches.calls.Load() != 0 {
		t.Fatalf("restore reached %d jobs, returned %v", branches.calls.Load(), err)
	}
	testutil.FailErr(t, "restore lane", os.Mkdir(root, 0o700))
	writeBranchMeta(t, root, project, true)
	desc = listedWorkspace(t, svc, sess, first.WorkspaceKey)
	if desc.Preparation != prepared || desc.BindingJobID != "" || desc.State != workerworkspace.StateReady || desc.BranchRoot != root || desc.Incarnation == "" {
		t.Fatalf("restored lane = %+v", desc)
	}
	checkJobWorkspace(t, svc, sess, id, "")
	live, err := svc.Resolve(t.Context(), owner, project.ID, sess.ID, first.WorkspaceKey, desc.Incarnation, workerworkspace.IntentLive)
	testutil.FailErr(t, "open unbound folder", err)
	live.Release()
	if live.Lease.Root != root || live.BindingJobID != "" {
		t.Fatalf("live binding = %+v", live)
	}
	testutil.FailErr(t, "lose uncheckpointed tree", os.Remove(root))
	gone := listedWorkspace(t, svc, sess, first.WorkspaceKey)
	if gone.State != workerworkspace.StateGone {
		t.Fatalf("uncheckpointed lane = %+v", gone)
	}
	res, err = svc.Resolve(t.Context(), owner, project.ID, sess.ID, first.WorkspaceKey, "", workerworkspace.IntentRestore)
	res.Release()
	if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultGone || branches.calls.Load() != 0 {
		t.Fatalf("missing checkpoint reached %d jobs, returned %v", branches.calls.Load(), err)
	}

	mgr := workspace.NewManager(enginepaths.WorkerBranchesRootUnder(db.DataDir(database)), platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithIncarnations(reg)
	q.Branches.SetWorkerWorkspaceManager(mgr)
	primaryRoot := project.Roots[0]
	roots := []projectroot.RootRef{{ID: primaryRoot.ID, Label: primaryRoot.Label, Path: primary, IsPrimary: true}}
	b, _, err := mgr.CreateWorkerBranch(t.Context(), roots, primaryRoot.ID, "refreshed")
	testutil.FailErr(t, "prepare refresh", err)
	// The previous preparation's restore cannot stand in for a new one,
	// even though both share a workspace key and neither has a job.
	branches.entered, branches.release = make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc.SetRestoreJoinHookForTest(cancel)
	old := make(chan error, 1)
	go func() {
		r, err := svc.Resolve(t.Context(), owner, project.ID, sess.ID, first.WorkspaceKey, "", workerworkspace.IntentRestore)
		r.Release()
		old <- err
	}()
	select {
	case <-branches.entered:
	case err := <-old:
		t.Fatalf("previous preparation did not enter restore: %v", err)
	}
	refreshed := record("refresh", b.Root, 20)
	file := filepath.Join(b.Root, "edit.txt")
	testutil.FailErr(t, "edit", os.WriteFile(file, []byte("refresh"), 0o600))
	_, err = workspace.PublishBranchCheckpoint(t.Context(), db.DataDir(database), b.Root)
	testutil.FailErr(t, "publish checkpoint", err)
	testbaseline.StageCopyEviction(t, mgr, b.Root)
	testutil.FailErr(t, "evict", mgr.EvictWorkerBranch(t.Context(), b.Root, nil))
	cleared := listedWorkspace(t, svc, sess, first.WorkspaceKey)
	if cleared.Preparation != refreshed || cleared.State != workerworkspace.StateCleared || cleared.BindingJobID != "" || cleared.WorkspaceKey != first.WorkspaceKey {
		t.Fatalf("cleared lane = %+v", cleared)
	}
	res, err = svc.Resolve(ctx, owner, project.ID, sess.ID, first.WorkspaceKey, "", workerworkspace.IntentRestore)
	close(branches.release)
	if err := <-old; err == nil {
		t.Fatal("restored a superseded preparation")
	}
	testutil.FailErr(t, "restore latest preparation", err)
	defer res.Release()
	if res.Descriptor.Preparation != cleared.Preparation || res.Descriptor.Incarnation == "" {
		t.Fatalf("restore changed preparation or failed to open it: %+v -> %+v", cleared, res.Descriptor)
	}
	bytes, err := os.ReadFile(file)
	testutil.FailErr(t, "read restored edit", err)
	if string(bytes) != "refresh" || !res.Restore.Restored || res.Lease.Root != b.Root || res.BindingJobID != "" || branches.calls.Load() != 0 {
		t.Fatalf("restore = %+v, content %q, previous job calls %d", res, bytes, branches.calls.Load())
	}
	res.Release()
	nextJob := func(prev, label string) string {
		t.Helper()
		_, err := db.New(database).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
			JobID: prev, SettledAt: db.NullString("2026-01-02T00:00:00Z"),
		})
		testutil.FailErr(t, "settle previous job", err)
		next, err := q.EnqueueWithProjectID(t.Context(), project.ID, api.WorkerTask{
			AgentType: "implementer", Prompt: label, Brief: label, ProjectID: project.ID, ParentSessionID: sess.ID, WorkspacePath: primary,
			Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
		})
		testutil.FailErr(t, "enqueue next job", err)
		_, err = records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: label}, w.WorkerID, workerrecords.RoundSpec{
			JobID: next, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit next round", err)
		workertest.BindBranch(t, database, next, b.Root)
		return next
	}
	second := nextJob(id, "second")
	third := nextJob(second, "third")
	checkJobWorkspace(t, svc, sess, id, "")
	checkJobWorkspace(t, svc, sess, second, b.Root)
	checkJobWorkspace(t, svc, sess, third, b.Root)
}

func listedWorkspace(t *testing.T, svc *workerworkspace.Service, sess *api.Session, key string) workerworkspace.Descriptor {
	t.Helper()
	owner := people.Person{ID: sess.OwnerPersonID}
	list, err := svc.Descriptors(t.Context(), owner, sess.ProjectID, sess.ID)
	testutil.FailErr(t, "list worker folders", err)
	if len(list) != 1 || list[0].WorkspaceKey != key {
		t.Fatalf("worker folders = %+v", list)
	}
	return list[0]
}

func checkJobWorkspace(t *testing.T, svc *workerworkspace.Service, sess *api.Session, jobID, wantRoot string) {
	t.Helper()
	owner := people.Person{ID: sess.OwnerPersonID}
	desc, lookupErr := svc.DescriptorForJob(t.Context(), owner, sess.ProjectID, sess.ID, jobID)
	resolved, job, openErr := svc.ResolveForJob(t.Context(), owner, sess.ProjectID, sess.ID, jobID)
	defer resolved.Release()
	if wantRoot == "" {
		for _, err := range []error{lookupErr, openErr} {
			var fault *workerworkspace.Fault
			if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound {
				t.Errorf("superseded job %s found descriptor %+v or lease %+v, error %v", jobID, desc, resolved, err)
			}
		}
		return
	}
	testutil.FailErr(t, "look up current round", lookupErr)
	testutil.FailErr(t, "open current round", openErr)
	if desc.BranchRoot != wantRoot || resolved.Lease.Root != wantRoot || job.ID != jobID || resolved.Incarnation != desc.Incarnation {
		t.Fatalf("job %s: got %+v, %+v, %s", jobID, desc, resolved, job.ID)
	}
}

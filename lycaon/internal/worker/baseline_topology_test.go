package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCompletionRetainsBranchUntilBaselineTopologyCanBeLoaded(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	primary := t.TempDir()
	testdbseed.InsertSessionWithRoot(t, database, "parent", testdbseed.DefaultProjectID, primary)
	queue := NewSQLServices(database, 1).Queue
	data := testbaseline.DataDir(t, database)
	queue.Branches.SetBaselineStore(workspacebaseline.New(database, sourceblob.New(filepath.Join(data, "source-content")), filepath.Join(data, "worker-baselines")))
	queue.SetEventOutbox(eventoutbox.New(database, nil))
	id, err := queue.Enqueue(ctx, api.WorkerTask{ID: "topology", ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer", Prompt: "work", Brief: "work", WorkspacePath: primary, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
	testutil.FailErr(t, "enqueue", err)
	task, err := queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "poller"})
	testutil.FailErr(t, "claim", err)
	if task == nil {
		t.Fatal("worker not claimed")
	}
	branch := filepath.Join(testbaseline.DataDir(t, database), "worker-branches", id)
	testutil.FailErr(t, "create branch", os.MkdirAll(branch, 0o700))
	baseline := testbaseline.Durable(t, "root", database, id, branch)
	testutil.FailErr(t, "write change", os.WriteFile(filepath.Join(branch, "changed.txt"), []byte("retained"), 0o600))
	bound, err := queue.store.SetWorkerWorkspace(ctx, id, branch, baseline)
	testutil.FailErr(t, "bind branch", err)
	if !bound {
		t.Fatal("branch not bound")
	}
	task.WorkspaceRoot, task.WorkspaceBaselinePath = branch, baseline
	if committed, err := queue.Complete(ctx, task, api.WorkerResult{Summary: "done"}); err == nil || committed {
		t.Fatalf("missing topology completion = %v, %v", committed, err)
	}
	persisted, ok := queue.reads.Get(id)
	if !ok || persisted.Status != api.WorkerStatusRunning || persisted.WorkspaceOverlayPath != "" {
		t.Fatalf("failed completion changed job: %+v", persisted)
	}
	body, err := os.ReadFile(filepath.Join(branch, "changed.txt"))
	testutil.FailErr(t, "read retained branch", err)
	if string(body) != "retained" {
		t.Fatalf("retained body = %q", body)
	}
	testbaseline.RecordBranch(t, "root", primary, branch)
	committed, err := queue.Complete(ctx, task, api.WorkerResult{Summary: "done"})
	testutil.FailErr(t, "retry completion", err)
	if !committed {
		t.Fatal("retry did not commit")
	}
	persisted, ok = queue.reads.Get(id)
	if !ok || persisted.WorkspaceOverlayPath == "" {
		t.Fatalf("retry did not seal overlay: %+v", persisted)
	}
	reader, err := workspacebaseline.Open(ctx, persisted.WorkspaceOverlayPath, workspacebaseline.ContentStore(persisted.WorkspaceOverlayPath))
	testutil.FailErr(t, "open sealed overlay", err)
	defer func() { _ = reader.Close() }()
	if _, exists, err := reader.LookupIdentity(ctx, nil, "root", "changed.txt"); err != nil || !exists {
		t.Fatalf("sealed identity = %v, %v", exists, err)
	}
}

func TestSealedRoundCanLandAfterAnUnchangedRoundOnTheSameBranch(t *testing.T) {
	ctx := t.Context()
	f := newLayeredWorkerFixture(t, nil)
	testdbseed.InsertSession(t, f.db, "coord", testdbseed.DefaultProjectID)
	records := workerrecords.New(f.db)
	actor := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "editor", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
	})
	testutil.FailErr(t, "create worker", err)
	lanes := &WorkerLanes{Records: records, Lanes: workerlane.New(f.manager, records), State: workerlane.NewM14State(f.queue.reads)}
	f.queue.Branches.SetWorkerLanes(lanes)
	branch := filepath.Join(f.branches, testdbseed.DefaultProjectID, w.WorkerID)
	testutil.FailErr(t, "create branch", os.MkdirAll(branch, 0o700))
	testutil.FailErr(t, "record baseline branch", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
		FormatVersion:    workspace.JobMetaFormatV1,
		Roots:            []workspace.JobMetaRoot{{ID: "root-id", Path: f.source, Label: "source", IsPrimary: true}},
		SnapshotComplete: true,
	}))
	for _, name := range []string{"main.go", "gone.go"} {
		data, err := os.ReadFile(filepath.Join(f.source, name))
		testutil.FailErr(t, "read source", err)
		testutil.FailErr(t, "copy source", os.WriteFile(filepath.Join(branch, name), data, 0o644))
	}
	const edit = "package first\n"
	for _, id := range []string{"first", "second"} {
		_, err := f.queue.Enqueue(ctx, api.WorkerTask{
			ID: id, ParentSessionID: "coord", ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.source,
			WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			AgentType: "implementer", Prompt: "work", Brief: "work",
		})
		testutil.FailErr(t, "enqueue", err)
		_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-" + id}, w.WorkerID, workerrecords.RoundSpec{JobID: id, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit round", err)
		task, err := f.queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		if err != nil || task == nil || task.ID != id {
			t.Fatalf("claim %s = %+v, %v", id, task, err)
		}
		binding := &workspace.Binding{ID: w.WorkerID, Root: branch}
		b := f.queue.Branches
		other := *task
		for _, claim := range []*api.WorkerTask{task, &other} {
			testutil.FailErr(t, "bind baseline", b.bindWorkerBranch(ctx, claim, binding, workspace.SandboxLayout{}, b.baselines, f.manager, false, nil))
			stored, found, err := f.queue.reads.ReadTask(ctx, id)
			testutil.FailErr(t, "read binding", err)
			want := api.WorkerFolders{WorkspaceStateRoot: testbaseline.DataDir(t, f.db), WorkspaceRoot: branch}
			if !found || claim.WorkerFolders != want || stored.WorkerFolders != want || claim.WorkspaceBaselinePath != stored.WorkspaceBaselinePath {
				t.Fatalf("claim %s returned %+v, stored %+v, want %+v", id, claim.WorkerFolders, stored, want)
			}
		}
		if id == "first" {
			testutil.FailErr(t, "write first edit", os.WriteFile(filepath.Join(branch, "main.go"), []byte(edit), 0o644))
		}
		if won, err := f.queue.Complete(ctx, task, api.WorkerResult{Status: "complete"}); !won || err != nil {
			t.Fatalf("complete %s: won=%v err=%v", id, won, err)
		}
		assertFileHolds(t, filepath.Join(branch, "main.go"), edit)
		got, ok, err := f.queue.reads.ReadTask(ctx, id)
		if err != nil || !ok || (got.MergeStatus == api.WorkerMergeStatusPending) != (id == "first") {
			t.Fatalf("round %s = %+v, err=%v", id, got, err)
		}
	}
	svc := newMergeServiceForFixture(t, f)
	svc.Lanes = lanes
	result, err := svc.PromoteOverlay(ctx, "coord", "first", api.PromoteOverlayInput{})
	testutil.FailErr(t, "land earlier result", err)
	if result.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("earlier result = %+v", result)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), edit)
}

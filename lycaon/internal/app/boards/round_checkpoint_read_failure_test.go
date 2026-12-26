package boards

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// When reading a worker round's checkpoint fails, landing refuses and names the
// failed read instead of falling back to the lane's latest checkpoint from
// another round.
func TestRoundCheckpointReadFailureRefusesLanding(t *testing.T) {
	ctx := t.Context()
	primary, lane := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write primary", os.WriteFile(filepath.Join(primary, "total.go"), []byte("v0\n"), 0o644))

	database := testdbfixture.Open(t, "boards.db")
	testdbseed.InsertSessionWithRoot(t, database, "coord-1", testdbseed.DefaultProjectID, primary)

	records := workerrecords.New(database)
	actor := workerrecords.Actor{SessionID: "coord-1", Role: workerrecords.RoleCoordinator, PrincipalID: "coord-1"}
	receipt, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "op-worker"}, workerrecords.WorkerSpec{
		Name:      "impl-1",
		AgentType: "implementer",
		ScopeMode: string(api.TaskScopeModeWrite),
		Charter:   api.WorkerTaskCharter{Goal: "update total.go", DoneWhen: []string{"total.go updated"}},
	})
	testutil.FailErr(t, "create worker", err)

	queue := worker.NewSQLServices(database, 2).Queue
	enqueue := func(prompt string) string {
		t.Helper()
		id, err := queue.Enqueue(ctx, api.WorkerTask{
			ParentSessionID: "coord-1",
			ProjectID:       testdbseed.DefaultProjectID,
			WorkspacePath:   primary,
			Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
			AgentType:       "implementer",
			Prompt:          prompt,
			Brief:           prompt,
		})
		testutil.FailErr(t, "enqueue "+prompt, err)
		return id
	}
	job1, job2 := enqueue("round 1"), enqueue("round 2")
	stamp := time.Now().UTC().Format(time.RFC3339)
	queries := db.New(database)
	for i, item := range []struct {
		jobID        string
		checkpointID string
	}{
		{job1, "chk-round-1"},
		{job2, "chk-round-2"},
	} {
		testutil.FailErr(t, "insert round", queries.InsertWorkerRound(ctx, db.InsertWorkerRoundParams{
			WorkerID:        receipt.WorkerID,
			Ordinal:         int64(i + 1),
			JobID:           item.jobID,
			ExecutionTarget: string(api.ExecutionTargetLocal),
			OperationID:     fmt.Sprintf("op-round-%d", i+1),
			CreatedAt:       stamp,
		}))
		_, err := queries.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt:    sql.NullString{String: stamp, Valid: true},
			CheckpointID: item.checkpointID,
			JobID:        item.jobID,
		})
		testutil.FailErr(t, "settle round", err)
	}

	store, err := checkpoint.NewStore(filepath.Join(enginepaths.WorkerRecoveryRootUnder(t.TempDir()), "checkpoints"))
	testutil.FailErr(t, "open checkpoint store", err)
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "lane-view", BackingDir: t.TempDir(),
		Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}},
	})
	testutil.FailErr(t, "new core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		WorkerID: receipt.WorkerID, TaskID: job1, ProjectID: testdbseed.DefaultProjectID,
		SourceGeneration: "gen-1", Core: core, Store: store,
	})
	testutil.FailErr(t, "new publisher", err)
	for i, id := range []string{"chk-round-1", "chk-round-2"} {
		_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: "total.go"}, []byte(fmt.Sprintf("v%d\n", i+1)), 0o644)
		testutil.FailErr(t, "write round", err)
		_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: id, Trigger: checkpoint.TriggerWorkerCompletion})
		testutil.FailErr(t, "publish "+id, err)
	}
	meta := workspace.JobMeta{
		Roots:                     []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}},
		SnapshotComplete:          true,
		LastPublishedCheckpointID: "chk-round-2",
		CheckpointStoreDir:        store.RootDir(),
	}
	testutil.FailErr(t, "write job meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(lane)), meta))

	runtime := &Runtime{WorkerRecords: records}
	runtime.bindRoundCheckpoints(ctx)
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })

	scope := api.TaskScope{Mode: api.TaskScopeModeWrite}
	round1Task := &api.WorkerTask{ID: job1, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: primary, WorkspaceRoot: lane, Scope: &scope}
	_, manifest, ok, err := session.OpenTaskCheckpointStore(round1Task, "")
	testutil.FailErr(t, "open round 1 before failure", err)
	if !ok || manifest.CheckpointID != "chk-round-1" {
		t.Fatalf("round 1 opened %q, want chk-round-1", manifest.CheckpointID)
	}

	_, err = database.ExecContext(ctx, "UPDATE worker_rounds SET checkpoint_id = '' WHERE job_id = ?", job1)
	testutil.FailErr(t, "clear round checkpoint", err)
	if _, manifest, _, err := session.OpenTaskCheckpointStore(round1Task, ""); err == nil {
		t.Errorf("settled round without a checkpoint opened %q", manifest.CheckpointID)
	}

	// Make reading worker_rounds fail; round 1 must refuse rather than fall back to chk-round-2.
	testutil.FailErr(t, "close db to fail round reads", database.Close())
	if _, manifest, _, err := session.OpenTaskCheckpointStore(round1Task, ""); err == nil || !strings.Contains(err.Error(), job1) {
		t.Fatalf("failed round read opened %q with err=%v, want error naming %s", manifest.CheckpointID, err, job1)
	}
	roots := []projectroot.RootRef{{ID: "primary", Label: "primary", Path: primary, IsPrimary: true}}
	if _, manifest, _, _, err := session.NewTaskCheckpointPromoter(round1Task, roots, ""); err == nil || !strings.Contains(err.Error(), job1) {
		t.Fatalf("failed round read promoted %q with err=%v, want error naming %s", manifest.CheckpointID, err, job1)
	}
	if err := session.RevalidateTaskCheckpointPreview(ctx, round1Task, roots, &checkpoint.PromotionPreview{CheckpointID: "chk-round-1"}); err == nil || !strings.Contains(err.Error(), job1) {
		t.Fatalf("failed round read revalidated with err=%v, want error naming %s", err, job1)
	}
}

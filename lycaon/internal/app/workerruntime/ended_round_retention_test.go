package workerruntime

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// loseRecords makes every read of the worker records fail and returns the way back.
func (w *laneWorker) loseRecords() (restore func()) {
	w.t.Helper()
	closed := testdbfixture.Open(w.t, "records.db")
	testutil.FailErr(w.t, "close the records", closed.Close())
	use := func(records *workerrecords.Store) {
		w.engine.Queue.Branches.SetWorkerLanes(&worker.WorkerLanes{
			Lanes: workerlane.New(w.engine.Workspace, records), Records: records, State: workerlane.NewM14State(w.engine.Queue),
		})
	}
	use(workerrecords.New(closed))
	return func() { use(w.records) }
}

// Records that cannot be read do not say that a workspace belongs to no worker, so a round that ends
// then leaves it in place.
func TestAnUnreadableRecordDoesNotDeleteAWorkersWorkspace(t *testing.T) {
	w := newLaneWorker(t)
	first := w.startRound("job-1", "")
	mutate(t, w.liveView(first.WorkspaceRoot), "first\n")
	w.stop("job-1")
	w.startRound("job-2", "go on")

	restore := w.loseRecords()
	if err := w.engine.Queue.Cancel(t.Context(), "job-2", nil); err == nil {
		t.Fatal("the stop was recorded without knowing whose workspace it releases")
	}
	restore()

	w.stop("job-2")
	if got := w.content(w.startRound("job-3", "go on")); got != "first\n" {
		t.Fatalf("third round starts with %q", got)
	}
}

func TestAReviewerWhoseRecordCannotBeReadDoesNotRunInCurrentSource(t *testing.T) {
	w := newLaneWorker(t)
	id, err := w.engine.Queue.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", WorkspacePath: w.project, WorkspaceRootID: fixtureRootID,
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, AgentType: "reviewer", Prompt: "Review", Brief: "Review",
	})
	testutil.FailErr(t, "enqueue", err)
	restore := w.loseRecords()
	if task, err := w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), id); err == nil {
		t.Fatalf("the round was given %q", task.WorkspaceRoot)
	}
	restore()
	_, err = w.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), id)
	testutil.FailErr(t, "claim with readable records", err)
}

// A failed worker whose changes no checkpoint can hold keeps them in the recovery folder, and its
// result says so.
func TestAFailedWorkersUnpublishedChangesGoToTheRecoveryFolder(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	testdbseed.InsertSession(t, f.database, "coord", testdbseed.DefaultProjectID)
	_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET parent_session_id = 'coord' WHERE id = ?`, task.ID)
	testutil.FailErr(t, "bind coordinator", err)
	testutil.FailErr(t, "read claim", f.database.QueryRowContext(t.Context(), `SELECT claim_token FROM worker_jobs WHERE id = ?`, task.ID).Scan(&task.ClaimToken))
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
	blockPublication(t, task.WorkspaceRoot)

	won, err := f.engine.Queue.Fail(t.Context(), task, errors.New("provider failed"))
	if err != nil || !won {
		t.Fatalf("fail: won=%t err=%v", won, err)
	}
	if got := retainedFile(t, onlyRecord(t, f.engine, task.ID), "app.txt"); got != "unpromoted edit\n" {
		t.Fatalf("retained %q", got)
	}
	got, _ := f.engine.Queue.Get(task.ID)
	if got.Result == nil || got.Result.ChangeReport == nil || !got.Result.ChangeReport.ChangesInRecoveryFolder ||
		!slices.Contains(got.Result.ChangeReport.ChangedPaths, "app.txt") {
		t.Fatalf("result of the failed worker = %+v", got.Result)
	}
}

func (f *engineFixture) failableQueue() *testdbfixture.FailOnce {
	database := &testdbfixture.FailOnce{Handle: f.database}
	f.engine.Queue = worker.NewSQLServices(database, 0).Queue
	f.engine.Queue.Branches.SetBaselineStore(sourceledger.New(f.database, filepath.Join(f.dataRoot, "source-content"), sourceledger.Timing{}).Baselines)
	return database
}

// keptChange reads a file the worker changed from its workspace or from the recovery folder.
func (f *engineFixture) keptChange(task *api.WorkerTask, rel string) string {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(task.WorkspaceRoot, rel))
	if errors.Is(err, os.ErrNotExist) {
		records, listErr := f.engine.Recovery.ListInterruptedRecords(task.ID)
		testutil.FailErr(f.t, "list the recovery folder", listErr)
		if len(records) == 0 {
			f.t.Fatal("the worker's changes are gone: its workspace was deleted and the recovery folder has nothing")
		}
		return retainedFile(f.t, onlyRecord(f.t, f.engine, task.ID), rel)
	}
	testutil.FailErr(f.t, "read the workspace", err)
	return string(raw)
}

// A finished round whose changes nothing captured is not recorded as one that has none.
func TestARoundDoesNotFinishWithoutTheChangesItCouldNotCapture(t *testing.T) {
	for name, closed := range map[string]bool{"its view is gone": false, "its record cannot be read": true} {
		t.Run(name, func(t *testing.T) {
			if closed && os.Geteuid() == 0 {
				t.Skip("root reads a closed file")
			}
			f := newEngineFixture(t)
			_, err := f.engine.Queue.Enqueue(t.Context(), api.WorkerTask{
				ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.project, WorkspaceRootID: fixtureRootID,
				Scope:     &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"."}},
				AgentType: "implementer", Prompt: "Change app.txt", Brief: "Change app.txt",
			})
			testutil.FailErr(t, "enqueue", err)
			task, err := f.engine.Queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim", err)

			// The workspace an engine finds when it has no view of it.
			task.WorkspaceRoot = filepath.Join(f.engine.BranchRoot, "project", task.ID)
			writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
			metaDir := enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)
			testutil.FailErr(t, "write the record", workspace.WriteJobMeta(metaDir, workspace.JobMeta{
				FormatVersion: workspace.JobMetaFormatV2, SnapshotComplete: true,
				Roots:              []workspace.JobMetaRoot{{ID: fixtureRootID, Label: fixtureRootID, Path: f.project, IsPrimary: true}},
				JobMetaPreparation: workspace.JobMetaPreparation{PreparationKind: adapter.PreparationMounted, VisibilityMode: adapter.VisibilityLive},
			}))
			record := filepath.Join(metaDir, "state.json")
			if closed {
				testutil.FailErr(t, "close the record", os.Chmod(record, 0))
				if _, err := os.ReadFile(record); !errors.Is(err, os.ErrPermission) {
					t.Fatalf("the closed record can be read: %v", err)
				}
			}

			won, err := f.engine.Queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete", Summary: "done"})
			testutil.FailErr(t, "open the record", os.Chmod(record, 0o600))
			if err == nil {
				got, _ := f.engine.Queue.Get(task.ID)
				t.Fatalf("the round finished: won=%v status=%s merge=%q", won, got.Status, got.MergeStatus)
			}
			if edit := f.keptChange(task, "app.txt"); edit != "unpromoted edit\n" {
				t.Fatalf("the workspace has %q", edit)
			}
		})
	}
}

// A failed round whose workspace is gone does not report that nothing changed when the record that
// names its checkpoint cannot be read.
func TestAFailedRoundReportsChangesWhenItsRecordCannotBeRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a closed file")
	}
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "unpromoted edit\n")
	published, err := workspace.PublishBranchCheckpoint(t.Context(), task.WorkspaceRoot)
	testutil.FailErr(t, "publish an attempt nothing recorded", err)
	testutil.FailErr(t, "lose the workspace", os.RemoveAll(task.WorkspaceRoot))
	record := filepath.Join(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), "state.json")
	testutil.FailErr(t, "close the record", os.Chmod(record, 0))
	if _, err := os.ReadFile(record); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("the closed record can be read: %v", err)
	}

	won, err := f.engine.Queue.Fail(t.Context(), task, errors.New("provider failed"))
	testutil.FailErr(t, "fail the round", err)
	got, _ := f.engine.Queue.Get(task.ID)
	if !won || got.Status != api.WorkerStatusFailed || got.Result == nil || got.Result.ChangeReport == nil || !got.Result.ChangeReport.WorkspaceDirty {
		t.Fatalf("the round that published %s ended as won=%v %s with %+v", published, won, got.Status, got.Result)
	}
}

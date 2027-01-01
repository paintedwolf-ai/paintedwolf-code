//go:build darwin || linux

package worker

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// A worker's later round works on the folder its earlier round published. Whatever state that round
// is in, a backup carries what it wrote after that checkpoint, and the restored round can finish.
func TestBackupHoldsWhatARoundWroteAfterTheLastCheckpoint(t *testing.T) {
	for _, mode := range []string{"copy", "stand-in mount", "system mount"} {
		t.Run(mode, func(t *testing.T) {
			selector := platform.NewSelector(platform.Config{})
			switch mode {
			case "stand-in mount":
				selector = fixtureMountedSelector()
			case "system mount":
				selector = workspace.HostSelector()
				selector.BudgetFor = adaptertest.ZeroBudget
				adaptertest.RequireMount(t, selector)
			}
			checkOpenRoundBackup(t, mode, selector)
		})
	}
}

func checkOpenRoundBackup(t *testing.T, mode string, selector *adapter.Selector) {
	ctx := t.Context()
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o644))
	gittest.InitCommit(t, project, "initial")
	database := testdbfixture.Open(t, "store.db")
	state := testbaseline.DataDir(t, database)
	t.Setenv("LYCAON_CONFIG_DIR", state)
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", project)
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err = database.ExecContext(ctx, `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child", err)

	f := openRounds(t, database, state, selector)
	f.dir, f.coord = project, workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child"})
	testutil.FailErr(t, "create worker", err)
	write := func(task *api.WorkerTask, name string) {
		t.Helper()
		if mode == "stand-in mount" {
			writeThroughClaimedView(t, selector, task, name, name+"\n")
			return
		}
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(task.WorkspaceRoot, name), []byte(name+"\n"), 0o644))
	}

	first := f.claim(t, "job-first", func() {
		_, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-first", ExecutionTarget: "local"})
		testutil.FailErr(t, "admit first round", err)
	})
	t.Cleanup(func() { _ = f.manager.SettleBranchRuntime(context.WithoutCancel(ctx), first.WorkspaceRoot, nil) })
	write(first, "first.txt")
	f.finish(t, first)
	second := f.claim(t, "job-second", func() {
		_, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "start"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-second", ExecutionTarget: "local", Instruction: "go on"})
		testutil.FailErr(t, "start second round", err)
	})
	if second.WorkspaceRoot != first.WorkspaceRoot {
		t.Fatalf("the second round left the folder: %s, %s", first.WorkspaceRoot, second.WorkspaceRoot)
	}
	write(second, "newest.txt")
	var commit string
	if mode == "copy" {
		gittest.CommitAll(t, second.WorkspaceRoot, "newest")
		commit = strings.TrimSpace(gittest.Run(t, second.WorkspaceRoot, "rev-parse", "HEAD"))
	}

	archives := map[api.WorkerStatus]string{}
	for _, status := range []api.WorkerStatus{api.WorkerStatusFailed, api.WorkerStatusCanceled, api.WorkerStatusWaiting, api.WorkerStatusRunning} {
		_, err := database.ExecContext(ctx, `UPDATE worker_jobs SET status = ? WHERE id = ?`, string(status), second.ID)
		testutil.FailErr(t, "set status", err)
		archives[status], _ = f.backUp(t, state)
	}
	for status, archive := range archives {
		restored, _, task := restoreRound(t, archive, second.ID)
		requireRestoredRound(t, string(status), restored, task, mode == "copy")
	}

	f.finish(t, second)
	archive, manifest := f.backUp(t, state)
	if len(manifest.RetainedBranchTrees) != 0 {
		t.Fatalf("a finished round kept its tree: %v", manifest.RetainedBranchTrees)
	}
	finished, _, result := restoreRound(t, archive, second.ID)
	requirePublished(t, "finished", finished, result)
	if mode != "copy" {
		return
	}
	// Open views are shared by name within a process, so the original worker has to be done first.
	restoredState, database2, task := restoreRound(t, archives[api.WorkerStatusRunning], second.ID)
	if got := strings.TrimSpace(gittest.Run(t, task.WorkspaceRoot, "rev-parse", "HEAD")); got != commit {
		t.Fatalf("restored commit %q, want %q", got, commit)
	}
	again := openRounds(t, database2, restoredState, platform.NewSelector(platform.Config{}))
	_, lease, _, err := again.services.Queue.Branches.EnsureWorkerBranch(ctx, task.ID)
	testutil.FailErr(t, "open restored folder", err)
	lease.Release()
	task.ClaimToken = second.ClaimToken
	again.finish(t, task)
	requirePublished(t, "finished after the restore", restoredState, task)
}

func openRounds(t *testing.T, database *db.Store, state string, selector *adapter.Selector) laneRounds {
	t.Helper()
	services := NewSQLServices(database, 4)
	q := services.Queue
	q.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(state, "source-content"), sourceledger.Timing{}).Baselines)
	branches := enginepaths.WorkerBranchesRootUnder(state)
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	recovery := openEngineRecovery(t, state, privateGit)
	manager := workspace.NewManager(branches, selector, workspace.Filesystem{}).WithPrivateGit(privateGit).WithRecovery(recovery)
	_, err = manager.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "read earlier views", err)
	q.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(database)
	q.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, Checkpoints: recovery, State: workerlane.NewM14State(q.reads)})
	return laneRounds{database: database, services: services, manager: manager, selector: selector, records: records}
}

func (f laneRounds) finish(t *testing.T, task *api.WorkerTask) {
	t.Helper()
	won, err := f.services.Queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete %s: won=%v err=%v", task.ID, won, err)
	}
	// The worker's next round starts once the coordinator has this outcome.
	testutil.FailErr(t, "deliver outcome", f.services.Queue.MarkOutcomeDelivered(t.Context(), task.ID))
}

func (f laneRounds) backUp(t *testing.T, state string) (string, backup.Manifest) {
	t.Helper()
	archive := filepath.Join(t.TempDir(), "backup.zip")
	var manifest backup.Manifest
	done := make(chan error, 1)
	go func() {
		var err error
		manifest, err = backup.Create(t.Context(), backup.CreateOpts{
			ConfigDir: state, DBPath: filepath.Join(state, "store.db"), SQLDB: &reclaimedStore{Store: f.database, state: state}, AppVersion: "test", SchemaUserVersion: db.SchemaVersion,
		}, archive)
		done <- err
	}()
	testutil.FailErr(t, "back up", testutil.Receive(t, "the backup beside a reclamation", done))
	return archive, manifest
}

// reclaimedStore asks to reclaim stored bodies when the backup first reads the rounds it has to save.
type reclaimedStore struct {
	*db.Store
	state string
	once  sync.Once
}

func (s *reclaimedStore) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	s.once.Do(func() {
		device, reclaimed := bloblifecycle.ForDevice(s.state), make(chan struct{})
		go func() {
			device.Lock()
			defer device.Unlock()
			close(reclaimed)
		}()
		for device.TryRLock() {
			device.RUnlock()
			select {
			case <-reclaimed:
				return
			default:
				runtime.Gosched()
			}
		}
	})
	return s.Store.QueryContext(ctx, query, args...)
}

func restoreRound(t *testing.T, archive, jobID string) (string, *db.Store, *api.WorkerTask) {
	t.Helper()
	state := t.TempDir()
	_, err := backup.Stage(t.Context(), backup.StageOpts{ConfigDir: state, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage backup", err)
	testutil.FailErr(t, "restore backup", backup.ApplyPending(t.Context(), state))
	database := testdbfixture.OpenPath(t, filepath.Join(state, "store.db"))
	task, ok, err := NewSQLServices(database, 1).Queue.reads.ReadTask(t.Context(), jobID)
	if err != nil || !ok {
		t.Fatalf("read restored round: found=%v err=%v", ok, err)
	}
	return state, database, task
}

func requireRestoredRound(t *testing.T, label, state string, task *api.WorkerTask, tree bool) {
	t.Helper()
	if !tree {
		requirePublished(t, label, state, task)
		return
	}
	for _, name := range []string{"first.txt", "newest.txt"} {
		if got, err := os.ReadFile(filepath.Join(task.WorkspaceRoot, name)); err != nil || string(got) != name+"\n" {
			t.Errorf("%s round restored %s as %q, %v", label, name, got, err)
		}
	}
}

func requirePublished(t *testing.T, label, state string, task *api.WorkerTask) {
	t.Helper()
	meta, err := workspace.ReadBranchMeta(state, task.WorkspaceRoot)
	testutil.FailErr(t, "read restored record", err)
	_, manifest, err := meta.OpenPublication(state, meta.LastPublishedCheckpointID)
	testutil.FailErr(t, "open restored checkpoint", err)
	for _, name := range []string{"first.txt", "newest.txt"} {
		if !slices.ContainsFunc(manifest.Entries, func(e checkpoint.ManifestEntry) bool { return e.Path.Rel == name && !e.Deleted }) {
			t.Errorf("%s round: the restored checkpoint lacks %s", label, name)
		}
	}
}

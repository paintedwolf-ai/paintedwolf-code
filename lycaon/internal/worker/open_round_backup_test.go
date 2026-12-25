//go:build darwin || linux

package worker

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testvolume"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	firstRound  = "job-first"
	secondRound = "job-second"
	firstFile   = "first.go"
	newestFile  = "newest.go"
)

// laneInstallation is one engine's worker services over one state folder.
type laneInstallation struct {
	dataDir string
	db      db.Handle
	queue   *SQLQueue
	manager *workspace.Manager
	records *workerrecords.Store
}

func openLaneInstallation(t *testing.T, database db.Handle, dataDir, boot string, selector *adapter.Selector) laneInstallation {
	t.Helper()
	branches := enginepaths.WorkerBranchesRootUnder(dataDir)
	privateGit, err := workspace.OpenPrivateGit(branches)
	testutil.FailErr(t, "open private Git", err)
	store, err := checkpoint.NewStore(filepath.Join(enginepaths.WorkerRecoveryRootUnder(dataDir), "checkpoints"))
	testutil.FailErr(t, "open checkpoint store", err)
	coordinator, err := recovery.NewCoordinator(recovery.CoordinatorConfig{
		RootDir: enginepaths.WorkerRecoveryStateUnder(dataDir), CheckpointStore: store, GitStore: privateGit.Store(), GitManager: privateGit,
		CurrentBootID: boot, ProcessCtrl: recovery.RecordedProcessController{},
		MountReconciler: recovery.ConnectionReconciler{Recoveries: platform.ConnectionRecoveries()},
	})
	testutil.FailErr(t, "open recovery", err)
	manager := workspace.NewManager(branches, selector, workspace.Filesystem{CloneFile: testvolume.CopyAsClone}).WithPrivateGit(privateGit).WithRecovery(coordinator)
	queue := NewSQLServices(database, 4).Queue
	queue.Branches.SetBaselineStore(sourceledger.New(database, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	queue.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(database)
	queue.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(queue)})
	return laneInstallation{dataDir: dataDir, db: database, queue: queue, manager: manager, records: records}
}

// openSecondRound runs a worker's first round to its checkpoint and leaves its second one open,
// with a file only the branch holds.
func openSecondRound(t *testing.T, project string, selector *adapter.Selector) (laneInstallation, *api.WorkerTask) {
	t.Helper()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(project, "main.go"), []byte("package main\n"), 0o644))
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "root-id", project)
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child", err)
	inst := openLaneInstallation(t, database, testbaseline.DataDir(t, database), "first-boot", selector)
	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	worker, err := inst.records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child"})
	testutil.FailErr(t, "create worker", err)

	claim := func(id string, admit func() error) *api.WorkerTask {
		t.Helper()
		_, err := inst.queue.Enqueue(t.Context(), api.WorkerTask{ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
			WorkspacePath: project, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			AgentType: "implementer", Prompt: id, Brief: id})
		testutil.FailErr(t, "enqueue "+id, err)
		testutil.FailErr(t, "admit "+id, admit())
		next, err := inst.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim "+id, err)
		task, err := inst.queue.Branches.ClaimWorkerBranch(t.Context(), id)
		testutil.FailErr(t, "claim branch of "+id, err)
		task.ClaimToken = next.ClaimToken
		return task
	}
	first := claim(firstRound, func() error {
		_, err := inst.records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-first"}, worker.WorkerID, workerrecords.RoundSpec{JobID: firstRound, ExecutionTarget: "local"})
		return err
	})
	testutil.FailErr(t, "write in the first round", os.WriteFile(filepath.Join(first.WorkspaceRoot, firstFile), []byte("package first\n"), 0o644))
	inst.complete(t, first)
	second := claim(secondRound, func() error {
		_, err := inst.records.StartRound(t.Context(), coord, workerrecords.Op{ID: "start-second"}, worker.WorkerID, workerrecords.RoundStart{JobID: secondRound, ExecutionTarget: "local", Instruction: "go on"})
		return err
	})
	if second.WorkspaceRoot != first.WorkspaceRoot {
		t.Fatalf("the second round left the worker's branch: %s, %s", first.WorkspaceRoot, second.WorkspaceRoot)
	}
	testutil.FailErr(t, "write in the second round", os.WriteFile(filepath.Join(second.WorkspaceRoot, newestFile), []byte("package newest\n"), 0o644))
	return inst, second
}

func (i laneInstallation) complete(t *testing.T, task *api.WorkerTask) {
	t.Helper()
	won, err := i.queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete %s: won=%v err=%v", task.ID, won, err)
	}
}

func (i laneInstallation) backUp(t *testing.T) (string, backup.Manifest, error) {
	t.Helper()
	archive := filepath.Join(t.TempDir(), "backup.zip")
	manifest, err := backup.Create(t.Context(), backup.CreateOpts{
		ConfigDir: i.dataDir, DBPath: filepath.Join(i.dataDir, "store.db"), SQLDB: i.db, AppVersion: "test", SchemaUserVersion: db.SchemaVersion,
	}, archive)
	return archive, manifest, err
}

// restoreAndStart restores archive on another device and runs what a start does to worker views.
func restoreAndStart(t *testing.T, archive string, selector *adapter.Selector) (laneInstallation, *api.WorkerTask) {
	t.Helper()
	dataDir := t.TempDir()
	_, err := backup.Stage(t.Context(), backup.StageOpts{ConfigDir: dataDir, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage backup", err)
	testutil.FailErr(t, "apply backup", backup.ApplyPending(t.Context(), dataDir))
	restored := openLaneInstallation(t, testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db")), dataDir, "second-boot", selector)
	testutil.FailErr(t, "start", SettleWorkerViewsAtStartup(t.Context(), restored.queue, restored.queue.Branches, restored.manager))
	task, ok := restored.queue.Get(secondRound)
	if !ok {
		t.Fatal("the backup lost the second round")
	}
	return restored, task
}

func requireRoundFiles(t *testing.T, inst laneInstallation) {
	t.Helper()
	_, lease, _, err := inst.queue.Branches.EnsureWorkerBranch(t.Context(), secondRound)
	testutil.FailErr(t, "open restored branch", err)
	defer lease.Release()
	for _, name := range []string{firstFile, newestFile} {
		if _, err := os.Stat(filepath.Join(lease.Root, name)); err != nil {
			t.Fatalf("restored branch lost %s: %v", name, err)
		}
	}
}

func requirePublishedRound(t *testing.T, inst laneInstallation) {
	t.Helper()
	task, ok := inst.queue.Get(secondRound)
	if !ok {
		t.Fatal("second round is missing")
	}
	_, manifest, published, err := session.OpenTaskCheckpointStore(task, "")
	testutil.FailErr(t, "open the round's checkpoint", err)
	for _, name := range []string{firstFile, newestFile} {
		if !published || !slices.ContainsFunc(manifest.Entries, func(entry checkpoint.ManifestEntry) bool { return entry.Path.Rel == name }) {
			t.Fatalf("the round's result lacks %s: published=%v entries=%+v", name, published, manifest.Entries)
		}
	}
}

// branchPlace is where a worker's branch lies.
type branchPlace struct {
	name    string
	project string
	volume  *testvolume.Volume
}

func branchPlaces(t *testing.T, volume *testvolume.Volume) []branchPlace {
	t.Helper()
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	return []branchPlace{
		{name: "in the state folder", project: project},
		{name: "on another volume", project: volume.Dir(t, "project"), volume: volume},
	}
}

func (p branchPlace) requireBranch(t *testing.T, inst laneInstallation, task *api.WorkerTask) string {
	t.Helper()
	if placed := !strings.HasPrefix(task.WorkspaceRoot, inst.dataDir+string(filepath.Separator)); placed != (p.volume != nil) {
		t.Fatalf("%s: branch is at %s", p.name, task.WorkspaceRoot)
	}
	address, ok, err := workerplacement.LogicalFromPhysical(inst.dataDir, task.WorkspaceRoot)
	if err != nil || !ok {
		t.Fatalf("branch has no stored address: ok=%v err=%v", ok, err)
	}
	return address
}

// A backup never leaves out a round's newest files without a word: it holds the tree until the
// round's own checkpoint is published, and names the volume when it cannot read the tree.
func TestBackupHoldsTheNewestWorkOfEveryRound(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	for _, place := range branchPlaces(t, volume) {
		t.Run(place.name, func(t *testing.T) {
			inst, task := openSecondRound(t, place.project, platform.NewSelector(platform.Config{}))
			address := place.requireBranch(t, inst, task)
			for _, status := range api.AllWorkerStatusValues() {
				if status == api.WorkerStatusComplete {
					continue
				}
				_, err := inst.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status=? WHERE id=?`, status, secondRound)
				testutil.FailErr(t, "set status", err)
				_, manifest, err := inst.backUp(t)
				testutil.FailErr(t, "back up a round that is "+string(status), err)
				if !slices.ContainsFunc(manifest.Files, func(file backup.FileEntry) bool { return file.RelPath == address+"/"+newestFile }) {
					t.Fatalf("a round that is %s lost its newest file", status)
				}
				if place.volume == nil {
					continue
				}
				want, err := filepath.EvalSymlinks(place.volume.Root)
				testutil.FailErr(t, "resolve volume", err)
				place.volume.Eject(t)
				_, _, err = inst.backUp(t)
				var away *backup.VolumeUnavailableError
				if !errors.As(err, &away) || !errors.Is(err, backup.ErrCaptureIncomplete) || away.Volume != want {
					t.Fatalf("a round that is %s on an absent volume: %v", status, err)
				}
				place.volume.Remount(t)
			}
			_, err := inst.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status='running' WHERE id=?`, secondRound)
			testutil.FailErr(t, "resume the round", err)
			inst.complete(t, task)

			requireResult := func(state string) {
				t.Helper()
				archive, manifest, err := inst.backUp(t)
				testutil.FailErr(t, "back up a finished round "+state, err)
				if len(manifest.RetainedBranchTrees) != 0 {
					t.Fatalf("a finished round %s kept its tree: %v", state, manifest.RetainedBranchTrees)
				}
				restored, _ := restoreAndStart(t, archive, platform.NewSelector(platform.Config{}))
				requirePublishedRound(t, restored)
			}
			finished := func(state string) {
				t.Helper()
				requireResult(state)
				if place.volume != nil {
					place.volume.Eject(t)
					requireResult(state + " on an absent volume")
					place.volume.Remount(t)
				}
			}
			finished("with its tree")
			testutil.FailErr(t, "evict", inst.manager.EvictWorkerBranch(t.Context(), task.WorkspaceRoot))
			finished("without its tree")
		})
	}
}

func TestRestoredCopiedRoundCanBeFinished(t *testing.T) {
	volume, ran := testvolume.New(t, testvolume.Movable)
	if ran {
		return
	}
	for _, place := range branchPlaces(t, volume) {
		t.Run(place.name, func(t *testing.T) {
			inst, open := openSecondRound(t, place.project, platform.NewSelector(platform.Config{}))
			place.requireBranch(t, inst, open)
			archive, _, err := inst.backUp(t)
			testutil.FailErr(t, "back up", err)
			restored, task := restoreAndStart(t, archive, platform.NewSelector(platform.Config{}))
			requireRoundFiles(t, restored)
			task.ClaimToken = open.ClaimToken
			restored.complete(t, task)
			requirePublishedRound(t, restored)
		})
	}
}

// A mounted view's tree is restored as plain files. The round's own changes cannot be told from its
// sources any more, so finishing it is refused and the files stay.
func TestRestoredMountedRoundKeepsItsNewestWork(t *testing.T) {
	mountedSelector := func() *adapter.Selector {
		selector := workspace.HostSelector()
		selector.BudgetFor = adaptertest.ZeroBudget
		return selector
	}
	skipWithoutMount(t, mountedSelector())
	database := testdbfixture.Open(t, "location.db")
	t.Setenv("LYCAON_CONFIG_DIR", testbaseline.DataDir(t, database))
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	inst, open := openSecondRound(t, project, mountedSelector())
	t.Cleanup(func() {
		_ = inst.manager.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: filepath.Base(open.WorkspaceRoot), Root: open.WorkspaceRoot})
	})
	if mounted, err := differentDevice(open.WorkspaceRoot); err != nil || !mounted {
		t.Fatalf("branch is not a mounted view: mounted=%v err=%v", mounted, err)
	}
	archive, _, err := inst.backUp(t)
	testutil.FailErr(t, "back up", err)
	restored, task := restoreAndStart(t, archive, mountedSelector())
	if _, id, ok := workspace.BranchCheckpoint(task.WorkspaceRoot); !ok || id == "" {
		t.Fatal("the first round's checkpoint did not come back")
	}
	requireRoundFiles(t, restored)
	task.ClaimToken = open.ClaimToken
	if won, err := restored.queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"}); err == nil {
		t.Fatalf("a round without a base was finished: won=%v", won)
	}
	requireRoundFiles(t, restored)
}

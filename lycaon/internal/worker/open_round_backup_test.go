//go:build darwin || linux

package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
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
	// selector is what the manager chooses adapters with.
	selector *adapter.Selector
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
	return laneInstallation{dataDir: dataDir, db: database, queue: queue, manager: manager, records: records, selector: selector}
}

// openSecondRound runs a worker's first round to its checkpoint and leaves its second one open,
// with a file only the branch holds.
func openSecondRound(t *testing.T, project string, selector *adapter.Selector) (laneInstallation, *api.WorkerTask) {
	t.Helper()
	return openRound(t, project, selector, secondRound)
}

// openRound leaves the worker's round jobID open. An open first round holds both files itself.
func openRound(t *testing.T, project string, selector *adapter.Selector, jobID string) (laneInstallation, *api.WorkerTask) {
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
	testutil.FailErr(t, "write in the first round", inst.write(first, firstFile, "package first\n"))
	if jobID == firstRound {
		testutil.FailErr(t, "write the newest file", inst.write(first, newestFile, "package newest\n"))
		return inst, first
	}
	inst.complete(t, first)
	second := claim(secondRound, func() error {
		_, err := inst.records.StartRound(t.Context(), coord, workerrecords.Op{ID: "start-second"}, worker.WorkerID, workerrecords.RoundStart{JobID: secondRound, ExecutionTarget: "local", Instruction: "go on"})
		return err
	})
	if second.WorkspaceRoot != first.WorkspaceRoot {
		t.Fatalf("the second round left the worker's branch: %s, %s", first.WorkspaceRoot, second.WorkspaceRoot)
	}
	testutil.FailErr(t, "write in the second round", inst.write(second, newestFile, "package newest\n"))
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

func requireRoundFiles(t *testing.T, inst laneInstallation, jobID string) {
	t.Helper()
	_, lease, _, err := inst.queue.Branches.EnsureWorkerBranch(t.Context(), jobID)
	testutil.FailErr(t, "open restored branch", err)
	defer lease.Release()
	for _, name := range []string{firstFile, newestFile} {
		_, err := os.Stat(filepath.Join(lease.Root, name))
		if view := inst.view(&api.WorkerTask{WorkspaceRoot: lease.Root}); view != nil && inst.standsIn(view) {
			_, err = view.Core.ReadFile(layeredfs.QualifiedPath{RootID: "root-id", Rel: name})
		}
		if err != nil {
			t.Fatalf("restored branch lost %s: %v", name, err)
		}
	}
}

// view is the live view this installation serves for a round, or nil.
func (i laneInstallation) view(task *api.WorkerTask) *adapter.PreparedView {
	state, _, ok := workspace.BranchWorkspaceState(task.WorkspaceRoot)
	if !ok || i.selector.Registry == nil {
		return nil
	}
	_, view, _ := i.selector.Registry.AdapterForView(state.Identity.ViewID)
	return view
}

// standsIn reports a mounted view without a kernel mount, whose files only its core can reach.
func (i laneInstallation) standsIn(view *adapter.PreparedView) bool {
	if view.Facts.PreparationKind != adapter.PreparationMounted {
		return false
	}
	mounted, err := adapter.MountBoundaryPresent(view.PrimaryWorkPath)
	return err == nil && !mounted
}

func (i laneInstallation) write(task *api.WorkerTask, name, content string) error {
	if view := i.view(task); view != nil && i.standsIn(view) {
		_, err := view.Core.WriteFile(layeredfs.QualifiedPath{RootID: "root-id", Rel: name}, []byte(content), 0o644)
		return err
	}
	return os.WriteFile(filepath.Join(task.WorkspaceRoot, name), []byte(content), 0o644)
}

// writeWhenAdmitted writes as a worker does: a kernel mount holds a write back while a checkpoint is
// taken, which the stand-in answers with an error instead.
func (i laneInstallation) writeWhenAdmitted(task *api.WorkerTask, name, content string) error {
	for {
		if err := i.write(task, name, content); !errors.Is(err, layeredfs.ErrBarrierActive) {
			return err
		}
		runtime.Gosched()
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
			requireRoundFiles(t, restored, secondRound)
			task.ClaimToken = open.ClaimToken
			restored.complete(t, task)
			requirePublishedRound(t, restored)
		})
	}
}

// roundMount is how a mounted round's files are reached: through the system's own mount, or through
// a stand-in that keeps real storage and has no kernel mount.
type roundMount struct {
	selector func() *adapter.Selector
	standIn  bool
}

var roundMounts = map[string]roundMount{
	"system mount": {selector: func() *adapter.Selector {
		selector := workspace.HostSelector()
		selector.BudgetFor = adaptertest.ZeroBudget
		return selector
	}},
	"stand-in mount": {standIn: true, selector: func() *adapter.Selector {
		mounted := adaptertest.NewMounted(adaptertest.MountedConfig{
			AdapterID: adapter.AdapterFUSELinux, TargetOS: runtime.GOOS,
			MountProbeFn: func(context.Context, string, string) (adapter.ReasonCode, string, error) {
				return adapter.ReasonNone, "", nil
			},
			MountViewFn: func(context.Context, string, []adapter.PreparedRoot) error { return nil },
		})
		selector := adapter.NewSelector(runtime.GOOS, mounted, mounted, adapter.NewEagerCopyAdapter())
		selector.BudgetFor, selector.Confinement = adaptertest.ZeroBudget, fixtureConfinement{}
		return selector
	}},
}

func copiedSelector() *adapter.Selector { return platform.NewSelector(platform.Config{}) }

// openMountedRound opens the worker's round jobID over a mount.
func openMountedRound(t *testing.T, mount roundMount, jobID string) (laneInstallation, *api.WorkerTask) {
	t.Helper()
	if !mount.standIn {
		skipWithoutMount(t, mount.selector())
	}
	database := testdbfixture.Open(t, "location.db")
	t.Setenv("LYCAON_CONFIG_DIR", testbaseline.DataDir(t, database))
	project, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve project", err)
	inst, open := openRound(t, project, mount.selector(), jobID)
	t.Cleanup(func() {
		_ = inst.manager.DestroyWorkerWorkspace(context.WithoutCancel(t.Context()), &workspace.Binding{ID: filepath.Base(open.WorkspaceRoot), Root: open.WorkspaceRoot})
	})
	if mounted, err := differentDevice(open.WorkspaceRoot); !mount.standIn && (err != nil || !mounted) {
		t.Fatalf("branch is not a mounted view: mounted=%v err=%v", mounted, err)
	}
	return inst, open
}

// recordsOf reads what an installation records about a branch and its worker's jobs.
func (i laneInstallation) recordsOf(t *testing.T, task *api.WorkerTask) string {
	t.Helper()
	var records strings.Builder
	for _, path := range []string{
		filepath.Join(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), "state.json"),
		filepath.Join(enginepaths.WorkerRecoveryStateUnder(i.dataDir), "journals", filepath.Base(task.WorkspaceRoot)+".json"),
	} {
		raw, err := os.ReadFile(path)
		testutil.FailErr(t, "read "+path, err)
		records.Write(raw)
	}
	for _, dir := range []string{"checkpoints", "retention"} {
		entries, err := os.ReadDir(filepath.Join(enginepaths.WorkerRecoveryRootUnder(i.dataDir), "checkpoints", dir))
		testutil.FailErr(t, "list "+dir, err)
		for _, entry := range entries {
			records.WriteString(entry.Name() + "\n")
		}
	}
	job, ok := i.queue.Get(task.ID)
	if !ok {
		t.Fatalf("%s is missing", task.ID)
	}
	fmt.Fprintf(&records, "%s %s", job.Status, job.MergeStatus)
	return records.String()
}

// A backup of an open mounted round holds its newest files with the base they changed, so the round
// goes on and finishes on another device, whether or not that one can mount. The running round does
// not learn of the copy: no record names it, and the round finishes with its own result.
func TestARestoredMountedRoundGoesOnAndFinishes(t *testing.T) {
	for name, mount := range roundMounts {
		t.Run(name, func(t *testing.T) {
			inst, open := openMountedRound(t, mount, secondRound)
			before := inst.recordsOf(t, open)
			archive, manifest, err := inst.backUp(t)
			testutil.FailErr(t, "back up", err)
			if len(manifest.RetainedBranchTrees) != 0 {
				t.Fatalf("the backup holds a mounted tree: %v", manifest.RetainedBranchTrees)
			}
			if after := inst.recordsOf(t, open); after != before {
				t.Fatalf("the backup changed what the worker's records say:\n%s\nbefore:\n%s", after, before)
			}
			for restoredOn, selector := range map[string]func() *adapter.Selector{"mounted": mount.selector, "copied": copiedSelector} {
				restored, task := restoreAndStart(t, archive, selector())
				if task.Status != api.WorkerStatusRunning {
					t.Fatalf("restored %s, the round is %s", restoredOn, task.Status)
				}
				requireRoundFiles(t, restored, secondRound)
				task.ClaimToken = open.ClaimToken
				restored.complete(t, task)
				requirePublishedRound(t, restored)
			}
			inst.complete(t, open)
			requirePublishedRound(t, inst)
		})
	}
}

// A worker keeps writing while its round is backed up. The backup holds one moment: of two files
// written in turn, the second is never ahead of the first and at most one step behind it.
func TestABackupHoldsOneMomentOfAWritingRound(t *testing.T) {
	for name, mount := range roundMounts {
		t.Run(name, func(t *testing.T) {
			inst, open := openMountedRound(t, mount, secondRound)
			started, stop, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			go func() {
				for step := 1; ; step++ {
					for _, file := range []string{"lead", "follow"} {
						if err := inst.writeWhenAdmitted(open, file, strconv.Itoa(step)); err != nil {
							done <- err
							return
						}
					}
					if step == 1 {
						close(started)
					}
					select {
					case <-stop:
						done <- nil
						return
					default:
					}
				}
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatalf("the worker cannot write: %v", err)
			}
			archive, _, err := inst.backUp(t)
			close(stop)
			testutil.FailErr(t, "write while the backup runs", <-done)
			testutil.FailErr(t, "back up", err)

			restored, _ := restoreAndStart(t, archive, copiedSelector())
			_, lease, _, err := restored.queue.Branches.EnsureWorkerBranch(t.Context(), secondRound)
			testutil.FailErr(t, "open the restored branch", err)
			defer lease.Release()
			var steps [2]int
			for index, file := range []string{"lead", "follow"} {
				raw, err := os.ReadFile(filepath.Join(lease.Root, file))
				testutil.FailErr(t, "read "+file, err)
				steps[index], err = strconv.Atoi(string(raw))
				testutil.FailErr(t, "parse "+file, err)
			}
			if ahead := steps[0] - steps[1]; ahead != 0 && ahead != 1 {
				t.Fatalf("the backup mixes moments: %v", steps)
			}
		})
	}
}

// A backup that cannot save a round's changes ends without an archive and names the worker. Once
// the changes can be read again, the next one holds them.
func TestABackupNamesTheWorkerWhoseChangesItCannotSave(t *testing.T) {
	inst, open := openMountedRound(t, roundMounts["stand-in mount"], secondRound)
	working := filepath.Join(inst.view(open).BackingDir, "working")
	aside := t.TempDir()
	move := func(from, to string) {
		t.Helper()
		files, err := os.ReadDir(from)
		testutil.FailErr(t, "list changes", err)
		for _, file := range files {
			testutil.FailErr(t, "move "+file.Name(), os.Rename(filepath.Join(from, file.Name()), filepath.Join(to, file.Name())))
		}
	}
	move(working, aside)
	archive, _, err := inst.backUp(t)
	var unsaved *backup.WorkerUnsavedError
	if !errors.As(err, &unsaved) || !errors.Is(err, backup.ErrCaptureIncomplete) || unsaved.Worker != "fixer" {
		t.Fatalf("a backup without the round's changes: %v", err)
	}
	if _, err := os.Stat(archive); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an incomplete backup was left behind: %v", err)
	}
	move(aside, working)
	archive, _, err = inst.backUp(t)
	testutil.FailErr(t, "back up again", err)
	restored, _ := restoreAndStart(t, archive, copiedSelector())
	requireRoundFiles(t, restored, secondRound)
}

// The copy before an upgrade is taken while no mount is served, so it holds the storage of each
// mount. A round that published nothing yet must not stop the upgrade either.
func TestTheCopyBeforeAnUpgradeHoldsAMountedRoundsNewestWork(t *testing.T) {
	for _, jobID := range []string{firstRound, secondRound} {
		t.Run(jobID, func(t *testing.T) {
			mount := roundMounts["stand-in mount"]
			inst, open := openMountedRound(t, mount, jobID)
			if !inst.view(open).Core.ParkBacking() {
				t.Fatal("the round's files are still in use")
			}
			path := filepath.Join(inst.dataDir, "store.db")
			plan, err := db.PlanUpgrade(t.Context(), inst.db)
			testutil.FailErr(t, "plan upgrade", err)
			testutil.FailErr(t, "check before the upgrade", backup.ValidateLiveReferences(t.Context(), inst.db, inst.dataDir))
			opts := backup.CreateOpts{ConfigDir: inst.dataDir, DBPath: path, SQLDB: inst.db, AppVersion: "1.0.0", SchemaUserVersion: db.SchemaVersion}
			testutil.FailErr(t, "copy before the upgrade", backup.CaptureUpgradeRecovery(t.Context(), opts, plan, "1.0.1"))

			storage := inst.view(open).BackingDir
			testutil.FailErr(t, "lose the storage", os.RemoveAll(storage))
			_, err = backup.StageLatestUpgradeRecovery(t.Context(), backup.StageOpts{ConfigDir: inst.dataDir, SchemaVersion: db.SchemaVersion})
			testutil.FailErr(t, "stage the copy", err)
			testutil.FailErr(t, "close the store", inst.db.Close())
			testutil.FailErr(t, "restore the copy", backup.ApplyPending(t.Context(), inst.dataDir))

			restored := openLaneInstallation(t, testdbfixture.OpenPath(t, path), inst.dataDir, "first-boot", mount.selector())
			testutil.FailErr(t, "start", SettleWorkerViewsAtStartup(t.Context(), restored.queue, restored.queue.Branches, restored.manager))
			requireRoundFiles(t, restored, jobID)
		})
	}
}

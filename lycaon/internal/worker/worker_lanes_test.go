package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/adaptertest"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type claimedLane struct {
	manager  *workspace.Manager
	queue    *SQLQueue
	records  *workerrecords.Store
	coord    workerrecords.Actor
	workerID string
	first    *api.WorkerTask
	enqueue  func(string)
	claim    func(string) *api.WorkerTask
}

func newClaimedLane(t *testing.T) claimedLane {
	t.Helper()
	lane := newAdmittedLane(t, nil)
	lane.first = lane.claim("job-1")
	testutil.FailErr(t, "leave notes", os.WriteFile(filepath.Join(lane.first.WorkspaceRoot, "notes.txt"), []byte("found the encoder\n"), 0o644))
	return lane
}

func newAdmittedLane(t *testing.T, created func() error) claimedLane {
	t.Helper()
	dir := t.TempDir()
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", dir)
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child", err)

	q := NewSQLServices(sqlDB, 4).Queue
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{}).Baselines)
	manager := workspace.NewManager(filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(sqlDB)
	var views workerlane.Workspaces = manager
	if created != nil {
		views = observedLaneCreation{Workspaces: manager, created: created}
	}
	q.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(views, records), Records: records, State: workerlane.NewM14State(q.reads)})

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child"})
	testutil.FailErr(t, "create worker", err)

	enqueue := func(id string) {
		t.Helper()
		_, err := q.Enqueue(t.Context(), api.WorkerTask{ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
			WorkspacePath: dir, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			AgentType: "implementer", Prompt: "fix main.go", Brief: "fix main.go",
		})
		testutil.FailErr(t, "enqueue "+id, err)
	}
	claim := func(id string) *api.WorkerTask {
		t.Helper()
		claimed, err := q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim "+id, err)
		if claimed == nil || claimed.ID != id {
			t.Fatalf("claimed %+v, want %s", claimed, id)
		}
		branch, err := q.Branches.ClaimWorkerBranch(t.Context(), id)
		testutil.FailErr(t, "branch "+id, err)
		branch.ClaimToken = claimed.ClaimToken
		return branch
	}

	session.SetRoundCheckpoints(records.RoundByJob)
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
	enqueue("job-1")
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-1"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round 1", err)
	return claimedLane{manager: manager, queue: q, records: records, coord: coord, workerID: w.WorkerID, enqueue: enqueue, claim: claim}
}

// A write worker's rounds run in one lane: what a round left there, landed
// or not, is still there when the worker is sent back, and a job that runs no
// worker round keeps its own branch.
func TestWorkerRoundsShareTheirLaneThroughTheClaimPath(t *testing.T) {
	lane := newClaimedLane(t)
	first := lane.first
	records, sqlDB, manager := lane.records, lane.queue.store.db, lane.manager
	won, err := lane.queue.Fail(t.Context(), first, os.ErrDeadlineExceeded)
	if err != nil || !won {
		t.Fatalf("fail round 1: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "deliver round 1", lane.queue.MarkOutcomeDelivered(t.Context(), first.ID))
	if _, err := os.Stat(filepath.Join(first.WorkspaceRoot, "notes.txt")); err != nil {
		t.Fatalf("a failed round destroyed its worker's lane: %v", err)
	}

	lane.enqueue("job-2")
	_, err = lane.records.AdmitRound(t.Context(), lane.coord, workerrecords.Op{ID: "start-2"}, lane.workerID, workerrecords.RoundSpec{JobID: "job-2", ExecutionTarget: "local", Instruction: "finish the fix"})
	testutil.FailErr(t, "start round 2", err)
	unbound, found, err := records.RoundByJob(t.Context(), "job-2")
	if err != nil || !found {
		t.Fatalf("read unbound round: %v, %v", found, err)
	}
	second := lane.claim("job-2")
	if second.WorkspaceRoot != first.WorkspaceRoot {
		t.Fatalf("round 2 moved the lane: %s -> %s", first.WorkspaceRoot, second.WorkspaceRoot)
	}
	if _, err := os.Stat(filepath.Join(second.WorkspaceRoot, "notes.txt")); err != nil {
		t.Fatalf("round 2 lost what round 1 left: %v", err)
	}

	check := func(task *api.WorkerTask, want ...string) {
		t.Helper()
		paths, err := session.InspectOverlayChanges(t.Context(), task, nil, "")
		report := BuildChangeReport(t.Context(), *task, ChangeReportDeps{})
		slices.Sort(paths)
		slices.Sort(report.ChangedPaths)
		if err != nil || !slices.Equal(paths, want) || !slices.Equal(report.ChangedPaths, want) {
			t.Errorf("%s: changes %v (%v), report %v, want %v", task.ID, paths, err, report.ChangedPaths, want)
		}
	}
	check(first, "notes.txt")
	check(second)
	session.SetRoundCheckpoints(func(context.Context, string) (workerrecords.Round, bool, error) {
		return unbound, true, nil
	})
	if _, err := session.InspectOverlayChanges(t.Context(), second, nil, ""); err == nil {
		t.Fatal("unknown round start reported an unchanged folder")
	}
	session.SetRoundCheckpoints(records.RoundByJob)
	if _, err := sqlDB.ExecContext(t.Context(), "UPDATE worker_rounds SET start_checkpoint_id = NULL WHERE job_id = ?", second.ID); err == nil {
		t.Fatal("lost the start of a running round")
	}
	testutil.FailErr(t, "edit in second round", os.WriteFile(filepath.Join(second.WorkspaceRoot, "main.go"), []byte("package edited\n"), 0o644))
	check(second, "main.go")
	_, err = workspace.PublishBranchCheckpoint(t.Context(), second.WorkspaceStateRoot, second.WorkspaceRoot)
	testutil.FailErr(t, "publish before settlement", err)
	recovery, err := manager.CheckpointCoordinator()
	testutil.FailErr(t, "read coordinator", err)
	_, err = recovery.CollectGarbage(t.Context())
	testutil.FailErr(t, "collect while running", err)
	session.SetRoundCheckpoints(workerrecords.New(sqlDB).RoundByJob)
	check(second, "main.go")
	testutil.FailErr(t, "edit after publication", os.WriteFile(filepath.Join(second.WorkspaceRoot, "extra.txt"), []byte("extra\n"), 0o644))
	check(second, "extra.txt", "main.go")
	won, err = lane.queue.Complete(t.Context(), second, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("settle round 2: won=%v err=%v", won, err)
	}
	if _, err := sqlDB.ExecContext(t.Context(), "UPDATE worker_rounds SET start_checkpoint_id = '' WHERE job_id = ?", second.ID); err == nil {
		t.Fatal("replaced the start of a settled round")
	}
	check(second, "extra.txt", "main.go", "notes.txt")
	check(first, "notes.txt")

	lane.enqueue("job-solo")
	solo := lane.claim("job-solo")
	if solo.WorkspaceRoot == first.WorkspaceRoot {
		t.Fatal("a job outside any worker round took the worker's lane")
	}
}

type frameFailures struct {
	discardOutcomeRecorder
	jobs []string
}

func (d *frameFailures) OnWorkerFailed(_ context.Context, id string, _ error) error {
	d.jobs = append(d.jobs, id)
	return nil
}

func TestWorkerFrameDamageSettlesOnce(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, reported := range []bool{false, true} {
			t.Run(fmt.Sprintf("restart=%t/reported=%t", restart, reported), func(t *testing.T) {
				lane := newClaimedLane(t)
				ctx := t.Context()
				q, task := lane.queue, lane.first
				child := &api.Session{ID: "child", ParentSessionID: lane.coord.SessionID}
				messages := workermessaging.Delivery{Records: lane.records}
				if _, ok, err := messages.RoundFrame(ctx, child); err != nil || !ok {
					t.Fatalf("first frame ok=%t error=%v", ok, err)
				}
				if reported {
					acceptReport(t, q, task.ID, child.ID)
				}
				_, err := q.store.db.ExecContext(ctx, "UPDATE workers SET criteria_json='[null]' WHERE id=?", lane.workerID)
				testutil.FailErr(t, "damage instructions", err)
				if restart {
					messages.Records = workerrecords.New(q.store.db)
				}
				read := func() workeroutcomes.ParentReading {
					t.Helper()
					r, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{ProjectID: task.ProjectID, CoordinatorSessionID: lane.coord.SessionID, WorkerEnabled: true, Ledger: q.reads, Facts: workeroutcomes.WorkerFactsPort{Records: messages.Records}})
					testutil.FailErr(t, "parent wait", err)
					return r
				}
				if wait := read().WholeSetWait(""); wait.Satisfied || wait.InterruptReason != workeroutcomes.WaitInterruptNone {
					t.Fatalf("running damaged: %+v", wait)
				}
				frame, ok, err := messages.RoundFrame(ctx, child)
				var damage *workerrecords.InstructionDamage
				if ok || !errors.As(err, &damage) || damage.WorkerID != lane.workerID || frame.Frame.Ordinal != 0 {
					t.Fatalf("next frame=%+v ok=%v err=%v", frame, ok, err)
				}
				recorder := &frameFailures{}
				calls := 0
				frameErr := err
				poller := NewLocalWorkerPoller(q, q.reads, scriptedExecutor{run: func() (api.WorkerResult, error) {
					calls++
					return api.WorkerResult{}, fmt.Errorf("assemble: %w", frameErr)
				}}, DefaultWorkersConfig(), recorder)
				poller.execute(ctx, task)
				if calls != 1 {
					t.Fatalf("execution count %d", calls)
				}
				testutil.FailErr(t, "pending delivery", poller.settlePending(ctx))
				final, found, err := q.reads.ReadTask(ctx, task.ID)
				testutil.FailErr(t, "failed job", err)
				if !found || final.Status != api.WorkerStatusFailed || final.Error == "" || len(recorder.jobs) != 1 || recorder.jobs[0] != task.ID {
					t.Fatalf("job=%+v failures=%v", final, recorder.jobs)
				}
				r := read()
				if !r.WholeSetWait("").Satisfied || len(r.Workers) != 1 || r.Workers[0].State != api.WorkerStateRecovering || r.Workers[0].Reason != workerstate.ReasonUnreadable || r.Workers[0].DeliveryOutstanding {
					t.Fatalf("after settlement=%+v", r)
				}
				rounds, err := messages.Records.Rounds(ctx, lane.coord, lane.workerID)
				testutil.FailErr(t, "history", err)
				if len(rounds) != 1 || rounds[0].SettledAt == "" || rounds[0].CheckpointID == "" {
					t.Fatalf("rounds=%+v", rounds)
				}
				content, err := os.ReadFile(filepath.Join(task.WorkspaceRoot, "notes.txt"))
				if err != nil || string(content) != "found the encoder\n" {
					t.Fatalf("work lost: %q %v", content, err)
				}
			})
		}
	}
}

func newMergeServiceForFixture(t *testing.T, f *layeredWorkerFixture) *MergeService {
	t.Helper()
	svc := &MergeService{
		Queue:     f.queue.reads,
		Branches:  f.queue.Branches,
		Store:     f.promotions,
		DataDir:   testbaseline.DataDir(t, f.db),
		Workspace: f.manager,
	}
	if f.db != nil {
		svc.Lanes = &WorkerLanes{Records: workerrecords.New(f.db)}
	}
	return svc
}

func writeNChanges(t *testing.T, root string, prefix string, n int) {
	t.Helper()
	for i := range n {
		name := fmt.Sprintf("%s-%02d.txt", prefix, i)
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte(fmt.Sprintf("content-%s-%d\n", prefix, i)), 0o644))
	}
}

func TestPreviewAndPromoteLeaveLaterChangesAlone(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	completed := f.completeWithChange(t, task, func() {
		writeNChanges(t, task.WorkspaceRoot, "change", 8)
		testutil.FailErr(t, "remove gone.go", os.Remove(filepath.Join(task.WorkspaceRoot, "gone.go")))
	})
	_, manifest, hasCP, err := session.OpenTaskCheckpointStore(t.Context(), completed, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !hasCP || len(manifest.Entries) == 0 {
		t.Fatalf("expected published checkpoint with entries, hasCP=%v entries=%d", hasCP, len(manifest.Entries))
	}

	svc := newMergeServiceForFixture(t, f)

	later := filepath.Join(task.WorkspaceRoot, "change-00.txt")
	testutil.FailErr(t, "edit after completion", os.WriteFile(later, []byte("later\n"), 0o644))
	prev1, err := svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview 1", err)
	if prev1.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview 1 status = %s, want pending", prev1.Status)
	}
	assertFileHolds(t, later, "later\n")

	prev2, err := svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview 2", err)
	if prev2.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview 2 status = %s, want pending", prev2.Status)
	}
	assertFileHolds(t, later, "later\n")

	promoted, err := svc.PromoteOverlay(t.Context(), "", completed.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote", err)
	if promoted.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promote status = %s, want merged", promoted.Status)
	}
	assertFileHolds(t, later, "later\n")
	assertFileHolds(t, filepath.Join(f.source, "change-00.txt"), "content-change-0\n")
	if _, err := os.Lstat(filepath.Join(f.source, "gone.go")); !os.IsNotExist(err) {
		t.Fatalf("gone.go still exists after promote: %v", err)
	}
}

// A result whose saved copy is damaged is refused by name before anything is landed, and says where the
// worker's files are as long as they are there.
func TestAResultThatCannotBeReadIsRefusedByName(t *testing.T) {
	firstBlob := func(t *testing.T, store *checkpoint.Store, manifest checkpoint.Manifest) string {
		for _, entry := range manifest.Entries {
			if entry.Final.SHA256 != "" {
				return store.BlobPath(entry.Final.SHA256)
			}
		}
		t.Fatal("the result holds no file")
		return ""
	}
	replace := func(t *testing.T, path string) {
		testutil.FailErr(t, "remove "+path, os.Remove(path))
		testutil.FailErr(t, "damage "+path, os.WriteFile(path, []byte("{"), 0o600))
	}
	for name, damage := range map[string]func(*testing.T, *checkpoint.Store, checkpoint.Manifest){
		"checkpoint missing": func(t *testing.T, store *checkpoint.Store, m checkpoint.Manifest) {
			testutil.FailErr(t, "remove", os.RemoveAll(filepath.Join(store.RootDir(), "checkpoints", m.CheckpointID)))
		},
		"checkpoint damaged": func(t *testing.T, store *checkpoint.Store, m checkpoint.Manifest) {
			replace(t, filepath.Join(store.RootDir(), "checkpoints", m.CheckpointID, "manifest.json"))
		},
		"content missing": func(t *testing.T, store *checkpoint.Store, m checkpoint.Manifest) {
			testutil.FailErr(t, "remove", os.Remove(firstBlob(t, store, m)))
		},
		"content damaged": func(t *testing.T, store *checkpoint.Store, m checkpoint.Manifest) {
			replace(t, firstBlob(t, store, m))
		},
	} {
		for _, folderGone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, folder gone %t", name, folderGone), func(t *testing.T) {
				f := newLayeredWorkerFixture(t, nil)
				task := f.claim(t)
				completed := f.completeWithChange(t, task, func() { writeNChanges(t, task.WorkspaceRoot, "lost", 2) })
				store, manifest, _, err := session.OpenTaskCheckpointStore(t.Context(), completed, "")
				testutil.FailErr(t, "open the result", err)
				if session.ResultUnreadable(completed.ID) {
					t.Fatal("a sound result counts as damaged")
				}
				damage(t, store, manifest)
				if folderGone {
					testutil.FailErr(t, "remove the folder", os.RemoveAll(completed.WorkspaceRoot))
				}
				svc := newMergeServiceForFixture(t, f)
				svc.Sessions = f.queue.reads
				_, previewErr := svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
				if !session.ResultUnreadable(completed.ID) {
					t.Fatal("first use did not record the damage")
				}
				_, promoteErr := svc.PromoteOverlay(t.Context(), "", completed.ID, api.PromoteOverlayInput{})
				for step, err := range map[string]error{"preview": previewErr, "landing": promoteErr} {
					var refused *toolrejection.ToolReject
					if !errors.As(err, &refused) || refused.Code != policycode.OverlayResultUnreadable {
						t.Fatalf("%s: %v, want %s", step, err, policycode.OverlayResultUnreadable)
					}
					if got, named := refused.Data["path"]; named == folderGone || (named && got != completed.WorkspaceRoot) {
						t.Fatalf("%s names the folder %v, gone %t", step, got, folderGone)
					}
				}
				after, ok := f.queue.reads.Get(completed.ID)
				if !ok || after.MergeStatus != api.WorkerMergeStatusPending {
					t.Fatalf("the refused result changed its state: %+v", after)
				}
				if _, err := os.Lstat(filepath.Join(f.source, "lost-00.txt")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a refused landing wrote to the project: %v", err)
				}
			})
		}
	}
}

func TestEachLaneRoundPublishesItsOwnResult(t *testing.T) {
	for _, mode := range []string{"copy", "mount", "settled", "review", "sequences", "copy-stack", "mount-stack", "git-review", "git-edit", "clean", "inherited", "failed-first", "failed-last", "unreadable", "missing", "null", "duplicate", "offline"} {
		t.Run(mode, func(t *testing.T) {
			checkLaneResult(t, mode)
		})
	}
}

type laneRounds struct {
	database *db.Store
	services SQLServices
	manager  *workspace.Manager
	selector *adapter.Selector
	records  *workerrecords.Store
	coord    workerrecords.Actor
	workerID string
	dir      string
}

func checkLaneResult(t *testing.T, mode string) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval source", err)
	testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644))
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", dir)
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child", err)

	services := NewSQLServices(sqlDB, 4)
	q := services.Queue
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(testbaseline.DataDir(t, sqlDB), "source-content"), sourceledger.Timing{}).Baselines)
	branches := filepath.Join(testbaseline.DataDir(t, sqlDB), "worker-branches")
	selector := platform.NewSelector(platform.Config{})
	if mode == "git-review" || mode == "git-edit" || mode == "mount-stack" {
		t.Setenv("LYCAON_CONFIG_DIR", filepath.Dir(branches))
		selector = workspace.HostSelector()
		selector.BudgetFor = adaptertest.ZeroBudget
		adaptertest.RequireMount(t, selector)
		if mode != "mount-stack" {
			gittest.InitCommit(t, dir, "initial")
		}
	} else if mode != "copy" && mode != "review" && mode != "sequences" && mode != "copy-stack" {
		selector = fixtureMountedSelector()
	}
	manager := workspace.NewManager(branches, selector, workspace.Filesystem{})
	recovery, err := manager.CheckpointCoordinator()
	testutil.FailErr(t, "use workspace checkpoints", err)
	manager.WithRecovery(recovery)
	_, err = manager.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "read existing views before claiming", err)
	q.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(sqlDB)
	q.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, Checkpoints: recovery, State: workerlane.NewM14State(q.reads)})

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)

	f := laneRounds{
		database: sqlDB, services: services, manager: manager, selector: selector,
		records: records, coord: coord, workerID: w.WorkerID, dir: dir,
	}

	session.SetRoundCheckpoints(records.RoundByJob)
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })
	r1 := f.claim(t, "job-r1", func() {
		_, err := records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-r1"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-r1", ExecutionTarget: "local"})
		testutil.FailErr(t, "admit r1", err)
	})
	switch mode {
	case "copy-stack", "mount-stack":
		f.reviewStack(t, r1, mode == "mount-stack")
	case "sequences":
		f.reviewSequences(t, r1)
	case "review", "git-review", "git-edit":
		f.review(t, r1, mode)
	case "copy", "mount", "settled":
		f.publish(t, mode, r1)
	default:
		f.release(t, mode, r1)
	}
}

func (f laneRounds) claim(t *testing.T, id string, admit func()) *api.WorkerTask {
	return f.claimAs(t, id, "child", "implementer", api.TaskScope{Mode: api.TaskScopeModeWrite}, admit)
}

func (f laneRounds) claimAs(t *testing.T, id, child, agent string, scope api.TaskScope, admit func()) *api.WorkerTask {
	t.Helper()
	q := f.services.Queue
	_, err := q.Enqueue(t.Context(), api.WorkerTask{ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: child,
		WorkspacePath: f.dir, WorkspaceRootID: "root-id", Scope: &scope,
		AgentType: agent, Prompt: "round " + id, Brief: "round " + id,
	})
	testutil.FailErr(t, "enqueue "+id, err)
	admit()
	next, err := q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim "+id, err)
	if scope.Mode == api.TaskScopeModeRead {
		other := testdbfixture.Open(t, "rounds.db")
		broken := workerrecords.New(other)
		testutil.FailErr(t, "disconnect review reader", other.Close())
		lanes := q.Branches.lanes
		q.Branches.SetWorkerLanes(&WorkerLanes{Records: broken, Lanes: workerlane.New(f.manager, broken)})
		got, err := q.Branches.ClaimWorkerBranch(t.Context(), id)
		q.Branches.SetWorkerLanes(lanes)
		if got != nil || !errors.Is(err, ErrWorkerBranchClaimFailed) {
			t.Fatalf("review without a readable round: %+v, %v", got, err)
		}
	}
	branch, err := q.Branches.ClaimWorkerBranch(t.Context(), id)
	testutil.FailErr(t, "branch "+id, err)
	branch.ClaimToken = next.ClaimToken
	return branch
}

func (f laneRounds) complete(t *testing.T, task *api.WorkerTask) {
	t.Helper()
	q := f.services.Queue
	poller := NewLocalWorkerPoller(q, q.reads, completeExecutor{}, DefaultWorkersConfig(), discardOutcomeRecorder{})
	poller.execute(t.Context(), task)
	got, ok, err := q.reads.ReadTask(t.Context(), task.ID)
	if err != nil || !ok || got.Status != api.WorkerStatusComplete {
		t.Fatalf("poller completion for %s: %+v, %v", task.ID, got, err)
	}
	testutil.FailErr(t, "deliver "+task.ID, q.MarkOutcomeDelivered(t.Context(), task.ID))
}

func (f laneRounds) release(t *testing.T, mode string, r1 *api.WorkerTask) {
	sqlDB, q, coord, records := f.database, f.services.Queue, f.coord, f.records
	selector, manager := f.selector, f.manager
	var err error
	ctx := t.Context()
	finish := func(task *api.WorkerTask, fail bool) {
		t.Helper()
		if !fail {
			f.complete(t, task)
			return
		}
		won, err := q.Fail(ctx, task, os.ErrInvalid)
		if !won || err != nil {
			t.Fatalf("settle %s: %v %v", task.ID, won, err)
		}
		testutil.FailErr(t, "deliver "+task.ID, q.MarkOutcomeDelivered(ctx, task.ID))
	}
	if mode == "inherited" {
		writeThroughClaimedView(t, selector, r1, "first.txt", "previous\n")
	}
	finish(r1, mode == "failed-first")
	r2 := f.claim(t, "job-r2", func() {
		_, err := records.AdmitRound(ctx, coord, workerrecords.Op{ID: "start-r2"}, f.workerID, workerrecords.RoundSpec{
			JobID: "job-r2", ExecutionTarget: "local", Instruction: "round 2",
		})
		testutil.FailErr(t, "start clean round", err)
	})
	if r2.WorkspaceRoot != r1.WorkspaceRoot {
		t.Fatal("clean round did not share the first folder")
	}
	finish(r2, mode == "failed-last")
	switch mode {
	case "inherited":
		_, err = sqlDB.ExecContext(ctx, "UPDATE worker_jobs SET merge_status = ? WHERE id = ?", api.WorkerMergeStatusRejected, r1.ID)
	case "unreadable":
		_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET result_json = '{"change_report":{"workspace_dirty":1}}' WHERE id = ?`, r1.ID)
	case "null":
		_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET result_json = '{"change_report":{"workspace_dirty":null},"status":"complete"}' WHERE id = ?`, r1.ID)
	case "duplicate":
		_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET result_json = '{"change_report":{"workspace_dirty":true,"workspace_dirty":false},"status":"complete"}' WHERE id = ?`, r1.ID)
	case "missing":
		_, err = sqlDB.ExecContext(ctx, "UPDATE worker_jobs SET result_json = '{}' WHERE id = ?", r1.ID)
	}
	testutil.FailErr(t, "record outcome", err)
	root := r1.WorkspaceRoot
	testutil.FailErr(t, "disconnect", manager.SettleBranchRuntime(ctx, root, nil).Report())
	_, err = records.Close(ctx, coord, workerrecords.Op{ID: "close"}, f.workerID, "done")
	testutil.FailErr(t, "close after clean round", err)
	parent := filepath.Dir(root)
	if mode == "offline" {
		testutil.FailErr(t, "take folder away", os.Rename(parent, parent+".away"))
		testutil.FailErr(t, "block access to absent disk", os.WriteFile(parent, nil, 0o600))
	}
	n, err := q.Branches.ReleaseDisposedBranches(ctx)
	if mode == "offline" {
		if n != 0 {
			t.Fatal("released an absent folder")
		}
		testutil.FailErr(t, "restore access", os.Remove(parent))
		testutil.FailErr(t, "return folder", os.Rename(parent+".away", parent))
		n, err = q.Branches.ReleaseDisposedBranches(ctx)
		testutil.FailErr(t, "resume removal", err)
	} else {
		testutil.FailErr(t, "release holders", err)
	}
	for _, task := range []*api.WorkerTask{r1, r2} {
		var held bool
		err := sqlDB.QueryRowContext(ctx, "SELECT workspace_relpath IS NOT NULL FROM worker_jobs WHERE id = ?", task.ID).Scan(&held)
		testutil.FailErr(t, "read references", err)
		want := task == r1 && (mode == "failed-first" || mode == "unreadable" || mode == "missing" || mode == "null" || mode == "duplicate") || task == r2 && mode == "failed-last"
		if held != want {
			t.Errorf("%s held=%v want %v", task.ID, held, want)
		}
	}
	wantRemoved := mode == "offline" || mode == "clean" || mode == "inherited"
	wantN := 0
	if wantRemoved {
		wantN = 1
	}
	if n != wantN {
		t.Fatalf("release after clean round: %d, want %d", n, wantN)
	}
}

func (f laneRounds) publish(t *testing.T, mode string, r1 *api.WorkerTask) {
	sqlDB, q, coord, records := f.database, f.services.Queue, f.coord, f.records
	selector, manager, services := f.selector, f.manager, f.services
	if mode == "copy" {
		testutil.FailErr(t, "write r1", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "r1.txt"), []byte("round-1\n"), 0o644))
	} else {
		writeThroughClaimedView(t, selector, r1, "r1.txt", "round-1\n")
	}
	won, err := q.Complete(t.Context(), r1, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete r1: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "deliver r1", q.MarkOutcomeDelivered(t.Context(), r1.ID))
	_, cp1, ok := workspace.BranchCheckpoint(r1.WorkspaceRoot)
	if !ok || cp1 == "" {
		t.Fatal("round 1 did not publish a checkpoint")
	}
	svc := &MergeService{
		Queue: q.reads, Branches: q.Branches, Store: services.Promotions,
		DataDir: testbaseline.DataDir(t, sqlDB), Workspace: manager,
	}
	if mode != "copy" {
		ctx := t.Context()
		root := r1.WorkspaceRoot
		_, err = sqlDB.ExecContext(ctx, "UPDATE worker_jobs SET merge_status = ? WHERE id = ?", api.WorkerMergeStatusRejected, r1.ID)
		testutil.FailErr(t, "reject round", err)
		if mode == "settled" {
			testutil.FailErr(t, "disconnect", manager.SettleBranchRuntime(ctx, root, nil).Report())
		}
		testutil.FailErr(t, "release job", services.Promotions.ReleaseDisposedBranch(ctx, r1.ID, manager))
		if _, err := os.Stat(root); err != nil {
			t.Fatalf("open lane lost its folder: %v", err)
		}
		_, err = records.Close(ctx, coord, workerrecords.Op{ID: "close"}, f.workerID, "done")
		testutil.FailErr(t, "close lane", err)
		n, err := q.Branches.ReleaseDisposedBranches(ctx)
		if n != 1 || err != nil {
			t.Fatalf("last release: %d, %v", n, err)
		}
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Fatalf("closed lane left a folder: %v", err)
		}
		return
	}
	testutil.FailErr(t, "surviving edit", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "before.txt"), []byte("before binding\n"), 0o644))
	r2 := f.claim(t, "job-r2", func() {
		_, err := records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "start-r2"}, f.workerID, workerrecords.RoundSpec{
			JobID: "job-r2", ExecutionTarget: "local", Instruction: "round 2",
		})
		testutil.FailErr(t, "start r2", err)
	})
	if r2.WorkspaceRoot != r1.WorkspaceRoot {
		t.Fatalf("round 2 moved lane: %s -> %s", r1.WorkspaceRoot, r2.WorkspaceRoot)
	}
	if paths, err := session.InspectOverlayChanges(t.Context(), r2, nil, ""); err != nil || len(paths) != 0 {
		t.Fatalf("reused folder assigned earlier changes to the new round: %v, %v", paths, err)
	}
	start, found, err := records.RoundByJob(t.Context(), r2.ID)
	if err != nil || !found {
		t.Fatalf("round 2 binding: %v, %v", found, err)
	}
	if id, err := start.LiveStart(); err != nil || id == cp1 || id == "" {
		t.Fatalf("surviving edit was not sealed at binding: %q, %v", id, err)
	}
	testutil.FailErr(t, "write r2", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "r2.txt"), []byte("round-2\n"), 0o644))
	won, err = q.Complete(t.Context(), r2, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete r2: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "deliver r2", q.MarkOutcomeDelivered(t.Context(), r2.ID))
	_, cp2, ok := workspace.BranchCheckpoint(r2.WorkspaceRoot)
	if !ok || cp2 == "" || cp2 == cp1 {
		t.Fatalf("round 2 checkpoint = %q (cp1=%q, ok=%v)", cp2, cp1, ok)
	}
	_, manifest, _, err := session.OpenTaskCheckpointStore(t.Context(), r2, cp2)
	testutil.FailErr(t, "open round 2's result", err)
	held := map[string]bool{}
	for _, entry := range manifest.Entries {
		held[entry.Path.Rel] = true
	}
	if !held["r1.txt"] || !held["r2.txt"] {
		t.Fatalf("round 2's result holds %v, want what both rounds changed", held)
	}

	assertFileHolds(t, filepath.Join(r2.WorkspaceRoot, "r1.txt"), "round-1\n")
	prev, err := svc.PreviewForSession(t.Context(), "coord", r2.ID, "", nil)
	testutil.FailErr(t, "preview r2", err)
	if prev.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview r2 status = %s, want pending", prev.Status)
	}
	f.checkRoundReadFailure(t, svc, r1, r2)
	_, err = svc.RejectOverlay(t.Context(), "coord", r1.ID, "start afresh")
	testutil.FailErr(t, "reject both rounds", err)
	r3 := f.claim(t, "job-r3", func() {
		_, err := records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "start-r3"}, f.workerID, workerrecords.RoundSpec{
			JobID: "job-r3", ExecutionTarget: "local", Instruction: "round 3",
		})
		testutil.FailErr(t, "start r3", err)
	})
	if paths, err := session.InspectOverlayChanges(t.Context(), r3, nil, ""); err != nil || len(paths) != 0 {
		t.Fatalf("start after rejection: %v, %v", paths, err)
	}
	testutil.FailErr(t, "write r3", os.WriteFile(filepath.Join(r3.WorkspaceRoot, "r3.txt"), []byte("round-3\n"), 0o644))
	_, err = workspace.PublishBranchCheckpoint(t.Context(), r3.WorkspaceStateRoot, r3.WorkspaceRoot)
	testutil.FailErr(t, "seal before stop", err)
	testutil.FailErr(t, "cancel r3", q.Cancel(t.Context(), r3.ID, nil))
	got, found, err := q.reads.ReadTask(t.Context(), r3.ID)
	if err != nil || !found || got.Status != api.WorkerStatusCanceled || got.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("stop after publication: %+v, %v", got, err)
	}
}

func TestOverlayStackCrossPRInteractions(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	largeBody := strings.Repeat("L", api.MaxFileEditBytes+api.MaxFileEditBytes/2)
	const updatedMain = "package main\n\nfunc ok() int { return 42 }\n"

	completed := f.completeWithChange(t, task, func() {
		testutil.FailErr(t, "write valid main.go", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte(updatedMain), 0o644))
		testutil.FailErr(t, "mkdir build", os.MkdirAll(filepath.Join(task.WorkspaceRoot, "build"), 0o755))
		testutil.FailErr(t, "write broken build/broken.go", os.WriteFile(filepath.Join(task.WorkspaceRoot, "build", "broken.go"), []byte("package build\nfunc (\n"), 0o644))
		testutil.FailErr(t, "mkdir assets", os.MkdirAll(filepath.Join(task.WorkspaceRoot, "assets"), 0o755))
		testutil.FailErr(t, "write large assets/big.txt", os.WriteFile(filepath.Join(task.WorkspaceRoot, "assets", "big.txt"), []byte(largeBody), 0o644))
	})
	_, manifest, hasCP, err := session.OpenTaskCheckpointStore(t.Context(), completed, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !hasCP || len(manifest.Entries) == 0 {
		t.Fatalf("expected published checkpoint, hasCP=%v entries=%d", hasCP, len(manifest.Entries))
	}

	svc := newMergeServiceForFixture(t, f)

	prev, err := svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	if prev.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview status = %s, want pending", prev.Status)
	}

	// Syntax refusal also applies to a result containing a large file;
	// primary remains untouched and overlay stays pending.
	_, err = svc.PromoteOverlay(t.Context(), "", completed.ID, api.PromoteOverlayInput{})
	rej := toolrejection.AsToolReject(err)
	if rej == nil || rej.Code != policycode.OverlayPromoteSyntaxUnhealthy {
		t.Fatalf("promote without drop err = %v, want %s", err, policycode.OverlayPromoteSyntaxUnhealthy)
	}
	if rej.Data["unhealthy_count"] != 1 || rej.Data["unhealthy_in_scope_count"] != 0 || rej.Data["path"] != "build/broken.go" {
		t.Fatalf("syntax refusal data = %+v, want unhealthy_count=1 unhealthy_in_scope_count=0 path=build/broken.go", rej.Data)
	}
	assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main\n")
	if _, err := os.Lstat(filepath.Join(f.source, "build")); !os.IsNotExist(err) {
		t.Fatalf("build/ should not exist on primary after refusal: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(f.source, "assets", "big.txt")); !os.IsNotExist(err) {
		t.Fatalf("assets/big.txt should not exist on primary after refusal: %v", err)
	}

	// A replacement at the old address must not receive the worker's files.
	testutil.FailErr(t, "remove workspace", os.RemoveAll(completed.WorkspaceRoot))
	testutil.FailErr(t, "replace workspace", os.Mkdir(completed.WorkspaceRoot, 0o755))
	later := filepath.Join(completed.WorkspaceRoot, "main.go")
	testutil.FailErr(t, "write new work", os.WriteFile(later, []byte("package later\n"), 0o644))
	promoted, err := svc.PromoteOverlay(t.Context(), "", completed.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{
			{Path: "build", Action: api.WorkerPromoteResolutionActionDrop},
		},
	})
	testutil.FailErr(t, "promote with drop after workspace recreate", err)
	if promoted.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promote status = %s, want merged", promoted.Status)
	}
	assertFileHolds(t, later, "package later\n")
	assertFileHolds(t, filepath.Join(f.source, "main.go"), updatedMain)
	assertFileHolds(t, filepath.Join(f.source, "assets", "big.txt"), largeBody)
	if _, err := os.Lstat(filepath.Join(f.source, "build")); !os.IsNotExist(err) {
		t.Fatalf("dropped folder build/ must not exist on primary: %v", err)
	}

	statusByPath := make(map[string]api.WorkerPromotePathOutcome, len(promoted.PathStatus))
	for _, ps := range promoted.PathStatus {
		statusByPath[ps.Path] = ps.Status
	}
	if statusByPath["build/broken.go"] != api.WorkerPromotePathOutcomeDropped {
		t.Fatalf("build/broken.go status = %q, want dropped (all: %+v)", statusByPath["build/broken.go"], statusByPath)
	}
	if statusByPath["main.go"] != api.WorkerPromotePathOutcomeApplied {
		t.Fatalf("main.go status = %q, want applied", statusByPath["main.go"])
	}
	if statusByPath["assets/big.txt"] != api.WorkerPromotePathOutcomeApplied {
		t.Fatalf("assets/big.txt status = %q, want applied", statusByPath["assets/big.txt"])
	}
	for _, ap := range promoted.Applied {
		if ap == "build" || strings.HasPrefix(ap, "build/") {
			t.Fatalf("dropped path %q leaked into Applied: %v", ap, promoted.Applied)
		}
	}
	if promoted.OverlayPromotion == nil {
		t.Fatal("OverlayPromotion = nil, want bounded summary")
	}
	if len(promoted.OverlayPromotion.Files) != 1 || promoted.OverlayPromotion.Files[0].Path != "main.go" {
		t.Fatalf("OverlayPromotion.Files = %+v, want only main.go inline", promoted.OverlayPromotion.Files)
	}
	if promoted.OverlayPromotion.FilesOmitted != 1 {
		t.Fatalf("OverlayPromotion.FilesOmitted = %d, want 1 (assets/big.txt omitted)", promoted.OverlayPromotion.FilesOmitted)
	}
}

func (f laneRounds) readTwice(t *testing.T, r1 *api.WorkerTask, name, head string) (string, string) {
	t.Helper()
	sqlDB, coord, records := f.database, f.coord, f.records
	ctx := t.Context()
	_, checkpoint, err := workspace.ReadBranchCheckpoint(r1.WorkspaceRoot)
	testutil.FailErr(t, "read subject checkpoint", err)
	names, found, err := records.NamesByJob(ctx, r1.ID)
	if !found || err != nil {
		t.Fatalf("read subject result: %v", err)
	}
	subject, err := json.Marshal(workerrecords.ReviewSubject{ResultID: names.Handle, WorkerID: f.workerID, JobID: r1.ID, CheckpointID: checkpoint})
	testutil.FailErr(t, "seal subject", err)
	child, agent, scope := name+"-child", "reviewer", api.TaskScope{Mode: api.TaskScopeModeRead}
	testdbseed.InsertChildSession(t, sqlDB, child, "coord")
	reader, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: name}, workerrecords.WorkerSpec{
		Name: name, AgentType: agent, ScopeMode: workerrecords.ScopeRead, ChildSessionID: child,
	})
	testutil.FailErr(t, "create reader", err)
	first := f.claimAs(t, name+"-read-1", child, agent, scope, func() {
		_, err := records.AdmitRound(ctx, coord, workerrecords.Op{ID: name + "-first"}, reader.WorkerID, workerrecords.RoundSpec{
			JobID: name + "-read-1", ExecutionTarget: "local", ReviewSubject: subject,
		})
		testutil.FailErr(t, "admit review", err)
	})
	if head != "" {
		t.Cleanup(func() {
			if mounted, err := differentDevice(first.WorkspaceRoot); err == nil && mounted {
				testutil.FailErr(t, "settle reader", f.manager.SettleBranchRuntime(context.WithoutCancel(ctx), first.WorkspaceRoot, nil).Report())
			}
		})
		if mounted, err := differentDevice(first.WorkspaceRoot); !mounted || err != nil {
			t.Fatalf("review mount: %v, %v", mounted, err)
		}
		if got := gittest.Run(t, first.WorkspaceRoot, "rev-parse", "HEAD"); got != head {
			t.Fatalf("reader started at %q, want %q", got, head)
		}
	}
	f.complete(t, first)
	next := f.claimAs(t, name+"-read-2", child, agent, scope, func() {
		_, err := records.AdmitRound(ctx, coord, workerrecords.Op{ID: name + "-again"}, reader.WorkerID, workerrecords.RoundSpec{
			JobID: name + "-read-2", ExecutionTarget: "local", ReviewSubject: subject, Instruction: "review again",
		})
		testutil.FailErr(t, "continue review", err)
	})
	if first.WorkspaceRoot == "" || first.WorkspaceRoot != next.WorkspaceRoot || first.WorkspaceRoot == r1.WorkspaceRoot {
		t.Fatal("review did not reuse its sealed folder")
	}
	f.complete(t, next)
	return reader.WorkerID, next.WorkspaceRoot

}

func (f laneRounds) review(t *testing.T, r1 *api.WorkerTask, mode string) {
	q, coord, records := f.services.Queue, f.coord, f.records
	ctx := t.Context()
	testutil.FailErr(t, "edit subject", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "main.go"), []byte("package updated\n"), 0o644))
	var head string
	if mode == "git-review" || mode == "git-edit" {
		defer func() {
			testutil.FailErr(t, "settle writer", f.manager.SettleBranchRuntime(ctx, r1.WorkspaceRoot, nil).Report())
		}()
		gittest.CommitAll(t, r1.WorkspaceRoot, "review this")
		head = gittest.Run(t, r1.WorkspaceRoot, "rev-parse", "HEAD")
	}
	f.complete(t, r1)
	reader, root := f.readTwice(t, r1, "reader", head)
	assertFileHolds(t, filepath.Join(root, "main.go"), "package updated\n")
	assertFileHolds(t, filepath.Join(f.dir, "main.go"), "package main\n")
	if mode == "git-edit" {
		gittest.Run(t, root, "branch", "after-review")
	}
	_, err := records.Close(ctx, coord, workerrecords.Op{ID: "close"}, reader, "done")
	testutil.FailErr(t, "close reader", err)
	n, err := q.Branches.ReleaseDisposedBranches(ctx)
	if mode == "git-edit" {
		if n != 0 {
			t.Fatalf("removed changed repository: %d, %v", n, err)
		}
		return
	}
	if n != 1 || err != nil {
		t.Fatalf("review folder not released: %d, %v", n, err)
	}
	if head == "" {
		assertFileHolds(t, filepath.Join(r1.WorkspaceRoot, "main.go"), "package updated\n")
	}
}

// Vary the order of later publications, reviews, edits, loss of access
// and final releases. Only the test knows which edits are unpublished.
func (f laneRounds) reviewSequences(t *testing.T, writer *api.WorkerTask) {
	ctx := t.Context()
	type review struct {
		id, root, body string
		closed         bool
		edit           string
	}
	var readers []*review
	rng := rand.New(rand.NewPCG(17, 93))
	parent := filepath.Dir(writer.WorkspaceRoot)
	online := true
	check := func() {
		t.Helper()
		for _, r := range readers {
			root := r.root
			if !online {
				root = filepath.Join(parent+".away", filepath.Base(root))
			}
			if r.closed && r.edit == "" {
				if _, err := os.Lstat(root); os.IsNotExist(err) {
					continue
				}
			}
			info, err := os.Lstat(root)
			if err != nil || !info.IsDir() {
				t.Fatalf("lost %s review: %v", r.edit, err)
			}
			path := filepath.Join(root, "main.go")
			info, err = os.Lstat(path)
			switch r.edit {
			case "delete":
				if !os.IsNotExist(err) {
					t.Fatalf("deletion changed: %v", err)
				}
			case "link":
				if target, err := os.Readlink(path); err != nil || target != "elsewhere" {
					t.Fatalf("link changed: %s %v", target, err)
				}
			case "folder":
				if err != nil || !info.IsDir() {
					t.Fatalf("folder changed: %v", err)
				}
			default:
				if r.edit == "mode" && (err != nil || info.Mode().Perm() != 0o755) {
					t.Fatalf("mode changed: %v %v", info, err)
				}
				assertFileHolds(t, path, r.body)
			}
		}
	}
	sweep := func() {
		t.Helper()
		n, err := f.services.Queue.Branches.ReleaseDisposedBranches(ctx)
		if online && err != nil || !online && n != 0 {
			t.Fatalf("sweep online=%v removed=%d: %v", online, n, err)
		}
		check()
	}
	for i, edit := range []string{"", "conflict", "content", "later", "mode", "link", "folder", "delete"} {
		name := fmt.Sprintf("publication-%d", i)
		if i > 0 {
			writer = f.claim(t, name, func() {
				_, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: name}, f.workerID, workerrecords.RoundSpec{
					JobID: name, ExecutionTarget: "local", Instruction: name,
				})
				testutil.FailErr(t, "start publication", err)
			})
		}
		body := fmt.Sprintf("package revision%d\n", i)
		testutil.FailErr(t, "write subject", os.WriteFile(filepath.Join(writer.WorkspaceRoot, "main.go"), []byte(body), 0o644))
		check()
		f.complete(t, writer)
		check()
		_, checkpoint, err := workspace.ReadBranchCheckpoint(writer.WorkspaceRoot)
		testutil.FailErr(t, "publication", err)
		steps := []func(){
			func() {
				id, root := f.readTwice(t, writer, fmt.Sprintf("reader%d", i), "")
				readers = append(readers, &review{id: id, root: root, body: body})
			},
			func() {
				testutil.FailErr(t, "disconnect", os.Rename(parent, parent+".away"))
				testutil.FailErr(t, "block", os.WriteFile(parent, nil, 0o600))
				online = false
				sweep()
				testutil.FailErr(t, "unblock", os.Remove(parent))
				testutil.FailErr(t, "reconnect", os.Rename(parent+".away", parent))
				online = true
			},
			sweep,
		}
		if i > 0 {
			r := readers[i-1]
			steps = append(steps, func() {
				if edit == "conflict" {
					dir := enginepaths.MetaDirForBranchRoot(r.root)
					meta, err := workspace.LoadJobMeta(dir)
					testutil.FailErr(t, "reader metadata", err)
					if len(meta.ParentCheckpointIDs) != 1 || meta.ParentCheckpointIDs[0] == checkpoint || checkpoint == "" {
						t.Fatal("expected distinct publications")
					}
					meta.ParentCheckpointIDs = []string{checkpoint}
					testutil.FailErr(t, "record different parent", workspace.WriteJobMeta(dir, meta))
					check()
				}
				path := filepath.Join(r.root, "main.go")
				r.edit = edit
				switch edit {
				case "mode":
					testutil.FailErr(t, "change mode", os.Chmod(path, 0o755))
				case "delete", "folder", "link":
					testutil.FailErr(t, "delete", os.Remove(path))
					if edit == "folder" {
						testutil.FailErr(t, "replace with folder", os.Mkdir(path, 0o700))
					}
					if edit == "link" {
						testutil.FailErr(t, "replace with link", os.Symlink("elsewhere", path))
					}
				default:
					r.body = body
					if edit == "content" {
						r.body = "package unpublished\n"
					}
					testutil.FailErr(t, "edit reader", os.WriteFile(path, []byte(r.body), 0o644))
				}
				check()
				_, err := f.records.Close(ctx, f.coord, workerrecords.Op{ID: "close-" + r.id}, r.id, "done")
				testutil.FailErr(t, "close reader", err)
				r.closed = true
			})
		}
		rng.Shuffle(len(steps), func(a, b int) { steps[a], steps[b] = steps[b], steps[a] })
		for _, step := range steps {
			step()
			check()
		}
	}
	clean := readers[len(readers)-1]
	_, err := f.records.Close(ctx, f.coord, workerrecords.Op{ID: "close-last"}, clean.id, "done")
	testutil.FailErr(t, "close last reader", err)
	clean.closed = true
	sweep()
	if _, err := os.Lstat(clean.root); !os.IsNotExist(err) {
		t.Fatalf("clean review remained: %v", err)
	}
}

// Each writer adds one new file on top of all earlier publications.
// A clean review can be released at every depth through its own preparation.
func (f laneRounds) reviewStack(t *testing.T, writer *api.WorkerTask, mounted bool) {
	ctx := t.Context()
	checkMount := func(root string) {
		t.Helper()
		if got, err := differentDevice(root); err != nil || got != mounted {
			t.Fatalf("mounted=%v, want %v: %v", got, mounted, err)
		}
		if mounted {
			t.Cleanup(func() {
				if live, err := differentDevice(root); err == nil && live {
					testutil.FailErr(t, "disconnect stack", f.manager.SettleBranchRuntime(context.WithoutCancel(ctx), root, nil).Report())
				}
			})
		}
	}
	var reviews []string
	for i := range 4 {
		name := fmt.Sprintf("layer%d", i)
		if i != 0 {
			child := name + "-session"
			testdbseed.InsertChildSession(t, f.database, child, "coord")
			baseNames, ok, err := f.records.NamesByJob(ctx, writer.ID)
			testutil.FailErr(t, "lookup base result", err)
			if !ok || baseNames.Handle == "" {
				t.Fatalf("missing result handle for base job %s", writer.ID)
			}
			w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: name}, workerrecords.WorkerSpec{
				Name: name, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child,
			})
			testutil.FailErr(t, "create writer", err)
			f.workerID = w.WorkerID
			scope := api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: writer.ID}
			writer = f.claimAs(t, name, child, "implementer", scope, func() {
				_, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: name + "-admit"}, w.WorkerID, workerrecords.RoundSpec{
					JobID: name, ExecutionTarget: "local",
				})
				testutil.FailErr(t, "admit writer", err)
			})
		}
		checkMount(writer.WorkspaceRoot)
		testutil.FailErr(t, "extend stack", os.WriteFile(filepath.Join(writer.WorkspaceRoot, name), []byte(name), 0o644))
		f.complete(t, writer)
		id, root := f.readTwice(t, writer, fmt.Sprintf("check%d", i), "")
		checkMount(root)
		for j := 0; j <= i; j++ {
			file := fmt.Sprintf("layer%d", j)
			assertFileHolds(t, filepath.Join(root, file), file)
		}
		_, err := f.records.Close(ctx, f.coord, workerrecords.Op{ID: name + "-close"}, id, "done")
		testutil.FailErr(t, "close review", err)
		reviews = append(reviews, root)
	}
	_, err := f.services.Queue.Branches.ReleaseDisposedBranches(ctx)
	testutil.FailErr(t, "release clean reviews", err)
	for i, root := range reviews {
		_, err := os.Lstat(root)
		if !os.IsNotExist(err) {
			t.Errorf("clean review %d remained: %v", i, err)
		}
	}
}

func (f laneRounds) checkRoundReadFailure(t *testing.T, svc *MergeService, first, second *api.WorkerTask) {
	t.Helper()
	ctx := t.Context()
	const child = "author-session"
	testdbseed.InsertChildSession(t, f.database, child, "coord")
	author, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "author"}, workerrecords.WorkerSpec{
		Name: "author", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child,
	})
	testutil.FailErr(t, "create peer", err)
	peer := f.claimAs(t, "author-job", child, "implementer", api.TaskScope{Mode: api.TaskScopeModeWrite}, func() {
		_, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "author-admit"}, author.WorkerID, workerrecords.RoundSpec{JobID: "author-job", ExecutionTarget: "local"})
		testutil.FailErr(t, "admit peer", err)
	})
	testutil.FailErr(t, "edit peer", os.WriteFile(filepath.Join(peer.WorkspaceRoot, "r1.txt"), []byte("peer"), 0o644))
	f.complete(t, peer)
	svc.Sessions = f.services.Tasks
	defer func() { svc.Sessions = nil }()
	latest, found, err := f.records.RoundByJob(ctx, second.ID)
	if err != nil || !found || latest.ResultID == "" {
		t.Fatalf("second round: %+v %v", latest, err)
	}
	clean, err := svc.PreviewForSession(ctx, "coord", peer.ID, "", nil)
	if err != nil || clean.UnknownOverlap != nil || !slices.Equal(clean.OverlapOverlayIDs, []string{latest.ResultID}) {
		t.Fatalf("readable rounds: overlap %v unknown %+v err %v", clean.OverlapOverlayIDs, clean.UnknownOverlap, err)
	}
	failure := errors.New("first round unavailable")
	session.SetRoundCheckpoints(func(ctx context.Context, id string) (workerrecords.Round, bool, error) {
		if id == first.ID {
			return workerrecords.Round{}, false, failure
		}
		return f.records.RoundByJob(ctx, id)
	})
	defer session.SetRoundCheckpoints(f.records.RoundByJob)
	older, err := svc.PreviewForSession(ctx, "coord", first.ID, "", nil)
	if !errors.Is(err, failure) || len(older.Paths) != 0 {
		t.Fatalf("older preview used another publication: %v %v", older.Paths, err)
	}
	out, err := svc.PreviewForSession(ctx, "coord", peer.ID, "", nil)
	if err != nil || out.UnknownOverlap == nil || !slices.Equal(out.UnknownOverlap.Workers, []string{"fixer"}) || len(out.OverlapOverlayIDs) != 0 {
		t.Fatalf("unreadable older peer: overlap %v unknown %+v err %v", out.OverlapOverlayIDs, out.UnknownOverlap, err)
	}
}

type diskFullWorkspaceManager struct {
	*workspace.Manager
}

func (*diskFullWorkspaceManager) HoldSpaceReserve() bool { return false }

func TestStoppingDamagedWriteJobPreservesLaneFolderAndNextRoundContinues(t *testing.T) {
	for _, tc := range []struct {
		name     string
		edit     bool
		diskFull bool
	}{
		{name: "unchanged", edit: false, diskFull: false},
		{name: "with edits", edit: true, diskFull: false},
		{name: "with edits and disk full", edit: true, diskFull: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initial := map[string][]byte{
				"main.go": []byte("package main\nfunc a() {}\n"),
			}
			f := newRetainedLaneFixture(t, initial)
			r1 := f.startRound(t, "job-r1", true)
			laneRoot := r1.WorkspaceRoot
			wantContent := "package main\nfunc a() {}\n"
			if tc.edit {
				wantContent = "package main\nfunc a() { /* wip */ }\n"
				testutil.FailErr(t, "edit main.go", os.WriteFile(filepath.Join(laneRoot, "main.go"), []byte(wantContent), 0o644))
			}
			if tc.diskFull {
				f.queue.Branches.SetWorkerWorkspaceManager(&diskFullWorkspaceManager{Manager: f.manager})
			}

			// Corrupt the job's scope_json with valid JSON of invalid shape so reading it as an ordinary WorkerTask fails.
			_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET scope_json = '{"mode":123}' WHERE id = ?`, r1.ID)
			testutil.FailErr(t, "corrupt scope_json", err)

			testutil.FailErr(t, "cancel damaged job", f.queue.Cancel(t.Context(), r1.ID, nil))
			testutil.FailErr(t, "deliver canceled outcome", f.queue.MarkOutcomeDelivered(t.Context(), r1.ID))

			// Lane folder and any written changes must survive.
			if _, err := os.Stat(laneRoot); err != nil {
				t.Fatalf("lane folder %q was deleted: %v", laneRoot, err)
			}
			assertFileHolds(t, filepath.Join(laneRoot, "main.go"), wantContent)

			// Restore normal disk reserve for round 2 and verify it continues in the same lane folder.
			if tc.diskFull {
				f.queue.Branches.SetWorkerWorkspaceManager(f.manager)
			}
			r2 := f.startRound(t, "job-r2", false)
			if r2.WorkspaceRoot != laneRoot {
				t.Fatalf("round 2 workspace = %q, want same lane folder %q", r2.WorkspaceRoot, laneRoot)
			}
			assertFileHolds(t, filepath.Join(r2.WorkspaceRoot, "main.go"), wantContent)
		})
	}
}

func TestDeletedChatKeepsUndecidedChangesAfterRestart(t *testing.T) {
	for _, scenario := range []string{"stopped_with_changes", "earlier_round_undecided", "never_damaged_complete"} {
		for _, action := range []string{"preview", "promote", "reject"} {
			t.Run(scenario+"/"+action, func(t *testing.T) {
				ctx := t.Context()
				const origBody = "package main\nfunc a() {}\n"
				const editedBody = "package main\nfunc a() { /* kept */ }\n"
				f := newRetainedLaneFixture(t, map[string][]byte{"main.go": []byte(origBody)})

				r1 := f.startRound(t, "job-r1", true)
				testutil.FailErr(t, "edit main.go", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "main.go"), []byte(editedBody), 0o644))
				var targetJobID string
				switch scenario {
				case "stopped_with_changes":
					testutil.FailErr(t, "stop r1", f.queue.FinishCanceled(ctx, r1.ID, nil))
					testutil.FailErr(t, "deliver r1", f.queue.MarkOutcomeDelivered(ctx, r1.ID))
					targetJobID = r1.ID
				case "earlier_round_undecided":
					r1Done := f.completeRound(t, r1)
					targetJobID = r1Done.ID
					r2 := f.startRound(t, "job-r2", false)
					testutil.FailErr(t, "stop r2", f.queue.FinishCanceled(ctx, r2.ID, nil))
					testutil.FailErr(t, "deliver r2", f.queue.MarkOutcomeDelivered(ctx, r2.ID))
				case "never_damaged_complete":
					r1Done := f.completeRound(t, r1)
					targetJobID = r1Done.ID
				}

				// Delete the worker's child chat, closing the worker with chat_deleted.
				testutil.FailErr(t, "delete child chat", sessionstore.NewSQL(f.db).Sessions.Delete(ctx, "child"))

				// Restart engine on the same store.
				f.restartEngine(t)

				w, err := f.records.Worker(ctx, f.coord, f.workerID)
				testutil.FailErr(t, "load closed worker", err)
				if w.ClosedReason != workerrecords.CloseChatDeleted {
					t.Fatalf("closed_reason = %q, want %q", w.ClosedReason, workerrecords.CloseChatDeleted)
				}

				switch action {
				case "preview":
					prev, err := f.merge.PreviewForSession(ctx, "coord", targetJobID, "", nil)
					testutil.FailErr(t, "preview after chat deleted", err)
					if prev.Status != api.WorkerMergeStatusPending {
						t.Fatalf("preview status = %q, want pending", prev.Status)
					}
				case "promote":
					res, err := f.merge.PromoteOverlay(ctx, "coord", targetJobID, api.PromoteOverlayInput{})
					testutil.FailErr(t, "promote after chat deleted", err)
					if res.Status != api.WorkerMergeStatusMerged {
						t.Fatalf("promote status = %q, want merged", res.Status)
					}
					assertFileHolds(t, filepath.Join(f.source, "main.go"), editedBody)
				case "reject":
					out, err := f.merge.RejectOverlay(ctx, "coord", targetJobID, "discard changes")
					testutil.FailErr(t, "reject after chat deleted", err)
					if out.OverlayID != targetJobID {
						t.Fatalf("reject overlay_id = %q, want %q", out.OverlayID, targetJobID)
					}
					assertFileHolds(t, filepath.Join(f.source, "main.go"), origBody)
				}
			})
		}
	}
}

// A round whose starting state cannot be recorded gets no folder, and gets both
// once the state can be read.
func TestARoundIsNotBoundWithoutItsStart(t *testing.T) {
	f := newRetainedLaneFixture(t, map[string][]byte{"main.go": []byte("package main\n")})
	r1 := f.startRound(t, "job-r1", true)
	testutil.FailErr(t, "make the first edit", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "edit.txt"), []byte("first\n"), 0o644))
	f.completeRound(t, r1)

	claimed := f.claimRound(t, "job-r2", false)
	// A capture reads files whatever their mode, but not before it can record the
	// modes it changes for that.
	blocked := filepath.Join(enginepaths.MetaDirForBranchRoot(r1.WorkspaceRoot), enginepaths.WorkerLentModes.Name())
	testutil.FailErr(t, "block the capture", os.Mkdir(blocked, 0o700))
	branch, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), "job-r2")
	testutil.FailErr(t, "unblock the capture", os.Remove(blocked))
	if !errors.Is(err, errRoundStartUnread) || !executionErrorRetryable(err) {
		t.Fatalf("branch = %+v, err = %v, want an unread start another attempt can repair", branch, err)
	}
	job, found, err := f.queue.reads.ReadTask(t.Context(), "job-r2")
	if err != nil || !found || job.WorkspaceRoot != "" {
		t.Fatalf("a round without its start has folder %+v (found=%v err=%v)", job, found, err)
	}

	won, err := f.queue.Retry(t.Context(), claimed, errRoundStartUnread)
	if err != nil || !won {
		t.Fatalf("retry: won=%v err=%v", won, err)
	}
	branch, err = f.queue.Branches.ClaimWorkerBranch(t.Context(), "job-r2")
	testutil.FailErr(t, "claim the branch again", err)
	round, found, err := f.records.RoundByJob(t.Context(), "job-r2")
	if err != nil || !found || branch.WorkspaceRoot != r1.WorkspaceRoot {
		t.Fatalf("round = %+v (found=%v err=%v) in %s", round, found, err, branch.WorkspaceRoot)
	}
	if _, err := round.LiveStart(); err != nil {
		t.Fatalf("the bound round has no start: %v", err)
	}
}

type retainedLaneFixture struct {
	source     string
	roots      []projectroot.RootRef
	db         *db.Store
	queue      *SQLQueue
	promotions *PromotionStore
	manager    *workspace.Manager
	records    *workerrecords.Store
	lanes      *WorkerLanes
	merge      *MergeService
	coord      workerrecords.Actor
	workerID   string
	dataDir    string
}

func newRetainedLaneFixture(t *testing.T, initialFiles map[string][]byte) *retainedLaneFixture {
	t.Helper()
	source, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "eval source", err)
	for rel, data := range initialFiles {
		full := filepath.Join(source, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "seed "+rel, os.WriteFile(full, data, 0o644))
	}
	sqlDB := testdbfixture.Open(t, "retained-lane.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", source)
	roots := []projectroot.RootRef{{ID: "root-id", Label: "primary", Path: source, IsPrimary: true}}

	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
	testutil.FailErr(t, "insert child session", err)

	services := NewSQLServices(sqlDB, 4)
	q := services.Queue
	dataDir := testbaseline.DataDir(t, sqlDB)
	q.Branches.SetBaselineStore(sourceledger.New(sqlDB, filepath.Join(dataDir, "source-content"), sourceledger.Timing{}).Baselines)
	manager := workspace.NewManager(filepath.Join(dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(sqlDB)
	lanes := &WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(q.reads)}
	q.Branches.SetWorkerLanes(lanes)

	session.SetRoundCheckpoints(records.RoundByJob)
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create-worker"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)

	merge := &MergeService{
		Queue: services.Tasks, Branches: q.Branches, Store: services.Promotions,
		Sessions: services.Tasks, DataDir: dataDir, Workspace: manager, Lanes: lanes,
	}
	return &retainedLaneFixture{
		source: source, roots: roots, db: sqlDB, queue: q,
		promotions: services.Promotions, manager: manager, records: records,
		lanes: lanes, merge: merge, coord: coord, workerID: w.WorkerID, dataDir: dataDir,
	}
}

func (f *retainedLaneFixture) startRound(t *testing.T, jobID string, first bool) *api.WorkerTask {
	t.Helper()
	claimed := f.claimRound(t, jobID, first)
	branch, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), jobID)
	testutil.FailErr(t, "claim branch "+jobID, err)
	branch.ClaimToken = claimed.ClaimToken
	return branch
}

func (f *retainedLaneFixture) claimRound(t *testing.T, jobID string, first bool) *api.WorkerTask {
	t.Helper()
	_, err := f.queue.Enqueue(t.Context(), api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		WorkspacePath: f.source, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
		AgentType: "implementer", Prompt: "round " + jobID, Brief: "round " + jobID,
	})
	testutil.FailErr(t, "enqueue "+jobID, err)
	if first {
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, f.workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	} else {
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "start-" + jobID}, f.workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local", Instruction: "next " + jobID})
	}
	testutil.FailErr(t, "admit/start "+jobID, err)
	claimed, err := f.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim "+jobID, err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("claimed %+v, want %s", claimed, jobID)
	}
	return claimed
}

func (f *retainedLaneFixture) completeRound(t *testing.T, task *api.WorkerTask) *api.WorkerTask {
	t.Helper()
	won, err := f.queue.Complete(t.Context(), task, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete %s: won=%v err=%v", task.ID, won, err)
	}
	// The worker's next round starts once the coordinator has this outcome.
	testutil.FailErr(t, "deliver outcome "+task.ID, f.queue.MarkOutcomeDelivered(t.Context(), task.ID))
	done, ok := f.queue.reads.Get(task.ID)
	if !ok || done == nil {
		t.Fatalf("completed task %s missing", task.ID)
	}
	return done
}

func (f *retainedLaneFixture) restartEngine(t *testing.T) {
	t.Helper()
	nextMgr := workspace.NewManager(filepath.Join(f.dataDir, "worker-branches"), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	_, err := nextMgr.RecoverWorkerViews(t.Context())
	testutil.FailErr(t, "recover worker views after restart", err)
	f.manager = nextMgr
	f.queue.Branches.SetWorkerWorkspaceManager(nextMgr)
	f.lanes = &WorkerLanes{Lanes: workerlane.New(nextMgr, f.records), Records: f.records, State: workerlane.NewM14State(f.queue.reads)}
	f.queue.Branches.SetWorkerLanes(f.lanes)
	f.merge.Workspace = nextMgr
	f.merge.Lanes = f.lanes
}

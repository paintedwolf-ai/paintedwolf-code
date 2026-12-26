package worker

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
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
	q.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(views, records), Records: records, State: workerlane.NewM14State(q)})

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

	enqueue("job-1")
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-1"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit round 1", err)
	return claimedLane{queue: q, records: records, coord: coord, workerID: w.WorkerID, enqueue: enqueue, claim: claim}
}

// A write worker's rounds run in one lane: what a round left there, landed
// or not, is still there when the worker is sent back, and a job that runs no
// worker round keeps its own branch.
func TestWorkerRoundsShareTheirLaneThroughTheClaimPath(t *testing.T) {
	lane := newClaimedLane(t)
	first := lane.first
	won, err := lane.queue.Fail(t.Context(), first, os.ErrDeadlineExceeded)
	if err != nil || !won {
		t.Fatalf("fail round 1: won=%v err=%v", won, err)
	}
	if _, err := os.Stat(filepath.Join(first.WorkspaceRoot, "notes.txt")); err != nil {
		t.Fatalf("a failed round destroyed its worker's lane: %v", err)
	}

	lane.enqueue("job-2")
	_, err = lane.records.StartRound(t.Context(), lane.coord, workerrecords.Op{ID: "start-2"}, lane.workerID, workerrecords.RoundStart{JobID: "job-2", ExecutionTarget: "local", Instruction: "finish the fix"})
	testutil.FailErr(t, "start round 2", err)
	second := lane.claim("job-2")
	if second.WorkspaceRoot != first.WorkspaceRoot {
		t.Fatalf("round 2 moved the lane: %s -> %s", first.WorkspaceRoot, second.WorkspaceRoot)
	}
	if _, err := os.Stat(filepath.Join(second.WorkspaceRoot, "notes.txt")); err != nil {
		t.Fatalf("round 2 lost what round 1 left: %v", err)
	}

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
				_, err := q.db.ExecContext(ctx, "UPDATE workers SET criteria_json='[null]' WHERE id=?", lane.workerID)
				testutil.FailErr(t, "damage instructions", err)
				if restart {
					messages.Records = workerrecords.New(q.db)
				}
				read := func() workeroutcomes.ParentReading {
					t.Helper()
					r, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{ProjectID: task.ProjectID, CoordinatorSessionID: lane.coord.SessionID, WorkerEnabled: true, Ledger: q, BoundedLedger: q.ParentReads, Facts: workeroutcomes.WorkerFactsPort{Records: messages.Records}})
					testutil.FailErr(t, "parent wait", err)
					return r
				}
				if wait := read().WholeSetWait(""); wait.Satisfied || wait.InterruptReason != workeroutcomes.WaitInterruptNone {
					t.Fatalf("running damaged: %+v", wait)
				}
				frame, ok, err := messages.RoundFrame(ctx, child)
				var damage *workerrecords.InstructionDamage
				if ok || !errors.As(err, &damage) || damage.WorkerID != lane.workerID || frame.Ordinal != 0 {
					t.Fatalf("next frame=%+v ok=%v err=%v", frame, ok, err)
				}
				recorder := &frameFailures{}
				calls := 0
				frameErr := err
				poller := NewLocalWorkerPoller(q, scriptedExecutor{run: func() (api.WorkerResult, error) {
					calls++
					return api.WorkerResult{}, fmt.Errorf("assemble: %w", frameErr)
				}}, DefaultWorkersConfig(), recorder)
				poller.execute(ctx, task)
				if calls != 1 {
					t.Fatalf("execution count %d", calls)
				}
				testutil.FailErr(t, "pending delivery", poller.settlePending(ctx))
				final, found, err := q.ReadTask(ctx, task.ID)
				testutil.FailErr(t, "failed job", err)
				if !found || final.Status != api.WorkerStatusFailed || final.Error == "" || len(recorder.jobs) != 1 || recorder.jobs[0] != task.ID {
					t.Fatalf("job=%+v failures=%v", final, recorder.jobs)
				}
				r := read()
				if !r.WholeSetWait("").Satisfied || len(r.Workers) != 1 || r.Workers[0].State != workerstate.Recovering || r.Workers[0].Reason != workerstate.ReasonUnreadable || r.Workers[0].DeliveryOutstanding {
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

func setWorkerApplyManifestEntryHook(fn func(*checkpoint.Store, string, checkpoint.ManifestEntry, func() error) error) func() {
	var ptr *func(*checkpoint.Store, string, checkpoint.ManifestEntry, func() error) error
	if fn != nil {
		ptr = &fn
	}
	prev := session.ApplyManifestEntryHookForTest.Swap(ptr)
	return func() { session.ApplyManifestEntryHookForTest.Store(prev) }
}

func countWorkerSyncApplies(t *testing.T) *atomic.Int64 {
	t.Helper()
	var applied atomic.Int64
	restore := setWorkerApplyManifestEntryHook(func(_ *checkpoint.Store, _ string, _ checkpoint.ManifestEntry, apply func() error) error {
		applied.Add(1)
		return apply()
	})
	t.Cleanup(restore)
	return &applied
}

func newMergeServiceForFixture(t *testing.T, f *layeredWorkerFixture) *MergeService {
	t.Helper()
	return &MergeService{
		Queue:     f.queue,
		Branches:  f.queue.Branches,
		Store:     f.promotions,
		DataDir:   testbaseline.DataDir(t, f.db),
		Workspace: f.manager,
	}
}

func writeNChanges(t *testing.T, root string, prefix string, n int) {
	t.Helper()
	for i := range n {
		name := fmt.Sprintf("%s-%02d.txt", prefix, i)
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), []byte(fmt.Sprintf("content-%s-%d\n", prefix, i)), 0o644))
	}
}

func TestI6PreviewAndPromoteApplyZeroManifestEntries(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	completed := f.completeWithChange(t, task, func() {
		writeNChanges(t, task.WorkspaceRoot, "change", 8)
		testutil.FailErr(t, "remove gone.go", os.Remove(filepath.Join(task.WorkspaceRoot, "gone.go")))
	})
	_, manifest, hasCP, err := session.OpenTaskCheckpointStore(completed, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !hasCP || len(manifest.Entries) == 0 {
		t.Fatalf("expected published checkpoint with entries, hasCP=%v entries=%d", hasCP, len(manifest.Entries))
	}

	svc := newMergeServiceForFixture(t, f)
	applied := countWorkerSyncApplies(t)

	prev1, err := svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview 1", err)
	if prev1.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview 1 status = %s, want pending", prev1.Status)
	}
	if got := applied.Load(); got != 0 {
		t.Fatalf("preview 1 applied %d manifest entries, want 0", got)
	}

	prev2, err := svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview 2", err)
	if prev2.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview 2 status = %s, want pending", prev2.Status)
	}
	if got := applied.Load(); got != 0 {
		t.Fatalf("preview 2 applied %d manifest entries, want 0", got)
	}

	promoted, err := svc.PromoteOverlay(t.Context(), "", completed.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote", err)
	if promoted.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promote status = %s, want merged", promoted.Status)
	}
	if got := applied.Load(); got != 0 {
		t.Fatalf("preview+preview+promote applied %d manifest entries, want 0", got)
	}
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
				store, manifest, _, err := session.OpenTaskCheckpointStore(completed, "")
				testutil.FailErr(t, "open the result", err)
				if session.ResultUnreadable(completed.ID) {
					t.Fatal("a sound result counts as damaged")
				}
				damage(t, store, manifest)
				if folderGone {
					testutil.FailErr(t, "remove the folder", os.RemoveAll(completed.WorkspaceRoot))
				}
				svc := newMergeServiceForFixture(t, f)
				svc.Sessions = f.queue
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
				after, ok := f.queue.Get(completed.ID)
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

func TestI6ClearMarkForcesExactRebuildThenSkips(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	completed := f.completeWithChange(t, task, func() {
		writeNChanges(t, task.WorkspaceRoot, "clear", 5)
	})
	_, manifest, hasCP, err := session.OpenTaskCheckpointStore(completed, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !hasCP || len(manifest.Entries) == 0 {
		t.Fatalf("expected published checkpoint, hasCP=%v entries=%d", hasCP, len(manifest.Entries))
	}

	testutil.FailErr(t, "clear mark", session.ClearWorkspaceCheckpointMark(completed))

	svc := newMergeServiceForFixture(t, f)
	applied := countWorkerSyncApplies(t)

	_, err = svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview after clear", err)
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("preview after clear applied %d entries, want exact manifest count %d", got, len(manifest.Entries))
	}

	applied.Store(0)
	_, err = svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "second preview after clear", err)
	if got := applied.Load(); got != 0 {
		t.Fatalf("second preview applied %d entries, want 0", got)
	}
}

func TestI6SecondRoundClaimClearsMarkAndCompleteMarksNewCheckpoint(t *testing.T) {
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
	manager := workspace.NewManager(branches, platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	q.Branches.SetWorkerWorkspaceManager(manager)
	records := workerrecords.New(sqlDB)
	q.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(q)})

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)

	enqueueAndClaim := func(id string, admit func()) *api.WorkerTask {
		t.Helper()
		_, err := q.Enqueue(t.Context(), api.WorkerTask{ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
			WorkspacePath: dir, WorkspaceRootID: "root-id", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
			AgentType: "implementer", Prompt: "round " + id, Brief: "round " + id,
		})
		testutil.FailErr(t, "enqueue "+id, err)
		admit()
		next, err := q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim "+id, err)
		branch, err := q.Branches.ClaimWorkerBranch(t.Context(), id)
		testutil.FailErr(t, "branch "+id, err)
		branch.ClaimToken = next.ClaimToken
		return branch
	}

	// Round 1: write, complete (kept/published checkpoint), verify marked.
	r1 := enqueueAndClaim("job-r1", func() {
		_, err := records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "admit-r1"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-r1", ExecutionTarget: "local"})
		testutil.FailErr(t, "admit r1", err)
	})
	testutil.FailErr(t, "write r1", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "r1.txt"), []byte("round-1\n"), 0o644))
	won, err := q.Complete(t.Context(), r1, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete r1: won=%v err=%v", won, err)
	}
	_, cp1, ok := workspace.BranchCheckpoint(r1.WorkspaceRoot)
	if !ok || cp1 == "" {
		t.Fatal("round 1 did not publish a checkpoint")
	}
	svc := &MergeService{
		Queue: q, Branches: q.Branches, Store: services.Promotions,
		DataDir: testbaseline.DataDir(t, sqlDB), Workspace: manager,
	}
	applied := countWorkerSyncApplies(t)
	testutil.FailErr(t, "sync r1 skips when marked", session.SyncTaskCheckpointToWorkspace(r1, svc.taskRootRefs(t.Context(), r1)))
	if got := applied.Load(); got != 0 {
		t.Fatalf("round 1 sync after completion applied %d entries, want 0", got)
	}

	// Round 2 on the same lane: ClaimWorkerBranch must clear cp1's mark BEFORE the worker writes.
	r2 := enqueueAndClaim("job-r2", func() {
		_, err := records.StartRound(t.Context(), coord, workerrecords.Op{ID: "start-r2"}, w.WorkerID, workerrecords.RoundStart{
			JobID: "job-r2", ExecutionTarget: "local", Instruction: "round 2",
		})
		testutil.FailErr(t, "start r2", err)
	})
	if r2.WorkspaceRoot != r1.WorkspaceRoot {
		t.Fatalf("round 2 moved lane: %s -> %s", r1.WorkspaceRoot, r2.WorkspaceRoot)
	}
	// Proving cp1's mark was cleared by ClaimWorkerBranch: a sync for cp1 must apply entries now.
	applied.Store(0)
	testutil.FailErr(t, "sync after r2 claim rebuilds", session.SyncTaskCheckpointToWorkspace(r1, svc.taskRootRefs(t.Context(), r1)))
	if got := applied.Load(); got == 0 {
		t.Fatal("ClaimWorkerBranch for round 2 failed to clear round 1's checkpoint mark")
	}
	// Re-clear mark as round 2 writes and completes.
	testutil.FailErr(t, "clear before r2 write", session.ClearWorkspaceCheckpointMark(r2))

	// Complete round 2 -> marks cp2 -> preview applies 0 entries.
	testutil.FailErr(t, "write r2", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "r2.txt"), []byte("round-2\n"), 0o644))
	won, err = q.Complete(t.Context(), r2, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete r2: won=%v err=%v", won, err)
	}
	_, cp2, ok := workspace.BranchCheckpoint(r2.WorkspaceRoot)
	if !ok || cp2 == "" || cp2 == cp1 {
		t.Fatalf("round 2 checkpoint = %q (cp1=%q, ok=%v)", cp2, cp1, ok)
	}
	_, manifest, _, err := session.OpenTaskCheckpointStore(r2, cp2)
	testutil.FailErr(t, "open round 2's result", err)
	held := map[string]bool{}
	for _, entry := range manifest.Entries {
		held[entry.Path.Rel] = true
	}
	if !held["r1.txt"] || !held["r2.txt"] {
		t.Fatalf("round 2's result holds %v, want what both rounds changed", held)
	}

	applied.Store(0)
	prev, err := svc.PreviewForSession(t.Context(), "coord", r2.ID, "", nil)
	testutil.FailErr(t, "preview r2", err)
	if prev.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview r2 status = %s, want pending", prev.Status)
	}
	if got := applied.Load(); got != 0 {
		t.Fatalf("preview r2 applied %d entries, want 0", got)
	}
}

func TestI6WorkspaceRemovedOrRecreatedBehindHostForcesRebuild(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	completed := f.completeWithChange(t, task, func() {
		writeNChanges(t, task.WorkspaceRoot, "gone-dir", 4)
	})
	_, manifest, hasCP, err := session.OpenTaskCheckpointStore(completed, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !hasCP {
		t.Fatal("expected checkpoint")
	}

	svc := newMergeServiceForFixture(t, f)
	applied := countWorkerSyncApplies(t)

	// Subcase 1: directory removed behind host's back.
	testutil.FailErr(t, "remove workspace", os.RemoveAll(completed.WorkspaceRoot))
	_, err = svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview after removal", err)
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("preview after removal applied %d entries, want %d", got, len(manifest.Entries))
	}
	applied.Store(0)
	_, err = svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "second preview after removal", err)
	if got := applied.Load(); got != 0 {
		t.Fatalf("second preview after removal applied %d entries, want 0", got)
	}

	// Subcase 2: directory removed and recreated at the exact same path.
	testutil.FailErr(t, "remove for recreate", os.RemoveAll(completed.WorkspaceRoot))
	testutil.FailErr(t, "recreate at same path", os.MkdirAll(completed.WorkspaceRoot, 0o755))
	applied.Store(0)
	_, err = svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview after recreate", err)
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("preview after recreate applied %d entries, want %d", got, len(manifest.Entries))
	}
	applied.Store(0)
	_, err = svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "second preview after recreate", err)
	if got := applied.Load(); got != 0 {
		t.Fatalf("second preview after recreate applied %d entries, want 0", got)
	}
}

type mergeAssessmentSig struct {
	status    api.WorkerMergeStatus
	paths     []string
	clean     []string
	changed   []string
	applied   []string
	conflicts []string
}

func previewAssessmentSignature(res api.WorkerMergeResult) mergeAssessmentSig {
	conflicts := make([]string, 0, len(res.Conflicts))
	for _, c := range res.Conflicts {
		conflicts = append(conflicts, c.Path+":"+string(c.Reason))
	}
	return mergeAssessmentSig{
		status:    res.Status,
		paths:     res.Paths,
		clean:     res.CleanPaths,
		changed:   res.ChangedPaths,
		applied:   res.Applied,
		conflicts: conflicts,
	}
}

func TestI6PropertyPreviewAssessmentMatchesForcedFullSync(t *testing.T) {
	for seed := uint64(1); seed <= 4; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, seed*31+7))
			f := newLayeredWorkerFixture(t, nil)
			svc := newMergeServiceForFixture(t, f)

			var active *api.WorkerTask
			startNewWorker := func(step int) {
				t.Helper()
				task := f.claim(t)
				active = f.completeWithChange(t, task, func() {
					n := 1 + rng.IntN(4)
					writeNChanges(t, task.WorkspaceRoot, fmt.Sprintf("s%d-w%d", seed, step), n)
				})
			}
			startNewWorker(0)

			for step := 1; step <= 8; step++ {
				op := rng.IntN(7)
				switch op {
				case 0, 1: // preview and assert equivalence to forced full sync
					fast, err := svc.PreviewForSession(t.Context(), "", active.ID, "", nil)
					testutil.FailErr(t, fmt.Sprintf("step %d fast preview", step), err)

					testutil.FailErr(t, "clear mark", session.ClearWorkspaceCheckpointMark(active))
					forced, err := svc.PreviewForSession(t.Context(), "", active.ID, "", nil)
					testutil.FailErr(t, fmt.Sprintf("step %d forced preview", step), err)

					sigFast := previewAssessmentSignature(fast)
					sigForced := previewAssessmentSignature(forced)
					if !reflect.DeepEqual(sigFast, sigForced) {
						t.Fatalf("step %d assessment mismatch:\nfast:   %+v\nforced: %+v", step, sigFast, sigForced)
					}
				case 2: // simulate restart with workspace removed
					testutil.FailErr(t, "remove ws", os.RemoveAll(active.WorkspaceRoot))
				case 3: // simulate workspace recreated empty at same path
					testutil.FailErr(t, "remove ws for recreate", os.RemoveAll(active.WorkspaceRoot))
					testutil.FailErr(t, "recreate ws", os.MkdirAll(active.WorkspaceRoot, 0o755))
				case 4: // simulate partial sync failure after clearing mark
					testutil.FailErr(t, "clear mark", session.ClearWorkspaceCheckpointMark(active))
					errInjected := errors.New("partial sync fault")
					var calls atomic.Int64
					restore := setWorkerApplyManifestEntryHook(func(_ *checkpoint.Store, _ string, _ checkpoint.ManifestEntry, apply func() error) error {
						if calls.Add(1) == 1 {
							return apply()
						}
						return errInjected
					})
					_ = session.SyncTaskCheckpointToWorkspace(active, svc.taskRootRefs(t.Context(), active))
					restore()
				case 5: // promote current worker and claim/complete a new one
					promoted, err := svc.PromoteOverlay(t.Context(), "", active.ID, api.PromoteOverlayInput{})
					testutil.FailErr(t, fmt.Sprintf("step %d promote", step), err)
					if promoted.Status != api.WorkerMergeStatusMerged {
						t.Fatalf("step %d promote status = %s", step, promoted.Status)
					}
					startNewWorker(step)
				case 6: // claim and complete a fresh worker
					startNewWorker(step)
				}
			}
		})
	}
}

func TestI6ClaimRefusesMutationOnNonENOENTInvalidationFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permission checks")
	}
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	completed := f.completeWithChange(t, task, func() {
		writeNChanges(t, task.WorkspaceRoot, "inval-claim", 2)
	})
	_, manifest, hasCP, err := session.OpenTaskCheckpointStore(completed, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !hasCP {
		t.Fatal("expected published checkpoint")
	}
	svc := newMergeServiceForFixture(t, f)
	applied := countWorkerSyncApplies(t)
	testutil.FailErr(t, "sync skips when marked", session.SyncTaskCheckpointToWorkspace(completed, svc.taskRootRefs(t.Context(), completed)))
	if got := applied.Load(); got != 0 {
		t.Fatalf("expected completed workspace to be marked (applied %d entries)", got)
	}

	markDir := filepath.Join(filepath.Dir(session.CheckpointStoreDirForTask(completed)), "workspace-marks")
	testutil.FailErr(t, "chmod mark dir read-only", os.Chmod(markDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(markDir, 0o700) })

	if _, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), completed.ID); !errors.Is(err, ErrWorkerBranchClaimFailed) {
		t.Fatalf("ClaimWorkerBranch error = %v, want ErrWorkerBranchClaimFailed", err)
	}

	// Restore mark dir perms: old mark must still be unusable (sync forces full rebuild) and claim succeeds.
	testutil.FailErr(t, "restore mark dir perms", os.Chmod(markDir, 0o700))
	applied.Store(0)
	testutil.FailErr(t, "sync after failed clear rebuilds", session.SyncTaskCheckpointToWorkspace(completed, svc.taskRootRefs(t.Context(), completed)))
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("sync after failed clear applied %d entries, want full rebuild %d", got, len(manifest.Entries))
	}
	if _, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), completed.ID); err != nil {
		t.Fatalf("ClaimWorkerBranch after restoring perms: %v", err)
	}
}

// TestOverlayStackCrossPRInteractions exercises #3273 (bounded promotion text),
// #3274 (syntax refusal counts + drop offer), #3275 (workspace reuse + fallback
// rebuild after workspace state change), and #3277 (honest folder drop) together
// through the real preview -> refusal -> workspace change -> drop-and-promote flow.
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
	_, manifest, hasCP, err := session.OpenTaskCheckpointStore(completed, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !hasCP || len(manifest.Entries) == 0 {
		t.Fatalf("expected published checkpoint, hasCP=%v entries=%d", hasCP, len(manifest.Entries))
	}

	svc := newMergeServiceForFixture(t, f)
	applied := countWorkerSyncApplies(t)

	// 1. Preview reuses marked checkpoint workspace (#3275: 0 manifest entries applied).
	prev, err := svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	if prev.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview status = %s, want pending", prev.Status)
	}
	if got := applied.Load(); got != 0 {
		t.Fatalf("preview applied %d manifest entries, want 0", got)
	}

	// 2. Promote without drop hits #3274 syntax refusal even alongside #3273 large file;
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

	// 3. Mutate workspace state between preview and promote (recreate empty dir at same path);
	// #3275 must detect stale identity and fall back to rebuilding every manifest entry.
	testutil.FailErr(t, "remove ws", os.RemoveAll(completed.WorkspaceRoot))
	testutil.FailErr(t, "recreate ws", os.MkdirAll(completed.WorkspaceRoot, 0o755))
	applied.Store(0)

	// 4. Retry promote with honest folder drop (#3277) for "build":
	// fallback rebuild runs (#3275), build/ is honestly dropped (#3277),
	// main.go + assets/big.txt land on primary, and OverlayPromotion stays bounded (#3273).
	promoted, err := svc.PromoteOverlay(t.Context(), "", completed.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{
			{Path: "build", Action: api.WorkerPromoteResolutionActionDrop},
		},
	})
	testutil.FailErr(t, "promote with drop after workspace recreate", err)
	if promoted.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promote status = %s, want merged", promoted.Status)
	}
	if got := applied.Load(); got != int64(len(manifest.Entries)) {
		t.Fatalf("fallback rebuild applied %d entries, want exact manifest count %d", got, len(manifest.Entries))
	}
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

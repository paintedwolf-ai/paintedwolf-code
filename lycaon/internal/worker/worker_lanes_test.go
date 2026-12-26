package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// A write worker's rounds run in one lane: what a round left there, landed
// or not, is still there when the worker is sent back, and a job that runs no
// worker round keeps its own branch.
func TestWorkerRoundsShareTheirLaneThroughTheClaimPath(t *testing.T) {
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
	q.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(q.reads)})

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
	first := claim("job-1")
	testutil.FailErr(t, "leave notes", os.WriteFile(filepath.Join(first.WorkspaceRoot, "notes.txt"), []byte("found the encoder\n"), 0o644))
	won, err := q.Fail(t.Context(), first, os.ErrDeadlineExceeded)
	if err != nil || !won {
		t.Fatalf("fail round 1: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "mark job-1 delivered", q.MarkOutcomeDelivered(t.Context(), "job-1"))
	if _, err := os.Stat(filepath.Join(first.WorkspaceRoot, "notes.txt")); err != nil {
		t.Fatalf("a failed round destroyed its worker's lane: %v", err)
	}

	enqueue("job-2")
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "start-2"}, w.WorkerID, workerrecords.RoundSpec{JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "finish the fix"})
	testutil.FailErr(t, "start round 2", err)
	second := claim("job-2")
	if second.WorkspaceRoot != first.WorkspaceRoot {
		t.Fatalf("round 2 moved the lane: %s -> %s", first.WorkspaceRoot, second.WorkspaceRoot)
	}
	if _, err := os.Stat(filepath.Join(second.WorkspaceRoot, "notes.txt")); err != nil {
		t.Fatalf("round 2 lost what round 1 left: %v", err)
	}

	enqueue("job-solo")
	solo := claim("job-solo")
	if solo.WorkspaceRoot == first.WorkspaceRoot {
		t.Fatal("a job outside any worker round took the worker's lane")
	}
}

func newMergeServiceForFixture(t *testing.T, f *layeredWorkerFixture) *MergeService {
	t.Helper()
	return &MergeService{
		Queue:     f.queue.reads,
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

	prev1, err := svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview 1", err)
	if prev1.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview 1 status = %s, want pending", prev1.Status)
	}

	prev2, err := svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview 2", err)
	if prev2.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview 2 status = %s, want pending", prev2.Status)
	}

	promoted, err := svc.PromoteOverlay(t.Context(), "", completed.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote", err)
	if promoted.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promote status = %s, want merged", promoted.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "change-00.txt"), "content-change-0\n")
	if _, err := os.Lstat(filepath.Join(f.source, "gone.go")); !os.IsNotExist(err) {
		t.Fatalf("gone.go still exists after promote: %v", err)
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

	_, err = svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview after clear", err)

	_, err = svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "second preview after clear", err)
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
	q.Branches.SetWorkerLanes(&WorkerLanes{Lanes: workerlane.New(manager, records), Records: records, State: workerlane.NewM14State(q.reads)})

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
		Queue: q.reads, Branches: q.Branches, Store: services.Promotions,
		DataDir: testbaseline.DataDir(t, sqlDB), Workspace: manager,
	}

	// Round 2 on the same lane: ClaimWorkerBranch must clear cp1's mark BEFORE the worker writes.
	testutil.FailErr(t, "mark r1 delivered", q.MarkOutcomeDelivered(t.Context(), r1.ID))
	r2 := enqueueAndClaim("job-r2", func() {
		_, err := records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "start-r2"}, w.WorkerID, workerrecords.RoundSpec{
			JobID: "job-r2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "round 2",
		})
		testutil.FailErr(t, "start r2", err)
	})
	if r2.WorkspaceRoot != r1.WorkspaceRoot {
		t.Fatalf("round 2 moved lane: %s -> %s", r1.WorkspaceRoot, r2.WorkspaceRoot)
	}

	// Complete round 2 -> marks cp2 -> preview succeeds from sealed checkpoint.
	testutil.FailErr(t, "write r2", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "r2.txt"), []byte("round-2\n"), 0o644))
	won, err = q.Complete(t.Context(), r2, api.WorkerResult{Status: "complete"})
	if err != nil || !won {
		t.Fatalf("complete r2: won=%v err=%v", won, err)
	}
	_, cp2, ok := workspace.BranchCheckpoint(r2.WorkspaceRoot)
	if !ok || cp2 == "" || cp2 == cp1 {
		t.Fatalf("round 2 checkpoint = %q (cp1=%q, ok=%v)", cp2, cp1, ok)
	}

	prev, err := svc.PreviewForSession(t.Context(), "coord", r2.ID, "", nil)
	testutil.FailErr(t, "preview r2", err)
	if prev.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview r2 status = %s, want pending", prev.Status)
	}
}

func TestI6WorkspaceRemovedOrRecreatedBehindHostForcesRebuild(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	completed := f.completeWithChange(t, task, func() {
		writeNChanges(t, task.WorkspaceRoot, "gone-dir", 4)
	})
	_, _, hasCP, err := session.OpenTaskCheckpointStore(completed, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !hasCP {
		t.Fatal("expected checkpoint")
	}

	svc := newMergeServiceForFixture(t, f)

	// Subcase 1: directory removed behind host's back; preview reads the sealed
	// checkpoint directly without recreating or writing into the workspace.
	testutil.FailErr(t, "remove workspace", os.RemoveAll(completed.WorkspaceRoot))
	_, err = svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview after removal", err)
	if _, statErr := os.Lstat(completed.WorkspaceRoot); !os.IsNotExist(statErr) {
		t.Fatalf("preview recreated removed workspace: err=%v", statErr)
	}

	// Subcase 2: directory recreated empty at the exact same path; preview still
	// reads the sealed checkpoint without writing into the workspace.
	testutil.FailErr(t, "recreate at same path", os.MkdirAll(completed.WorkspaceRoot, 0o755))
	_, err = svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview after recreate", err)
	entries, readErr := os.ReadDir(completed.WorkspaceRoot)
	testutil.FailErr(t, "readdir recreated workspace", readErr)
	if len(entries) != 0 {
		t.Fatalf("preview wrote %d entries into recreated workspace, want 0", len(entries))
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
				case 4: // simulate workspace mutated behind host's back after clearing mark
					testutil.FailErr(t, "clear mark", session.ClearWorkspaceCheckpointMark(active))
					testutil.FailErr(t, "recreate ws", os.MkdirAll(active.WorkspaceRoot, 0o755))
					testutil.FailErr(t, "write stray file", os.WriteFile(filepath.Join(active.WorkspaceRoot, "stray.txt"), []byte("unsealed\n"), 0o644))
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
	_, _, hasCP, err := session.OpenTaskCheckpointStore(completed, "")
	testutil.FailErr(t, "open checkpoint", err)
	if !hasCP {
		t.Fatal("expected published checkpoint")
	}

	markDir := filepath.Join(filepath.Dir(session.CheckpointStoreDirForTask(completed)), "workspace-marks")
	testutil.FailErr(t, "chmod mark dir read-only", os.Chmod(markDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(markDir, 0o700) })

	if _, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), completed.ID); !errors.Is(err, ErrWorkerBranchClaimFailed) {
		t.Fatalf("ClaimWorkerBranch error = %v, want ErrWorkerBranchClaimFailed", err)
	}

	// Restore mark dir perms: claim succeeds.
	testutil.FailErr(t, "restore mark dir perms", os.Chmod(markDir, 0o700))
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

	// 1. Preview reads sealed checkpoint directly without mutating the workspace.
	prev, err := svc.PreviewForSession(t.Context(), "", completed.ID, "", nil)
	testutil.FailErr(t, "preview", err)
	if prev.Status != api.WorkerMergeStatusPending {
		t.Fatalf("preview status = %s, want pending", prev.Status)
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
	// promote still reads the sealed checkpoint without writing into the workspace.
	testutil.FailErr(t, "remove ws", os.RemoveAll(completed.WorkspaceRoot))
	testutil.FailErr(t, "recreate ws", os.MkdirAll(completed.WorkspaceRoot, 0o755))

	// 4. Retry promote with honest folder drop (#3277) for "build":
	// build/ is honestly dropped (#3277), main.go + assets/big.txt land on primary,
	// and OverlayPromotion stays bounded (#3273).
	promoted, err := svc.PromoteOverlay(t.Context(), "", completed.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{
			{Path: "build", Action: api.WorkerPromoteResolutionActionDrop},
		},
	})
	testutil.FailErr(t, "promote with drop after workspace recreate", err)
	if promoted.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("promote status = %s, want merged", promoted.Status)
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

type workspaceSnapshot map[string]workspaceEntry

type workspaceEntry struct {
	mode       fs.FileMode
	content    []byte
	linkTarget string
}

func snapshotWorkingFiles(t *testing.T, root string) workspaceSnapshot {
	t.Helper()
	snap := make(workspaceSnapshot)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == root {
			return nil
		}
		if d.Name() == ".git" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		entry := workspaceEntry{mode: info.Mode()}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			entry.linkTarget = target
		case info.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			entry.content = data
		}
		snap[rel] = entry
		return nil
	})
	testutil.FailErr(t, "snapshot working files "+root, err)
	return snap
}

func snapshotWorkspaceTree(t *testing.T, root string) workspaceSnapshot {
	t.Helper()
	snap := make(workspaceSnapshot)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		entry := workspaceEntry{mode: info.Mode()}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			entry.linkTarget = target
		case info.Mode().IsRegular():
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			entry.content = raw
		}
		snap[rel] = entry
		return nil
	})
	testutil.FailErr(t, "snapshot workspace", err)
	return snap
}

func assertTreeByteIdentical(t *testing.T, label string, before, after workspaceSnapshot) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("%s: entry count changed %d -> %d (want=%v got=%v)", label, len(before), len(after), slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
	}
	for rel, b := range before {
		a, ok := after[rel]
		if !ok {
			t.Fatalf("%s: path %q vanished", label, rel)
		}
		if a.mode != b.mode || a.linkTarget != b.linkTarget || !bytes.Equal(a.content, b.content) {
			t.Fatalf("%s: path %q mutated (mode %v->%v, link %q->%q, bytes %d->%d)",
				label, rel, b.mode, a.mode, b.linkTarget, a.linkTarget, len(b.content), len(a.content))
		}
	}
}

type retainedLaneFixture struct {
	source     string
	extraRoot  string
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

func newRetainedLaneFixture(t *testing.T, initialFiles map[string][]byte, multiRoot bool) *retainedLaneFixture {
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

	var extraRoot string
	if multiRoot {
		extraRoot, err = filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "eval extra root", err)
		testutil.FailErr(t, "seed extra root", os.WriteFile(filepath.Join(extraRoot, "extra.txt"), []byte("extra-v0\n"), 0o644))
		testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "extra-id", extraRoot)
		roots = append(roots, projectroot.RootRef{ID: "extra-id", Label: "extra", Path: extraRoot, IsPrimary: false})
	}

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

	session.SetRoundCheckpoints(func(jobID string) (string, bool) {
		r, ok, rErr := records.RoundByJob(context.Background(), jobID)
		if rErr != nil || !ok {
			return "", false
		}
		return r.CheckpointID, r.CheckpointID != ""
	})
	t.Cleanup(func() { session.SetRoundCheckpoints(nil) })

	coord := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create-worker"}, workerrecords.WorkerSpec{
		Name: "fixer", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child",
	})
	testutil.FailErr(t, "create worker", err)

	var projects ProjectStore
	if multiRoot {
		projects = project.NewSQLRegistry(sqlDB)
		q.Branches.SetProjectStore(projects)
	}

	merge := &MergeService{
		Queue: services.Tasks, Branches: q.Branches, Store: services.Promotions,
		Sessions: services.Tasks, DataDir: dataDir, Workspace: manager, Lanes: lanes, Projects: projects,
	}
	return &retainedLaneFixture{
		source: source, extraRoot: extraRoot, roots: roots, db: sqlDB, queue: q,
		promotions: services.Promotions, manager: manager, records: records,
		lanes: lanes, merge: merge, coord: coord, workerID: w.WorkerID, dataDir: dataDir,
	}
}

func (f *retainedLaneFixture) startRound(t *testing.T, jobID string, first bool) *api.WorkerTask {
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
	branch, err := f.queue.Branches.ClaimWorkerBranch(t.Context(), jobID)
	testutil.FailErr(t, "claim branch "+jobID, err)
	branch.ClaimToken = claimed.ClaimToken
	return branch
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

// Invariant I10: preview, review, failed landing, successful landing, and
// recovery from an interrupted landing of an earlier result leave the running
// round's workspace byte-identical, including uncheckpointed edits, deleted and
// renamed paths, binary files, multiple roots, and a missing checkpoint mark.
func TestI10EarlierResultOperationsNeverWriteRunningWorkspace(t *testing.T) {
	t.Run("single-root full lifecycle", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"main.go":    []byte("package main\nfunc a() {}\n"),
			"keep.txt":   []byte("keep-v0\n"),
			"delete.txt": []byte("delete-v0\n"),
			"rename.txt": []byte("rename-v0\n"),
		}, false)

		// Round 1 makes changes and delivers.
		r1 := f.startRound(t, "job-r1", true)
		testutil.FailErr(t, "r1 main.go", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "main.go"), []byte("package main\nfunc a() { /* r1 */ }\n"), 0o644))
		testutil.FailErr(t, "r1 bin", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "data.bin"), []byte{0x00, 0x01, 0x02, 0xff}, 0o644))
		r1Done := f.completeRound(t, r1)

		// Round 2 starts on the same retained lane and makes uncheckpointed edits:
		// edits main.go, writes new binary bytes, deletes delete.txt, renames rename.txt.
		r2 := f.startRound(t, "job-r2", false)
		if r2.WorkspaceRoot != r1.WorkspaceRoot {
			t.Fatalf("round 2 moved lane: %s -> %s", r1.WorkspaceRoot, r2.WorkspaceRoot)
		}
		testutil.FailErr(t, "r2 edit main.go", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "main.go"), []byte("package main\nfunc a() { /* r2-wip */ }\n"), 0o644))
		testutil.FailErr(t, "r2 edit bin", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "data.bin"), []byte{0xde, 0xad, 0xbe, 0xef, 0x00}, 0o644))
		testutil.FailErr(t, "r2 delete", os.Remove(filepath.Join(r2.WorkspaceRoot, "delete.txt")))
		testutil.FailErr(t, "r2 rename", os.Rename(filepath.Join(r2.WorkspaceRoot, "rename.txt"), filepath.Join(r2.WorkspaceRoot, "renamed.txt")))
		testutil.FailErr(t, "r2 scratch", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "wip.tmp"), []byte("uncheckpointed\n"), 0o644))
		// Clear checkpoint mark to ensure a missing mark does not trigger workspace rehydration.
		testutil.FailErr(t, "clear mark", session.ClearWorkspaceCheckpointMark(r1Done))

		before := snapshotWorkspaceTree(t, r2.WorkspaceRoot)

		// 1. Preview of Round 1.
		prev, err := f.merge.PreviewForSession(t.Context(), "coord", r1Done.ID, "", nil)
		testutil.FailErr(t, "preview r1", err)
		if prev.Status != api.WorkerMergeStatusPending {
			t.Fatalf("preview r1 status = %s", prev.Status)
		}
		assertTreeByteIdentical(t, "after preview", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		// 2. Review inspection of Round 1.
		_, err = session.InspectOverlayChanges(t.Context(), r1Done, f.roots, "")
		testutil.FailErr(t, "inspect changes r1", err)
		_, err = session.InspectOverlayChangedEntries(t.Context(), r1Done, f.roots, "")
		testutil.FailErr(t, "inspect entries r1", err)
		assertTreeByteIdentical(t, "after review inspection", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		// 3. Failed landing of Round 1 (injected SQL commit fault).
		_, err = f.db.ExecContext(t.Context(), `CREATE TRIGGER fail_r1_commit BEFORE UPDATE OF merge_status ON worker_jobs WHEN NEW.merge_status='merged' BEGIN SELECT RAISE(ABORT, 'injected'); END`)
		testutil.FailErr(t, "install fault trigger", err)
		if _, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{}); err == nil {
			t.Fatal("expected failed promote under fault trigger")
		}
		_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER fail_r1_commit`)
		testutil.FailErr(t, "drop fault trigger", err)
		assertTreeByteIdentical(t, "after failed landing", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		// 4. Recovery from an interrupted landing of Round 1.
		hook := &stackedPromotionHook{crash: true}
		f.merge.Scans = hook
		crashDuring(t, func() { _, _ = f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{}) })
		hook.crash = false
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, r1Done.ID)
		testutil.FailErr(t, "expire lease", err)
		testutil.FailErr(t, "recover orphaned apply", f.merge.RecoverOrphanedMergeApplies(t.Context()))
		assertTreeByteIdentical(t, "after interrupted landing recovery", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		// 5. Successful landing of Round 1 while Round 2 is still running.
		f.merge.Scans = nil
		promoted, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote r1 while r2 running", err)
		if promoted.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("promote r1 status = %s, want merged", promoted.Status)
		}
		assertTreeByteIdentical(t, "after successful landing", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		// Project received Round 1's sealed changes (not Round 2's WIP).
		assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main\nfunc a() { /* r1 */ }\n")
		gotBin, err := os.ReadFile(filepath.Join(f.source, "data.bin"))
		testutil.FailErr(t, "read project data.bin", err)
		if !bytes.Equal(gotBin, []byte{0x00, 0x01, 0x02, 0xff}) {
			t.Fatalf("project data.bin = %x, want r1 bytes", gotBin)
		}
		// RefreshIdle must refuse while Round 2 is unsettled.
		refreshed, err := f.lanes.Refresh(t.Context(), r1Done, f.roots)
		testutil.FailErr(t, "refresh while unsettled", err)
		if refreshed {
			t.Fatal("RefreshIdle refreshed the lane while round 2 was unsettled")
		}
		assertTreeByteIdentical(t, "after refused refresh", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))
	})

	t.Run("multi-root isolation", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"main.go": []byte("package main\n"),
		}, true)
		r1 := f.startRound(t, "job-mr1", true)
		primarySub, err := projectroot.BranchDirForID("root-id")
		testutil.FailErr(t, "primary branch dir", err)
		extraSub, err := projectroot.BranchDirForID("extra-id")
		testutil.FailErr(t, "extra branch dir", err)
		testutil.FailErr(t, "r1 primary edit", os.WriteFile(filepath.Join(r1.WorkspaceRoot, primarySub, "main.go"), []byte("package main // r1\n"), 0o644))
		testutil.FailErr(t, "r1 extra edit", os.WriteFile(filepath.Join(r1.WorkspaceRoot, extraSub, "extra.txt"), []byte("extra-r1\n"), 0o644))
		r1Done := f.completeRound(t, r1)

		r2 := f.startRound(t, "job-mr2", false)
		testutil.FailErr(t, "r2 primary wip", os.WriteFile(filepath.Join(r2.WorkspaceRoot, primarySub, "main.go"), []byte("package main // r2-wip\n"), 0o644))
		testutil.FailErr(t, "r2 extra wip", os.WriteFile(filepath.Join(r2.WorkspaceRoot, extraSub, "extra.txt"), []byte("extra-r2-wip\n"), 0o644))
		testutil.FailErr(t, "clear mark", session.ClearWorkspaceCheckpointMark(r1Done))

		before := snapshotWorkspaceTree(t, r2.WorkspaceRoot)
		_, err = f.merge.PreviewForSession(t.Context(), "coord", r1Done.ID, "", nil)
		testutil.FailErr(t, "preview multi-root r1", err)
		assertTreeByteIdentical(t, "multi-root after preview", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))

		promoted, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote multi-root r1", err)
		if promoted.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("multi-root promote status = %s", promoted.Status)
		}
		assertTreeByteIdentical(t, "multi-root after promote", before, snapshotWorkspaceTree(t, r2.WorkspaceRoot))
		assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main // r1\n")
		assertFileHolds(t, filepath.Join(f.extraRoot, "extra.txt"), "extra-r1\n")
	})
}

// Invariant I4: For every round of a worker with unlanded earlier results,
// the files a result records as changed are exactly those that differ from
// the previous result (read from the entries of the result's own sealed
// checkpoint, not the workspace compared with the project).
func TestI4ResultRecordsFilesChangedSincePreviousResult(t *testing.T) {
	initial := map[string][]byte{
		"a.go": []byte("package p\n\nconst A = 1\n"),
		"b.go": []byte("package p\n\nconst B = 1\n"),
	}
	f := newRetainedLaneFixture(t, initial, false)

	loadStoredResult := func(t *testing.T, jobID string) api.WorkerResult {
		t.Helper()
		var raw string
		err := f.db.QueryRowContext(t.Context(), `SELECT result_json FROM worker_results WHERE worker_job_id = ?`, jobID).Scan(&raw)
		testutil.FailErr(t, "query worker_results "+jobID, err)
		var res api.WorkerResult
		testutil.FailErr(t, "unmarshal worker_results "+jobID, json.Unmarshal([]byte(raw), &res))
		return res
	}

	assertChanged := func(t *testing.T, label string, task *api.WorkerTask, want []string) {
		t.Helper()
		if task == nil || task.Result == nil || task.Result.ChangeReport == nil {
			t.Fatalf("%s: Result.ChangeReport is nil, want changed=%v", label, want)
		}
		got := task.Result.ChangeReport.ChangedPaths
		if !slices.Equal(got, want) {
			t.Fatalf("%s: task.Result.ChangeReport.ChangedPaths = %v, want %v", label, got, want)
		}
		if task.Result.ChangeReport.WorkspaceDirty != (len(want) > 0) {
			t.Fatalf("%s: WorkspaceDirty = %v, want %v", label, task.Result.ChangeReport.WorkspaceDirty, len(want) > 0)
		}
		stored := loadStoredResult(t, task.ID)
		if stored.ChangeReport == nil || !slices.Equal(stored.ChangeReport.ChangedPaths, want) {
			t.Fatalf("%s: stored worker_results ChangeReport = %+v, want %v", label, stored.ChangeReport, want)
		}
	}

	// Round 1: changes a.go (stays unlanded).
	r1 := f.startRound(t, "job-1", true)
	testutil.FailErr(t, "r1 write a.go", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "a.go"), []byte("package p\n\nconst A = 2\n"), 0o644))
	r1Done := f.completeRound(t, r1)
	assertChanged(t, "round 1 (edit a.go)", r1Done, []string{"a.go"})

	// Round 2: changes b.go while a.go is still unlanded. Must record ONLY b.go.
	r2 := f.startRound(t, "job-2", false)
	testutil.FailErr(t, "r2 write b.go", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "b.go"), []byte("package p\n\nconst B = 2\n"), 0o644))
	r2Done := f.completeRound(t, r2)
	assertChanged(t, "round 2 (edit b.go, a.go unlanded)", r2Done, []string{"b.go"})

	// Round 3: changes nothing while a.go and b.go are still unlanded. Must record nothing.
	r3 := f.startRound(t, "job-3", false)
	r3Done := f.completeRound(t, r3)
	assertChanged(t, "round 3 (no changes, a.go & b.go unlanded)", r3Done, nil)

	// Round 4: reverts a.go back to its original content while b.go stays unlanded.
	// Differs from round 3 on a.go only.
	r4 := f.startRound(t, "job-4", false)
	testutil.FailErr(t, "r4 revert a.go", os.WriteFile(filepath.Join(r4.WorkspaceRoot, "a.go"), initial["a.go"], 0o644))
	r4Done := f.completeRound(t, r4)
	assertChanged(t, "round 4 (revert a.go)", r4Done, []string{"a.go"})

	stop := func(jobID string) *api.WorkerTask {
		t.Helper()
		testutil.FailErr(t, "stop "+jobID, f.queue.FinishCanceled(t.Context(), jobID, nil))
		testutil.FailErr(t, "deliver outcome "+jobID, f.queue.MarkOutcomeDelivered(t.Context(), jobID))
		stopped, ok := f.queue.reads.Get(jobID)
		if !ok {
			t.Fatalf("stopped round %s is gone", jobID)
		}
		return stopped
	}

	// Round 5 is stopped after an edit, round 6 before one.
	r5 := f.startRound(t, "job-5", false)
	testutil.FailErr(t, "r5 write a.go", os.WriteFile(filepath.Join(r5.WorkspaceRoot, "a.go"), []byte("package p\n\nconst A = 5\n"), 0o644))
	assertChanged(t, "round 5 (stopped after editing a.go)", stop(r5.ID), []string{"a.go"})
	r6 := f.startRound(t, "job-6", false)
	assertChanged(t, "round 6 (stopped with no changes)", stop(r6.ID), nil)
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
			f := newRetainedLaneFixture(t, initial, false)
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
				f := newRetainedLaneFixture(t, map[string][]byte{"main.go": []byte(origBody)}, false)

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

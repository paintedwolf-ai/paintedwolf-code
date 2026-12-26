package worker

import (
	"encoding/json"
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
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *workerToolsFixture) changeStates(t *testing.T) map[string]workerrecords.Disposition {
	t.Helper()
	ds, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "dispositions", err)
	out := map[string]workerrecords.Disposition{}
	for _, d := range ds {
		out[d.ResultID] = d
	}
	return out
}

// A worker's later rounds carry an earlier round's changes in its lane, so
// rejecting the earlier result rejects the later ones; while a later round
// still runs, the rejection is refused.
func TestRejectionReachesLaterRoundsOfTheLane(t *testing.T) {
	f := newWorkerToolsFixture(t)
	merge := &MergeService{Queue: f.queue.reads, Branches: f.queue.Branches, Store: f.promotions, DataDir: t.TempDir()}
	f.deliverWith(t, "job-1", "checkpoint-1")
	f.deliverWith(t, "job-2", "checkpoint-2")
	f.deliverWith(t, "job-3", "")

	testutil.FailErr(t, "insert running round", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-4", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "survey", Brief: "survey",
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job-4"}, f.workerID, workerrecords.RoundSpec{JobID: "job-4", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit running round", err)
	_, err = merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
	wantReject(t, err, policycode.OverlayRejectWorkerWorking.String())
	if states := f.changeStates(t); len(states) != 0 {
		t.Fatalf("refused rejection disposed results: %+v", states)
	}

	n, err := db.New(f.db).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{SettledAt: db.NullString(timelayout.Format(time.Now().UTC())), JobID: "job-4"})
	if err != nil || n != 1 {
		t.Fatalf("settle running round: n=%d err=%v", n, err)
	}
	out, err := merge.RejectOverlay(t.Context(), "coord", "job-1", "wrong approach")
	testutil.FailErr(t, "reject", err)
	if len(out.Later) != 1 || out.Later[0] != "job-2" {
		t.Fatalf("later rounds rejected = %v", out.Later)
	}
	states := f.changeStates(t)
	for _, id := range []string{"result-job-1", "result-job-2"} {
		if states[id].ChangeState != workerrecords.ChangeRejected || states[id].AccountedAt == "" {
			t.Fatalf("%s = %+v", id, states[id])
		}
	}
	if task, ok := f.queue.reads.Get("job-2"); !ok || task.MergeStatus != api.WorkerMergeStatusRejected {
		t.Fatalf("job-2 = %+v", task)
	}
}

// Shelving a result sets aside the earlier pending changes its lane carried.
func TestShelvingCarriesEarlierPendingChanges(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliverWith(t, "job-1", "checkpoint-1")
	f.deliverWith(t, "job-2", "")
	f.deliverWith(t, "job-3", "checkpoint-3")
	_, err := f.run(t, ShelveOverlayTool, "call-shelve", map[string]any{"overlay_id": "result-job-3", "reason": "later"})
	testutil.FailErr(t, "shelve", err)
	states := f.changeStates(t)
	for _, id := range []string{"result-job-1", "result-job-3"} {
		if states[id].ChangeState != workerrecords.ChangeShelved || states[id].AccountedAt == "" {
			t.Fatalf("%s = %+v", id, states[id])
		}
	}
	if _, ok := states["result-job-2"]; ok {
		t.Fatalf("a round without changes was shelved: %+v", states["result-job-2"])
	}
}

func (f *workerToolsFixture) claimRound(t *testing.T, jobID string) *api.WorkerTask {
	t.Helper()
	testutil.FailErr(t, "insert job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "implementer", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "fix", Brief: "fix", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite},
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, f.workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	claimed, err := f.queue.store.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal}, 0, nil)
	testutil.FailErr(t, "claim", err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("claimed %+v, want %s", claimed, jobID)
	}
	return claimed
}

// A write round that fails or is stopped keeps the changes its branch
// published under its result, which then admits the change tools; one
// without changes is aborted.
func TestEndedRoundsKeepTheirChanges(t *testing.T) {
	f := newWorkerToolsFixture(t)
	claimed := f.claimRound(t, "job-1")
	won, _, err := f.queue.store.FailJob(t.Context(), claimed, "limit", nil, nil, "checkpoint-1", "")
	if err != nil || !won {
		t.Fatalf("fail: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "mark job-1 delivered", f.queue.MarkOutcomeDelivered(t.Context(), "job-1"))
	if task, ok := f.queue.reads.Get("job-1"); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("failed round = %+v", task)
	}
	var resultID string
	testutil.FailErr(t, "read result", f.db.QueryRowContext(t.Context(), `SELECT id FROM worker_results WHERE worker_job_id = 'job-1'`).Scan(&resultID))
	_, err = f.run(t, ShelveOverlayTool, "call-shelve", map[string]any{"overlay_id": resultID, "reason": "later"})
	testutil.FailErr(t, "shelve the failed round's changes", err)

	f.claimRound(t, "job-2")
	won, err = f.queue.store.CancelJob(t.Context(), "job-2", nil, "checkpoint-2")
	if err != nil || !won {
		t.Fatalf("cancel: won=%v err=%v", won, err)
	}
	testutil.FailErr(t, "mark job-2 delivered", f.queue.MarkOutcomeDelivered(t.Context(), "job-2"))
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "rounds", err)
	if len(rounds) != 2 || rounds[0].CheckpointID != "checkpoint-1" || rounds[1].CheckpointID != "checkpoint-2" {
		t.Fatalf("rounds = %+v", rounds)
	}
	if task, ok := f.queue.reads.Get("job-2"); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
		t.Fatalf("stopped round = %+v", task)
	}

	claimed = f.claimRound(t, "job-3")
	won, _, err = f.queue.store.FailJob(t.Context(), claimed, "error", nil, nil, "", "")
	if err != nil || !won {
		t.Fatalf("fail without changes: won=%v err=%v", won, err)
	}
	if task, ok := f.queue.reads.Get("job-3"); !ok || task.MergeStatus != api.WorkerMergeStatusAborted {
		t.Fatalf("round without changes = %+v", task)
	}
}

// Invariant I9: landing each result oldest-first (with later rounds started
// before earlier results landed) leaves the project identical to landing the
// last result alone, including reverts, deletes, re-edits, and renames.
func TestI9LandingOrderMatchesFinalResultAlone(t *testing.T) {
	t.Run("revert delete reedit rename", func(t *testing.T) {
		initial := map[string][]byte{
			"app.go":   []byte("line1\nline2\nline3\nline4\n"),
			"keep.txt": []byte("keep-orig\n"),
			"drop.txt": []byte("drop-orig\n"),
		}
		runScenario := func(t *testing.T, landEachRound bool) workspaceSnapshot {
			t.Helper()
			f := newRetainedLaneFixture(t, initial, false)

			// Round 1: edit line2, create added.txt, create move_me.txt.
			r1 := f.startRound(t, "job-1", true)
			testutil.FailErr(t, "r1 app.go", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "app.go"), []byte("line1\nline2-r1\nline3\nline4\n"), 0o644))
			testutil.FailErr(t, "r1 added.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "added.txt"), []byte("added-in-r1\n"), 0o644))
			testutil.FailErr(t, "r1 move_me.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "move_me.txt"), []byte("moved-body\n"), 0o644))
			r1Done := f.completeRound(t, r1)

			// Start Round 2 BEFORE Round 1 lands (retained lane).
			r2 := f.startRound(t, "job-2", false)
			if landEachRound {
				// Land Round 1 while Round 2 is working.
				out, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
				testutil.FailErr(t, "promote r1", err)
				if out.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("promote r1 status = %s", out.Status)
				}
			}

			// Round 2: revert line2 back to original, delete added.txt, rename move_me.txt -> moved.txt.
			testutil.FailErr(t, "r2 revert app.go", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "app.go"), []byte("line1\nline2\nline3\nline4\n"), 0o644))
			testutil.FailErr(t, "r2 delete added.txt", os.Remove(filepath.Join(r2.WorkspaceRoot, "added.txt")))
			testutil.FailErr(t, "r2 rename move_me.txt", os.Rename(filepath.Join(r2.WorkspaceRoot, "move_me.txt"), filepath.Join(r2.WorkspaceRoot, "moved.txt")))
			r2Done := f.completeRound(t, r2)

			// Start Round 3 BEFORE Round 2 lands.
			r3 := f.startRound(t, "job-3", false)
			if landEachRound {
				// Preview then promote Round 2 (tests stacked preview + revalidate + promote).
				_, err := f.merge.PreviewForSession(t.Context(), "coord", r2Done.ID, "", nil)
				testutil.FailErr(t, "preview r2", err)
				out, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{})
				testutil.FailErr(t, "promote r2", err)
				if out.Status != api.WorkerMergeStatusMerged {
					t.Fatalf("promote r2 status = %s", out.Status)
				}
			}

			// Round 3: edit line2 again (no false conflict) and delete drop.txt.
			testutil.FailErr(t, "r3 reedit app.go", os.WriteFile(filepath.Join(r3.WorkspaceRoot, "app.go"), []byte("line1\nline2-r3\nline3\nline4\n"), 0o644))
			testutil.FailErr(t, "r3 delete drop.txt", os.Remove(filepath.Join(r3.WorkspaceRoot, "drop.txt")))
			r3Done := f.completeRound(t, r3)

			out, err := f.merge.PromoteOverlay(t.Context(), "coord", r3Done.ID, api.PromoteOverlayInput{})
			testutil.FailErr(t, "promote r3", err)
			if out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promote r3 status = %s", out.Status)
			}
			return snapshotWorkspaceTree(t, f.source)
		}

		seq := runScenario(t, true)
		finalOnly := runScenario(t, false)
		assertTreeByteIdentical(t, "sequential vs final-only", finalOnly, seq)
		if string(seq["app.go"].content) != "line1\nline2-r3\nline3\nline4\n" {
			t.Fatalf("app.go = %q", seq["app.go"].content)
		}
		if _, exists := seq["added.txt"]; exists {
			t.Fatal("added.txt should be deleted")
		}
		if _, exists := seq["move_me.txt"]; exists {
			t.Fatal("move_me.txt should be renamed")
		}
		if string(seq["moved.txt"].content) != "moved-body\n" {
			t.Fatalf("moved.txt = %q", seq["moved.txt"].content)
		}
		if _, exists := seq["drop.txt"]; exists {
			t.Fatal("drop.txt should be deleted")
		}
	})

	t.Run("generated multi-round sequences", func(t *testing.T) {
		for seed := uint64(1); seed <= 8; seed++ {
			t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
				runI9GeneratedSequence(t, seed)
			})
		}
	})

	t.Run("later round undoes the earlier one", func(t *testing.T) {
		initial := map[string][]byte{"f0.txt": []byte("a0\n")}
		rounds := [][]i9Op{
			{{kind: i9OpWrite, file: "added.txt", body: "added\n"}},
			{{kind: i9OpDelete, file: "added.txt"}},
		}
		seq := executeI9Sequence(t, 101, initial, rounds, []i9BetweenAction{i9BetweenNormal}, true)
		finalOnly := executeI9Sequence(t, 101, initial, rounds, []i9BetweenAction{i9BetweenNormal}, false)
		assertTreeByteIdentical(t, "sequential vs final-only", finalOnly, seq)
	})

	t.Run("directory and file trade places", func(t *testing.T) {
		// swap is the worker's own; tracked is a project file the second round restores.
		initial := map[string][]byte{"f0.txt": []byte("a0\n"), "tracked": []byte("t0\n")}
		asDir := []i9Op{
			{kind: i9OpDelete, file: "swap"}, {kind: i9OpMkdirFile, file: "swap/nested.txt", body: "nested\n"},
			{kind: i9OpDelete, file: "tracked"}, {kind: i9OpMkdirFile, file: "tracked/nested.txt", body: "nested\n"},
		}
		asFile := []i9Op{
			{kind: i9OpDelete, file: "swap"}, {kind: i9OpWrite, file: "swap", body: "plain\n"},
			{kind: i9OpDelete, file: "tracked"}, {kind: i9OpWrite, file: "tracked", body: "t0\n"},
		}
		// Each change of kind meets a live, a rebuilt, a twice rebuilt and a reopened workspace.
		between := []i9BetweenAction{i9BetweenNormal, i9BetweenEvictRebuild, i9BetweenEvictRebuild, i9BetweenRestart, i9BetweenLandAfterNextSeals}
		rounds := [][]i9Op{asDir, asFile, asDir, asFile, asDir, asFile}
		seq := executeI9Sequence(t, 100, initial, rounds, between, true)
		finalOnly := executeI9Sequence(t, 100, initial, rounds, between, false)
		assertTreeByteIdentical(t, "sequential vs final-only", finalOnly, seq)
	})
}

type i9OpKind int

const (
	i9OpWrite i9OpKind = iota
	i9OpDelete
	i9OpMkdirFile
	i9OpRename
	i9OpSymlink
	i9OpCommit
)

type i9Op struct {
	kind   i9OpKind
	file   string
	target string
	body   string
}

type i9BetweenAction int

const (
	i9BetweenNormal i9BetweenAction = iota
	i9BetweenNoOpRound
	i9BetweenRejectContinue
	i9BetweenEvictRebuild
	i9BetweenRestart
	i9BetweenLandAfterNextSeals
)

func applyI9Ops(t *testing.T, root string, ops []i9Op, isGitWorktree bool) []string {
	t.Helper()
	var commits []string
	for idx, o := range ops {
		p := filepath.Join(root, filepath.FromSlash(o.file))
		switch o.kind {
		case i9OpDelete:
			_ = os.RemoveAll(p)
		case i9OpWrite, i9OpMkdirFile:
			testutil.FailErr(t, "mkdir "+o.file, os.MkdirAll(filepath.Dir(p), 0o755))
			_ = os.Remove(p)
			testutil.FailErr(t, "write "+o.file, os.WriteFile(p, []byte(o.body), 0o644))
		case i9OpRename:
			if _, err := os.Lstat(p); err == nil {
				dst := filepath.Join(root, filepath.FromSlash(o.target))
				_ = os.RemoveAll(dst)
				testutil.FailErr(t, "rename "+o.file, os.Rename(p, dst))
			}
		case i9OpSymlink:
			_ = os.RemoveAll(p)
			testutil.FailErr(t, "symlink "+o.file, os.Symlink(o.target, p))
		case i9OpCommit:
			if isGitWorktree {
				gittest.Run(t, root, "add", "-A")
				gittest.Run(t, root, "commit", "--allow-empty", "-m", fmt.Sprintf("gen-commit-%d", idx))
				commits = append(commits, strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD")))
			}
		}
	}
	return commits
}

func resetDirToSnapshot(t *testing.T, dir string, snap workspaceSnapshot) {
	t.Helper()
	testutil.FailErr(t, "clear refDir", os.RemoveAll(dir))
	testutil.FailErr(t, "mkdir refDir", os.MkdirAll(dir, 0o755))
	for rel, entry := range snap {
		dst := filepath.Join(dir, filepath.FromSlash(rel))
		switch {
		case entry.mode.IsDir():
			testutil.FailErr(t, "ref mkdir", os.MkdirAll(dst, 0o755))
		case entry.mode&os.ModeSymlink != 0:
			testutil.FailErr(t, "ref symlink", os.Symlink(entry.linkTarget, dst))
		default:
			testutil.FailErr(t, "ref dir", os.MkdirAll(filepath.Dir(dst), 0o755))
			testutil.FailErr(t, "ref write", os.WriteFile(dst, entry.content, 0o644))
		}
	}
}

func generateI9Plan(seed uint64, initial map[string][]byte) ([][]i9Op, []i9BetweenAction) {
	files := []string{"f0.txt", "f1.txt", "f2.txt", "sub/nested.txt"}
	rng := rand.New(rand.NewPCG(seed, seed*19+3))
	rounds := make([][]i9Op, 3)
	between := make([]i9BetweenAction, 2)
	firstSlot := []i9BetweenAction{
		i9BetweenNormal,
		i9BetweenNoOpRound,
		i9BetweenRejectContinue,
		i9BetweenEvictRebuild,
		i9BetweenRestart,
		i9BetweenLandAfterNextSeals,
	}
	secondSlot := []i9BetweenAction{
		i9BetweenEvictRebuild,
		i9BetweenRestart,
		i9BetweenLandAfterNextSeals,
		i9BetweenNoOpRound,
		i9BetweenNormal,
	}
	for r := range rounds {
		for range 2 {
			name := files[rng.IntN(len(files))]
			switch rng.IntN(7) {
			case 0:
				rounds[r] = append(rounds[r], i9Op{kind: i9OpDelete, file: name})
			case 1:
				if orig, ok := initial[name]; ok {
					rounds[r] = append(rounds[r], i9Op{kind: i9OpWrite, file: name, body: string(orig)})
				} else {
					rounds[r] = append(rounds[r], i9Op{kind: i9OpMkdirFile, file: name, body: fmt.Sprintf("r%d-s%d\n", r, seed)})
				}
			case 2:
				rounds[r] = append(rounds[r], i9Op{kind: i9OpRename, file: "f1.txt", target: fmt.Sprintf("moved-%d.txt", r)})
			case 3:
				rounds[r] = append(rounds[r], i9Op{kind: i9OpSymlink, file: "link.txt", target: "f0.txt"})
			case 4:
				rounds[r] = append(rounds[r], i9Op{kind: i9OpCommit})
			default:
				rounds[r] = append(rounds[r], i9Op{kind: i9OpWrite, file: name, body: fmt.Sprintf("a%d\nb%d\nc%d\n", r+1, rng.IntN(5), seed)})
			}
		}
		if r == 0 {
			between[r] = firstSlot[int(seed-1)%len(firstSlot)]
		} else if r < len(between) {
			between[r] = secondSlot[int(seed-1)%len(secondSlot)]
		}
	}
	return rounds, between
}

func runI9GeneratedSequence(t *testing.T, seed uint64) {
	t.Helper()
	initial := map[string][]byte{
		"f0.txt": []byte("a0\nb0\nc0\n"),
		"f1.txt": []byte("x0\ny0\nz0\n"),
	}
	rounds, between := generateI9Plan(seed, initial)
	seq := executeI9Sequence(t, seed, initial, rounds, between, true)
	finalOnly := executeI9Sequence(t, seed, initial, rounds, between, false)
	assertTreeByteIdentical(t, fmt.Sprintf("seed %d", seed), finalOnly, seq)
}

func executeI9Sequence(t *testing.T, seed uint64, initial map[string][]byte, rounds [][]i9Op, between []i9BetweenAction, landEach bool) workspaceSnapshot {
	t.Helper()
	f := newRetainedLaneFixture(t, initial, false)
	gittest.InitCommit(t, f.source, "initial")
	refDir := t.TempDir()
	for rel, body := range initial {
		p := filepath.Join(refDir, filepath.FromSlash(rel))
		testutil.FailErr(t, "seed ref", os.MkdirAll(filepath.Dir(p), 0o755))
		testutil.FailErr(t, "write ref", os.WriteFile(p, body, 0o644))
	}
	var lastPending, deferredLand *api.WorkerTask
	jobSeq := 0
	nextJobID := func(prefix string) string {
		jobSeq++
		return fmt.Sprintf("%s-%d", prefix, jobSeq)
	}
	for r, ops := range rounds {
		task := f.startRound(t, nextJobID("gen-r"), jobSeq == 0)
		if landEach && deferredLand == nil && lastPending != nil && lastPending.MergeStatus == api.WorkerMergeStatusPending {
			out, err := f.merge.PromoteOverlay(t.Context(), "coord", lastPending.ID, api.PromoteOverlayInput{})
			testutil.FailErr(t, fmt.Sprintf("promote before r%d", r+1), err)
			if out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promote before r%d status = %s", r+1, out.Status)
			}
			lastPending = nil
		}
		applyI9Ops(t, task.WorkspaceRoot, ops, true)
		applyI9Ops(t, refDir, ops, false)
		done := f.completeRound(t, task)
		if done.MergeStatus == api.WorkerMergeStatusPending {
			lastPending = done
		}
		if landEach && deferredLand != nil && deferredLand.MergeStatus == api.WorkerMergeStatusPending {
			out, err := f.merge.PromoteOverlay(t.Context(), "coord", deferredLand.ID, api.PromoteOverlayInput{})
			testutil.FailErr(t, fmt.Sprintf("promote deferred after r%d seals", r+1), err)
			if out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("promote deferred status = %s", out.Status)
			}
			if lastPending != nil && lastPending.ID == deferredLand.ID {
				lastPending = nil
			}
			deferredLand = nil
		}
		assertTreeByteIdentical(t, fmt.Sprintf("seed %d r%d workspace", seed, r+1), snapshotWorkingFiles(t, refDir), snapshotWorkingFiles(t, task.WorkspaceRoot))
		if changed, _, handled, cErr := workspace.HasBranchChangesSinceCheckpoint(t.Context(), task.WorkspaceRoot, nil); cErr != nil {
			t.Fatalf("seed %d r%d HasBranchChangesSinceCheckpoint err: %v", seed, r+1, cErr)
		} else if handled && changed {
			t.Fatalf("seed %d r%d reported unsaved changes immediately after sealing", seed, r+1)
		}
		if r >= len(between) {
			continue
		}
		switch between[r] {
		case i9BetweenNormal:
		case i9BetweenNoOpRound:
			noopTask := f.startRound(t, nextJobID("gen-noop"), false)
			// Rewriting the index without staging anything is not a change.
			gittest.Run(t, noopTask.WorkspaceRoot, "update-index", "--index-version", "4")
			noopDone := f.completeRound(t, noopTask)
			if noopDone.MergeStatus != api.WorkerMergeStatusAborted {
				t.Fatalf("seed %d r%d no-op round merge_status = %s, want aborted", seed, r+1, noopDone.MergeStatus)
			}
			if lastPending != nil {
				if prev, ok := f.queue.reads.Get(lastPending.ID); !ok || prev.MergeStatus != api.WorkerMergeStatusPending {
					t.Fatalf("seed %d r%d earlier result %s changed after no-op round: %+v", seed, r+1, lastPending.ID, prev)
				}
			}
			assertTreeByteIdentical(t, fmt.Sprintf("seed %d r%d post-noop workspace", seed, r+1), snapshotWorkingFiles(t, refDir), snapshotWorkingFiles(t, noopTask.WorkspaceRoot))
		case i9BetweenRejectContinue:
			if lastPending != nil && lastPending.MergeStatus == api.WorkerMergeStatusPending {
				_, err := f.merge.RejectOverlay(t.Context(), "coord", lastPending.ID, "reset in generator")
				testutil.FailErr(t, "reject in generator", err)
				lastPending = nil
				deferredLand = nil
				resetDirToSnapshot(t, refDir, snapshotWorkingFiles(t, f.source))
			}
		case i9BetweenEvictRebuild:
			if lastPending != nil {
				testutil.FailErr(t, fmt.Sprintf("seed %d r%d evict", seed, r+1), f.manager.EvictWorkerBranch(t.Context(), task.WorkspaceRoot))
			}
		case i9BetweenRestart:
			f.restartEngine(t)
		case i9BetweenLandAfterNextSeals:
			if landEach && lastPending != nil && lastPending.MergeStatus == api.WorkerMergeStatusPending {
				deferredLand = lastPending
			}
		}
	}
	if lastPending != nil && lastPending.MergeStatus == api.WorkerMergeStatusPending {
		out, err := f.merge.PromoteOverlay(t.Context(), "coord", lastPending.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote final", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("promote final status = %s", out.Status)
		}
	}
	return snapshotWorkingFiles(t, f.source)
}

// Invariant I21: with an earlier result landed and the project then edited,
// edits outside the later result's remaining changes survive, edits to the same
// lines conflict without overwriting, and canceled/shelved/partial-path cases
// behave consistently.
func TestI21LandingKeepsProjectEditsAndReportsConflicts(t *testing.T) {
	t.Run("non-overlapping project edit survives and same-line edit conflicts", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"doc.txt":  []byte("line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"),
			"conf.txt": []byte("alpha\nbeta\ngamma\n"),
		}, false)

		r1 := f.startRound(t, "job-1", true)
		testutil.FailErr(t, "r1 doc", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "doc.txt"), []byte("line1-r1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"), 0o644))
		testutil.FailErr(t, "r1 conf", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "conf.txt"), []byte("alpha-r1\nbeta\ngamma\n"), 0o644))
		r1Done := f.completeRound(t, r1)

		r2 := f.startRound(t, "job-2", false)
		// Land Round 1 while Round 2 is working.
		out1, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote r1", err)
		if out1.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("r1 status = %s", out1.Status)
		}

		// Person edits doc.txt line 8 (non-overlapping) and conf.txt line 1 (overlapping with r2's edit).
		testutil.FailErr(t, "person doc", os.WriteFile(filepath.Join(f.source, "doc.txt"), []byte("line1-r1\nline2\nline3\nline4\nline5\nline6\nline7\nline8-person\n"), 0o644))
		testutil.FailErr(t, "person conf", os.WriteFile(filepath.Join(f.source, "conf.txt"), []byte("alpha-person\nbeta\ngamma\n"), 0o644))

		// Round 2 reverts doc.txt line 1 and edits conf.txt line 1.
		testutil.FailErr(t, "r2 doc", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "doc.txt"), []byte("line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8\n"), 0o644))
		testutil.FailErr(t, "r2 conf", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "conf.txt"), []byte("alpha-r2\nbeta\ngamma\n"), 0o644))
		r2Done := f.completeRound(t, r2)

		// Promoting Round 2 without resolutions must conflict on conf.txt and overwrite nothing.
		conflictOut, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{})
		wantReject(t, err, policycode.OverlayPromoteConflict.String())
		if len(conflictOut.Conflicts) != 1 || conflictOut.Conflicts[0].Path != "conf.txt" {
			t.Fatalf("conflicts = %+v, want [conf.txt]", conflictOut.Conflicts)
		}
		assertFileHolds(t, filepath.Join(f.source, "conf.txt"), "alpha-person\nbeta\ngamma\n")
		assertFileHolds(t, filepath.Join(f.source, "doc.txt"), "line1-r1\nline2\nline3\nline4\nline5\nline6\nline7\nline8-person\n")

		// Resolving conf.txt with keep_ours lands doc.txt cleanly, keeping person's line8 edit AND r2's line1 revert!
		out2, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{
			Resolutions: []api.WorkerPromoteResolution{{Path: "conf.txt", Action: api.WorkerPromoteResolutionActionKeepOurs}},
		})
		testutil.FailErr(t, "promote r2 with keep_ours", err)
		if out2.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("r2 status = %s", out2.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "doc.txt"), "line1\nline2\nline3\nline4\nline5\nline6\nline7\nline8-person\n")
		assertFileHolds(t, filepath.Join(f.source, "conf.txt"), "alpha-person\nbeta\ngamma\n")
	})

	t.Run("person revert after round 1 stays reverted when round 2 changes another file", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"a.txt": []byte("a-orig\n"),
			"b.txt": []byte("b-orig\n"),
		}, false)

		r1 := f.startRound(t, "job-i34-1", true)
		testutil.FailErr(t, "r1 a.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "a.txt"), []byte("a-r1\n"), 0o644))
		r1Done := f.completeRound(t, r1)

		r2 := f.startRound(t, "job-i34-2", false)
		out1, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote r1", err)
		if out1.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("r1 status = %s", out1.Status)
		}

		// Person restores a.txt back to original.
		testutil.FailErr(t, "person restore a.txt", os.WriteFile(filepath.Join(f.source, "a.txt"), []byte("a-orig\n"), 0o644))

		// Round 2 only edits b.txt.
		testutil.FailErr(t, "r2 b.txt", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "b.txt"), []byte("b-r2\n"), 0o644))
		r2Done := f.completeRound(t, r2)

		out2, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote r2", err)
		if out2.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("r2 status = %s", out2.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "a-orig\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "b-r2\n")
	})

	t.Run("canceled later round retains edits and shelved earlier result still composes", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"a.txt": []byte("a0\n"),
			"b.txt": []byte("b0\n"),
		}, false)

		r1 := f.startRound(t, "job-s1", true)
		testutil.FailErr(t, "r1 a.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "a.txt"), []byte("a1\n"), 0o644))
		r1Done := f.completeRound(t, r1)

		// Shelve round 1.
		rounds, err := f.records.Rounds(t.Context(), f.coord, f.workerID)
		testutil.FailErr(t, "rounds", err)
		_, err = f.records.SetChange(t.Context(), f.coord, workerrecords.Op{ID: "shelve-r1"}, rounds[0].ResultID, workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "hold"})
		testutil.FailErr(t, "shelve r1", err)

		// Round 2 runs on the retained lane, edits b.txt, and is canceled keeping its checkpoint.
		r2 := f.startRound(t, "job-s2", false)
		testutil.FailErr(t, "r2 b.txt", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "b.txt"), []byte("b2\n"), 0o644))
		testutil.FailErr(t, "cancel r2", f.queue.FinishCanceled(t.Context(), r2.ID, nil))

		// Landing the canceled round 2 composes shelved r1 + r2 cleanly.
		out, err := f.merge.PromoteOverlay(t.Context(), "coord", r2.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote canceled r2", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("promote r2 status = %s", out.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "a1\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "b2\n")
		_ = r1Done
	})

	t.Run("land with dropped file then later round edits that file", testI21DroppedFileEditedLater)
	t.Run("keep_theirs with checkpoint refuses missing path instead of reading live workspace", testI21KeepTheirsMissingCheckpointPath)
}

func testI21DroppedFileEditedLater(t *testing.T) {
	f := newRetainedLaneFixture(t, map[string][]byte{
		"a.txt": []byte("a-orig\n"),
		"b.txt": []byte("b-orig\n"),
	}, false)

	r1 := f.startRound(t, "job-drop-1", true)
	testutil.FailErr(t, "r1 a.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "a.txt"), []byte("a-r1\n"), 0o644))
	testutil.FailErr(t, "r1 b.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "b.txt"), []byte("b-r1\n"), 0o644))
	r1Done := f.completeRound(t, r1)

	r2 := f.startRound(t, "job-drop-2", false)
	out1, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{Path: "b.txt", Action: api.WorkerPromoteResolutionActionDrop}},
	})
	testutil.FailErr(t, "promote r1 dropping b.txt", err)
	if out1.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("r1 status = %s", out1.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "a.txt"), "a-r1\n")
	assertFileHolds(t, filepath.Join(f.source, "b.txt"), "b-orig\n")

	testutil.FailErr(t, "r2 b.txt", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "b.txt"), []byte("b-r2\n"), 0o644))
	r2Done := f.completeRound(t, r2)

	conflictOut, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{})
	wantReject(t, err, policycode.OverlayPromoteConflict.String())
	if len(conflictOut.Conflicts) != 1 || conflictOut.Conflicts[0].Path != "b.txt" {
		t.Fatalf("conflicts = %+v, want [b.txt]", conflictOut.Conflicts)
	}
	assertFileHolds(t, filepath.Join(f.source, "b.txt"), "b-orig\n")

	out2, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{
		Resolutions: []api.WorkerPromoteResolution{{Path: "b.txt", Action: api.WorkerPromoteResolutionActionKeepTheirs}},
	})
	testutil.FailErr(t, "promote r2 keep_theirs", err)
	if out2.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("r2 status = %s", out2.Status)
	}
	assertFileHolds(t, filepath.Join(f.source, "a.txt"), "a-r1\n")
	assertFileHolds(t, filepath.Join(f.source, "b.txt"), "b-r2\n")
}

func testI21KeepTheirsMissingCheckpointPath(t *testing.T) {
	f := newRetainedLaneFixture(t, map[string][]byte{
		"a.txt": []byte("a-orig\n"),
	}, false)
	r1 := f.startRound(t, "job-kt-1", true)
	testutil.FailErr(t, "r1 a.txt", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "a.txt"), []byte("a-r1\n"), 0o644))
	r1Done := f.completeRound(t, r1)

	testutil.FailErr(t, "live unsealed", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "live_only.txt"), []byte("secret-live\n"), 0o644))
	promote := PromoteRootsForTask(r1Done, f.roots)
	_, _, err := preparePromoteResolution(promote, r1Done, f.roots, "", api.WorkerPromoteResolution{
		Path: "live_only.txt", Action: api.WorkerPromoteResolutionActionKeepTheirs,
	})
	if err == nil {
		t.Fatal("expected preparePromoteResolution to fail for path missing from checkpoint instead of reading live workspace")
	}
}

// Invariant I35: rejecting a result transitively rejects later rounds on the
// same lane and orphans every stacked dependent across workers (including
// in-flight/not-yet-delivered workers stacked on later rounds), while leaving
// unrelated or refreshed results untouched.
func TestI35RejectionFollowsActualBaseTransitively(t *testing.T) {
	f := newWorkerToolsFixture(t)
	merge := &MergeService{Queue: f.queue.reads, Branches: f.queue.Branches, Store: f.promotions, Sessions: f.queue.reads, DataDir: t.TempDir()}

	// Worker A: round 1 (job-a1) -> round 2 (job-a2) on same lane.
	f.deliverWith(t, "job-a1", "cp-a1")
	f.deliverWith(t, "job-a2", "cp-a2")

	// Helper to insert a second/third worker and its jobs.
	now := timelayout.Format(time.Now().UTC())
	insertSession := func(id string) {
		t.Helper()
		_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, id, testdbseed.DefaultProjectID, now, now, now)
		testutil.FailErr(t, "insert session "+id, err)
	}
	insertSession("child-b")
	insertSession("child-c")
	insertSession("child-d")
	insertSession("child-e")

	wb, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-wb"}, workerrecords.WorkerSpec{Name: "worker-b", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-b"})
	testutil.FailErr(t, "create wb", err)
	wc, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-wc"}, workerrecords.WorkerSpec{Name: "worker-c", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-c"})
	testutil.FailErr(t, "create wc", err)
	wd, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-wd"}, workerrecords.WorkerSpec{Name: "worker-d", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-d"})
	testutil.FailErr(t, "create wd", err)
	we, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-we"}, workerrecords.WorkerSpec{Name: "worker-e", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-e"})
	testutil.FailErr(t, "create we", err)

	insertDelivered := func(workerID, childSess, jobID, baseID, wsRoot string) {
		t.Helper()
		testutil.FailErr(t, "insert "+jobID, f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: childSess,
			WorkspaceRoot: wsRoot, AgentType: "implementer", Status: api.WorkerStatusRunning,
			MergeStatus: api.WorkerMergeStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
			Scope:  &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: baseID},
			Prompt: jobID, Brief: jobID,
		}))
		_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit "+jobID, err)
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, "result-"+jobID, jobID, now)
		testutil.FailErr(t, "insert result "+jobID, err)
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', workspace_relpath = ?, merge_status = 'pending' WHERE id = ?`, wsRoot, jobID)
		testutil.FailErr(t, "set workspace_relpath and merge_status "+jobID, err)
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = ? WHERE job_id = ?`, now, "cp-"+jobID, jobID)
		testutil.FailErr(t, "settle "+jobID, err)
	}

	// Worker B: stacked on job-a2 (A's later round!), has delivered round 1 (job-b1) and round 2 (job-b2).
	insertDelivered(wb.WorkerID, "child-b", "job-b1", "job-a2", "worker-branches/b1")
	insertDelivered(wb.WorkerID, "child-b", "job-b2", "", "worker-branches/b1")

	// Worker C: NOT YET DELIVERED (running!) stacked on job-b2 (transitive through B's later round!).
	testutil.FailErr(t, "insert job-c1", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-c1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-c",
		WorkspaceRoot: "worker-branches/c1", AgentType: "implementer", Status: api.WorkerStatusPending,
		ExecutionTarget: api.ExecutionTargetLocal,
		Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: "job-b2"},
		Prompt:          "job-c1", Brief: "job-c1",
	}))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-job-c1"}, wc.WorkerID, workerrecords.RoundSpec{JobID: "job-c1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit job-c1", err)
	claimedC, err := f.queue.store.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal}, 0, nil)
	testutil.FailErr(t, "claim job-c1", err)
	if claimedC == nil || claimedC.ID != "job-c1" {
		t.Fatalf("claimed %+v, want job-c1", claimedC)
	}

	// Worker D: independent (not stacked on A/B/C) -> must remain pending!
	insertDelivered(wd.WorkerID, "child-d", "job-d1", "", "worker-branches/d1")

	// Worker E: round 1 on worker-branches/e1 (stacked on job-a1) and round 2 rebuilt on a refreshed worker-branches/e2 ->
	// job-e1 is orphaned, while job-e2 (rebuilt on a refreshed lane with no checkpoint chain to e1) is untouched!
	insertDelivered(we.WorkerID, "child-e", "job-e1", "job-a1", "worker-branches/e1")
	insertDelivered(we.WorkerID, "child-e", "job-e2", "", "worker-branches/e2")

	// Reject job-a1!
	out, err := merge.RejectOverlay(t.Context(), "coord", "job-a1", "bad direction")
	testutil.FailErr(t, "reject job-a1", err)

	if !slices.Equal(out.Later, []string{"job-a2"}) {
		t.Fatalf("out.Later = %v, want [job-a2]", out.Later)
	}
	wantOrphaned := []string{"job-b1", "job-b2", "job-c1", "job-e1"}
	if !slices.Equal(out.Orphaned, wantOrphaned) {
		t.Fatalf("out.Orphaned = %v, want %v", out.Orphaned, wantOrphaned)
	}

	for _, id := range []string{"job-a1", "job-a2"} {
		if task, ok := f.queue.reads.Get(id); !ok || task.MergeStatus != api.WorkerMergeStatusRejected {
			t.Fatalf("%s merge_status = %v, want rejected", id, task.MergeStatus)
		}
	}
	for _, id := range wantOrphaned {
		if task, ok := f.queue.reads.Get(id); !ok || task.MergeStatus != api.WorkerMergeStatusOrphaned {
			t.Fatalf("%s merge_status = %v, want orphaned", id, task.MergeStatus)
		}
	}
	// Independent Worker D and refreshed job-e2 must remain pending!
	for _, id := range []string{"job-d1", "job-e2"} {
		if task, ok := f.queue.reads.Get(id); !ok || task.MergeStatus != api.WorkerMergeStatusPending {
			t.Fatalf("%s merge_status = %v, want pending", id, task.MergeStatus)
		}
	}

	// If in-flight job-c1 subsequently completes, it must STAY orphaned and never become promotable!
	comp, err := f.queue.store.CompleteJob(t.Context(), claimedC.ID, api.WorkerResult{Status: "complete"}, claimedC.ClaimToken, api.WorkerMergeStatusPending, false, "", "cp-c1", "")
	testutil.FailErr(t, "complete orphaned job-c1", err)
	if !comp.Committed {
		t.Fatal("expected job-c1 completion to commit")
	}
	if task, ok := f.queue.reads.Get("job-c1"); !ok || task.MergeStatus != api.WorkerMergeStatusOrphaned {
		t.Fatalf("completed orphaned job-c1 merge_status = %v, want orphaned", task.MergeStatus)
	}
	if _, err := merge.PromoteOverlay(t.Context(), "coord", "job-c1", api.PromoteOverlayInput{}); err == nil {
		t.Fatal("expected orphaned job-c1 to refuse promotion")
	}
}

// Invariant I26: A review of one result leaves every later result of the
// worker unreviewed, including one that carries it; a landing that carries
// earlier results records them and copies no review.
func TestLandingRecordsCarriedResultsWithoutCopyingReview(t *testing.T) {
	f := newWorkerToolsFixture(t)
	// Round 1 (landed separately), Round 2 (open, will be carried), Round 3 (open, will land and carry round 2).
	f.deliverWith(t, "job-1", "checkpoint-1")
	f.deliverWith(t, "job-2", "checkpoint-2")
	f.deliverWith(t, "job-3", "checkpoint-3")

	// Bind a review specifically to round 2.
	subject, err := f.ops.Review(t.Context(), f.coord, "result-job-2")
	testutil.FailErr(t, "review result-job-2", err)
	if subject.ResultID != "result-job-2" || subject.CheckpointID != "checkpoint-2" {
		t.Fatalf("review subject = %+v, want result-job-2 / checkpoint-2", subject)
	}
	testutil.FailErr(t, "review started", f.ops.ReviewStarted(t.Context(), f.coord, workerrecords.Op{ID: "rev-start-2"}, subject))

	// Create a reviewer worker with its own child session bound to result-job-2 so review evidence exists in worker_rounds.
	_, err = f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES ('child-rev', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'code-reviewer', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 'coord', NULL)`, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "insert reviewer child session", err)
	reviewer, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-rev"}, workerrecords.WorkerSpec{
		Name: "rev-1", AgentType: "code-reviewer", ScopeMode: "read", ChildSessionID: "child-rev",
	})
	testutil.FailErr(t, "create reviewer", err)
	rawSubj, err := json.Marshal(subject)
	testutil.FailErr(t, "marshal review subject", err)
	testutil.FailErr(t, "insert reviewer job", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "rev-job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-rev",
		AgentType: "code-reviewer", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "review", Brief: "review",
	}))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-rev"}, reviewer.WorkerID, workerrecords.RoundSpec{
		JobID: "rev-job-1", ExecutionTarget: "local", ReviewSubject: rawSubj,
	})
	testutil.FailErr(t, "admit reviewer round", err)
	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete' WHERE id = 'rev-job-1'`)
	testutil.FailErr(t, "finish reviewer job", err)

	// Land round 1 first; nothing earlier to carry.
	projDir := t.TempDir()
	root1 := filepath.Join(testbaseline.DataDir(t, f.db), "worker-branches", "lane.r1")
	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_relpath = NULL WHERE id = 'job-1'`)
	testutil.FailErr(t, "clear relpath job-1", err)
	bound, err := f.queue.store.SetWorkerWorkspace(t.Context(), "job-1", root1, testbaseline.Durable(t, "root1", f.db, "job-1", projDir))
	if err != nil || !bound {
		t.Fatalf("bind workspace job-1: bound=%v err=%v", bound, err)
	}
	tok1, ok, err := f.queue.store.BeginMergeApply(t.Context(), "job-1")
	if err != nil || !ok {
		t.Fatalf("begin apply job-1: ok=%v err=%v", ok, err)
	}
	var carried1 []string
	testutil.FailErr(t, "commit job-1", f.queue.store.CommitPromotion(t.Context(), "job-1", tok1, PromotionCommit{
		Plan:        obligation.Plan{ID: "lc-1", WorkerJobID: "job-1", CanonicalPath: projDir},
		CarriedJobs: &carried1,
	}))
	if len(carried1) != 0 {
		t.Fatalf("job-1 carried = %v, want empty", carried1)
	}

	// Land round 3; it must carry round 2 and skip already-landed round 1.
	root3 := filepath.Join(testbaseline.DataDir(t, f.db), "worker-branches", "lane.r3")
	_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_relpath = NULL WHERE id = 'job-3'`)
	testutil.FailErr(t, "clear relpath job-3", err)
	bound, err = f.queue.store.SetWorkerWorkspace(t.Context(), "job-3", root3, testbaseline.Durable(t, "root3", f.db, "job-3", projDir))
	if err != nil || !bound {
		t.Fatalf("bind workspace job-3: bound=%v err=%v", bound, err)
	}
	tok3, ok, err := f.queue.store.BeginMergeApply(t.Context(), "job-3")
	if err != nil || !ok {
		t.Fatalf("begin apply job-3: ok=%v err=%v", ok, err)
	}
	var carried3 []string
	testutil.FailErr(t, "commit job-3", f.queue.store.CommitPromotion(t.Context(), "job-3", tok3, PromotionCommit{
		Plan:        obligation.Plan{ID: "lc-3", WorkerJobID: "job-3", CanonicalPath: projDir},
		CarriedJobs: &carried3,
	}))
	if !slices.Equal(carried3, []string{"job-2"}) {
		t.Fatalf("job-3 carried = %v, want [job-2]", carried3)
	}

	// Both result-job-2 and result-job-3 share landed_change_id lc-3, while result-job-1 keeps lc-1.
	ds, err := f.records.Dispositions(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "dispositions", err)
	byID := map[string]workerrecords.Disposition{}
	for _, d := range ds {
		byID[d.ResultID] = d
	}
	if byID["result-job-1"].LandedChangeID != "lc-1" || byID["result-job-2"].LandedChangeID != "lc-3" || byID["result-job-3"].LandedChangeID != "lc-3" {
		t.Fatalf("landed_change_ids = r1:%q r2:%q r3:%q", byID["result-job-1"].LandedChangeID, byID["result-job-2"].LandedChangeID, byID["result-job-3"].LandedChangeID)
	}

	// No review record was copied to result-job-3: the only review subject in the DB still targets result-job-2.
	var countFor3 int
	err = f.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_rounds WHERE review_subject_json LIKE '%result-job-3%'`).Scan(&countFor3)
	testutil.FailErr(t, "query review subjects for job-3", err)
	if countFor3 != 0 {
		t.Fatalf("review subject copied to result-job-3: count=%d", countFor3)
	}

	// ProjectOverlayToolResult carries carried_results in the model-facing projection.
	proj, err := ProjectOverlayToolResult(api.WorkerMergeResult{
		JobID:          "job-3",
		ResultHandle:   "result-job-3",
		Mode:           "merge",
		Status:         api.WorkerMergeStatusMerged,
		CarriedResults: []string{"result-job-2"},
	})
	testutil.FailErr(t, "project overlay result", err)
	if !slices.Equal(proj.CarriedResults, []string{"result-job-2"}) {
		t.Fatalf("projected carried_results = %v, want [result-job-2]", proj.CarriedResults)
	}
}

// worker_history returns per-result admitted operations matching workerstate.DeriveResult.
func TestWorkerHistoryIncludesPerResultOperations(t *testing.T) {
	f := newWorkerToolsFixture(t)
	f.deliverWith(t, "job-1", "checkpoint-1")
	// Start round 2 so round 1 is an earlier open result while round 2 is working.
	_, err := f.run(t, InstructWorkerTool, "call-start-2", map[string]any{"worker": "surveyor", "instructions": "continue"})
	testutil.FailErr(t, "start round 2", err)

	raw, err := f.run(t, WorkerHistoryTool, "call-hist", map[string]any{"worker": "surveyor"})
	testutil.FailErr(t, "worker_history", err)
	var out struct {
		Rounds []struct {
			Round      int64    `json:"round"`
			OverlayID  string   `json:"overlay_id"`
			Operations []string `json:"operations"`
		} `json:"rounds"`
	}
	testutil.FailErr(t, "unmarshal history", json.Unmarshal([]byte(raw), &out))
	if len(out.Rounds) < 2 || out.Rounds[0].OverlayID != "result-job-1" {
		t.Fatalf("rounds = %+v", out.Rounds)
	}
	ops := out.Rounds[0].Operations
	if !slices.Contains(ops, "preview") || !slices.Contains(ops, "promote") || !slices.Contains(ops, "review") {
		t.Fatalf("earlier open result while working missing preview/promote/review: %v", ops)
	}
	if slices.Contains(ops, "reject") || slices.Contains(ops, "shelve") {
		t.Fatalf("earlier open result while working admitted reject/shelve: %v", ops)
	}
}

// Invariant I37: a round whose only act is a Git commit (with no working-tree
// file diff since its parent checkpoint, or an empty commit on round 1) seals
// a checkpoint, survives workspace eviction, and imports its commit on landing.
func TestI37CommitOnlyRoundSealsSurvivesEvictionAndLands(t *testing.T) {
	t.Run("commit after previous round survives eviction and lands", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"app.go": []byte("package app\n"),
		}, false)
		gittest.InitCommit(t, f.source, "initial")

		r1 := f.startRound(t, "job-git-1", true)
		testutil.FailErr(t, "r1 edit", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "app.go"), []byte("package app // r1\n"), 0o644))
		r1Done := f.completeRound(t, r1)
		if r1Done.MergeStatus != api.WorkerMergeStatusPending {
			t.Fatalf("r1 merge_status = %s, want pending", r1Done.MergeStatus)
		}
		round1, ok, err := f.records.RoundByJob(t.Context(), r1Done.ID)
		testutil.FailErr(t, "round 1", err)
		if !ok || round1.CheckpointID == "" {
			t.Fatalf("round 1 checkpoint missing: ok=%v round=%+v", ok, round1)
		}

		r2 := f.startRound(t, "job-git-2", false)
		gittest.Run(t, r2.WorkspaceRoot, "add", "app.go")
		gittest.Run(t, r2.WorkspaceRoot, "commit", "-m", "round 2 commit")
		commitOID := strings.TrimSpace(gittest.Run(t, r2.WorkspaceRoot, "rev-parse", "HEAD"))
		r2Done := f.completeRound(t, r2)
		if r2Done.MergeStatus != api.WorkerMergeStatusPending {
			t.Fatalf("commit-only r2 merge_status = %s, want pending", r2Done.MergeStatus)
		}
		round2, ok, err := f.records.RoundByJob(t.Context(), r2Done.ID)
		testutil.FailErr(t, "round 2", err)
		if !ok || round2.CheckpointID == "" || round2.CheckpointID == round1.CheckpointID {
			t.Fatalf("commit-only r2 did not seal a new checkpoint: r1=%s r2=%+v", round1.CheckpointID, round2)
		}

		// Evict the workspace so the commit exists only in the sealed checkpoint.
		testutil.FailErr(t, "evict workspace", f.manager.EvictWorkerBranch(t.Context(), r2Done.WorkspaceRoot))

		out, err := f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote commit-only r2", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("promote r2 status = %s, want merged", out.Status)
		}
		assertFileHolds(t, filepath.Join(f.source, "app.go"), "package app // r1\n")
		imported := gittest.Run(t, f.source, "for-each-ref", "--format=%(objectname)", "refs/lycaon/workers/")
		if !strings.Contains(imported, commitOID) {
			t.Fatalf("project missing imported commit %s; refs=%q", commitOID, imported)
		}
	})

	t.Run("first round empty commit survives eviction and lands", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"app.go": []byte("package app\n"),
		}, false)
		gittest.InitCommit(t, f.source, "initial")

		r1 := f.startRound(t, "job-git-empty-1", true)
		gittest.Run(t, r1.WorkspaceRoot, "commit", "--allow-empty", "-m", "empty worker commit")
		commitOID := strings.TrimSpace(gittest.Run(t, r1.WorkspaceRoot, "rev-parse", "HEAD"))
		r1Done := f.completeRound(t, r1)
		if r1Done.MergeStatus != api.WorkerMergeStatusPending {
			t.Fatalf("empty-commit r1 merge_status = %s, want pending", r1Done.MergeStatus)
		}
		testutil.FailErr(t, "evict workspace", f.manager.EvictWorkerBranch(t.Context(), r1Done.WorkspaceRoot))

		out, err := f.merge.PromoteOverlay(t.Context(), "coord", r1Done.ID, api.PromoteOverlayInput{})
		testutil.FailErr(t, "promote empty-commit r1", err)
		if out.Status != api.WorkerMergeStatusMerged {
			t.Fatalf("promote r1 status = %s, want merged", out.Status)
		}
		imported := gittest.Run(t, f.source, "for-each-ref", "--format=%(objectname)", "refs/lycaon/workers/")
		if !strings.Contains(imported, commitOID) {
			t.Fatalf("project missing imported empty commit %s; refs=%q", commitOID, imported)
		}
	})
}

// Invariant I35 (fourth review): a rejection that arrives before a later round
// seals reaches it via its recorded base even when workspace roots differ, and
// the stacked landing path refuses any chain containing a rejected ancestor
// with OVERLAY_PROMOTE_PARENT_REJECTED.
func TestI35RejectedAncestorRefusesStackedLandingAndBeforeSeal(t *testing.T) {
	t.Run("rejection reaches unsealed later round on different root via recorded base", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"a.txt": []byte("a0\n"),
		}, false)

		r1 := f.startRound(t, "job-rej-1", true)
		testutil.FailErr(t, "r1 edit", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "a.txt"), []byte("a1\n"), 0o644))
		r1Done := f.completeRound(t, r1)
		round1, ok, err := f.records.RoundByJob(t.Context(), r1Done.ID)
		testutil.FailErr(t, "round 1", err)
		if !ok || round1.CheckpointID == "" {
			t.Fatalf("round 1 checkpoint missing: %+v", round1)
		}

		// Create a second worker B with delivered round b1 stacked on r1, and
		// an unsealed in-flight round b2 running on a different workspace root
		// whose recorded JobMeta names b1's checkpoint as its parent.
		now := timelayout.Format(time.Now().UTC())
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
			VALUES ('child-b', ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'implementer', ?, ?, ?, 'coord', NULL)`, testdbseed.DefaultProjectID, now, now, now)
		testutil.FailErr(t, "insert child-b", err)
		wb, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-wb"}, workerrecords.WorkerSpec{Name: "worker-b", AgentType: "implementer", ScopeMode: "write", ChildSessionID: "child-b"})
		testutil.FailErr(t, "create wb", err)

		// Deliver b1 on a real workspace root whose JobMeta points to r1's checkpoint.
		b1Root := filepath.Join(f.dataDir, "worker-branches", "b1")
		b2Root := filepath.Join(f.dataDir, "worker-branches", "b2-rebuilt")
		testutil.FailErr(t, "mkdir b1", os.MkdirAll(b1Root, 0o755))
		testutil.FailErr(t, "mkdir b2", os.MkdirAll(b2Root, 0o755))
		storeDir, _, hasCP := workspace.BranchCheckpoint(r1Done.WorkspaceRoot)
		if !hasCP {
			t.Fatal("r1 missing checkpoint store")
		}
		testutil.FailErr(t, "write b1 meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(b1Root), workspace.JobMeta{
			Roots: []workspace.JobMetaRoot{{ID: "root-id", Label: "primary", Path: f.source, IsPrimary: true}},
			JobMetaLineage: workspace.JobMetaLineage{
				CheckpointStoreDir:        storeDir,
				ParentCheckpointIDs:       []string{round1.CheckpointID},
				LastPublishedCheckpointID: round1.CheckpointID,
			},
		}))
		testutil.FailErr(t, "write b2 meta", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(b2Root), workspace.JobMeta{
			Roots: []workspace.JobMetaRoot{{ID: "root-id", Label: "primary", Path: f.source, IsPrimary: true}},
			JobMetaLineage: workspace.JobMetaLineage{
				CheckpointStoreDir:  storeDir,
				ParentCheckpointIDs: []string{round1.CheckpointID},
			},
		}))

		testutil.FailErr(t, "insert job-b1", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: "job-b1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-b",
			WorkspaceRoot: b1Root, AgentType: "implementer", Status: api.WorkerStatusRunning,
			MergeStatus: api.WorkerMergeStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
			Scope:  &api.TaskScope{Mode: api.TaskScopeModeWrite, BaseOverlayID: r1Done.ID},
			Prompt: "b1", Brief: "b1",
		}))
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-b1"}, wb.WorkerID, workerrecords.RoundSpec{JobID: "job-b1", ExecutionTarget: "local"})
		testutil.FailErr(t, "admit b1", err)
		_, err = f.db.ExecContext(t.Context(), `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('result-job-b1', 'job-b1', 'complete', ?)`, now)
		testutil.FailErr(t, "insert result b1", err)
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'complete', workspace_relpath = 'worker-branches/b1', merge_status = 'pending' WHERE id = 'job-b1'`)
		testutil.FailErr(t, "update b1", err)
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = ? WHERE job_id = 'job-b1'`, now, round1.CheckpointID)
		testutil.FailErr(t, "settle b1", err)
		testutil.FailErr(t, "deliver outcome b1", f.queue.MarkOutcomeDelivered(t.Context(), "job-b1"))

		// job-b2 is still running (unsealed, no checkpoint yet) on b2Root (different root from b1Root).
		testutil.FailErr(t, "insert job-b2", f.queue.store.InsertTask(t.Context(), api.WorkerTask{
			ID: "job-b2", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child-b",
			WorkspaceRoot: b2Root, AgentType: "implementer", Status: api.WorkerStatusPending,
			ExecutionTarget: api.ExecutionTargetLocal,
			Scope:           &api.TaskScope{Mode: api.TaskScopeModeWrite},
			Prompt:          "b2", Brief: "b2",
		}))
		_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "start-b2"}, wb.WorkerID, workerrecords.RoundSpec{JobID: "job-b2", ExecutionTarget: "local", Instruction: "continue"})
		testutil.FailErr(t, "start b2", err)
		claimedB2, err := f.queue.store.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal}, 0, nil)
		testutil.FailErr(t, "claim b2", err)
		if claimedB2 == nil || claimedB2.ID != "job-b2" {
			t.Fatalf("claimed %+v, want job-b2", claimedB2)
		}
		_, err = f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_relpath = 'worker-branches/b2-rebuilt' WHERE id = 'job-b2'`)
		testutil.FailErr(t, "set b2 workspace", err)

		out, err := f.merge.RejectOverlay(t.Context(), "coord", r1Done.ID, "bad base")
		testutil.FailErr(t, "reject r1", err)
		if !slices.Contains(out.Orphaned, "job-b2") {
			t.Fatalf("unsealed later round job-b2 escaped rejection: orphaned=%v", out.Orphaned)
		}
		if task, ok := f.queue.reads.Get("job-b2"); !ok || task.MergeStatus != api.WorkerMergeStatusOrphaned {
			t.Fatalf("job-b2 merge_status = %v, want orphaned", task.MergeStatus)
		}
	})

	t.Run("stacked landing refuses chain with rejected ancestor using OVERLAY_PROMOTE_PARENT_REJECTED", func(t *testing.T) {
		f := newRetainedLaneFixture(t, map[string][]byte{
			"a.txt": []byte("a0\n"),
			"b.txt": []byte("b0\n"),
		}, false)

		r1 := f.startRound(t, "job-chain-1", true)
		testutil.FailErr(t, "r1 edit", os.WriteFile(filepath.Join(r1.WorkspaceRoot, "a.txt"), []byte("a1\n"), 0o644))
		r1Done := f.completeRound(t, r1)

		r2 := f.startRound(t, "job-chain-2", false)
		// Reject r1's status directly (modeling a rejection that arrived before r2 sealed).
		testutil.FailErr(t, "mark r1 rejected", f.promotions.SetMergeStatuses(t.Context(), []MergeStatusUpdate{{JobID: r1Done.ID, Status: api.WorkerMergeStatusRejected}}))

		testutil.FailErr(t, "r2 edit", os.WriteFile(filepath.Join(r2.WorkspaceRoot, "b.txt"), []byte("b2\n"), 0o644))
		r2Done := f.completeRound(t, r2)

		_, err := f.merge.PreviewForSession(t.Context(), "coord", r2Done.ID, "", nil)
		wantReject(t, err, "OVERLAY_PROMOTE_PARENT_REJECTED")

		_, err = f.merge.PromoteOverlay(t.Context(), "coord", r2Done.ID, api.PromoteOverlayInput{})
		wantReject(t, err, "OVERLAY_PROMOTE_PARENT_REJECTED")

		assertFileHolds(t, filepath.Join(f.source, "a.txt"), "a0\n")
		assertFileHolds(t, filepath.Join(f.source, "b.txt"), "b0\n")
	})
}

package workerruntime

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// [process-crash evidence, not physical power-loss proof] Every phase crashes after its durable
// begin; the next engine exposes only the complete checkpoint and preserves interrupted work.
func TestRestartAfterCrashInEveryPhaseExposesOnlyCompleteCheckpoints(t *testing.T) {
	for _, phase := range []recovery.TransitionPhase{
		recovery.PhasePreparation, recovery.PhaseActiveMutation, recovery.PhaseBarrierFlush, recovery.PhasePublication,
		recovery.PhaseRefImport, recovery.PhaseFilePromotion, recovery.PhaseRelease,
	} {
		t.Run(string(phase), func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMountedWorker()
			view := f.liveView(task.WorkspaceRoot)
			mutate(t, view, "checkpoint-A\n")
			testutil.FailErr(t, "delete in A", view.Core.Unlink(layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "keep.txt"}, false))
			f.publish(task, view, "cp-A")

			// Later work overwrites A's bytes and recreates what A deleted, then the process dies.
			mutate(t, view, "unsealed-after-A\n")
			_, err := view.Core.WriteFile(layeredfs.QualifiedPath{RootID: fixtureRootID, Rel: "keep.txt"}, []byte("recreated\n"), 0o644)
			testutil.FailErr(t, "recreate", err)
			if phase == recovery.PhasePublication {
				_, pubErr := f.publisher(task, view).Publish(t.Context(), checkpoint.PublishRequest{
					CheckpointID: "cp-half",
					FaultInjector: func(stage checkpoint.FaultStage) error {
						if stage == checkpoint.FaultBeforeManifestSync {
							return errSimulatedCrash
						}
						return nil
					},
				})
				if !errors.Is(pubErr, errSimulatedCrash) {
					t.Fatalf("publication fault: %v", pubErr)
				}
			}
			testutil.FailErr(t, "journal begin", f.engine.Recovery.RecordTransition(task.ID, view.ViewID, phase, recovery.StateBegin, "cp-A", "op-"+string(phase),
				[]layeredfs.QualifiedPath{primaryPath}, phase == recovery.PhaseActiveMutation))

			engine := f.boot()
			testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))

			// Every removal settles again before it begins, so the same connection may be asked for again.
			if got := slices.Compact(f.script.calls()); len(got) != 1 || got[0] != task.ID {
				t.Fatalf("settled connections = %v", got)
			}
			if got := f.readBranch(task.WorkspaceRoot, "app.txt"); got != "checkpoint-A\n" {
				t.Fatalf("resumed branch shows %q", got)
			}
			if _, err := os.Stat(filepath.Join(task.WorkspaceRoot, "keep.txt")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("checkpoint A's deletion was not restored: %v", err)
			}
			journal, err := engine.Recovery.LoadWorkerJournal(task.ID)
			testutil.FailErr(t, "journal", err)
			if journal.LastPublishedCheckpointID != "cp-A" || journal.ActivePhase != "" {
				t.Fatalf("journal after recovery %+v", journal)
			}
			if _, err := engine.Recovery.VerifyCheckpointReconstructible(t.Context(), "cp-half"); err == nil {
				t.Fatal("a half-written checkpoint must not read as complete")
			}
			records, err := engine.Recovery.ListInterruptedRecords(task.ID)
			testutil.FailErr(t, "interrupted records", err)
			if len(records) != 1 || records[0].InterruptedPhase != phase || !slices.Contains(records[0].AffectedPaths, primaryPath) {
				t.Fatalf("interrupted records %+v", records)
			}
			if !quarantineHolds(t, records[0].QuarantineDir, "unsealed-after-A\n") {
				t.Fatal("interrupted bytes were not preserved")
			}

			// The killed view keeps its one record. The rebuilt view was not released either; its
			// working log names its scope, and it holds no second copy of what the checkpoint has.
			engine = f.boot()
			testutil.FailErr(t, "repeat startup recovery", engine.RecoverWorkerViews(t.Context()))
			again, err := engine.Recovery.ListInterruptedRecords(task.ID)
			testutil.FailErr(t, "interrupted records", err)
			if len(again) != 2 || again[0].ViewID == again[1].ViewID {
				t.Fatalf("retry duplicated salvage: %+v", again)
			}
			for _, record := range again {
				if record.ID == records[0].ID {
					continue
				}
				if record.UnknownScope || quarantineHolds(t, record.QuarantineDir, "checkpoint-A\n") {
					t.Fatalf("rebuilt view record: %+v", record)
				}
			}
		})
	}
}

// [process-crash evidence, not physical power-loss proof] A fault inside the real apply restores the
// original target, whether the process lives to roll back or a restart does it. The checkpoint and its
// claim stay for repair, no landing is recorded, and a later promotion starts from the original.
func TestFailedPromotionKeepsCheckpointForRepairAcrossRestart(t *testing.T) {
	for _, step := range []string{"mid_file_apply", "before_ref_import"} {
		for _, crash := range []bool{false, true} {
			name := step + "/failure"
			if crash {
				name = step + "/crash"
			}
			t.Run(name, func(t *testing.T) {
				f := newEngineFixture(t)
				task := f.claimMountedWorker()
				view := f.liveView(task.WorkspaceRoot)
				mutate(t, view, "checkpoint-A\n")
				f.publish(task, view, "cp-A")

				f.faults = func(_ recovery.TransitionPhase, at string) error {
					if at != step {
						return nil
					}
					if crash {
						panic(errSimulatedCrash)
					}
					return errSimulatedCrash
				}
				engine := f.boot()
				targets := map[string]string{fixtureRootID: f.project}
				promoter, err := checkpoint.NewPromoter(checkpoint.PromoterConfig{Store: checkpointStore(f), TargetRoots: targets, PrimaryRoot: fixtureRootID})
				testutil.FailErr(t, "promoter", err)
				txDir := filepath.Join(t.TempDir(), "promotion")
				txn, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: txDir, ID: "cp-A"})
				testutil.FailErr(t, "begin", err)
				request := recovery.StackedPromotionRequest{ChildCheckpointID: "cp-A", TargetRoots: targets, Promoter: promoter, Transaction: txn}
				if crash {
					crashPromotion(t, func() { _, _ = engine.Recovery.PromoteStackedCheckpoint(t.Context(), request) })
				} else if _, err := engine.Recovery.PromoteStackedCheckpoint(t.Context(), request); !errors.Is(err, errSimulatedCrash) {
					t.Fatalf("promotion fault: %v", err)
				}

				f.faults = nil
				engine = f.boot()
				testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))
				found, err := checkpoint.RecoverTransaction(t.Context(), checkpoint.TransactionConfig{Dir: txDir})
				testutil.FailErr(t, "promotion recovery", err)
				if found != crash {
					t.Fatalf("record after restart: found=%v crash=%v", found, crash)
				}
				if _, err := engine.Recovery.VerifyCheckpointReconstructible(t.Context(), "cp-A"); err != nil {
					t.Fatalf("failed promotion lost its checkpoint: %v", err)
				}
				claims, err := engine.Recovery.ListClaims()
				testutil.FailErr(t, "claims", err)
				if !slices.ContainsFunc(claims, func(c recovery.RetentionClaim) bool { return c.Kind == recovery.ClaimPromotion }) {
					t.Fatalf("promotion claim gone after failure: %+v", claims)
				}
				if _, landed, err := engine.Recovery.LoadLandingReceipt("cp-A"); err != nil || landed {
					t.Fatalf("failed promotion recorded a landing: landed=%v err=%v", landed, err)
				}
				raw, err := os.ReadFile(filepath.Join(f.project, "app.txt"))
				testutil.FailErr(t, "read target", err)
				if string(raw) != "trunk\n" {
					t.Fatalf("target after %s = %q, want the original", step, raw)
				}

				retry, err := checkpoint.BeginTransaction(checkpoint.TransactionConfig{Dir: txDir, ID: "cp-A"})
				testutil.FailErr(t, "begin retry", err)
				request.Transaction = retry
				_, err = engine.Recovery.PromoteStackedCheckpoint(t.Context(), request)
				testutil.FailErr(t, "retry promotion", err)
				testutil.FailErr(t, "commit retry", retry.Commit())
				testutil.FailErr(t, "settle retry", engine.Recovery.SettleStackedPromotion("cp-A"))
				if _, landed, err := engine.Recovery.LoadLandingReceipt("cp-A"); err != nil || !landed {
					t.Fatalf("retry did not land: landed=%v err=%v", landed, err)
				}
				raw, err = os.ReadFile(filepath.Join(f.project, "app.txt"))
				testutil.FailErr(t, "read landed target", err)
				if string(raw) != "checkpoint-A\n" {
					t.Fatalf("landed target = %q", raw)
				}
			})
		}
	}
}

// crashPromotion stops fn where its fault panicked, so nothing after that point runs.
func crashPromotion(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); !isPanicError(r, errSimulatedCrash) {
			t.Fatalf("expected a simulated crash, got %v", r)
		}
	}()
	fn()
}

func quarantineHolds(t *testing.T, dir, want string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type().IsRegular() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			found = found || string(raw) == want
		}
		return nil
	})
	testutil.FailErr(t, "walk quarantine", err)
	return found
}

func TestRestartWithoutCheckpointFailsWorkerWithTypedReasonAndKeepsWork(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "only-copy\n")
	journalFromBranch(f, task)

	engine := f.boot()
	testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))

	got, ok := engine.Queue.Get(task.ID)
	if !ok || got.Status != api.WorkerStatusFailed {
		t.Fatalf("task after recovery %+v", got)
	}
	records, err := engine.Recovery.ListInterruptedRecords(task.ID)
	testutil.FailErr(t, "interrupted", err)
	if len(records) != 1 || !quarantineHolds(t, records[0].QuarantineDir, "only-copy\n") {
		t.Fatalf("only copy not preserved: %+v", records)
	}
}

// A worker that cannot be read at startup stays interrupted, and its next claim gives it back
// the workspace it had.
func TestRestartWithAnUnreadJobLeavesTheWorkerToItsNextClaim(t *testing.T) {
	for nth, fired := 1, true; fired; nth++ {
		t.Run(fmt.Sprintf("read %d", nth), func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMountedWorker()
			view := f.liveView(task.WorkspaceRoot)
			mutate(t, view, "checkpoint-A\n")
			f.publish(task, view, "cp-A")

			engine := f.boot()
			database := f.failableQueue()
			f.bindWorkspace(f.selector)
			var err error
			database.During("FROM worker_jobs", nth, func() { err = engine.RecoverWorkerViews(t.Context()) })
			fired = database.Fired()
			testutil.FailErr(t, "startup recovery", err)

			requireResumable(t, f, task)
		})
	}
}

// Startup cannot rebuild a workspace from a file it cannot read; the next claim can.
func TestRestartWithAnUnreadFileLeavesTheWorkerToItsNextClaim(t *testing.T) {
	for _, unread := range []string{"manifest", "content"} {
		t.Run(unread, func(t *testing.T) {
			f := newEngineFixture(t)
			task := f.claimMountedWorker()
			view := f.liveView(task.WorkspaceRoot)
			mutate(t, view, "checkpoint-A\n")
			f.publish(task, view, "cp-A")

			path := f.checkpointFile("cp-A", unread)
			engine := f.boot()
			restore := makeUnreadable(t, path)
			err := engine.RecoverWorkerViews(t.Context())
			restore()
			testutil.FailErr(t, "startup recovery", err)

			requireResumable(t, f, task)
		})
	}
}

// requireResumable claims a worker again and finds its last checkpoint in its workspace.
func requireResumable(t *testing.T, f *engineFixture, task *api.WorkerTask) {
	t.Helper()
	var stopped bool
	testutil.FailErr(t, "read stop", f.database.QueryRowContext(t.Context(), `SELECT cancel_requested_at IS NOT NULL FROM worker_jobs WHERE id = ?`, task.ID).Scan(&stopped))
	if got, _ := f.engine.Queue.Get(task.ID); got.Status != api.WorkerStatusRunning || stopped {
		t.Fatalf("after startup the worker is %s, stop requested=%v", got.Status, stopped)
	}
	claimed, err := f.engine.Queue.Branches.ClaimWorkerBranch(t.Context(), task.ID)
	testutil.FailErr(t, "claim again", err)
	if got := f.readBranch(claimed.WorkspaceRoot, "app.txt"); got != "checkpoint-A\n" {
		t.Fatalf("resumed branch shows %q", got)
	}
}

// A lane outlives the round that lost it to a restart.
func TestRestartGivesALaneBackToItsRound(t *testing.T) {
	w := newLaneWorker(t)
	round := w.startRound("job-1")
	lane := *round
	lane.ID = filepath.Base(round.WorkspaceRoot)
	w.recordConnection(round.WorkspaceRoot)
	view := w.liveView(round.WorkspaceRoot)
	mutate(t, view, "checkpoint-A\n")
	w.publish(&lane, view, "cp-A")

	engine := w.boot()
	w.bindRecords()
	testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))
	if present, err := workspace.BranchTreePresent(round.WorkspaceRoot); err != nil || present {
		t.Fatalf("the restart did not lose the view: present=%v err=%v", present, err)
	}
	requireResumable(t, w.engineFixture, round)
}

// A reviewer's view is rebuilt from the sealed result it shows, without which its round ends.
func TestRestartGivesAReviewerItsSubjectBack(t *testing.T) {
	w := newLaneWorker(t)
	round := w.startRound("job-1")
	lane := *round
	lane.ID = filepath.Base(round.WorkspaceRoot)
	view := w.liveView(round.WorkspaceRoot)
	mutate(t, view, "checkpoint-A\n")
	w.publish(&lane, view, "cp-A")
	roots := []projectroot.RootRef{{ID: fixtureRootID, Label: fixtureRootID, Path: w.project, IsPrimary: true}}
	binding, _, err := w.engine.Workspace.CreateStackedWorkerBranch(t.Context(), roots, fixtureRootID, "reviewer.1", "cp-A")
	testutil.FailErr(t, "prepare the reviewer's view", err)
	w.recordConnection(binding.Root)

	engine := w.boot()
	testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))
	usable, err := engine.Workspace.BranchUsable(binding.Root)
	if err != nil || !usable {
		t.Fatalf("usable=%v err=%v", usable, err)
	}
	rebuilt, err := engine.Workspace.RebuildRecoveredBranch(t.Context(), binding.Root)
	if err != nil || !rebuilt {
		t.Fatalf("rebuilt=%v err=%v", rebuilt, err)
	}
	if got := w.readBranch(binding.Root, "app.txt"); got != "checkpoint-A\n" {
		t.Fatalf("the reviewer sees %q", got)
	}
}

// loseLane restarts the engine while the round's only copy is in a view that nothing can rebuild,
// and ends the round.
func (w *laneWorker) loseLane(round *api.WorkerTask) {
	w.t.Helper()
	ctx := w.t.Context()
	mutate(w.t, w.liveView(round.WorkspaceRoot), "only-copy\n")
	w.recordConnection(round.WorkspaceRoot)

	engine := w.boot()
	w.bindRecords()
	testutil.FailErr(w.t, "startup recovery", engine.RecoverWorkerViews(ctx))
	_, err := engine.Queue.Branches.ClaimWorkerBranch(ctx, round.ID)
	if !errors.Is(err, worker.ErrWorkerBranchClaimFailed) {
		w.t.Fatalf("claim without a workspace = %v", err)
	}
	// This process still has the lost view open, which a restarted one does not, so failing the
	// round here would publish it. The records are settled as the restarted process leaves them.
	w.settleWithoutResult(round.ID, "failed")
	records, err := engine.Recovery.ListInterruptedRecords(filepath.Base(round.WorkspaceRoot))
	testutil.FailErr(w.t, "interrupted work", err)
	if len(records) != 1 || !quarantineHolds(w.t, records[0].QuarantineDir, "only-copy\n") {
		w.t.Fatalf("only copy not preserved: %+v", records)
	}
}

func (w *laneWorker) settleWithoutResult(jobID, status string) {
	w.t.Helper()
	now := timelayout.Format(time.Now().UTC())
	_, err := w.database.ExecContext(w.t.Context(), `UPDATE worker_jobs SET status = ?, completed_at = ? WHERE id = ?`, status, now, jobID)
	testutil.FailErr(w.t, "end the round", err)
	_, err = w.database.ExecContext(w.t.Context(), `UPDATE worker_rounds SET settled_at = ? WHERE job_id = ?`, now, jobID)
	testutil.FailErr(w.t, "settle the round", err)
}

// A lane lost with nothing to rebuild it from ends its round. The worker's next round gets a new
// lane, and keeps it, also when the lost one was made after a landing.
func TestALaneThatCannotBeRebuiltIsReplaced(t *testing.T) {
	for _, landed := range []bool{false, true} {
		t.Run(fmt.Sprintf("landed=%v", landed), func(t *testing.T) {
			w := newLaneWorker(t)
			if landed {
				w.sealedResult("job-0", "cp-A", "manifest")
				w.land("job-0")
			}
			lost := w.startRound("job-1")
			w.loseLane(lost)
			w.bindWorkspace(materializedSelector())
			w.bindRecords()

			next := w.startRound("job-2")
			if next.WorkspaceRoot == lost.WorkspaceRoot {
				t.Fatal("the next round runs in the lost lane")
			}
			if got := w.readBranch(next.WorkspaceRoot, "app.txt"); got != "trunk\n" {
				t.Fatalf("the new lane shows %q", got)
			}
			writeTreeFile(t, next.WorkspaceRoot, "app.txt", "second try\n")
			before := treeFiles(t, next.WorkspaceRoot)
			w.settleWithoutResult("job-2", "complete")
			further := w.startRound("job-3")
			if after := treeFiles(t, further.WorkspaceRoot); further.WorkspaceRoot != next.WorkspaceRoot || !maps.Equal(before, after) {
				t.Fatalf("the round after it runs in %s with %v, want %s with %v", further.WorkspaceRoot, after, next.WorkspaceRoot, before)
			}
		})
	}
}

// land records that a round's result is in the project.
func (w *laneWorker) land(jobID string) {
	w.t.Helper()
	ctx := w.t.Context()
	_, err := w.database.ExecContext(ctx, `UPDATE worker_jobs SET merge_status = 'merged' WHERE id = ?`, jobID)
	testutil.FailErr(w.t, "merge the result", err)
	_, err = w.database.ExecContext(ctx, `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES (?, ?, ?, ?)`,
		"landed-"+jobID, jobID, w.project, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(w.t, "record the landing", err)
	_, err = w.records.SetChange(ctx, w.coord, workerrecords.Op{ID: "land-" + jobID}, "result-"+jobID, workerrecords.Change{State: workerrecords.ChangeLanded, LandedChangeID: "landed-" + jobID})
	testutil.FailErr(w.t, "land the result", err)
}

// treeFiles reads every file below root; a missing root has none.
func treeFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) && path == root {
			return nil
		}
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		raw, err := os.ReadFile(path)
		files[path] = string(raw)
		return err
	})
	testutil.FailErr(t, "read "+root, err)
	return files
}

func TestRestartWithUnresolvedConnectionRetainsDataAndRetries(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "checkpoint-A\n")
	f.publish(task, view, "cp-A")
	mutate(t, view, "unsealed\n")

	f.script.set(adapter.ConnectionServerAlive)
	engine := f.boot()
	testutil.FailErr(t, "startup keeps serving past one stuck worker", engine.RecoverWorkerViews(t.Context()))
	if idents, err := engine.Recovery.ListMountIdentities(task.ID); err != nil || len(idents) != 1 {
		t.Fatalf("identity must survive for retry: %+v err=%v", idents, err)
	}
	if claims := unresolvedClaims(t, engine, task.ID); len(claims) != 1 {
		t.Fatalf("unresolved custody claims %+v", claims)
	}
	if present, err := workspace.BranchTreePresent(task.WorkspaceRoot); err != nil || !present {
		t.Fatal("an unresolved branch must not be marked for rebuild")
	}
	fenced, ok := engine.Queue.Get(task.ID)
	if !ok || fenced.Status != api.WorkerStatusRunning {
		t.Fatalf("task after unresolved recovery %+v", fenced)
	}
	var unresolved *recovery.UnresolvedSettlementError
	if err := engine.Queue.Cancel(t.Context(), task.ID, nil); !errors.As(err, &unresolved) || !unresolved.RetainedCustody {
		t.Fatalf("cancel during unresolved settlement: %v", err)
	}
	if got, _ := engine.Queue.Get(task.ID); got.Status.IsTerminal() {
		t.Fatalf("cancellation committed over unresolved settlement: %+v", got)
	}
	if _, err := os.Stat(task.WorkspaceRoot); err != nil {
		t.Fatalf("data deleted during unresolved settlement: %v", err)
	}
	if err := engine.Workspace.EvictWorkerBranch(t.Context(), task.WorkspaceRoot); !errors.Is(err, workspace.ErrBranchRetained) {
		t.Fatalf("eviction during unresolved settlement: %v", err)
	}

	f.script.set(adapter.ConnectionDetached)
	testutil.FailErr(t, "retry cancellation", engine.Queue.Cancel(t.Context(), task.ID, nil))
	if got, _ := engine.Queue.Get(task.ID); got.Status != api.WorkerStatusCanceled {
		t.Fatalf("retry did not finish: %+v", got)
	}
	if claims := unresolvedClaims(t, engine, task.ID); len(claims) != 0 {
		t.Fatalf("settled custody claims remain %+v", claims)
	}
	// The view died with its engine, so the stop cannot seal the last write into a checkpoint. Both that
	// write and the undecided checkpoint go to the recovery folder.
	records, err := engine.Recovery.ListInterruptedRecords(task.ID)
	testutil.FailErr(t, "interrupted records", err)
	for _, want := range []string{"unsealed\n", "checkpoint-A\n"} {
		if !slices.ContainsFunc(records, func(r recovery.InterruptedWorkingRecord) bool { return quarantineHolds(t, r.QuarantineDir, want) }) {
			t.Fatalf("%q is not in the recovery folder after cancellation: %+v", want, records)
		}
	}
	if _, err := engine.Recovery.VerifyCheckpointReconstructible(t.Context(), "cp-A"); err != nil {
		t.Fatalf("release deleted the retained checkpoint: %v", err)
	}
}

func unresolvedClaims(t *testing.T, engine *Runtime, workerID string) []recovery.RetentionClaim {
	t.Helper()
	claims, err := engine.Recovery.ListClaims()
	testutil.FailErr(t, "list claims", err)
	var out []recovery.RetentionClaim
	for _, claim := range claims {
		if claim.Kind == recovery.ClaimUnresolvedSettlement && claim.WorkerID == workerID {
			out = append(out, claim)
		}
	}
	return out
}

func TestProjectReconcileSettlesBeforeDeletingAndLeavesLiveWorkersAlone(t *testing.T) {
	f := newEngineFixture(t)
	stale := f.claimMountedWorker()
	live := f.claimMountedWorker()
	mergeWorker(t, f, stale)
	f.boot()

	f.script.onSettle = func(rec adapter.RecordedConnection) {
		if rec.ViewID == stale.ID {
			if _, err := os.Stat(stale.WorkspaceRoot); err != nil {
				t.Errorf("sandbox deleted before its mount settled: %v", err)
			}
		}
	}
	f.script.set(adapter.ConnectionServerAlive)
	removed, err := f.engine.ReconcileWorkerSandboxes(t.Context(), []string{f.project})
	var unresolved *recovery.UnresolvedSettlementError
	if !errors.As(err, &unresolved) || removed != 0 {
		t.Fatalf("removed=%d err=%v", removed, err)
	}
	if _, statErr := os.Stat(stale.WorkspaceRoot); statErr != nil {
		t.Fatalf("unresolved sandbox removed: %v", statErr)
	}

	f.script.set(adapter.ConnectionDetached)
	removed, err = f.engine.ReconcileWorkerSandboxes(t.Context(), []string{f.project})
	testutil.FailErr(t, "retry reconcile", err)
	if removed == 0 {
		t.Fatal("settled sandbox was not removed")
	}
	if _, statErr := os.Stat(stale.WorkspaceRoot); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("settled sandbox survives: %v", statErr)
	}
	if slices.Contains(f.script.calls(), live.ID) {
		t.Fatal("reconciliation of a serving engine settled a live worker")
	}
	if _, statErr := os.Stat(live.WorkspaceRoot); statErr != nil {
		t.Fatalf("live sandbox removed: %v", statErr)
	}
}

func mergeWorker(t *testing.T, f *engineFixture, task *api.WorkerTask) {
	t.Helper()
	_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'merged', status = 'complete' WHERE id = ?`, task.ID)
	testutil.FailErr(t, "mark merged", err)
}

func TestCancelReleasesAViewThisEngineServesThroughItsAdapter(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "unsealed\n")

	testutil.FailErr(t, "cancel", f.engine.Queue.Cancel(t.Context(), task.ID, nil))

	if got, _ := f.engine.Queue.Get(task.ID); got.Status != api.WorkerStatusCanceled {
		t.Fatalf("cancel: %+v", got)
	}
	if len(f.script.calls()) != 0 {
		t.Fatal("a view this engine serves must release through its adapter, not recovery")
	}
	if idents, err := f.engine.Recovery.ListMountIdentities(task.ID); err != nil || len(idents) != 0 {
		t.Fatalf("identity after release: %+v err=%v", idents, err)
	}
	if records, err := f.engine.Recovery.ListInterruptedRecords(task.ID); err != nil || len(records) != 1 || !quarantineHolds(t, records[0].QuarantineDir, "unsealed\n") {
		t.Fatalf("unsealed work after cancellation: %+v err=%v", records, err)
	}
}

func TestRunStopRoutesThroughSettlementBeforeCommit(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	const runID = "run-under-stop"
	_, err := f.database.ExecContext(t.Context(), `UPDATE worker_jobs SET workflow_run_id = ? WHERE id = ?`, runID, task.ID)
	testutil.FailErr(t, "bind run", err)
	f.boot()
	stop := &worker.RunStopService{Queue: f.engine.Queue}

	f.script.set(adapter.ConnectionForeign)
	var unresolved *recovery.UnresolvedSettlementError
	if err := stop.CancelWorkersByRunID(t.Context(), runID, "stop"); !errors.As(err, &unresolved) {
		t.Fatalf("run stop over unresolved mount: %v", err)
	}
	if got, _ := f.engine.Queue.Get(task.ID); got.Status.IsTerminal() {
		t.Fatalf("run stop committed over unresolved mount: %+v", got)
	}
	f.script.set(adapter.ConnectionDetached)
	testutil.FailErr(t, "retry run stop", stop.CancelWorkersByRunID(t.Context(), runID, "stop"))
	if got, _ := f.engine.Queue.Get(task.ID); got.Status != api.WorkerStatusCanceled {
		t.Fatalf("run stop after settlement: %+v", got)
	}
}

func TestRetentionEvictsOnlyWhatARetainedCheckpointCanRebuild(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "only-copy\n")
	journalFromBranch(f, task)

	engine := f.boot()
	report := sweepSealed(t, engine, task.ID)
	if report.Skipped != 1 || report.EvictedIdle+report.EvictedBudget != 0 {
		t.Fatalf("recorded view must not evict: %+v", report)
	}

	// Settled, but its working data is the only copy: still refused.
	f.script.set(adapter.ConnectionAbsent)
	reports := engine.Recovery.RecoverWorkerRuntime(t.Context(), task.ID)
	if !reports.Deletable() || reports.Reason != recovery.ReasonNoCheckpoint {
		t.Fatalf("settlement: %+v", reports)
	}
	report = sweepSealed(t, engine, task.ID)
	if report.Skipped != 1 {
		t.Fatalf("only unsealed result must not evict: %+v", report)
	}
	if _, err := os.Stat(task.WorkspaceRoot); err != nil {
		t.Fatalf("tree gone: %v", err)
	}
}

func TestRetentionEvictsVerifiedCheckpointAndLeaseRebuildsIt(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "checkpoint-A\n")
	f.publish(task, view, "cp-A")

	// A settled worker that has not resumed: an active one holds its rebuilt view and is retained.
	engine := f.boot()
	settled := engine.Recovery.RecoverWorkerRuntime(t.Context(), task.ID)
	// The view was never released; its working log names what it changed.
	if !settled.Deletable() || settled.Interrupted == nil || settled.Interrupted.UnknownScope {
		t.Fatalf("settlement: %+v", settled)
	}
	report := sweepSealed(t, engine, task.ID)
	if report.EvictedIdle+report.EvictedBudget != 1 {
		t.Fatalf("sweep %+v", report)
	}
	if _, err := os.Stat(task.WorkspaceRoot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tree survives eviction: %v", err)
	}
	_, lease, _, err := engine.Queue.Branches.EnsureWorkerBranch(t.Context(), task.ID)
	testutil.FailErr(t, "rebuild from checkpoint", err)
	defer lease.Release()
	if got := f.readBranch(task.WorkspaceRoot, "app.txt"); got != "checkpoint-A\n" {
		t.Fatalf("rebuilt branch %q", got)
	}
}

// A workspace whose tree and record are both missing is reported as gone, not as a failed read.
func TestAWorkspaceWithoutItsRecordIsGone(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMaterializedWorker()
	writeTreeFile(t, task.WorkspaceRoot, "app.txt", "changed\n")
	won, err := f.engine.Queue.Fail(t.Context(), task, errors.New("provider failed"))
	if err != nil || !won {
		t.Fatalf("fail the round: %v, %v", won, err)
	}
	engine := f.boot()
	testutil.FailErr(t, "remove the tree", os.RemoveAll(task.WorkspaceRoot))
	testutil.FailErr(t, "remove the record", os.RemoveAll(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)))
	if _, _, _, err := engine.Queue.Branches.EnsureWorkerBranch(t.Context(), task.ID); !errors.Is(err, worker.ErrWorkerBranchGone) {
		t.Fatalf("err = %v", err)
	}
}

func sweepSealed(t *testing.T, engine *Runtime, jobID string) branchretention.Report {
	t.Helper()
	deps := engine.BranchRetentionDeps()
	deps.Jobs = func(context.Context) (map[string]branchretention.JobState, error) {
		return map[string]branchretention.JobState{jobID: {Sealed: true}}, nil
	}
	report, err := branchretention.ReclaimSealed(t.Context(), deps)
	testutil.FailErr(t, "sweep", err)
	return report
}

func TestStartupCollectsOnlyUnreferencedRetainedData(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "checkpoint-A\n")
	f.publish(task, view, "cp-A")
	store := checkpointStore(f)
	orphanBlob := filepath.Join(store.RootDir(), "blobs", "0000000000000000000000000000000000000000000000000000000000000000")
	testutil.FailErr(t, "seed orphan blob", os.WriteFile(orphanBlob, []byte("orphan"), 0o600))
	staged := filepath.Join(store.RootDir(), "checkpoints", "cp-staged")
	testutil.FailErr(t, "seed staged checkpoint", os.MkdirAll(staged, 0o700))
	testutil.FailErr(t, "seed staged manifest", os.WriteFile(filepath.Join(staged, "manifest.json.tmp"), []byte("{}"), 0o600))

	engine := f.boot()
	testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))

	if _, err := os.Stat(orphanBlob); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unreferenced blob retained: %v", err)
	}
	if _, err := os.Stat(staged); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged checkpoint retained: %v", err)
	}
	if _, err := engine.Recovery.VerifyCheckpointReconstructible(t.Context(), "cp-A"); err != nil {
		t.Fatalf("collection broke a retained checkpoint: %v", err)
	}
}

func TestInvalidMetadataIsRefusedAndRetainedThroughEveryDeletionPath(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	journalFromBranch(f, task)
	path := filepath.Join(f.engine.Recovery.RootDir(), "journals", task.ID+".json")
	future := []byte(`{"format_version":99,"worker_id":"` + task.ID + `","project_id":"p"}`)
	testutil.FailErr(t, "seed future journal", os.WriteFile(path, future, 0o600))

	engine := f.boot()
	testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))
	mergeWorker(t, f, task)
	if _, err := engine.ReconcileWorkerSandboxes(t.Context(), []string{f.project}); !errors.Is(err, recovery.ErrUnsupportedFormatVersion) {
		t.Fatalf("reconcile with unknown journal: %v", err)
	}
	if _, err := os.Stat(task.WorkspaceRoot); err != nil {
		t.Fatalf("refused worker's sandbox removed: %v", err)
	}
	if err := engine.Workspace.EvictWorkerBranch(t.Context(), task.WorkspaceRoot); !errors.Is(err, workspace.ErrBranchRetained) {
		t.Fatalf("eviction with unknown journal: %v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != string(future) {
		t.Fatalf("unknown journal changed: %q err=%v", raw, err)
	}
}

// A stop is recorded only once the records of what the worker ran could be read. A record that was not
// read keeps the stop waiting, and the next try ends it. A damaged one can never be read, so it does not.
func TestAStopWaitsForRecordsThatWereNotRead(t *testing.T) {
	records := map[string]func(f *engineFixture, task *api.WorkerTask) string{
		"journal": func(f *engineFixture, _ *api.WorkerTask) string {
			return filepath.Join(f.engine.Recovery.RootDir(), "journals", "*.json")
		},
		"identity": func(f *engineFixture, _ *api.WorkerTask) string {
			return filepath.Join(f.engine.Recovery.RootDir(), "mounts", "*.json")
		},
		"claim": func(f *engineFixture, _ *api.WorkerTask) string {
			return filepath.Join(f.engine.Recovery.RootDir(), "retention", "*.json")
		},
		"connection": func(f *engineFixture, _ *api.WorkerTask) string {
			return filepath.Join(f.engine.BranchRoot, ".adapter", "*", "*", "connections", "*.json")
		},
		"branch": func(_ *engineFixture, task *api.WorkerTask) string {
			return filepath.Join(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), "state.json")
		},
	}
	setup := func(t *testing.T, pattern func(*engineFixture, *api.WorkerTask) string) (*engineFixture, *api.WorkerTask, []string) {
		f := newEngineFixture(t)
		task := f.claimMountedWorker()
		view := f.liveView(task.WorkspaceRoot)
		mutate(t, view, "checkpoint-A\n")
		f.publish(task, view, "cp-A")
		f.boot()
		paths, err := filepath.Glob(pattern(f, task))
		if err != nil || len(paths) == 0 {
			t.Fatalf("no such record: %v, %v", paths, err)
		}
		return f, task, paths
	}
	t.Run("branch missing on a full disk", func(t *testing.T) {
		f := newEngineFixture(t)
		task := f.claimMountedWorker()
		view := f.liveView(task.WorkspaceRoot)
		mutate(t, view, "checkpoint-A\n")
		f.publish(task, view, "cp-A")
		mutate(t, view, "unpublished\n")
		testutil.FailErr(t, "lose the branch's record", os.Remove(records["branch"](f, task)))
		f.writeHook = func(_, name string, _ []byte) error {
			if strings.HasPrefix(name, "intr-") {
				return syscall.ENOSPC
			}
			return nil
		}
		f.boot()
		testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
		if got, _ := f.engine.Queue.Get(task.ID); got.Status != api.WorkerStatusCanceled {
			t.Fatalf("the stopped worker is %s", got.Status)
		}
		if _, err := os.Lstat(view.BackingDir); err != nil {
			t.Fatalf("the files that could not be saved are gone: %v", err)
		}
	})
	for name, pattern := range records {
		t.Run(name+" not read", func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root reads a closed file")
			}
			f, task, paths := setup(t, pattern)
			for _, path := range paths {
				testutil.FailErr(t, "close "+path, os.Chmod(path, 0))
			}
			err := f.engine.Queue.Cancel(t.Context(), task.ID, nil)
			got, _ := f.engine.Queue.Get(task.ID)
			for _, path := range paths {
				testutil.FailErr(t, "open "+path, os.Chmod(path, 0o600))
			}
			if err == nil || got.Status.IsTerminal() {
				t.Fatalf("the stop was recorded without reading the %s: %s, %v", name, got.Status, err)
			}
			testutil.FailErr(t, "stop again", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
			if got, _ := f.engine.Queue.Get(task.ID); got.Status != api.WorkerStatusCanceled {
				t.Fatalf("the stopped worker is %s", got.Status)
			}
		})
		t.Run(name+" damaged", func(t *testing.T) {
			f, task, paths := setup(t, pattern)
			for _, path := range paths {
				testutil.FailErr(t, "damage "+path, os.WriteFile(path, []byte("{"), 0o600))
			}
			testutil.FailErr(t, "stop", f.engine.Queue.Cancel(t.Context(), task.ID, nil))
			if got, _ := f.engine.Queue.Get(task.ID); got.Status != api.WorkerStatusCanceled {
				t.Fatalf("the stopped worker is %s", got.Status)
			}
			// The view is gone, so what is left of the workspace is no workspace for a next round.
			if present, err := workspace.BranchTreePresent(task.WorkspaceRoot); present && err == nil {
				t.Fatal("the folder of the lost view passes for the workspace")
			}
		})
	}
}

func TestDiskFullDuringRecoveryKeepsLastResultAndRetries(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "checkpoint-A\n")
	f.publish(task, view, "cp-A")
	mutate(t, view, "unsealed\n")

	full := true
	f.writeHook = func(_, name string, _ []byte) error {
		if full {
			return syscall.ENOSPC
		}
		return nil
	}
	engine := f.boot()
	err := engine.RecoverWorkerViews(t.Context())
	if err != nil && !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("recovery on a full disk: %v", err)
	}
	full = false
	if _, statErr := os.Stat(task.WorkspaceRoot); statErr != nil {
		t.Fatalf("disk-full recovery removed data: %v", statErr)
	}
	engine = f.boot()
	testutil.FailErr(t, "retry startup recovery", engine.RecoverWorkerViews(t.Context()))
	if got := f.readBranch(task.WorkspaceRoot, "app.txt"); got != "checkpoint-A\n" {
		t.Fatalf("branch after retry %q", got)
	}
	if records, err := engine.Recovery.ListInterruptedRecords(task.ID); err != nil || len(records) != 1 || !quarantineHolds(t, records[0].QuarantineDir, "unsealed\n") {
		t.Fatalf("unsealed work after retry: %+v err=%v", records, err)
	}
}

// [process-crash evidence, not physical power-loss proof] Same-boot writers settle before
// recovery proceeds, and a process that only shares a PID value is never signaled.
func TestRestartSettlesSurvivingRecordedWriterAndNothingElse(t *testing.T) {
	writer := startSleeper(t)
	bystander := startSleeper(t)
	writerIdentity, err := adapter.CurrentProcessIdentity(writer.Process.Pid)
	if err != nil {
		t.Skipf("no process identity on this platform: %v", err)
	}
	bystanderIdentity, err := adapter.CurrentProcessIdentity(bystander.Process.Pid)
	testutil.FailErr(t, "bystander identity", err)

	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "checkpoint-A\n")
	f.publish(task, view, "cp-A")
	testutil.FailErr(t, "record writer", f.engine.Recovery.RecordWorkerProcess(task.ID, task.ID, writerIdentity))
	reused := adapter.ProcessIdentity{PID: bystanderIdentity.PID, Started: bystanderIdentity.Started + 1, BootID: bystanderIdentity.BootID}
	testutil.FailErr(t, "record reused pid", f.engine.Recovery.RecordWorkerProcess(task.ID, task.ID, reused))

	engine := f.boot()
	testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))
	if !writerIdentity.Ended() {
		t.Fatal("recorded writer survived settlement")
	}
	if bystanderIdentity.Ended() {
		t.Fatal("a process that only shares a recorded PID was stopped")
	}
}

func startSleeper(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", "read _")
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "sleeper stdin", err)
	testutil.FailErr(t, "start sleeper", cmd.Start())
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Process.Kill(); <-done })
	return cmd
}

// Fixture evidence: the rebuild runs on the fixture mounted adapter, with no kernel mount.
func TestRebuiltMountedViewPublishesAndSettlesLikeAClaimedOne(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	view := f.liveView(task.WorkspaceRoot)
	mutate(t, view, "checkpoint-A\n")
	f.publish(task, view, "cp-A")

	f.selector = mountedSelector()
	engine := f.boot()
	testutil.FailErr(t, "startup recovery", engine.RecoverWorkerViews(t.Context()))

	root := task.WorkspaceRoot
	if _, ok := consumer.LookupBranchEngine(root); !ok {
		t.Fatal("rebuilt view has no consumer engine")
	}
	rebuilt := f.liveView(root)
	if rebuilt.ViewID == view.ViewID {
		t.Fatalf("view %s was not rebuilt", rebuilt.ViewID)
	}
	mutate(t, rebuilt, "after-rebuild\n")
	published, err := workspace.PublishBranchCheckpoint(t.Context(), root)
	testutil.FailErr(t, "publish rebuilt view", err)
	journal, err := engine.Recovery.LoadWorkerJournal(task.ID)
	testutil.FailErr(t, "journal", err)
	_, recorded, ok := workspace.BranchCheckpoint(root)
	if !ok || published != recorded || journal.LastPublishedCheckpointID != recorded || recorded == "cp-A" {
		t.Fatalf("published=%q recorded=%q journal=%q", published, recorded, journal.LastPublishedCheckpointID)
	}

	testutil.FailErr(t, "destroy", engine.Workspace.DestroyWorkerWorkspace(t.Context(), &workspace.Binding{ID: task.ID, Root: root}))
	if _, ok := consumer.LookupBranchEngine(root); ok {
		t.Fatal("settlement left the rebuilt view's engine registered")
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("branch remains: %v", err)
	}
}

func TestSettlingALiveViewWithdrawsItsEngine(t *testing.T) {
	f := newEngineFixture(t)
	task := f.claimMountedWorker()
	viewID := f.liveView(task.WorkspaceRoot).ViewID
	if _, ok := consumer.LookupBranchEngine(task.WorkspaceRoot); !ok {
		t.Fatal("claim registered no engine")
	}
	testutil.FailErr(t, "settle", f.engine.Workspace.SettleBranchRuntime(t.Context(), task.WorkspaceRoot))
	if _, ok := consumer.LookupBranchEngine(task.WorkspaceRoot); ok {
		t.Fatal("settlement left the engine registered")
	}
	if _, _, live := f.views.AdapterForView(viewID); live {
		t.Fatal("settlement left the view registered")
	}
}

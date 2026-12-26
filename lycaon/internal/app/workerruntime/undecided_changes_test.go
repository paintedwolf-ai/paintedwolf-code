package workerruntime

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/branchretention"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *engineFixture) merges(lanes *worker.WorkerLanes) *worker.MergeService {
	return &worker.MergeService{
		Queue: f.engine.Queue, Branches: f.engine.Queue.Branches, Store: f.engine.Promotions,
		Workspace: f.engine.Workspace, Lanes: lanes, DataDir: f.dataRoot,
	}
}

// land applies the round's changes to the project and reports what app.txt then holds.
func (f *engineFixture) land(lanes *worker.WorkerLanes, round *api.WorkerTask) string {
	f.t.Helper()
	landed, err := f.merges(lanes).PromoteOverlay(f.t.Context(), round.ParentSessionID, round.ID, api.PromoteOverlayInput{})
	testutil.FailErr(f.t, "land the round's changes", err)
	if landed.Status != api.WorkerMergeStatusMerged {
		f.t.Fatalf("landing = %+v", landed)
	}
	got, err := os.ReadFile(filepath.Join(f.project, "app.txt"))
	testutil.FailErr(f.t, "read the project", err)
	return string(got)
}

func (f *engineFixture) openProject() {
	f.t.Helper()
	_, err := f.engine.ReconcileWorkerSandboxes(f.t.Context(), []string{f.project})
	testutil.FailErr(f.t, "clean up when the project opens", err)
}

// opensWith opens the project and requires that it keeps the round's workspace, or drops it. A
// workspace whose folder was cleared is kept as its record.
func (f *engineFixture) opensWith(round *api.WorkerTask, kept bool) {
	f.t.Helper()
	f.openProject()
	record := enginepaths.MetaDirForBranchRoot(round.WorkspaceRoot)
	if _, err := os.Lstat(record); (err == nil) != kept {
		f.t.Fatalf("workspace kept = %t, want %t: %v", err == nil, kept, err)
	}
	if _, err := os.Lstat(round.WorkspaceRoot); !kept && !os.IsNotExist(err) {
		f.t.Fatalf("the folder is left after the decision: %v", err)
	}
}

// shelve sets the round's result aside, which decides nothing about its changes.
func (f *engineFixture) shelve(round *api.WorkerTask) {
	f.t.Helper()
	var result string
	testutil.FailErr(f.t, "find the result", f.database.QueryRowContext(f.t.Context(),
		`SELECT id FROM worker_results WHERE worker_job_id = ?`, round.ID).Scan(&result))
	_, err := workerrecords.New(f.database).SetChange(f.t.Context(), workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}, workerrecords.Op{ID: "shelve"}, result,
		workerrecords.Change{State: workerrecords.ChangeShelved, ShelveReason: "later"})
	testutil.FailErr(f.t, "shelve", err)
}

// The changes of a failed or stopped round wait for a decision like those of a finished one: opening the
// project leaves them, wherever the worker has moved since, and the decision releases the workspace.
func TestUndecidedChangesOutliveOpeningTheProject(t *testing.T) {
	const edit = "undecided edit\n"
	endings := map[string]func(*worker.SQLQueue, *api.WorkerTask) error{
		"failed": func(q *worker.SQLQueue, round *api.WorkerTask) error {
			_, err := q.Fail(t.Context(), round, errors.New("provider failed"))
			return err
		},
		"finished": func(q *worker.SQLQueue, round *api.WorkerTask) error {
			_, err := q.Complete(t.Context(), round, api.WorkerResult{Status: "complete", Summary: "done"})
			return err
		},
		"stopped": func(q *worker.SQLQueue, round *api.WorkerTask) error {
			return q.Cancel(t.Context(), round.ID, nil)
		},
	}
	end := func(f *engineFixture, ending string, round *api.WorkerTask) {
		writeTreeFile(f.t, round.WorkspaceRoot, "app.txt", edit)
		testutil.FailErr(f.t, "end the round", endings[ending](f.engine.Queue, round))
	}
	workspaces := map[string]func(*engineFixture, string) (*api.WorkerTask, *worker.WorkerLanes){
		"the round's own": func(f *engineFixture, ending string) (*api.WorkerTask, *worker.WorkerLanes) {
			round := f.claimMaterializedWorker()
			end(f, ending, round)
			return round, nil
		},
		"one its worker left": func(f *engineFixture, ending string) (*api.WorkerTask, *worker.WorkerLanes) {
			w := f.newLaneWorker()
			round := w.startRound("job-1")
			end(f, ending, round)
			next := w.startRound("job-2")
			writeTreeFile(f.t, next.WorkspaceRoot, "app.txt", "rejected edit\n")
			testutil.FailErr(f.t, "finish the next round", endings["finished"](f.engine.Queue, next))
			_, err := f.merges(w.lanes).RejectOverlay(f.t.Context(), "coord", next.ID, "wrong approach")
			testutil.FailErr(f.t, "reject the next round", err)
			moved := w.startRound("job-3")
			if moved.WorkspaceRoot == round.WorkspaceRoot {
				f.t.Fatal("the worker did not move to another workspace")
			}
			testutil.FailErr(f.t, "end the last round", endings["failed"](f.engine.Queue, moved))
			return round, w.lanes
		},
		"a closed worker's": func(f *engineFixture, ending string) (*api.WorkerTask, *worker.WorkerLanes) {
			w := f.newLaneWorker()
			round := w.startRound("job-1")
			end(f, ending, round)
			_, err := w.records.Close(f.t.Context(), w.coord, workerrecords.Op{ID: "close"}, w.workerID, "done")
			testutil.FailErr(f.t, "close the worker", err)
			return round, w.lanes
		},
	}
	decisions := map[string]func(*engineFixture, *worker.WorkerLanes, *api.WorkerTask){
		"landed": func(f *engineFixture, lanes *worker.WorkerLanes, round *api.WorkerTask) {
			if got := f.land(lanes, round); got != edit {
				f.t.Fatalf("landed %q", got)
			}
		},
		"rejected": func(f *engineFixture, lanes *worker.WorkerLanes, round *api.WorkerTask) {
			_, err := f.merges(lanes).RejectOverlay(f.t.Context(), round.ParentSessionID, round.ID, "not wanted")
			testutil.FailErr(f.t, "reject", err)
		},
	}
	for ending := range endings {
		for name, leave := range workspaces {
			for decision, decide := range decisions {
				t.Run(ending+" in "+name+", then "+decision, func(t *testing.T) {
					f := newEngineFixture(t)
					f.bindWorkspace(adapter.NewSelector("", nil, nil, adapter.NewEagerCopyAdapter()))
					round, lanes := leave(f, ending)

					f.opensWith(round, true)
					decide(f, lanes, round)
					f.opensWith(round, false)
				})
			}
		}
		t.Run(ending+" in one its worker left, shelved, then landed", func(t *testing.T) {
			f := newEngineFixture(t)
			f.bindWorkspace(adapter.NewSelector("", nil, nil, adapter.NewEagerCopyAdapter()))
			round, lanes := workspaces["one its worker left"](f, ending)
			f.shelve(round)
			f.opensWith(round, true)
			decisions["landed"](f, lanes, round)
			f.opensWith(round, false)
		})
		t.Run(ending+" gives up its space and is rebuilt", func(t *testing.T) {
			f := newEngineFixture(t)
			round, lanes := workspaces["the round's own"](f, ending)
			_, err := branchretention.ReclaimSealed(t.Context(), f.engine.BranchRetentionDeps())
			testutil.FailErr(t, "reclaim", err)
			if present, err := workspace.BranchTreePresent(round.WorkspaceRoot); err != nil || present {
				t.Fatalf("the workspace still takes up space: %v", err)
			}
			f.openProject()
			if got := f.land(lanes, round); got != edit {
				t.Fatalf("landed %q", got)
			}
		})
	}
}

// However a round ends and whatever its workspace is, its changes wait under its own result, never
// under the checkpoint an earlier round left there. A round that changed nothing leaves nothing to decide.
func TestAnEndedRoundOffersItsOwnChanges(t *testing.T) {
	const edit = "second round\n"
	for kind, workspaces := range map[string]func() *adapter.Selector{"copied": materializedSelector, "mounted": mountedSelector} {
		for _, how := range []string{"finished", "failed", "stopped"} {
			write := func(w *laneWorker, round *api.WorkerTask, content string) {
				if kind == "mounted" {
					mutate(w.t, w.liveView(round.WorkspaceRoot), content)
					return
				}
				writeTreeFile(w.t, round.WorkspaceRoot, "app.txt", content)
			}
			t.Run(kind+"/"+how+"/unchanged", func(t *testing.T) {
				w := newLaneWorkerIn(t, workspaces())
				round := w.startRound("job-1")
				testutil.FailErr(t, "end the round", endRound(t, w.engine.Queue, round, how))
				ended, _ := w.engine.Queue.Get(round.ID)
				if ended.MergeStatus != api.WorkerMergeStatusAborted || ended.KeptWorkspace != "" {
					t.Fatalf("a round without changes left some to decide on: %+v", ended)
				}
			})
			for _, decision := range []string{"landed", "rejected"} {
				t.Run(kind+"/"+how+"/"+decision, func(t *testing.T) {
					w := newLaneWorkerIn(t, workspaces())
					first := w.startRound("job-1")
					write(w, first, "first round\n")
					testutil.FailErr(t, "end the first round", endRound(t, w.engine.Queue, first, "failed"))
					round := w.startRound("job-2")
					write(w, round, edit)
					testutil.FailErr(t, "end the round", endRound(t, w.engine.Queue, round, how))
					if ended, _ := w.engine.Queue.Get(round.ID); ended.MergeStatus != api.WorkerMergeStatusPending {
						t.Fatalf("the changes do not wait for a decision: %+v", ended)
					}
					want := edit
					if decision == "landed" {
						w.land(w.lanes, round)
					} else {
						_, err := w.merges(w.lanes).RejectOverlay(t.Context(), "coord", round.ID, "not wanted")
						testutil.FailErr(t, "reject", err)
						want = "trunk\n"
					}
					if got := w.readBranch(w.project, "app.txt"); got != want {
						t.Fatalf("the project has %q", got)
					}
				})
			}
		}
	}
}

// Changes that no checkpoint could take when their round ended stay in its workspace, which the job
// names. Nothing is offered until they are published, not even the checkpoint of an earlier round, and
// they are published when the workspace is opened again.
func TestChangesThatNoCheckpointCouldTakeStayInTheirWorkspace(t *testing.T) {
	const edit = "second round\n"
	ends := map[string]func(*laneWorker, *api.WorkerTask) error{
		"failed": func(w *laneWorker, round *api.WorkerTask) error {
			return endRound(w.t, w.engine.Queue, round, "failed")
		},
		"stopped": func(w *laneWorker, round *api.WorkerTask) error {
			return endRound(w.t, w.engine.Queue, round, "stopped")
		},
		"stopped with its workflow": func(w *laneWorker, round *api.WorkerTask) error {
			_, err := w.database.ExecContext(w.t.Context(), `UPDATE worker_jobs SET workflow_run_id = 'run' WHERE id = ?`, round.ID)
			testutil.FailErr(w.t, "bind the run", err)
			return (&worker.RunStopService{Queue: w.engine.Queue}).CancelWorkersByRunID(w.t.Context(), "run", "stop")
		},
	}
	restart := func(w *laneWorker) {
		w.boot()
		w.bindRecords()
		testutil.FailErr(w.t, "start again", w.engine.RecoverWorkerViews(w.t.Context()))
		w.openProject()
	}
	for how, end := range ends {
		for _, opened := range []string{"a restart", "the worker's next round"} {
			t.Run(how+", then "+opened, func(t *testing.T) {
				full := false
				f := newEngineFixture(t)
				f.selector = materializedSelector()
				f.faults = func(phase recovery.TransitionPhase, _ string) error {
					if full && phase == recovery.PhasePublication {
						return syscall.ENOSPC
					}
					return nil
				}
				f.boot()
				w := f.newLaneWorker()
				first := w.startRound("job-1")
				writeTreeFile(t, first.WorkspaceRoot, "app.txt", "first round\n")
				testutil.FailErr(t, "end the first round", endRound(t, w.engine.Queue, first, "failed"))
				round := w.startRound("job-2")
				writeTreeFile(t, round.WorkspaceRoot, "app.txt", edit)

				assertUnkept := func(when string) {
					t.Helper()
					ended, _ := w.engine.Queue.Get(round.ID)
					if !ended.Status.IsUnsuccessful() || ended.MergeStatus != api.WorkerMergeStatusAborted || ended.KeptWorkspace != round.WorkspaceRoot ||
						ended.Result == nil || ended.Result.UnsavedChanges == "" {
						t.Fatalf("%s the round is %+v", when, ended)
					}
					if _, err := w.merges(w.lanes).PromoteOverlay(t.Context(), "coord", round.ID, api.PromoteOverlayInput{}); err == nil {
						t.Errorf("%s the landing was not refused", when)
					}
					if got := w.readBranch(w.project, "app.txt"); got != "trunk\n" {
						t.Fatalf("%s the project has %q", when, got)
					}
					if got := w.readBranch(round.WorkspaceRoot, "app.txt"); got != edit {
						t.Fatalf("%s the workspace has %q", when, got)
					}
				}
				full = true
				testutil.FailErr(t, "end the round", end(w, round))
				assertUnkept("when it ended")
				restart(w)
				assertUnkept("after a restart without room")

				full = false
				if opened == "a restart" {
					restart(w)
				} else {
					w.startRound("job-3")
					testutil.FailErr(t, "stop job-3 before landing earlier round", w.engine.Queue.Cancel(t.Context(), "job-3", nil))
				}
				if kept, _ := w.engine.Queue.Get(round.ID); kept.MergeStatus != api.WorkerMergeStatusPending || kept.KeptWorkspace != "" {
					t.Fatalf("the changes do not wait for a decision: %+v", kept)
				}
				if got := w.land(w.lanes, round); got != edit {
					t.Fatalf("landed %q", got)
				}
			})
		}
	}
}

// A stop that could not be recorded has already published the changes. The next
// attempt finds that first checkpoint and does not publish a second time, even
// if every further publication is refused, for both copied and mounted views.
func TestARepeatedStopKeepsWhatTheFirstOnePublished(t *testing.T) {
	for kind, workspaces := range map[string]func() *adapter.Selector{"copied": materializedSelector, "mounted": mountedSelector} {
		t.Run(kind, func(t *testing.T) {
			refusePublish := false
			f := newEngineFixture(t)
			f.selector = workspaces()
			f.faults = func(phase recovery.TransitionPhase, _ string) error {
				if refusePublish && phase == recovery.PhasePublication {
					return syscall.ENOSPC
				}
				return nil
			}
			f.boot()
			w := f.newLaneWorker()
			round := w.startRound("job-1")
			if kind == "mounted" {
				mutate(t, w.liveView(round.WorkspaceRoot), "stopped edit\n")
			} else {
				writeTreeFile(t, round.WorkspaceRoot, "app.txt", "stopped edit\n")
			}
			_, err := w.database.ExecContext(t.Context(), `CREATE TRIGGER refuse_the_stop BEFORE UPDATE OF status ON worker_jobs WHEN NEW.status = 'canceled'
				BEGIN SELECT RAISE(ABORT, 'the store refuses the stop'); END`)
			testutil.FailErr(t, "make the store refuse", err)
			if err := w.engine.Queue.Cancel(t.Context(), round.ID, nil); err == nil {
				t.Fatal("the stop was recorded")
			}
			_, firstCheckpoint, ok := workspace.BranchCheckpoint(round.WorkspaceRoot)
			if !ok || firstCheckpoint == "" {
				t.Fatal("first stop did not record a published checkpoint")
			}

			// Refuse every further publication before retrying the stop.
			refusePublish = true
			_, err = w.database.ExecContext(t.Context(), `DROP TRIGGER refuse_the_stop`)
			testutil.FailErr(t, "repair the store", err)
			testutil.FailErr(t, "stop again", w.engine.Queue.Cancel(t.Context(), round.ID, nil))
			if kind == "mounted" {
				// Mounted view was released on the first stop, so nothing remains
				// to capture from and firstCheckpoint stands in.
				var recordedCheckpoint string
				testutil.FailErr(t, "read round checkpoint", w.database.QueryRowContext(t.Context(), `SELECT checkpoint_id FROM worker_rounds WHERE job_id = ?`, round.ID).Scan(&recordedCheckpoint))
				if recordedCheckpoint != firstCheckpoint {
					t.Fatalf("recorded checkpoint = %q, want first checkpoint %q", recordedCheckpoint, firstCheckpoint)
				}
			} else {
				// Copied folder still exists on disk: when re-publishing fails,
				// the old checkpoint does not stand in as complete; unsaved + folder stay.
				got, ok := w.engine.Queue.Get(round.ID)
				if !ok || got.MergeStatus != api.WorkerMergeStatusAborted || got.KeptWorkspace == "" || got.Result == nil || got.Result.UnsavedChanges == "" {
					t.Fatalf("copied stop with refused publish = %+v, want kept workspace and unsaved reason", got)
				}
				refusePublish = false
				testutil.FailErr(t, "settle kept changes once publish works", w.engine.Queue.Branches.KeepEndedChanges(t.Context(), round.WorkspaceRoot))
			}
			if got := w.land(w.lanes, round); got != "stopped edit\n" {
				t.Fatalf("landed %q", got)
			}
		})
	}
}

// TestStoppedCopyWithUnreadableStatManifestOffersChangesOnNextStart verifies
// that when publication fails and the stat manifest cannot be read during
// release, FinishCanceled does not mistake the unreadable manifest for recovery:
// the workspace stays recorded on the job and offers its changes on the next start.
func TestStoppedCopyWithUnreadableStatManifestOffersChangesOnNextStart(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not block root reads")
	}
	const edit = "unreadable manifest edit\n"
	full := false
	publishHits := 0
	f := newEngineFixture(t)
	f.selector = materializedSelector()
	f.faults = func(phase recovery.TransitionPhase, _ string) error {
		if full && phase == recovery.PhasePublication {
			publishHits++
			return syscall.ENOSPC
		}
		return nil
	}
	f.boot()
	w := f.newLaneWorker()
	round := w.startRound("job-1")
	writeTreeFile(t, round.WorkspaceRoot, "app.txt", edit)

	manifest := enginepaths.StatManifestForBranchRoot(round.WorkspaceRoot)
	t.Cleanup(func() { _ = os.Chmod(manifest, 0o600) })

	full = true
	testutil.FailErr(t, "make manifest unreadable", os.Chmod(manifest, 0o000))
	testutil.FailErr(t, "stop with unreadable manifest", w.engine.Queue.Cancel(t.Context(), round.ID, nil))
	if publishHits == 0 {
		t.Fatal("cancel did not reach publication before releasing the stopped branch")
	}
	if workspace.BranchHasView(round.WorkspaceRoot) {
		t.Fatal("stopped branch still has a live view; unreadable manifest path was not exercised")
	}
	testutil.FailErr(t, "restore manifest permissions", os.Chmod(manifest, 0o600))

	ended, ok := w.engine.Queue.Get(round.ID)
	if !ok || ended.Status != api.WorkerStatusCanceled || ended.MergeStatus != api.WorkerMergeStatusAborted ||
		ended.KeptWorkspace != round.WorkspaceRoot || ended.Result == nil || ended.Result.UnsavedChanges == "" {
		t.Fatalf("stopped round lost kept workspace on unreadable manifest: %+v", ended)
	}

	full = false
	w.boot()
	w.bindRecords()
	testutil.FailErr(t, "recover on next start", w.engine.RecoverWorkerViews(t.Context()))
	w.openProject()
	if kept, _ := w.engine.Queue.Get(round.ID); kept.MergeStatus != api.WorkerMergeStatusPending || kept.KeptWorkspace != "" {
		t.Fatalf("changes not offered after restart: %+v", kept)
	}
	if got := w.land(w.lanes, round); got != edit {
		t.Fatalf("landed %q, want %q", got, edit)
	}
}

// TestEditsAfterPublishedCheckpointAreCapturedOnEnd verifies that when a round
// publishes a checkpoint and then continues under the same job ID (after a
// commit failure, a decision suspension, or a lost claim), ending the round by
// stop or failure captures any later edits instead of reusing the stale
// checkpoint, and keeps unsaved + folder if the fresh publication fails.
func TestEditsAfterPublishedCheckpointAreCapturedOnEnd(t *testing.T) {
	const (
		firstEdit  = "first edit\n"
		secondEdit = "second edit after checkpoint\n"
	)
	for _, kind := range []string{"copied", "mounted"} {
		for _, afterPublish := range []string{"commit_fails", "decision_suspends", "claim_lost"} {
			for _, moreEdits := range []bool{false, true} {
				for _, endMode := range []string{"stop", "fail"} {
					restarts := []bool{false}
					if kind == "copied" {
						restarts = []bool{false, true}
					}
					for _, withRestart := range restarts {
						name := fmt.Sprintf("%s/%s/more=%v/%s/restart=%v", kind, afterPublish, moreEdits, endMode, withRestart)
						t.Run(name, func(t *testing.T) {
							f := newEngineFixture(t)
							if kind == "mounted" {
								f.selector = mountedSelector()
							} else {
								f.selector = materializedSelector()
							}
							f.boot()
							w := f.newLaneWorker()
							round := w.startRound("job-1")
							applyEdit := func(body string) {
								if kind == "mounted" {
									mutate(t, w.liveView(round.WorkspaceRoot), body)
								} else {
									writeTreeFile(t, round.WorkspaceRoot, "app.txt", body)
								}
							}
							applyEdit(firstEdit)

							// Simulate an earlier publication for this same job ID that did
							// not settle the round (commit failed, decision suspended, or claim lost).
							firstCP, err := workspace.PublishRoundCheckpoint(t.Context(), round.WorkspaceRoot, round.ID)
							testutil.FailErr(t, "first publish", err)
							if firstCP == "" {
								t.Fatal("expected non-empty first checkpoint")
							}
							switch afterPublish {
							case "decision_suspends":
								_, err := w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'held' WHERE id = ?`, round.ID)
								testutil.FailErr(t, "suspend job", err)
								_, err = w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'running' WHERE id = ?`, round.ID)
								testutil.FailErr(t, "resume job", err)
							case "claim_lost":
								// Expire the active claim, recover it to pending, and claim the
								// next attempt under the same job ID.
								_, err := w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, round.ID)
								testutil.FailErr(t, "expire claim", err)
								_, err = w.engine.Queue.RecoverExpiredClaims(t.Context())
								testutil.FailErr(t, "recover expired claim", err)
								reclaimed, err := w.engine.Queue.ClaimNext(t.Context(), worker.ClaimRequest{
									ProjectID:       round.ProjectID,
									ClaimedBy:       "test-reclaim",
									ExecutionTarget: api.ExecutionTargetLocal,
								})
								testutil.FailErr(t, "reclaim job", err)
								if reclaimed == nil || reclaimed.ID != round.ID {
									t.Fatalf("reclaimed = %+v, want %s", reclaimed, round.ID)
								}
								round.ClaimLease = reclaimed.ClaimLease
							case "commit_fails":
								// Job stayed running after publication failed to commit.
							}

							if withRestart {
								w.boot()
								w.bindRecords()
								testutil.FailErr(t, "recover after restart", w.engine.RecoverWorkerViews(t.Context()))
							}
							want := firstEdit
							if moreEdits {
								applyEdit(secondEdit)
								want = secondEdit
							}

							if endMode == "stop" {
								testutil.FailErr(t, "stop round", w.engine.Queue.Cancel(t.Context(), round.ID, nil))
							} else {
								won, err := w.engine.Queue.Fail(t.Context(), round, errors.New("round failed"))
								testutil.FailErr(t, "fail round", err)
								if !won {
									t.Fatal("fail did not win")
								}
							}

							if got := w.land(w.lanes, round); got != want {
								t.Fatalf("landed %q, want %q", got, want)
							}
						})
					}
				}
			}
		}
	}
}

// TestKeptWorkspaceSelectsLastRoundByOrdinalNotClock verifies that when two
// rounds in the same workspace both fail to publish and have reversed
// created_at timestamps, recovery selects the second round by its round
// ordinal so only the second round holds and lands the changes.
func TestKeptWorkspaceSelectsLastRoundByOrdinalNotClock(t *testing.T) {
	full := true
	f := newEngineFixture(t)
	f.selector = materializedSelector()
	f.faults = func(phase recovery.TransitionPhase, _ string) error {
		if full && phase == recovery.PhasePublication {
			return syscall.ENOSPC
		}
		return nil
	}
	f.boot()
	w := f.newLaneWorker()

	round1 := w.startRound("job-1")
	writeTreeFile(t, round1.WorkspaceRoot, "app.txt", "round 1 edit\n")
	testutil.FailErr(t, "stop round 1", w.engine.Queue.Cancel(t.Context(), round1.ID, nil))

	round2 := w.startRound("job-2")
	writeTreeFile(t, round2.WorkspaceRoot, "app.txt", "round 2 edit\n")
	testutil.FailErr(t, "stop round 2", w.engine.Queue.Cancel(t.Context(), round2.ID, nil))

	// Reverse created_at so round 1 appears newer by wall clock than round 2.
	_, err := w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = '2026-12-26T12:00:00Z' WHERE id = ?`, round1.ID)
	testutil.FailErr(t, "set round 1 created_at later", err)
	_, err = w.database.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = '2026-12-26T11:00:00Z' WHERE id = ?`, round2.ID)
	testutil.FailErr(t, "set round 2 created_at earlier", err)

	full = false
	w.boot()
	w.bindRecords()
	testutil.FailErr(t, "recover after restart", w.engine.RecoverWorkerViews(t.Context()))

	got1, _ := w.engine.Queue.Get(round1.ID)
	got2, _ := w.engine.Queue.Get(round2.ID)
	if got1.MergeStatus != api.WorkerMergeStatusAborted || got1.KeptWorkspace != "" {
		t.Fatalf("round 1 after recovery = %+v, want aborted with cleared kept workspace", got1)
	}
	if got2.MergeStatus != api.WorkerMergeStatusPending || got2.KeptWorkspace != "" {
		t.Fatalf("round 2 after recovery = %+v, want pending merge", got2)
	}
	if _, err := w.merges(w.lanes).PromoteOverlay(t.Context(), round1.ParentSessionID, round1.ID, api.PromoteOverlayInput{}); err == nil {
		t.Fatal("round 1 landing succeeded, want refusal")
	}
	if got := w.land(w.lanes, round2); got != "round 2 edit\n" {
		t.Fatalf("round 2 landed %q, want %q", got, "round 2 edit\n")
	}
}

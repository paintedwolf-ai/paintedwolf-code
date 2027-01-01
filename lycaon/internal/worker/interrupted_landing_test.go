package worker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A landing that a crash interrupted after it changed the project is undone. When
// it cannot be, because the file was edited since, it is still listed, says why,
// and a person's confirmed removal ends it without touching the file.
func TestInterruptedLandingEndsOrStaysDecidable(t *testing.T) {
	for _, damaged := range []bool{false, true} {
		for _, edited := range []bool{false, true} {
			t.Run(map[bool]string{false: "readable", true: "damaged"}[damaged]+map[bool]string{false: " untouched", true: " edited since"}[edited], func(t *testing.T) {
				ctx := t.Context()
				f := newLayeredWorkerFixture(t, nil)
				f.queue.SetEventOutbox(eventoutbox.New(f.db, nil))
				merge, control := newMergeServiceForFixture(t, f), removalControl(t, f)
				task := f.claim(t)
				job := f.completeWithChange(t, task, func() {
					testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package changed\n"), 0o644))
				})
				testbaseline.StageCopyEviction(t, f.manager, job.WorkspaceRoot)
				testutil.FailErr(t, "clear the saved folder", f.queue.Branches.EvictBranch(ctx, job.WorkspaceRoot))
				target := filepath.Join(f.source, "main.go")
				crashDuring(t, func() {
					tx, err := beginPromoteTransactionWith(merge.hostDataDirFor(job), job.ID, []promoteMutation{{
						path: "main.go", original: []byte("package main\n"), originalExists: true, originalMode: 0o644,
						target: []byte("package changed\n"), targetExists: true,
					}}, checkpoint.TransactionConfig{Reached: func(step checkpoint.TransactionStep, _ string) error {
						if step == checkpoint.StepTargetMutated {
							panic(errPromoteCrash)
						}
						return nil
					}})
					testutil.FailErr(t, "begin landing", err)
					testutil.FailErr(t, "land", tx.apply(ctx, PromoteRootsForTask(job, merge.taskRootRefs(ctx, job)), job))
				})
				assertFileHolds(t, target, "package changed\n")
				_, err := f.db.ExecContext(ctx, `UPDATE worker_jobs SET merge_status = 'applying', merge_claim_token = 'crashed',
					merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, job.ID)
				testutil.FailErr(t, "leave an interrupted landing", err)
				if damaged {
					f.damage(t, job.ID, "created_at", "not-a-time")
				}

				want := "package main\n"
				if edited {
					want = "package person\n"
					testutil.FailErr(t, "edit the landed file", os.WriteFile(target, []byte(want), 0o644))
					for range 2 {
						var refused *toolrejection.ToolReject
						if _, err := merge.RejectOverlay(ctx, "", job.ID, "discard"); err == nil || !damaged && errors.As(err, &refused) {
							t.Fatalf("decision about a landing that cannot be undone = %v, want the reason", err)
						}
					}
				} else {
					testutil.FailErr(t, "recover", merge.RecoverOrphanedMergeApplies(ctx))
				}
				listed, err := control.ProjectDependents(ctx, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "read dependents", err)
				if len(listed.Overlays) != 1 || listed.Overlays[0].Unreadable != damaged {
					t.Fatalf("listed changes = %+v, want the interrupted job", listed.Overlays)
				}
				if damaged {
					testutil.FailErr(t, "confirmed removal", control.ForceCancelForProjectDelete(ctx, testdbseed.DefaultProjectID, listed))
				} else if edited {
					testutil.FailErr(t, "give up", merge.GiveUpChanges(ctx, "", job.ID))
				} else if _, err := merge.RejectOverlay(ctx, "", job.ID, "discard"); err != nil {
					t.Fatalf("reject after the landing was undone: %v", err)
				}
				assertFileHolds(t, target, want)
				if left, err := control.ProjectDependents(ctx, testdbseed.DefaultProjectID); err != nil || left.HasAny() {
					t.Fatalf("left after the decision = %+v, err = %v", left, err)
				}
				names, err := workerrecords.New(f.db).ReferencedBranchNames(ctx)
				testutil.FailErr(t, "read folder holders", err)
				if _, held := names[job.ID]; held {
					t.Fatal("the job still holds its folder after its changes were decided")
				}
			})
		}
	}
}

func TestGiveUpChangesWaitsForARunningLanding(t *testing.T) {
	f := newLayeredWorkerFixture(t, nil)
	task := f.claim(t)
	job := f.completeWithChange(t, task, func() {
		testutil.FailErr(t, "edit", os.WriteFile(filepath.Join(task.WorkspaceRoot, "main.go"), []byte("package changed\n"), 0o644))
	})
	_, claimed, err := f.promotions.BeginMergeApply(t.Context(), job.ID)
	if err != nil || !claimed {
		t.Fatalf("begin landing: claimed = %v, err = %v", claimed, err)
	}
	if err := newMergeServiceForFixture(t, f).GiveUpChanges(t.Context(), "", job.ID); err == nil {
		t.Fatal("gave up changes that are being landed")
	}
	if got, err := f.promotions.ReadableJob(t.Context(), job.ID); err != nil || got.MergeStatus != api.WorkerMergeStatusApplying {
		t.Fatalf("job = %+v, err = %v, want its landing untouched", got, err)
	}
}

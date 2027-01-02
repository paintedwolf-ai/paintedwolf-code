package worker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
				f := newRemovalFixture(t)
				merge := f.merge
				job, err := merge.Store.ReadableJob(ctx, f.jobID)
				testutil.FailErr(t, "read job", err)
				testbaseline.StageCopyEviction(t, f.manager, job.WorkspaceRoot)
				testutil.FailErr(t, "clear the saved folder", f.manager.EvictWorkerBranch(ctx, job.WorkspaceRoot, nil))
				dir, err := merge.landings().dirFor(job)
				testutil.FailErr(t, "find the landing journal folder", err)
				target := filepath.Join(f.source, "main.go")
				crashDuring(t, func() {
					tx, err := beginPromoteTransactionWith(dir, job.ID, []promoteMutation{{
						path: "main.go", original: checkpoint.HeldContent([]byte("package main\n")), originalExists: true, originalMode: 0o644,
						target: checkpoint.HeldContent([]byte("package changed\n")), targetExists: true,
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
				_, err = f.db.ExecContext(ctx, `UPDATE worker_jobs SET merge_status = 'applying', merge_claim_token = 'crashed',
					merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, job.ID)
				testutil.FailErr(t, "leave an interrupted landing", err)
				if damaged {
					f.damage(t, "created_at", "not-a-time")
				}

				want := "package main\n"
				if edited {
					want = "package person\n"
					testutil.FailErr(t, "edit the landed file", os.WriteFile(target, []byte(want), 0o644))
					for range 2 {
						var refused *toolrejection.ToolReject
						if _, err := merge.RejectOverlay(ctx, job.ParentSessionID, job.ID, "discard"); err == nil || !damaged && errors.As(err, &refused) {
							t.Fatalf("decision about a landing that cannot be undone = %v, want the reason", err)
						}
					}
				} else {
					testutil.FailErr(t, "recover", merge.RecoverOrphanedMergeApplies(ctx))
				}
				listed := f.dependents(t, "")
				if len(listed.Overlays) != 1 || listed.Overlays[0].Unreadable != damaged {
					t.Fatalf("listed changes = %+v, want the interrupted job", listed.Overlays)
				}
				if damaged {
					testutil.FailErr(t, "confirmed removal", f.stopWork(t, "", listed))
				} else if edited {
					_, err := merge.GiveUpOverlay(ctx, job.ID, "discard", func([]string) error { return nil })
					testutil.FailErr(t, "give up", err)
				} else if _, err := merge.RejectOverlay(ctx, job.ParentSessionID, job.ID, "discard"); err != nil {
					t.Fatalf("reject after the landing was undone: %v", err)
				}
				assertFileHolds(t, target, want)
				if left := f.dependents(t, ""); left.HasAny() {
					t.Fatalf("left after the decision = %+v", left)
				}
				names, err := f.records.ReferencedBranchNames(ctx)
				testutil.FailErr(t, "read folder holders", err)
				if _, held := names[job.ID]; held {
					t.Fatal("the job still holds its folder after its changes were decided")
				}
			})
		}
	}
}

func TestDiscardUnreadableWaitsForARunningLanding(t *testing.T) {
	f := newRemovalFixture(t)
	_, claimed, err := f.promotions.BeginMergeApply(t.Context(), f.jobID)
	if err != nil || !claimed {
		t.Fatalf("begin landing: claimed = %v, err = %v", claimed, err)
	}
	f.damage(t, "created_at", "not-a-time")
	if err := f.merge.DiscardUnreadable(t.Context(), "", f.jobID); err == nil {
		t.Fatal("gave up changes that are being landed")
	}
	if got := f.mergeStatus(t); got != string(api.WorkerMergeStatusApplying) {
		t.Fatalf("merge status = %q, want the landing untouched", got)
	}
}

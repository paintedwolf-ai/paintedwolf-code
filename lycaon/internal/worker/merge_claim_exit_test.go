package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type claimExitHook struct {
	*stackedPromotionHook
	observed     context.Context
	beforeCommit func() error
}

func (h *claimExitHook) PrepareOverlayPromotion(ctx context.Context, _ api.WorkerTask, _, _ []string) (obligation.Plan, error) {
	h.observed = ctx
	return obligation.Plan{}, h.beforeCommit()
}

func TestPromotionLeaseEndsWithWork(t *testing.T) {
	for _, empty := range []bool{false, true} {
		for _, exit := range []string{"failed rollback", "panic", "commit"} {
			t.Run(fmt.Sprintf("empty %t/%s", empty, exit), func(t *testing.T) {
				f, task, w := claimReportFolder(t, "baseline")
				if !empty {
					w.write("main.go")
				}
				f.completeUnsealed(t, task)
				svc := newMergeServiceForFixture(t, f)
				dir := promoteTransactionDir(svc.hostDataDirFor(task), task.ID)
				hook := &claimExitHook{stackedPromotionHook: &stackedPromotionHook{}, beforeCommit: func() error {
					switch exit {
					case "panic":
						panic(errPromoteCrash)
					case "failed rollback":
						testutil.FailErr(t, "move journal", os.Rename(dir, dir+".saved"))
						testutil.FailErr(t, "block journal", os.WriteFile(dir, []byte("busy"), 0600))
						return errPromoteCrash
					}
					return nil
				}}
				svc.Scans = hook
				func() {
					if exit == "panic" {
						defer func() {
							if got := recover(); !isPanicError(got, errPromoteCrash) {
								t.Fatalf("panic %v", got)
							}
						}()
					}
					out, err := svc.PromoteOverlay(t.Context(), "", task.ID, api.PromoteOverlayInput{})
					if exit == "commit" {
						if err != nil || out.Status != api.WorkerMergeStatusMerged {
							t.Fatalf("commit %v %v", out.Status, err)
						}
					} else if !errors.Is(err, errPromoteCrash) {
						t.Fatalf("promotion %v", err)
					}
				}()
				if hook.observed == nil || !errors.Is(hook.observed.Err(), context.Canceled) {
					t.Fatal("apply still active after exit")
				}
				if exit == "commit" {
					return
				}
				if exit == "failed rollback" {
					testutil.FailErr(t, "remove blocker", os.Remove(dir))
					testutil.FailErr(t, "return journal", os.Rename(dir+".saved", dir))
				}
				current, ok := f.queue.reads.Get(task.ID)
				if !ok || current.MergeStatus != api.WorkerMergeStatusApplying {
					t.Fatalf("unsettled job %v", current)
				}
				_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, task.ID)
				testutil.FailErr(t, "expire claim", err)
				won, err := svc.reclaimOrphanedApply(t.Context(), current, task.ID)
				if !won || err != nil {
					t.Fatalf("recover %v %v", won, err)
				}
				current, ok = f.queue.reads.Get(task.ID)
				if !ok || current.MergeStatus != api.WorkerMergeStatusPending {
					t.Fatalf("recovered job %v", current)
				}
				assertFileHolds(t, filepath.Join(f.source, "main.go"), "package main\n")
			})
		}
	}
}

// isPanicError reports whether a recovered panic value is target.
func isPanicError(recovered any, target error) bool {
	err, ok := recovered.(error)
	return ok && errors.Is(err, target)
}

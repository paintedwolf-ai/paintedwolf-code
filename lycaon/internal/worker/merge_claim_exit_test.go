package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/scan/obligation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
				dir := promoteTransactionDir(promoteTestDir(t, svc, task), task.ID)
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

func TestPromoteOverlayUnfinishedTransactionKeepsResultAndLandsAfterRecovery(t *testing.T) {
	t.Run("pending with an unsettled journal", func(t *testing.T) { checkUnsettledJournalRecovery(t, false) })
	t.Run("interrupted with a damaged journal", func(t *testing.T) { checkUnsettledJournalRecovery(t, true) })
}

func checkUnsettledJournalRecovery(t *testing.T, damaged bool) {
	ctx := t.Context()
	fixture := newPublishedCheckpointWorker(t)
	q, primary, jobID := fixture.queue, fixture.primary, fixture.jobID
	dataDir := t.TempDir()
	svc := &MergeService{
		Queue:    q.reads,
		Branches: q.Branches,
		Store:    fixture.promotions,
		Reject:   overlayRejectFormatter(t),
		DataDir:  dataDir,
	}

	_, err := svc.PreviewForSession(ctx, "parent-cp", jobID, "summary", nil)
	testutil.FailErr(t, "PreviewForSession", err)

	// Leave an unsettled promotion journal on disk as if an earlier landing stopped before recovery.
	task, ok := q.reads.Get(jobID)
	if !ok {
		t.Fatalf("missing seeded worker task %s", jobID)
	}
	hostDataDir := promoteTestDir(t, svc, task)
	txDir := promoteTransactionDir(hostDataDir, jobID)
	_, err = checkpoint.BeginTransaction(checkpoint.TransactionConfig{
		Dir: txDir,
		ID:  promoteTransactionID(jobID),
	})
	testutil.FailErr(t, "seed unfinished promotion transaction", err)

	expire := func() {
		t.Helper()
		_, err := fixture.db.ExecContext(ctx, `UPDATE worker_jobs SET merge_lease_expires_at = '2000-01-01T00:00:00Z' WHERE id = ?`, jobID)
		testutil.FailErr(t, "expire claim", err)
	}
	journal := filepath.Join(txDir, "transaction.json")
	original, err := os.ReadFile(journal)
	testutil.FailErr(t, "read recovery journal", err)
	want := checkpoint.ErrTransactionUnfinished
	if damaged {
		_, won, err := fixture.promotions.BeginMergeApply(ctx, jobID)
		if err != nil || !won {
			t.Fatalf("claim interrupted landing: %v, %v", won, err)
		}
		expire()
		testutil.FailErr(t, "damage journal", os.WriteFile(journal, []byte("{}"), 0o600))
		want = checkpoint.ErrInvalidManifest
	}

	_, err = svc.PromoteOverlay(ctx, "parent-cp", jobID, api.PromoteOverlayInput{})
	tr := toolrejection.AsToolReject(err)
	if !errors.Is(err, want) || tr == nil || tr.Code != policycode.OverlayPromoteBlocked || tr.Data["reason"] != "transaction_unfinished" {
		t.Fatalf("unsettled landing lost its cause or recovery action: %v, %+v", err, tr)
	}
	task, ok = q.reads.Get(jobID)
	if !ok || task.MergeStatus != api.WorkerMergeStatusApplying {
		t.Fatalf("unsettled transaction is no longer eligible for recovery: %+v", task)
	}
	if damaged {
		testutil.FailErr(t, "restore journal", os.WriteFile(journal, original, 0o600))
	}
	expire()

	res, err := svc.PromoteOverlay(ctx, "parent-cp", jobID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "PromoteOverlay after recovery", err)
	if res.Status != api.WorkerMergeStatusMerged {
		t.Fatalf("PromoteOverlay status after recovery = %q, want %q", res.Status, api.WorkerMergeStatusMerged)
	}
	got, err := os.ReadFile(filepath.Join(primary, "app.go"))
	testutil.FailErr(t, "read promoted app.go", err)
	if string(got) != fixture.workerContent {
		t.Fatalf("app.go after recovery promotion = %q, want %q", string(got), fixture.workerContent)
	}
}

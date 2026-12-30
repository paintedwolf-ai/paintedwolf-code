package worker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	hostDataDir := svc.hostDataDirFor(task)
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

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/pkg/api"
)

// recoverInterruptedPromote rolls back an expired promotion.
func (s *MergeService) recoverInterruptedPromote(ctx context.Context, task *api.WorkerTask, jobID string) error {
	reclaimed, err := s.reclaimOrphanedApply(ctx, task, jobID)
	if err != nil {
		return err
	}
	if !reclaimed {
		return s.applyingElsewhere(ctx, jobID)
	}
	return nil
}

func (s *MergeService) applyingElsewhere(ctx context.Context, jobID string) error {
	return s.reject(ctx, policycode.OverlayPromoteNotPending, map[string]any{
		"job_id": jobID,
		"reason": "another promote is applying this overlay",
	})
}

// reclaimOrphanedApply restores one expired promotion.
func (s *MergeService) reclaimOrphanedApply(ctx context.Context, task *api.WorkerTask, jobID string) (bool, error) {
	if s.Store == nil {
		return false, fmt.Errorf("recover interrupted promote: merge store not configured")
	}
	token, ok, err := s.Store.ReclaimExpiredMergeApply(ctx, jobID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if err := s.recoverLanding(ctx, task, jobID); err != nil {
		// The next attempt must learn the reason, not that a landing is under way.
		cleanupCtx, cancel := promoteCleanupContext(ctx)
		defer cancel()
		return true, errors.Join(fmt.Errorf("%w: %w", checkpoint.ErrTransactionUnfinished, err), s.Store.ExpireMergeApply(cleanupCtx, jobID, token))
	}
	cleanupCtx, cancel := promoteCleanupContext(ctx)
	err = s.Store.ReleaseMergeApply(cleanupCtx, jobID, token)
	cancel()
	if err != nil {
		return true, fmt.Errorf("recover interrupted promote status: %w", err)
	}
	return true, nil
}

// Only applying jobs enter recovery. Leave the claim to expire while a journal remains.
func (s *MergeService) failedTransactionStart(ctx context.Context, claim *mergeApplyClaim, err error) error {
	if errors.Is(err, checkpoint.ErrTransactionUnfinished) {
		return err
	}
	return errors.Join(err, claim.release(ctx))
}

// errPromotionUnconfirmed reports a landing whose job row could not be read after its commit failed.
var errPromotionUnconfirmed = errors.New("whether the landing was committed is not known")

// confirmPromotion asks the job row about a commit that returned cause: an error after the commit
// does not undo it. It returns nil for a committed landing.
func confirmPromotion(ctx context.Context, jobs MergeQueue, store MergeStore, in promoteFinishInput, commit PromotionCommit, cause error) error {
	task, ok := jobs.Get(in.jobID)
	if !ok || task == nil {
		return errors.Join(errPromotionUnconfirmed, cause)
	}
	if task.MergeStatus != api.WorkerMergeStatusMerged {
		return cause
	}
	slog.WarnContext(ctx, "landing committed although its commit returned an error", "job_id", in.jobID, "err", cause)
	// Committing a merged job again changes nothing and tells those who wait for it.
	commitCtx, cancel := promoteCleanupContext(ctx)
	defer cancel()
	if err := store.CommitPromotion(commitCtx, in.jobID, in.claim.token, commit); err != nil {
		slog.WarnContext(ctx, "committed landing not announced", "job_id", in.jobID, "err", err)
	}
	return nil
}

// failPromoteTransaction rolls the target back before the job returns to pending. If rollback
// cannot finish the job stays applying, so its expired lease brings recovery back to the record.
// So does a landing that may be committed: its files stay until recovery has read the job row.
func failPromoteTransaction(ctx context.Context, tx *promoteTransaction, revertPending func() error, cause error) error {
	if errors.Is(cause, errPromotionUnconfirmed) {
		return cause
	}
	cleanupCtx, cancel := promoteCleanupContext(ctx)
	defer cancel()
	if err := tx.rollback(cleanupCtx); err != nil {
		return errors.Join(checkpoint.ErrTransactionUnfinished, err, cause)
	}
	return errors.Join(cause, revertPending())
}

func closeCommittedPromoteTransaction(ctx context.Context, tx *promoteTransaction, jobID string) {
	if err := tx.close(); err != nil {
		slog.WarnContext(ctx, "committed promote journal cleanup deferred", "job_id", jobID, "err", err)
	}
	if tx.afterCommit != nil {
		if err := tx.afterCommit(); err != nil {
			slog.WarnContext(ctx, "committed promote settlement deferred", "job_id", jobID, "err", err)
		}
	}
}

// endsPromoteRecord reports that nothing rolls a merge back any more: it landed,
// or its change was given up with the files left as they were.
func endsPromoteRecord(status api.WorkerMergeStatus) bool {
	return status == api.WorkerMergeStatusMerged || status == api.WorkerMergeStatusRejected
}

// settleCommittedPromotes finishes the close a crash interrupted after a merge
// landed or was given up. The job row is the commit fact: any other status keeps
// its journal.
func settleCommittedPromotes(ctx context.Context, jobs MergeQueue, dataDir string) {
	dirs, err := project.HostDataDirs(dataDir)
	if err != nil {
		slog.WarnContext(ctx, "committed promote settlement deferred", "err", err)
		return
	}
	for _, dir := range dirs {
		// Most projects have never promoted; do not leave a lock file in each of them.
		if exists, err := promotionEntry(filepath.Join(dir, promoteTransactionsDirName), os.ModeDir); err != nil || !exists {
			continue
		}
		lock, err := acquirePromoteFileLock(ctx, dir)
		if err != nil {
			slog.WarnContext(ctx, "committed promote settlement deferred", "dir", dir, "err", err)
			continue
		}
		settleCommittedPromotesIn(ctx, jobs, dir)
		lock.release()
	}
}

func settleCommittedPromotesIn(ctx context.Context, jobs MergeQueue, dir string) {
	journals := filepath.Join(dir, promoteTransactionsDirName)
	entries, err := os.ReadDir(journals)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.WarnContext(ctx, "committed promote settlement deferred", "dir", journals, "err", err)
		}
		return
	}
	for _, entry := range entries {
		name, path := entry.Name(), filepath.Join(journals, entry.Name())
		var err error
		switch {
		case entry.IsDir() && strings.HasSuffix(name, promoteTransactionSuffix):
			err = settleTransactionIfCommitted(jobs, dir, path)
		case entry.Type().IsRegular() && strings.HasSuffix(name, shippedPromoteJournal) && !strings.HasPrefix(name, "."):
			err = settleShippedJournalIfCommitted(jobs, dir, path)
		}
		if err != nil {
			slog.WarnContext(ctx, "committed promote settlement deferred", "journal", path, "err", err)
		}
	}
}

func settleTransactionIfCommitted(jobs MergeQueue, dir, path string) error {
	id, found, err := checkpoint.ReadTransactionID(path)
	if err != nil {
		return err
	}
	if !found {
		// A close removes the journal first, so what remains carries no authority.
		return os.RemoveAll(path)
	}
	jobID, ok := jobIDFromPromoteTransactionID(id)
	if !ok || promoteTransactionDir(dir, jobID) != path {
		return fmt.Errorf("promote transaction %q is not bound to its job", id)
	}
	task, ok := jobs.Get(jobID)
	if !ok || task == nil || !endsPromoteRecord(task.MergeStatus) {
		return nil
	}
	return checkpoint.RemoveTransactionRecord(path)
}

func settleShippedJournalIfCommitted(jobs MergeQueue, dir, path string) error {
	journal, found, err := readShippedPromoteJournal(path)
	if err != nil || !found {
		return err
	}
	if shippedPromoteJournalPath(dir, journal.JobID) != path {
		return fmt.Errorf("promote transaction %q is not bound to its job", journal.JobID)
	}
	task, ok := jobs.Get(journal.JobID)
	if !ok || task == nil || !endsPromoteRecord(task.MergeStatus) {
		return nil
	}
	return removeShippedPromoteJournal(path)
}

// syncPromoteTransactionDir makes a journal removal durable.
func syncPromoteTransactionDir(dir *os.File) error {
	if err := fssync.File(dir); err != nil {
		return fmt.Errorf("sync promote transaction directory: %w", err)
	}
	return nil
}

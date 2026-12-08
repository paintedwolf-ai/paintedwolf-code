package sourceledger

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/storageusage"
	"github.com/lycaon/lycaon/internal/workcount"
)

// ErrBlobMaintenanceDeferred reports that a capture held the object store when
// a pass tried for it. Progress so far stands; the caller tries again later.
var ErrBlobMaintenanceDeferred = errors.New("source blob maintenance deferred behind a capture")

const (
	blobMaintenanceBatchSize = 256
	// BlobGCInterval separates complete sweeps of the object store.
	BlobGCInterval = 5 * time.Minute
	// BlobGCRetry is how soon a deferred sweep tries again.
	BlobGCRetry = 30 * time.Second
)

// Maintenance leases exclude in-flight captures; writer transactions serialize
// reference checks against ledger writes without acquiring recordMu.

// StorageUsage reports revision-content retention.
func (s *Retention) StorageUsage(ctx context.Context) (storageusage.Usage, error) {
	used, err := s.queries.SumSourceBlobObjectBytes(ctx)
	if err != nil {
		return storageusage.Usage{}, err
	}
	return storageusage.Usage{
		Lane:      storageusage.LaneSourceBlobs,
		Scope:     storageusage.ScopeDevice,
		UsedBytes: asInt64(used),
	}, nil
}

// SweepBlobs scans shards and drains reclamation in batches. Releasing the
// lease between batches lets captures proceed; the cursor preserves progress.
func (s *Retention) SweepBlobs(ctx context.Context) error {
	if s == nil || s.sqlDB == nil {
		return nil
	}
	for {
		n, err := s.reclaimRecoveryBatch(ctx)
		if err != nil {
			return err
		}
		if n == 0 {
			break
		}
	}
	if err := s.baselines.Prune(ctx); err != nil {
		return err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		pass, err := s.pruneOrphanBatch(ctx)
		if err != nil {
			return err
		}
		if pass.CycleComplete {
			break
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		reclaimed, err := s.reclaimBlobBatch(ctx)
		if err != nil {
			return err
		}
		if reclaimed < blobMaintenanceBatchSize {
			return nil
		}
	}
}

// RunBlobGC schedules collection and retries deferred maintenance.
func (s *Retention) RunBlobGC(ctx context.Context, interval, retry time.Duration) error {
	timer := time.NewTimer(0)
	defer timer.Stop()
	tick := workcount.StartPeriodic("sourceledger.Retention.RunBlobGC", min(interval, retry))
	defer tick.Stop()
	var blobsDue time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			tick.Wake()
		}
		// Generations age out on the same cadence, so an idle engine still
		// releases the snapshots nothing references.
		var snapshotErr error
		snapshotReport := sourcesnapshot.SweepReport{CycleComplete: true}
		if s.snapshots != nil {
			snapshotReport, snapshotErr = s.snapshots.Sweep(ctx, time.Now().UTC().Add(-sourcesnapshot.Retention))
		}
		// Resuming a bounded snapshot cycle does not repeat the object store scan.
		var blobErr error
		if now := time.Now(); !now.Before(blobsDue) {
			blobErr = s.SweepBlobs(ctx)
			if blobErr == nil {
				blobsDue = now.Add(interval)
			}
		}
		deferred := errors.Is(snapshotErr, sourcesnapshot.ErrSweepInProgress) || errors.Is(blobErr, ErrBlobMaintenanceDeferred) ||
			(snapshotErr == nil && !snapshotReport.CycleComplete)
		if errors.Is(snapshotErr, sourcesnapshot.ErrSweepInProgress) {
			snapshotErr = nil
		}
		if errors.Is(blobErr, ErrBlobMaintenanceDeferred) {
			blobErr = nil
		}
		err := errors.Join(snapshotErr, blobErr)
		if ctx.Err() != nil {
			// A batch cut off mid-transaction reports the rollback; the
			// cancellation is the reason.
			return ctx.Err()
		}
		switch {
		case err != nil:
			return err
		case deferred:
			slog.DebugContext(ctx, "source maintenance deferred", "retry_in", retry)
			timer.Reset(retry)
		default:
			timer.Reset(interval)
		}
	}
}

// pruneOrphanBatch removes one batch of objects no row names.
func (s *Retention) pruneOrphanBatch(ctx context.Context) (sourceblob.OrphanPass, error) {
	release, ok, err := s.objects.TryAcquireMaintenanceLease()
	if err != nil {
		return sourceblob.OrphanPass{}, err
	}
	if !ok {
		return sourceblob.OrphanPass{}, ErrBlobMaintenanceDeferred
	}
	defer release()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return sourceblob.OrphanPass{}, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	pass, err := s.objects.PruneOrphansBatch(func(rel string) (bool, error) {
		stored, err := q.SourceBlobPathIsStored(ctx, rel)
		return stored != 0, err
	})
	if err != nil {
		return pass, err
	}
	return pass, tx.Commit()
}

// reclaimBlobBatch dequeues referenced candidates and deletes unreferenced ones.
// It returns the number settled.
func (s *Retention) reclaimBlobBatch(ctx context.Context) (int, error) {
	release, ok, err := s.objects.TryAcquireMaintenanceLease()
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, ErrBlobMaintenanceDeferred
	}
	defer release()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	q := s.queries.WithTx(tx)
	candidates, err := q.ListSourceBlobReclaimCandidates(ctx, blobMaintenanceBatchSize)
	if err != nil {
		return 0, err
	}
	for _, candidate := range candidates {
		if candidate.Referenced != 0 {
			if err := q.DeleteSourceBlobReclaimCandidate(ctx, candidate.Sha256); err != nil {
				return 0, err
			}
			continue
		}
		if err := s.deleteUnreferencedBlob(ctx, q, db.SourceBlobObjects{
			Sha256: candidate.Sha256, Size: candidate.Size, StoredSize: candidate.StoredSize,
			StorageRelpath: candidate.StorageRelpath,
		}); err != nil {
			return 0, err
		}
	}
	return len(candidates), tx.Commit()
}

// Remove bytes before committing the row deletion. A failed commit leaves
// the candidate queued for another batch.
func (s *Retention) deleteUnreferencedBlob(ctx context.Context, q *db.Queries, object db.SourceBlobObjects) error {
	if err := q.DeleteSourceBlobObject(ctx, object.Sha256); err != nil {
		return err
	}
	return s.objects.Remove(object.StorageRelpath)
}

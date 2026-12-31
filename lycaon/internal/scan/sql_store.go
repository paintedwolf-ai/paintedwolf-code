package scan

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrNoPendingScans is returned when ClaimNext finds no queued work.
var ErrNoPendingScans = errors.New("no pending code scans")

// SQLStore assembles scan persistence operations over one database.
type SQLStore struct {
	Reads      *ReadStore
	Runs       *RunStore
	Findings   *FindingStore
	Ignores    *IgnoreStore
	FullPasses *FullPassStore
	Series     *SeriesStore
	tx         *transactions
}

type transactions struct {
	db            db.Handle
	queries       *db.Queries
	series        *SeriesStore
	outbox        scanEventOutbox
	queueChanged  *WorkSignal
	seriesChanged *WorkSignal
}

type ReadStore struct {
	tx       *transactions
	findings *FindingStore
}

// FixedFindingsSince returns findings resolved at or after since for one scan series.
func (s *ReadStore) FixedFindingsSince(ctx context.Context, canonicalPath, scannerID string, since time.Time) ([]api.SecurityFinding, error) {
	if s == nil || s.findings == nil {
		return nil, nil
	}
	return s.findings.FixedFindingsSince(ctx, canonicalPath, scannerID, since)
}

type RunStore struct {
	tx      *transactions
	reads   *ReadStore
	Changed *WorkSignal
}

type FindingStore struct {
	tx *transactions
}

type IgnoreStore struct {
	tx            *transactions
	SecretIgnores SecretIgnoreSource
}

type FullPassStore struct {
	tx     *transactions
	series *SeriesStore
	reads  *ReadStore
}

type SeriesStore struct {
	tx            *transactions
	Changed       *WorkSignal
	runtimeStates sync.Map
}

// NewSQLStore creates the scan persistence components.
func NewSQLStore(database db.Handle) *SQLStore {
	tx := &transactions{
		db:            database,
		queries:       db.New(database),
		queueChanged:  &WorkSignal{},
		seriesChanged: &WorkSignal{},
	}
	reads := &ReadStore{tx: tx}
	findings := &FindingStore{tx: tx}
	reads.findings = findings
	series := &SeriesStore{tx: tx, Changed: tx.seriesChanged}
	tx.series = series
	return &SQLStore{
		Reads:      reads,
		Runs:       &RunStore{tx: tx, reads: reads, Changed: tx.queueChanged},
		Findings:   findings,
		Ignores:    &IgnoreStore{tx: tx},
		FullPasses: &FullPassStore{tx: tx, series: series, reads: reads},
		Series:     series,
		tx:         tx,
	}
}

// DB returns the underlying database handle.
func (s *SQLStore) DB() db.Handle {
	if s == nil || s.tx == nil {
		return nil
	}
	return s.tx.db
}

// Insert stores a code scan row.
func (s *RunStore) Insert(ctx context.Context, scan api.CodeScan, paths []string, baseSnapshotID string) error {
	return s.InsertForWorker(ctx, scan, paths, baseSnapshotID, nil)
}

func (s *RunStore) InsertForWorker(ctx context.Context, scan api.CodeScan, paths []string, baseSnapshotID string, worker *WorkerSource) error {
	if scan.ID == "" {
		scan.ID = uuid.NewString()
	}
	if scan.CreatedAt.IsZero() {
		scan.CreatedAt = time.Now().UTC()
	}
	if scan.Trigger == "" {
		scan.Trigger = api.ScanTriggerManual
	}
	if err := prepareScanFacts(&scan, paths); err != nil {
		return err
	}
	if err := s.ensureAssessmentForScan(ctx, scan); err != nil {
		return err
	}
	categoriesJSON, err := categoriesJSON(scan.Categories)
	if err != nil {
		return err
	}
	pathsJSON, err := db.MarshalJSON(NormalizeScanPaths(paths))
	if err != nil {
		return err
	}
	resultJSON, err := db.MarshalJSON(scan.Result)
	if err != nil {
		return err
	}
	reuseKey, err := scanReuseKey(scan, baseSnapshotID, worker)
	if err != nil {
		return err
	}
	return s.tx.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		if err := qtx.InsertCodeScan(ctx, db.InsertCodeScanRowParams{
			ID:                scan.ID,
			CanonicalPath:     scan.CanonicalPath,
			CategoriesJson:    categoriesJSON,
			ScannerID:         db.NullString(scan.ScannerID),
			ClaimedBy:         db.NullString(scan.ClaimedBy),
			ClaimToken:        db.NullString(scan.ClaimToken),
			Attempt:           int64(scan.Attempt),
			HeartbeatAt:       db.NullTimePtr(scan.HeartbeatAt),
			LeaseExpiresAt:    db.NullTimePtr(scan.LeaseExpiresAt),
			Status:            string(scan.Status),
			ResultJson:        resultJSON,
			CreatedAt:         timelayout.Format(scan.CreatedAt),
			DelegationID:      scan.DelegationID,
			HeadSha:           scan.HeadSHA,
			SourceSnapshotID:  scan.SourceSnapshotID,
			ReplacementScanID: scan.ReplacementScanID,
			Trigger:           string(scan.Trigger),
			CompletedAt:       db.NullTimePtr(scan.CompletedAt),
			PathsJson:         pathsJSON.String,
			ReuseKey:          reuseKey,
			Error:             db.NullString(scan.Error),
		}); err != nil {
			return err
		}
		if err := insertRunFactsTx(ctx, tx, scan, baseSnapshotID, worker); err != nil {
			return err
		}
		if _, err := bindScanContextsTx(ctx, qtx, tx, scan.ID, scan.AssessmentID, scan.WorkflowRunID, scan.SessionID, scan.CreatedAt); err != nil {
			return err
		}
		return s.tx.emitScanTx(ctx, tx, scan.ID)
	})
}

const scanSupersededMessage = "superseded by the scan for this snapshot"

// WorkSignal coalesces wakeups; pending work remains in the database.
type WorkSignal struct {
	once sync.Once
	wake chan struct{}
}

// Wake is the channel a waiter selects on.
func (s *WorkSignal) Wake() <-chan struct{} {
	s.once.Do(func() { s.wake = make(chan struct{}, 1) })
	return s.wake
}

// Notify wakes one waiter without blocking.
func (s *WorkSignal) Notify() {
	s.Wake()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

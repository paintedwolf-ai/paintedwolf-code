package scan

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetEventOutbox makes a scan transition and its wire event one commit.
func (s *SQLStore) SetEventOutbox(outbox scanEventOutbox) {
	if s != nil {
		s.tx.outbox = outbox
	}
}

type scanEventOutbox interface {
	EnqueueTx(ctx context.Context, tx *sql.Tx, topic api.EventTopic, key events.PublishKey, data any) error
	Notify()
}

// emitScanTx publishes the scan summary and event in the mutation transaction.
// The innermost attached root determines the event's project.
func (s *transactions) emitScanTx(ctx context.Context, tx *sql.Tx, id string) error {
	qtx := s.queries.WithTx(tx)
	row, err := qtx.GetCodeScan(ctx, id)
	if err != nil {
		return err
	}
	scan := codeScanFromRow(row)
	worker, err := hydrateScanFacts(ctx, qtx, scan)
	if err != nil {
		return err
	}
	if worker != nil {
		return publishScanSummary(ctx, qtx, scan)
	}
	if err := refreshAssessmentRollups(ctx, qtx, s.series, id); err != nil {
		return err
	}
	if err := refreshBoardComparisons(ctx, qtx, s.series, id); err != nil {
		return err
	}
	if err := publishScanSummary(ctx, qtx, scan); err != nil {
		return err
	}
	if s.outbox == nil {
		return nil
	}
	projectID, err := qtx.ProjectIDForCanonicalPath(ctx, scan.CanonicalPath)
	if db.IsNoRows(err) {
		// Unattached paths have no project event destination.
		return nil
	}
	if err != nil {
		return err
	}
	return s.outbox.EnqueueTx(ctx, tx, api.EventTopicScan,
		events.PublishKey{Project: projectID, Facet: scan.ID},
		api.CodeScanEvent{
			ScanID:         scan.ID,
			AssessmentID:   scan.AssessmentID,
			Categories:     scan.Categories,
			Status:         scan.Status,
			CoverageStatus: scan.CoverageStatus,
			FailureCode:    scan.FailureCode,
			FindingsCount:  scan.FindingsCount,
			Error:          strings.TrimSpace(scan.Error),
			Guidance:       scan.Guidance,
			Runtime:        scan.Runtime,
			Progress:       scan.Progress,
			StartedAt:      scan.StartedAt,
			LongRunningAt:  scan.LongRunningAt,
			LongRunning:    scan.LongRunning,
		})
}

// settleScanTx publishes a scan that has just ended and records that the sessions
// bound to it have not been shown its result.
func (s *transactions) settleScanTx(ctx context.Context, tx *sql.Tx, id string) error {
	if err := owedresults.OpenScanTx(ctx, tx, id, time.Now().UTC()); err != nil {
		return err
	}
	return s.emitScanTx(ctx, tx, id)
}
func (s *transactions) notify() {
	if s != nil && s.outbox != nil {
		s.outbox.Notify()
	}
}

// readSnapshot runs read inside a single SQLite read snapshot so multi-query
// scan and pass reads observe one consistent moment.
func (s *transactions) readSnapshot(ctx context.Context, read func(qtx *db.Queries) error) error {
	return db.InReadSnapshot(ctx, s.db, func(tx *sql.Tx) error {
		return read(s.queries.WithTx(tx))
	})
}

// inTx commits the mutation and its staged event together, then wakes delivery.
func (s *transactions) inTx(ctx context.Context, fn func(qtx *db.Queries, tx *sql.Tx) error) error {
	return db.InTx(ctx, s.db, s.queries, func() {
		s.notify()
		s.queueChanged.Notify()
		s.seriesChanged.Notify()
	}, fn)
}

// casInTx emits an event only for the winning transition.
func (s *transactions) casInTx(ctx context.Context, id string, mutate func(qtx *db.Queries) (int64, error)) (bool, error) {
	won := false
	err := s.inTx(ctx, func(qtx *db.Queries, tx *sql.Tx) error {
		n, err := mutate(qtx)
		if err != nil {
			return err
		}
		won = n == 1
		if !won {
			return nil
		}
		return s.emitScanTx(ctx, tx, id)
	})
	return won && err == nil, err
}

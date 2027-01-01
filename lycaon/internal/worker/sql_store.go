package worker

import (
	"context"
	"database/sql"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// SQLStore persists worker jobs.
type SQLStore struct {
	now              func() time.Time
	db               db.Handle
	queries          *db.Queries
	jobs             jobstate.Reader
	outbox           jobstate.JobEventOutbox
	records          *workerrecords.Store
	settlementCheck  SettlementAdmissionCheck
	damaged          db.DamagedRows
	outcomePageLimit int
	failureCatalog   ExecuteFailureRenderer
}

// NewSQLStore creates a worker job store.
func NewSQLStore(database db.Handle) *SQLStore {
	return NewSQLStoreIn(database, db.DataDir(database))
}

// NewSQLStoreIn creates a job store over a handle that does not name its directory, such as a read-only copy.
func NewSQLStoreIn(database db.Handle, dataDir string) *SQLStore {
	return &SQLStore{now: time.Now, db: database, queries: db.New(database), jobs: jobstate.NewReader(dataDir)}
}

// SetEventOutbox makes a job transition and its wire event one commit.
func (s *SQLStore) SetEventOutbox(outbox jobstate.JobEventOutbox) {
	if s != nil {
		s.outbox = outbox
	}
}

func (s *SQLStore) emitJobTx(ctx context.Context, tx *sql.Tx, jobID string) error {
	if s == nil {
		return nil
	}
	return s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, jobID)
}

// emitReadableJobTx lets a transition stand that a damaged job cannot announce:
// its damage outlives the transition, and the change is saved.
func (s *SQLStore) emitReadableJobTx(ctx context.Context, tx *sql.Tx, jobID string) error {
	if err := s.emitJobTx(ctx, tx, jobID); err != nil && !db.IsDamaged(err) {
		return err
	}
	return nil
}

func (s *SQLStore) notify() {
	if s != nil && s.outbox != nil {
		s.outbox.Notify()
	}
}

// inTx commits the mutation and its staged event together, then wakes delivery.
func (s *SQLStore) inTx(ctx context.Context, fn func(qtx *db.Queries, tx *sql.Tx) error) error {
	return db.InTx(ctx, s.db, s.queries, s.notify, fn)
}

// casInTx emits an event only for the winning transition.
func (s *SQLStore) casInTx(ctx context.Context, jobID string, mutate func(q *db.Queries) (int64, error)) (bool, error) {
	won := false
	err := s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		n, err := mutate(q)
		if err != nil {
			return err
		}
		won = n == 1
		if !won {
			return nil
		}
		return s.emitReadableJobTx(ctx, tx, jobID)
	})
	return won && err == nil, err
}

// mutateInTx runs one unconditional job write and announces the result.
func (s *SQLStore) mutateInTx(ctx context.Context, jobID string, mutate func(q *db.Queries) error) error {
	return s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		if err := mutate(q); err != nil {
			return err
		}
		return s.emitReadableJobTx(ctx, tx, jobID)
	})
}

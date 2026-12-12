package workerrecords

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// ParentGeneration returns the durable monotonic worker-state generation for
// parentSessionID. Existing parents with no recorded mutations return 0.
func (s *Store) ParentGeneration(ctx context.Context, parentSessionID string) (int64, error) {
	if s == nil || s.q == nil {
		return 0, nil
	}
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID == "" {
		return 0, nil
	}
	return s.q.GetWorkerParentGeneration(ctx, parentSessionID)
}

// ParentGenerationTx returns the durable monotonic worker-state generation for
// parentSessionID inside an existing transaction tx. Callers that commit a
// lease, winner, or sleep decision in tx can compare this against an observed
// reading generation atomically under SQLite's immediate writer lock.
func (s *Store) ParentGenerationTx(ctx context.Context, tx *sql.Tx, parentSessionID string) (int64, error) {
	if s == nil || s.q == nil {
		return 0, nil
	}
	parentSessionID = strings.TrimSpace(parentSessionID)
	if parentSessionID == "" {
		return 0, nil
	}
	q := s.q
	if tx != nil {
		q = s.q.WithTx(tx)
	}
	return q.GetWorkerParentGeneration(ctx, parentSessionID)
}

// ParentGenerationFromTx reads the durable monotonic generation for
// parentSessionID using tx directly.
func ParentGenerationFromTx(ctx context.Context, tx *sql.Tx, parentSessionID string) (int64, error) {
	parentSessionID = strings.TrimSpace(parentSessionID)
	if tx == nil || parentSessionID == "" {
		return 0, nil
	}
	return db.New(tx).GetWorkerParentGeneration(ctx, parentSessionID)
}

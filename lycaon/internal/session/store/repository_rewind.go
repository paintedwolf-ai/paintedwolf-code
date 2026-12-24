package store

import (
	"context"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

// RewindRepository persists recoverable rewind operations.
type RewindRepository interface {
	CommitRewind(ctx context.Context, id, sessionID, anchorMessageID string, response api.RewindSessionResponse) (int, error)
	CommittedRewindOperationsForSweep(ctx context.Context) ([]RewindOperationSweepItem, error)
	DeleteRewindOperation(ctx context.Context, id string, olderThan time.Time) error
	GetRewindOperation(ctx context.Context, id string) (*RewindOperation, error)
	PrepareRewind(ctx context.Context, op RewindOperation) error
	RewindOperationsForRecovery(ctx context.Context) ([]RewindOperation, error)
	RewindOperationsForRecoverySession(ctx context.Context, sessionID string) ([]RewindOperation, error)
	SetRewindPhase(ctx context.Context, id string, status RewindStatus, detail string) error
}

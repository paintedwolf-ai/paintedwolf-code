package progressclosure

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// Accounts reads presented unaccounted results and records acknowledgements in SQLite.
type Accounts interface {
	ListPresentedUnaccountedSucceeded(ctx context.Context, sessionID string) ([]workerrecords.PresentedUnaccountedResult, error)
	ResolveResultForAckTx(ctx context.Context, tx *sql.Tx, actor workerrecords.Actor, resultID string) (workerrecords.ResultRef, error)
	AccountJobsTx(ctx context.Context, tx *sql.Tx, jobIDs []string) error
}

// Service reads and acknowledges presented unaccounted worker finishes directly from SQLite.
type Service struct {
	accounts Accounts
}

var _ progress.TxReconciler = (*Service)(nil)

// New returns a stateless progress-closure service backed by accounts.
func New(accounts Accounts) *Service {
	if accounts == nil {
		panic("progress closure requires worker accounting")
	}
	return &Service{accounts: accounts}
}

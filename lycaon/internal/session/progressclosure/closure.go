package progressclosure

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// Accounts reads the results a checklist waits for and records the ones a
// coordinator accounts for.
type Accounts interface {
	ReadSnapshot(ctx context.Context) (*sql.Tx, error)
	ChecklistResultsTx(ctx context.Context, tx *sql.Tx, sessionID string) ([]db.ListChecklistResultsRow, error)
	ResolveResultForAckTx(ctx context.Context, tx *sql.Tx, actor workerrecords.Actor, resultID string) (workerrecords.ResultRef, error)
	AccountJobsTx(ctx context.Context, tx *sql.Tx, jobIDs []string) error
}

// StoppedWithWorkLeftChecker reports whether the worker that produced resultID
// is currently stopped with work left (P32).
type StoppedWithWorkLeftChecker func(ctx context.Context, actor workerrecords.Actor, resultID string) (string, bool, error)

// Service tells which worker results a session's checklist waits for. The
// stored records say so; the service keeps nothing of its own.
type Service struct {
	accounts            Accounts
	stoppedWithWorkLeft StoppedWithWorkLeftChecker
}

var _ progress.TxReconciler = (*Service)(nil)

func New(accounts Accounts) *Service {
	if accounts == nil {
		panic("progress closure requires worker accounting")
	}
	return &Service{accounts: accounts}
}

func (m *Service) SetStoppedWithWorkLeft(fn StoppedWithWorkLeftChecker) {
	m.stoppedWithWorkLeft = fn
}

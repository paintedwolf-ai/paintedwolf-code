package guidance

import (
	"context"

	"github.com/lycaon/lycaon/internal/evidence"
)

// EvidenceLedgerReader loads the durable evidence ledger for a session.
type EvidenceLedgerReader interface {
	LoadLedger(ctx context.Context, sessionID string) (evidence.Ledger, error)
}

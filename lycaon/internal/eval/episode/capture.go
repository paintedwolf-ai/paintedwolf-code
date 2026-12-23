package episode

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/db"
)

// openLedger opens a closed application ledger read-only. Its caller names the
// ledger; the engine keeps its other durable data in the ledger's directory.
func openLedger(ctx context.Context, ledger string) (*sql.DB, error) {
	if info, err := os.Stat(ledger + "-wal"); err == nil && info.Size() != 0 {
		return nil, fmt.Errorf("application evidence has uncheckpointed writes")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return db.OpenReadOnly(ctx, ledger)
}

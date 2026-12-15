package migrations

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"math"
)

//go:embed draft_step_visibility.go
var draftStepVisibilityImplementation []byte

//go:embed draft_step_visibility.sql
var draftStepVisibilitySQL []byte

// DraftStepVisibility adds the virtual messages.search_visible column,
// simplifies the FTS triggers to read it, and rewrites proven historical
// committed tool steps to draft_status='step'.
func DraftStepVisibility() Part {
	return Part{
		Source: append(append([]byte{}, draftStepVisibilityImplementation...), draftStepVisibilitySQL...),
		Writes: draftStepVisibilityWrites,
		Apply: func(ctx context.Context, tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, string(draftStepVisibilitySQL))
			return err
		},
	}
}

func draftStepVisibilityWrites(ctx context.Context, store DBTX, _ uint64) (uint64, error) {
	var pages uint64
	if err := store.QueryRowContext(ctx, `SELECT COALESCE(SUM(d.pgsize), 0)
		FROM dbstat d JOIN sqlite_schema s ON s.name = d.name
		WHERE s.tbl_name = 'messages' AND s.type IN ('table', 'index')`).Scan(&pages); err != nil {
		return 0, err
	}
	if pages > (math.MaxUint64-(1<<20))/2 {
		return 0, fmt.Errorf("draft step visibility write estimate overflows")
	}
	return 2*pages + (1 << 20), nil
}

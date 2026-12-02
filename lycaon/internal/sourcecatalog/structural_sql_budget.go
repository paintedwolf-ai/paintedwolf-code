package sourcecatalog

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/scratch"
)

type workspaceQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// The database and its growth allowance have the same lifetime. Page-count
// limits cover the SQLite header, overflow and B-tree pages as well as rows.
type structuralSQLBudget struct {
	charge    scratch.CatalogReservation
	source    *scratch.CatalogReservation
	pageBytes int64
	pages     int64
	credit    int64
}

func (b *structuralSQLBudget) prepare(ctx context.Context, db workspaceQuery, payload int) error {
	if b.pageBytes == 0 {
		if err := db.QueryRowContext(ctx, "PRAGMA page_size").Scan(&b.pageBytes); err != nil {
			return err
		}
	}
	// Reconcile with the actual B-tree before consuming the last allocation
	// margin. Amortize page_count queries across ordinary small insertions.
	estimate := int64(payload)*2 + 256
	if estimate <= b.credit {
		b.credit -= estimate
		return nil
	}
	var used int64
	if err := db.QueryRowContext(ctx, "PRAGMA page_count").Scan(&used); err != nil {
		return err
	}
	need := used + (estimate+b.pageBytes-1)/b.pageBytes + 8
	if need > b.pages {
		target := need + 16
		limit := defaultTreeStorePolicy().maxBytes
		if err := b.charge.ResizeFrom(target*b.pageBytes, limit, b.source); err != nil {
			target = need
			if err := b.charge.ResizeFrom(target*b.pageBytes, limit, b.source); err != nil {
				return err
			}
		}
		var actual int64
		if err := db.QueryRowContext(ctx, fmt.Sprintf("PRAGMA max_page_count=%d", target)).Scan(&actual); err != nil {
			return err
		}
		if actual != target {
			return fmt.Errorf("temporary database page ceiling %d, requested %d", actual, target)
		}
		b.pages = actual
	}
	b.credit = max(0, (b.pages-used-8)*b.pageBytes-estimate)
	return nil
}

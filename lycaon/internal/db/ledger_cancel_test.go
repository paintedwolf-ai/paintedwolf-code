package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// ledgerInterruptDBTX delegates schema inspection queries to the underlying
// database and switches to an interrupted context specifically when CheckLedger
// queries schema_migrations.
type ledgerInterruptDBTX struct {
	inner     DBTX
	ledgerCtx func() context.Context
	hitLedger bool
}

func (d *ledgerInterruptDBTX) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return d.inner.ExecContext(ctx, query, args...)
}

func (d *ledgerInterruptDBTX) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return d.inner.PrepareContext(ctx, query)
}

func (d *ledgerInterruptDBTX) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return d.inner.QueryRowContext(ctx, query, args...)
}

func (d *ledgerInterruptDBTX) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "FROM schema_migrations") {
		d.hitLedger = true
		return d.inner.QueryContext(d.ledgerCtx(), query, args...)
	}
	return d.inner.QueryContext(ctx, query, args...)
}

func TestPlanUpgradePreservesLedgerContextInterruption(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "store.db")
	store, err := OpenWithOptions(t.Context(), dbPath, UpgradeHooks{}, StoreOptions{FastTestSync: true})
	testutil.FailErr(t, "open fresh store", err)
	testutil.FailErr(t, "close fresh store", store.Close())

	reader, err := OpenReadOnly(t.Context(), dbPath)
	testutil.FailErr(t, "open read-only store", err)
	defer func() { _ = reader.Close() }()

	t.Run("context canceled during CheckLedger preserves context.Canceled", func(t *testing.T) {
		wrapped := &ledgerInterruptDBTX{
			inner: reader,
			ledgerCtx: func() context.Context {
				c, cancel := context.WithCancel(t.Context())
				cancel()
				return c
			},
		}
		_, err := PlanUpgrade(t.Context(), wrapped)
		if !wrapped.hitLedger {
			t.Fatal("PlanUpgrade did not reach CheckLedger")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("PlanUpgrade error = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("PlanUpgrade misclassified ledger cancellation as ErrStoreIncompatible: %v", err)
		}
		classified := ClassifyStoreFailure(err)
		if !errors.Is(classified, context.Canceled) || errors.Is(classified, ErrStoreIncompatible) {
			t.Fatalf("ClassifyStoreFailure(PlanUpgrade cancel) = %v, want context.Canceled without ErrStoreIncompatible", classified)
		}
	})

	t.Run("context deadline exceeded during CheckLedger preserves context.DeadlineExceeded", func(t *testing.T) {
		wrapped := &ledgerInterruptDBTX{
			inner: reader,
			ledgerCtx: func() context.Context {
				c, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
				t.Cleanup(cancel)
				return c
			},
		}
		_, err := PlanUpgrade(t.Context(), wrapped)
		if !wrapped.hitLedger {
			t.Fatal("PlanUpgrade did not reach CheckLedger")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("PlanUpgrade error = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("PlanUpgrade misclassified ledger deadline as ErrStoreIncompatible: %v", err)
		}
		classified := ClassifyStoreFailure(err)
		if !errors.Is(classified, context.DeadlineExceeded) || errors.Is(classified, ErrStoreIncompatible) {
			t.Fatalf("ClassifyStoreFailure(PlanUpgrade deadline) = %v, want context.DeadlineExceeded without ErrStoreIncompatible", classified)
		}
	})

	t.Run("genuine migration ledger mismatch still reports ErrStoreIncompatible", func(t *testing.T) {
		mismatchPath := filepath.Join(t.TempDir(), "mismatch.db")
		s, err := OpenWithOptions(t.Context(), mismatchPath, UpgradeHooks{}, StoreOptions{FastTestSync: true})
		testutil.FailErr(t, "open mismatch store", err)
		_, err = s.ExecContext(
			t.Context(),
			`INSERT INTO schema_migrations (id, from_revision, to_revision, checksum, applied_at) VALUES (?, ?, ?, ?, ?)`,
			"unregistered-migration-id", 1, 2, "deadbeef", "2026-01-01T00:00:00Z",
		)
		testutil.FailErr(t, "insert unregistered migration ledger row", err)
		testutil.FailErr(t, "close mismatch store", s.Close())

		r, err := OpenReadOnly(t.Context(), mismatchPath)
		testutil.FailErr(t, "open mismatch store read-only", err)
		defer func() { _ = r.Close() }()

		_, err = PlanUpgrade(t.Context(), r)
		if !errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("PlanUpgrade on ledger mismatch = %v, want ErrStoreIncompatible", err)
		}
		var incomp *StoreIncompatibleError
		if !errors.As(err, &incomp) || incomp.Reason != RecoveryReasonSchemaMismatch {
			t.Fatalf("PlanUpgrade on ledger mismatch = %v, want RecoveryReasonSchemaMismatch", err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("PlanUpgrade on ledger mismatch unexpectedly wrapped context error: %v", err)
		}
	})
}

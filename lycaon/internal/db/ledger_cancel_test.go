package db

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
)

// manualDeadlineContext exposes a caller context that remains live until expire
// triggers context.DeadlineExceeded at a deterministic boundary.
type manualDeadlineContext struct {
	context.Context
	done     chan struct{}
	mu       sync.Mutex
	deadline time.Time
	err      error
}

func newManualDeadlineContext(parent context.Context) *manualDeadlineContext {
	return &manualDeadlineContext{
		Context: parent,
		done:    make(chan struct{}),
	}
}

func (c *manualDeadlineContext) expire() {
	c.mu.Lock()
	if c.err == nil {
		c.deadline = time.Now()
		c.err = context.DeadlineExceeded
		close(c.done)
	}
	c.mu.Unlock()
}

func (c *manualDeadlineContext) Deadline() (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.deadline.IsZero() {
		return c.deadline, true
	}
	return c.Context.Deadline()
}

func (c *manualDeadlineContext) Done() <-chan struct{} {
	return c.done
}

func (c *manualDeadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return c.err
	}
	return c.Context.Err()
}

func TestOpenWithOptionsPreservesLedgerContextInterruption(t *testing.T) {
	t.Run("context canceled during CheckLedger on legacy store preserves context.Canceled and remains upgradable", func(t *testing.T) {
		source := seedDirtyWALLegacyStore(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var reachedLedger atomic.Bool
		_, err := OpenWithOptions(
			ctx,
			source,
			UpgradeHooks{
				Before: func(context.Context, UpgradeSource, migrations.Plan) error { return nil },
				beforeCheckLedger: func() {
					reachedLedger.Store(true)
					cancel()
				},
			},
			StoreOptions{FastTestSync: true},
		)
		if !reachedLedger.Load() {
			t.Fatalf("OpenWithOptions exited before reaching CheckLedger: %v", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("OpenWithOptions error = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("OpenWithOptions misclassified ledger cancellation as ErrStoreIncompatible: %v", err)
		}
		assertLegacyStoreUsableAndUpgradable(t, source)
	})

	t.Run("context deadline exceeded during CheckLedger on legacy store preserves context.DeadlineExceeded and remains upgradable", func(t *testing.T) {
		source := seedDirtyWALLegacyStore(t)
		ctx := newManualDeadlineContext(t.Context())

		var reachedLedger atomic.Bool
		_, err := OpenWithOptions(
			ctx,
			source,
			UpgradeHooks{
				Before: func(context.Context, UpgradeSource, migrations.Plan) error { return nil },
				beforeCheckLedger: func() {
					reachedLedger.Store(true)
					ctx.expire()
				},
			},
			StoreOptions{FastTestSync: true},
		)
		if !reachedLedger.Load() {
			t.Fatalf("OpenWithOptions exited before reaching CheckLedger: %v", err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("OpenWithOptions error = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("OpenWithOptions misclassified ledger deadline as ErrStoreIncompatible: %v", err)
		}
		assertLegacyStoreUsableAndUpgradable(t, source)
	})

	t.Run("context canceled during CheckLedger on current store preserves context.Canceled and remains openable", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "current.db")
		store, err := OpenWithOptions(t.Context(), dbPath, UpgradeHooks{}, StoreOptions{FastTestSync: true})
		testutil.FailErr(t, "open fresh store", err)
		_, err = store.ExecContext(t.Context(), `INSERT OR REPLACE INTO store_meta(key, value) VALUES('ledger_cancel_probe', 'ok')`)
		testutil.FailErr(t, "write probe row", err)
		testutil.FailErr(t, "close fresh store", store.Close())

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var reachedLedger atomic.Bool
		_, err = OpenWithOptions(
			ctx,
			dbPath,
			UpgradeHooks{
				beforeCheckLedger: func() {
					reachedLedger.Store(true)
					cancel()
				},
			},
			StoreOptions{FastTestSync: true},
		)
		if !reachedLedger.Load() {
			t.Fatalf("OpenWithOptions exited before reaching CheckLedger: %v", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("OpenWithOptions error = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("OpenWithOptions misclassified ledger cancellation as ErrStoreIncompatible: %v", err)
		}

		reopened, err := OpenWithOptions(t.Context(), dbPath, UpgradeHooks{}, StoreOptions{FastTestSync: true})
		testutil.FailErr(t, "reopen interrupted current store", err)
		defer func() { _ = reopened.Close() }()

		var integrity string
		testutil.FailErr(t, "integrity_check reopened store", reopened.QueryRowContext(t.Context(), `PRAGMA integrity_check`).Scan(&integrity))
		if integrity != "ok" {
			t.Fatalf("reopened store integrity_check = %q, want ok", integrity)
		}
		var probe string
		testutil.FailErr(t, "read preserved probe row", reopened.QueryRowContext(t.Context(), `SELECT value FROM store_meta WHERE key = 'ledger_cancel_probe'`).Scan(&probe))
		if probe != "ok" {
			t.Fatalf("reopened store probe = %q, want ok", probe)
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

		_, err = OpenWithOptions(t.Context(), mismatchPath, UpgradeHooks{}, StoreOptions{FastTestSync: true})
		if !errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("OpenWithOptions on ledger mismatch = %v, want ErrStoreIncompatible", err)
		}
		var incomp *StoreIncompatibleError
		if !errors.As(err, &incomp) || incomp.Reason != RecoveryReasonSchemaMismatch {
			t.Fatalf("OpenWithOptions on ledger mismatch = %v, want RecoveryReasonSchemaMismatch", err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("OpenWithOptions on ledger mismatch unexpectedly wrapped context error: %v", err)
		}
	})
}

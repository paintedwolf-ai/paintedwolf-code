package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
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

type ledgerFaultDBTX struct {
	DBTX
	ledgerErr error
	hit       *atomic.Bool
}

func (f ledgerFaultDBTX) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "FROM schema_migrations") {
		if f.hit != nil {
			f.hit.Store(true)
		}
		return nil, f.ledgerErr
	}
	return f.DBTX.QueryContext(ctx, query, args...)
}

func realSQLiteBusyError(t *testing.T) error {
	t.Helper()
	lockPath := filepath.Join(t.TempDir(), "busy.db")
	holder, err := sql.Open("sqlite", fileDSN(lockPath, "_pragma=busy_timeout(0)"))
	testutil.FailErr(t, "open lock holder", err)
	defer func() { _ = holder.Close() }()
	_, err = holder.ExecContext(t.Context(), `CREATE TABLE t (id INTEGER PRIMARY KEY)`)
	testutil.FailErr(t, "create busy table", err)
	conn, err := holder.Conn(t.Context())
	testutil.FailErr(t, "acquire holder conn", err)
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(t.Context(), `BEGIN EXCLUSIVE`)
	testutil.FailErr(t, "begin exclusive lock", err)
	defer func() { _, _ = conn.ExecContext(context.Background(), `ROLLBACK`) }()

	contender, err := sql.Open("sqlite", fileDSN(lockPath, "_pragma=busy_timeout(0)"))
	testutil.FailErr(t, "open contender", err)
	defer func() { _ = contender.Close() }()
	var ignored int
	busyErr := contender.QueryRowContext(t.Context(), `SELECT id FROM t LIMIT 1`).Scan(&ignored)
	var se *sqlite.Error
	if !errors.As(busyErr, &se) || se.Code()&0xff != sqlite3.SQLITE_BUSY {
		t.Fatalf("contender error = %v, want SQLITE_BUSY", busyErr)
	}
	return busyErr
}

func TestPlanUpgradeDistinguishesLedgerMismatchFromOperationalErrors(t *testing.T) {
	t.Run("SQLITE_BUSY during CheckLedger is not misclassified as schema mismatch", func(t *testing.T) {
		source := seedDirtyWALLegacyStore(t)
		reader, err := OpenReadOnly(t.Context(), source)
		testutil.FailErr(t, "open legacy reader", err)
		defer func() { _ = reader.Close() }()

		busyErr := realSQLiteBusyError(t)
		var hit atomic.Bool
		plan, err := PlanUpgrade(t.Context(), ledgerFaultDBTX{DBTX: reader, ledgerErr: busyErr, hit: &hit})
		if !hit.Load() {
			t.Fatalf("PlanUpgrade exited before CheckLedger: %v", err)
		}
		if !plan.Required() {
			t.Fatalf("PlanUpgrade plan.Required() = false, want true (plan must be computed before CheckLedger)")
		}
		if err == nil {
			t.Fatal("PlanUpgrade unexpectedly succeeded on SQLITE_BUSY")
		}
		var se *sqlite.Error
		if !errors.As(err, &se) || se.Code()&0xff != sqlite3.SQLITE_BUSY {
			t.Fatalf("PlanUpgrade error = %v, want SQLITE_BUSY", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("PlanUpgrade misclassified SQLITE_BUSY as ErrStoreIncompatible: %v", err)
		}
		classified := ClassifyStoreFailure(err)
		if errors.Is(classified, ErrStoreIncompatible) {
			t.Fatalf("ClassifyStoreFailure misclassified ledger SQLITE_BUSY as ErrStoreIncompatible: %v", classified)
		}
	})

	t.Run("I/O error during CheckLedger is classified as storage unavailable rather than schema mismatch", func(t *testing.T) {
		source := seedDirtyWALLegacyStore(t)
		reader, err := OpenReadOnly(t.Context(), source)
		testutil.FailErr(t, "open legacy reader", err)
		defer func() { _ = reader.Close() }()

		var hit atomic.Bool
		plan, err := PlanUpgrade(t.Context(), ledgerFaultDBTX{DBTX: reader, ledgerErr: syscall.EIO, hit: &hit})
		if !hit.Load() {
			t.Fatalf("PlanUpgrade exited before CheckLedger: %v", err)
		}
		if !plan.Required() {
			t.Fatalf("PlanUpgrade plan.Required() = false, want true (plan must be computed before CheckLedger)")
		}
		if !errors.Is(err, syscall.EIO) {
			t.Fatalf("PlanUpgrade error = %v, want syscall.EIO", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("PlanUpgrade misclassified syscall.EIO as ErrStoreIncompatible: %v", err)
		}
		classified := ClassifyStoreFailure(err)
		var incomp *StoreIncompatibleError
		if !errors.As(classified, &incomp) || incomp.Reason != RecoveryReasonStorageUnavailable {
			t.Fatalf("ClassifyStoreFailure(ledger EIO) = %v, want RecoveryReasonStorageUnavailable", classified)
		}
	})

	t.Run("ledger cancellation does not migrate through unknown state", func(t *testing.T) {
		source := seedDirtyWALLegacyStore(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var beforeCalled atomic.Bool
		_, err := OpenWithOptions(
			ctx,
			source,
			UpgradeHooks{
				Before: func(context.Context, UpgradeSource, migrations.Plan) error {
					beforeCalled.Store(true)
					return nil
				},
				beforeCheckLedger: cancel,
			},
			StoreOptions{FastTestSync: true},
		)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("OpenWithOptions error = %v, want context.Canceled", err)
		}
		if beforeCalled.Load() {
			t.Fatal("OpenWithOptions invoked upgrade Before hook after CheckLedger failed")
		}
		assertLegacyStoreUsableAndUpgradable(t, source)
	})
}

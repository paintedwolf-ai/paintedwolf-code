package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
)

type ledgerInterceptDBTX struct {
	base        DBTX
	intercepted bool
	onQuery     func(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func (d *ledgerInterceptDBTX) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return d.base.ExecContext(ctx, query, args...)
}

func (d *ledgerInterceptDBTX) PrepareContext(ctx context.Context, query string) (*sql.Stmt, error) {
	return d.base.PrepareContext(ctx, query)
}

func (d *ledgerInterceptDBTX) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return d.base.QueryRowContext(ctx, query, args...)
}

func (d *ledgerInterceptDBTX) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if strings.Contains(query, "FROM schema_migrations") && d.onQuery != nil {
		d.intercepted = true
		return d.onQuery(ctx, query, args...)
	}
	return d.base.QueryContext(ctx, query, args...)
}

type ledgerRowsErrConnector struct {
	nextErr error
}

func (c ledgerRowsErrConnector) Connect(context.Context) (driver.Conn, error) {
	return ledgerRowsErrConn{nextErr: c.nextErr}, nil
}

func (c ledgerRowsErrConnector) Driver() driver.Driver { return ledgerRowsErrDriver{} }

type ledgerRowsErrDriver struct{}

func (ledgerRowsErrDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("unexpected direct open")
}

type ledgerRowsErrConn struct {
	nextErr error
}

func (ledgerRowsErrConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}
func (ledgerRowsErrConn) Close() error              { return nil }
func (ledgerRowsErrConn) Begin() (driver.Tx, error) { return nil, errors.New("unexpected begin") }

func (c ledgerRowsErrConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return ledgerRowsErrRows{nextErr: c.nextErr}, nil
}

type ledgerRowsErrRows struct {
	nextErr error
}

func (ledgerRowsErrRows) Columns() []string {
	return []string{"id", "checksum", "from_revision", "to_revision"}
}
func (ledgerRowsErrRows) Close() error { return nil }
func (r ledgerRowsErrRows) Next([]driver.Value) error {
	if r.nextErr != nil {
		return r.nextErr
	}
	return io.EOF
}

func TestPlanUpgradePreservesLedgerCancellationAndOperationalFailures(t *testing.T) {
	path, registry, expectedPlan := upgradeFixture(t)
	before, err := os.ReadFile(path)
	testutil.FailErr(t, "read initial fixture bytes", err)

	reader, err := OpenReadOnly(t.Context(), path)
	testutil.FailErr(t, "open read-only fixture", err)
	defer func() { _ = reader.Close() }()

	t.Run("query_canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		wrapper := &ledgerInterceptDBTX{
			base: reader,
			onQuery: func(qctx context.Context, query string, args ...any) (*sql.Rows, error) {
				cancel()
				return reader.QueryContext(qctx, query, args...)
			},
		}
		_, err := planUpgrade(ctx, wrapper, registry)
		if !wrapper.intercepted {
			t.Fatal("ledger query was not intercepted")
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("planUpgrade canceled ledger error = %v, want context.Canceled", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("planUpgrade canceled ledger misclassified as ErrStoreIncompatible: %v", err)
		}
	})

	t.Run("query_deadline_exceeded", func(t *testing.T) {
		wrapper := &ledgerInterceptDBTX{
			base: reader,
			onQuery: func(context.Context, string, ...any) (*sql.Rows, error) {
				return nil, context.DeadlineExceeded
			},
		}
		_, err := planUpgrade(t.Context(), wrapper, registry)
		if !wrapper.intercepted {
			t.Fatal("ledger query was not intercepted")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("planUpgrade deadline ledger error = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("planUpgrade deadline ledger misclassified as ErrStoreIncompatible: %v", err)
		}
	})

	t.Run("rows_err_deadline_exceeded", func(t *testing.T) {
		errDB := sql.OpenDB(ledgerRowsErrConnector{nextErr: context.DeadlineExceeded})
		defer func() { _ = errDB.Close() }()
		wrapper := &ledgerInterceptDBTX{
			base: reader,
			onQuery: func(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
				return errDB.QueryContext(ctx, query, args...)
			},
		}
		_, err := planUpgrade(t.Context(), wrapper, registry)
		if !wrapper.intercepted {
			t.Fatal("ledger query was not intercepted")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("planUpgrade rows.Err deadline error = %v, want context.DeadlineExceeded", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("planUpgrade rows.Err deadline misclassified as ErrStoreIncompatible: %v", err)
		}
	})

	t.Run("transient_conn_done", func(t *testing.T) {
		wrapper := &ledgerInterceptDBTX{
			base: reader,
			onQuery: func(context.Context, string, ...any) (*sql.Rows, error) {
				return nil, sql.ErrConnDone
			},
		}
		_, err := planUpgrade(t.Context(), wrapper, registry)
		if !wrapper.intercepted {
			t.Fatal("ledger query was not intercepted")
		}
		if !errors.Is(err, sql.ErrConnDone) {
			t.Fatalf("planUpgrade sql.ErrConnDone = %v, want sql.ErrConnDone", err)
		}
		if errors.Is(err, ErrStoreIncompatible) {
			t.Fatalf("planUpgrade sql.ErrConnDone misclassified as ErrStoreIncompatible: %v", err)
		}
	})

	for _, tc := range []struct {
		name   string
		cause  error
		reason RecoveryReason
	}{
		{"io_error", syscall.EIO, RecoveryReasonStorageUnavailable},
		{"no_space", syscall.ENOSPC, RecoveryReasonInsufficientSpace},
	} {
		t.Run("storage_"+tc.name, func(t *testing.T) {
			wrapper := &ledgerInterceptDBTX{
				base: reader,
				onQuery: func(context.Context, string, ...any) (*sql.Rows, error) {
					return nil, tc.cause
				},
			}
			_, err := planUpgrade(t.Context(), wrapper, registry)
			if !wrapper.intercepted {
				t.Fatal("ledger query was not intercepted")
			}
			var failure *StoreIncompatibleError
			if !errors.As(err, &failure) {
				t.Fatalf("planUpgrade %s = %v, want StoreIncompatibleError", tc.name, err)
			}
			if failure.Reason != tc.reason {
				t.Fatalf("planUpgrade %s reason = %q, want %q", tc.name, failure.Reason, tc.reason)
			}
			if failure.StoreSchemaVersion != expectedPlan.Source.Revision {
				t.Fatalf("planUpgrade %s version = %d, want %d", tc.name, failure.StoreSchemaVersion, expectedPlan.Source.Revision)
			}
			if !errors.Is(err, tc.cause) {
				t.Fatalf("planUpgrade %s lost underlying cause %v: %v", tc.name, tc.cause, err)
			}
		})
	}

	after, err := os.ReadFile(path)
	testutil.FailErr(t, "read fixture bytes after ledger failures", err)
	if !reflect.DeepEqual(before, after) {
		t.Fatal("failed ledger planning modified source store bytes")
	}
	testutil.FailErr(t, "upgrade preserved store after ledger failures", upgradeExistingUsing(t.Context(), path, UpgradeHooks{}, true, registry))
}

func TestPlanUpgradeClassifiesGenuineLedgerMismatch(t *testing.T) {
	path, registry, plan := upgradeFixture(t)
	testutil.FailErr(t, "upgrade staged fixture", upgradeExistingUsing(t.Context(), path, UpgradeHooks{}, true, registry))

	writer, err := openWriter(t.Context(), path, StoreOptions{})
	testutil.FailErr(t, "open upgraded fixture", err)
	_, err = writer.ExecContext(t.Context(), `UPDATE schema_migrations SET checksum = 'tampered'`)
	testutil.FailErr(t, "alter ledger checksum", err)
	testutil.FailErr(t, "close upgraded fixture", writer.Close())

	reader, err := OpenReadOnly(t.Context(), path)
	testutil.FailErr(t, "reopen altered ledger", err)
	defer func() { _ = reader.Close() }()

	_, err = planUpgrade(t.Context(), reader, registry)
	var failure *StoreIncompatibleError
	if !errors.As(err, &failure) {
		t.Fatalf("planUpgrade altered ledger = %v, want StoreIncompatibleError", err)
	}
	if failure.Reason != RecoveryReasonSchemaMismatch {
		t.Fatalf("planUpgrade altered ledger reason = %q, want %q", failure.Reason, RecoveryReasonSchemaMismatch)
	}
	if failure.StoreSchemaVersion != plan.Target.Revision {
		t.Fatalf("planUpgrade altered ledger version = %d, want %d", failure.StoreSchemaVersion, plan.Target.Revision)
	}
	if !errors.Is(err, ErrStoreIncompatible) || !errors.Is(err, migrations.ErrLedgerMismatch) {
		t.Fatalf("planUpgrade altered ledger unwrap = %v, want ErrStoreIncompatible and ErrLedgerMismatch", err)
	}
}

func TestClassifyUpgradeFailureHandlesLedgerMismatchAndCancellation(t *testing.T) {
	t.Run("ledger_mismatch", func(t *testing.T) {
		err := classifyUpgradeFailure(migrations.ErrLedgerMismatch, 4)
		var failure *StoreIncompatibleError
		if !errors.As(err, &failure) || failure.Reason != RecoveryReasonSchemaMismatch || failure.StoreSchemaVersion != 4 {
			t.Fatalf("classifyUpgradeFailure(ErrLedgerMismatch) = %v, want schema_mismatch at revision 4", err)
		}
		if !errors.Is(err, migrations.ErrLedgerMismatch) {
			t.Fatalf("classifyUpgradeFailure(ErrLedgerMismatch) lost cause: %v", err)
		}
	})

	t.Run("unsupported_schema", func(t *testing.T) {
		err := classifyUpgradeFailure(migrations.ErrUnsupported, 4)
		var failure *StoreIncompatibleError
		if !errors.As(err, &failure) || failure.Reason != RecoveryReasonSchemaMismatch || failure.StoreSchemaVersion != 4 {
			t.Fatalf("classifyUpgradeFailure(ErrUnsupported) = %v, want schema_mismatch at revision 4", err)
		}
		if !errors.Is(err, migrations.ErrUnsupported) {
			t.Fatalf("classifyUpgradeFailure(ErrUnsupported) lost cause: %v", err)
		}
	})

	t.Run("integrity", func(t *testing.T) {
		err := classifyUpgradeFailure(migrations.ErrIntegrity, 4)
		var failure *StoreIncompatibleError
		if !errors.As(err, &failure) || failure.Reason != RecoveryReasonIntegrityFailed || !errors.Is(err, migrations.ErrIntegrity) {
			t.Fatalf("classifyUpgradeFailure(ErrIntegrity) = %v, want integrity_failed wrapping ErrIntegrity", err)
		}
	})

	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			err := classifyUpgradeFailure(cause, 4)
			if !errors.Is(err, cause) || errors.Is(err, ErrStoreIncompatible) {
				t.Fatalf("classifyUpgradeFailure(%v) = %v, want raw cancellation", cause, err)
			}
		})
	}
}

func TestStoreIncompatibleErrorAndClassifyStoreFailurePreserveCauses(t *testing.T) {
	var nilErr *StoreIncompatibleError
	if !errors.Is(nilErr, ErrStoreIncompatible) {
		t.Fatal("nil StoreIncompatibleError did not match ErrStoreIncompatible")
	}
	noCause := storeIncompatible(RecoveryReasonSchemaMismatch, 4, "mismatch")
	if !errors.Is(noCause, ErrStoreIncompatible) {
		t.Fatal("StoreIncompatibleError without cause did not match ErrStoreIncompatible")
	}

	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		got := ClassifyStoreFailure(cause)
		if !errors.Is(got, cause) || errors.Is(got, ErrStoreIncompatible) {
			t.Fatalf("ClassifyStoreFailure(%v) = %v, want cancellation preserved without ErrStoreIncompatible", cause, got)
		}
	}

	ioClassified := ClassifyStoreFailure(syscall.EIO)
	var failure *StoreIncompatibleError
	if !errors.As(ioClassified, &failure) || failure.Reason != RecoveryReasonStorageUnavailable || !errors.Is(ioClassified, syscall.EIO) {
		t.Fatalf("ClassifyStoreFailure(EIO) = %v, want storage_unavailable wrapping EIO", ioClassified)
	}
}

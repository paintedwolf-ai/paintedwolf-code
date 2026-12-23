package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type ledgerDriverConnector struct {
	queryErr error
	rows     [][]driver.Value
	nextErr  error
}

func (c *ledgerDriverConnector) Connect(context.Context) (driver.Conn, error) {
	return &ledgerDriverConn{connector: c}, nil
}

func (c *ledgerDriverConnector) Driver() driver.Driver { return ledgerDriver{} }

type ledgerDriver struct{}

func (ledgerDriver) Open(string) (driver.Conn, error) {
	return nil, errors.New("unexpected direct driver open")
}

type ledgerDriverConn struct {
	connector *ledgerDriverConnector
}

func (c *ledgerDriverConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("unexpected prepare")
}

func (c *ledgerDriverConn) Close() error              { return nil }
func (c *ledgerDriverConn) Begin() (driver.Tx, error) { return nil, errors.New("unexpected begin") }

func (c *ledgerDriverConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	if c.connector.queryErr != nil {
		return nil, c.connector.queryErr
	}
	return &ledgerDriverRows{
		rows:    c.connector.rows,
		nextErr: c.connector.nextErr,
	}, nil
}

type ledgerDriverRows struct {
	rows    [][]driver.Value
	index   int
	nextErr error
}

func (r *ledgerDriverRows) Columns() []string {
	return []string{"id", "checksum", "from_revision", "to_revision"}
}

func (r *ledgerDriverRows) Close() error { return nil }

func (r *ledgerDriverRows) Next(dest []driver.Value) error {
	if r.index < len(r.rows) {
		copy(dest, r.rows[r.index])
		r.index++
		return nil
	}
	if r.nextErr != nil {
		return r.nextErr
	}
	return io.EOF
}

func ledgerTestRegistry(t *testing.T) (*Registry, Step) {
	t.Helper()
	first := Baseline{Revision: 1, Shape: strings.Repeat("a", 64)}
	second := Baseline{Revision: 2, Shape: strings.Repeat("b", 64)}
	source := []byte("ALTER TABLE history ADD COLUMN label TEXT;")
	step := Step{
		ID:       "step-sealed",
		Source:   source,
		Revision: 2,
		Apply:    func(context.Context, *sql.Tx) error { return nil },
	}
	sum := sha256.Sum256(source)
	step.Checksum = hex.EncodeToString(sum[:])
	released := []Released{
		{Baseline: first},
		{Baseline: second, Step: step.ID, Checksum: step.Checksum},
	}
	registry, err := New(second, released, []Step{step})
	testutil.FailErr(t, "build ledger test registry", err)
	return registry, step
}

func TestCheckLedgerClassifiesGenuineMismatches(t *testing.T) {
	registry, step := ledgerTestRegistry(t)
	cases := []struct {
		name     string
		revision int
		row      []driver.Value
	}{
		{
			name:     "unknown_id",
			revision: 2,
			row:      []driver.Value{"unknown-step", step.Checksum, int64(1), int64(2)},
		},
		{
			name:     "wrong_from_revision",
			revision: 2,
			row:      []driver.Value{step.ID, step.Checksum, int64(0), int64(2)},
		},
		{
			name:     "wrong_to_revision",
			revision: 2,
			row:      []driver.Value{step.ID, step.Checksum, int64(1), int64(3)},
		},
		{
			name:     "exceeds_store_revision",
			revision: 1,
			row:      []driver.Value{step.ID, step.Checksum, int64(1), int64(2)},
		},
		{
			name:     "altered_sealed_checksum",
			revision: 2,
			row:      []driver.Value{step.ID, "tampered", int64(1), int64(2)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			database := sql.OpenDB(&ledgerDriverConnector{rows: [][]driver.Value{tc.row}})
			defer func() { _ = database.Close() }()

			err := registry.CheckLedger(t.Context(), database, tc.revision)
			if !errors.Is(err, ErrLedgerMismatch) {
				t.Fatalf("CheckLedger(%s) = %v, want ErrLedgerMismatch", tc.name, err)
			}
		})
	}
}

func TestCheckLedgerPreservesOperationalFailures(t *testing.T) {
	registry, step := ledgerTestRegistry(t)
	validRow := []driver.Value{step.ID, step.Checksum, int64(1), int64(2)}

	t.Run("valid_row_succeeds", func(t *testing.T) {
		database := sql.OpenDB(&ledgerDriverConnector{rows: [][]driver.Value{validRow}})
		defer func() { _ = database.Close() }()
		testutil.FailErr(t, "check valid ledger", registry.CheckLedger(t.Context(), database, 2))
	})

	for _, cause := range []struct {
		name string
		err  error
	}{
		{"canceled", context.Canceled},
		{"deadline_exceeded", context.DeadlineExceeded},
		{"io", syscall.EIO},
	} {
		t.Run("query_"+cause.name, func(t *testing.T) {
			database := sql.OpenDB(&ledgerDriverConnector{queryErr: cause.err})
			defer func() { _ = database.Close() }()

			err := registry.CheckLedger(t.Context(), database, 2)
			if !errors.Is(err, cause.err) {
				t.Fatalf("CheckLedger query failure = %v, want %v", err, cause.err)
			}
			if errors.Is(err, ErrLedgerMismatch) {
				t.Fatalf("CheckLedger query failure misclassified as ErrLedgerMismatch: %v", err)
			}
		})

		t.Run("rows_err_first_"+cause.name, func(t *testing.T) {
			database := sql.OpenDB(&ledgerDriverConnector{nextErr: cause.err})
			defer func() { _ = database.Close() }()

			err := registry.CheckLedger(t.Context(), database, 2)
			if !errors.Is(err, cause.err) {
				t.Fatalf("CheckLedger rows.Err failure = %v, want %v", err, cause.err)
			}
			if errors.Is(err, ErrLedgerMismatch) {
				t.Fatalf("CheckLedger rows.Err failure misclassified as ErrLedgerMismatch: %v", err)
			}
		})

		t.Run("rows_err_after_valid_row_"+cause.name, func(t *testing.T) {
			database := sql.OpenDB(&ledgerDriverConnector{
				rows:    [][]driver.Value{validRow},
				nextErr: cause.err,
			})
			defer func() { _ = database.Close() }()

			err := registry.CheckLedger(t.Context(), database, 2)
			if !errors.Is(err, cause.err) {
				t.Fatalf("CheckLedger mid-iteration rows.Err = %v, want %v", err, cause.err)
			}
			if errors.Is(err, ErrLedgerMismatch) {
				t.Fatalf("CheckLedger mid-iteration rows.Err misclassified as ErrLedgerMismatch: %v", err)
			}
		})
	}

	t.Run("scan_failure", func(t *testing.T) {
		badTypeRow := []driver.Value{step.ID, step.Checksum, "not-an-integer", int64(2)}
		database := sql.OpenDB(&ledgerDriverConnector{rows: [][]driver.Value{badTypeRow}})
		defer func() { _ = database.Close() }()

		err := registry.CheckLedger(t.Context(), database, 2)
		if err == nil {
			t.Fatal("CheckLedger scan failure succeeded unexpectedly")
		}
		if errors.Is(err, ErrLedgerMismatch) {
			t.Fatalf("CheckLedger scan failure misclassified as ErrLedgerMismatch: %v", err)
		}
	})
}

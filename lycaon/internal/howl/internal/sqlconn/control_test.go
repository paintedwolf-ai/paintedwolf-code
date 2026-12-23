package sqlconn

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/testutil"
)

const series = `WITH RECURSIVE seq(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM seq WHERE i<50000) `

func connection(t *testing.T, d *sqlite.Driver) *sql.Conn {
	t.Helper()
	db, c, err := Open(t.Context(), d, ":memory:?_defensive=1&_dqs=0")
	if err != nil {
		t.Fatalf("open driver: %v", err)
	}
	t.Cleanup(func() { c.Close(); db.Close(); d.ReleasePrivateModules() })
	return c
}

func TestProgressUntilClose(t *testing.T) {
	// Keep the production wall deadline off the critical path. Only the
	// driver's instruction callbacks can interrupt these runnable queries.
	synctest.Test(t, checkProgressUntilClose)
}

func checkProgressUntilClose(t *testing.T) {
	c := connection(t, sqlite.NewPrivateDriver())
	if err := Limits(c); err != nil {
		t.Fatalf("apply limits: %v", err)
	}
	for _, q := range []string{"SELECT sum(i) FROM seq", "SELECT i FROM seq"} {
		seen := 0
		err := meter(context.Background(), c, 12, StatementDeadline, nil, func(_ context.Context) error {
			rows, err := c.QueryContext(context.Background(), series+q)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				seen++
			}
			return rows.Err()
		})
		if !errors.Is(err, ErrBudget) || seen >= 50000 {
			t.Fatalf("%s fetched %d rows: %v", q, seen, err)
		}
		if q == "SELECT i FROM seq" && seen == 0 {
			t.Fatal("did not exercise repeated Next")
		}
		checkUnmetered(t, c)
	}
	if err := Meter(t.Context(), c, StatementDeadline, func(ctx context.Context) error {
		_, err := c.ExecContext(ctx, "SELECT nope")
		return err
	}); err == nil {
		t.Fatal("expected prepare error")
	}
	checkUnmetered(t, c)
}
func checkUnmetered(t *testing.T, c *sql.Conn) {
	t.Helper()
	var sum int64
	if err := c.QueryRowContext(t.Context(), series+"SELECT sum(i) FROM seq").Scan(&sum); err != nil || sum != 1250025000 {
		t.Errorf("cleared connection: %d %v", sum, err)
	}
}

// The driver may reach EOF before database/sql processes cancellation.
// Observe the driver's actual close before asking Next for another row.
type closeObserved struct {
	driver.Connector
	closed chan struct{}
}

func (c closeObserved) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return observedConn{conn, c.closed}, nil
}

type observedConn struct {
	driver.Conn
	closed chan struct{}
}

func (c observedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	if err != nil {
		return nil, err
	}
	if query == series+"SELECT i FROM seq" {
		return observedRows{rows, c.closed}, nil
	}
	return rows, nil
}

type observedRows struct {
	driver.Rows
	closed chan struct{}
}

func (r observedRows) Close() error {
	err := r.Rows.Close()
	close(r.closed)
	return err
}

func TestDriverCancellation(t *testing.T) {
	for _, d := range []*sqlite.Driver{{}, sqlite.NewPrivateDriver()} {
		closed := make(chan struct{})
		db := sql.OpenDB(closeObserved{connector{d, ":memory:"}, closed})
		c, err := db.Conn(t.Context())
		if err != nil {
			db.Close()
			t.Fatalf("open cancellation control: %v", err)
		}
		t.Cleanup(func() { c.Close(); db.Close(); d.ReleasePrivateModules() })
		cancelStream(t, c, closed)
		checkUnmetered(t, c)
	}
}
func cancelStream(t *testing.T, c *sql.Conn, closed <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rows, err := c.QueryContext(ctx, series+"SELECT i FROM seq")
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("no rows before cancel")
	}
	cancel()
	select {
	case <-closed:
	case <-t.Context().Done():
		t.Fatal("query was not released")
	}
	if rows.Next() || !errors.Is(rows.Err(), context.Canceled) {
		t.Errorf("cancel: %v", rows.Err())
	}
}
func TestStatementTail(t *testing.T) {
	c := connection(t, sqlite.NewPrivateDriver())
	text := "SELECT ';',:arg /* ; */; DELETE FROM absent;"
	tokens, complete, err := Lex(c, text)
	if err != nil || !complete || len(tokens) != 9 {
		t.Fatalf("tokens %q complete %t: %v", tokens, complete, err)
	}
	if err := Access(c, func(raw Control) error {
		tail, ro, _, params, e := raw.Inspect(text)
		if e != nil {
			return e
		}
		if text[tail:] != " DELETE FROM absent;" || !ro || len(params) != 1 || params[0] != ":arg" || !raw.Autocommit() {
			t.Errorf("bad prepared state tail %d %v", tail, params)
		}
		return nil
	}); err != nil {
		t.Fatalf("inspect: %v", err)
	}
}

func TestManagedRowPreflight(t *testing.T) {
	for _, private := range []bool{true, false} {
		var d *sqlite.Driver
		if private {
			d = sqlite.NewPrivateDriver()
		} else {
			d = &sqlite.Driver{}
		}
		c := connection(t, d)
		if _, err := c.ExecContext(t.Context(), "CREATE TABLE t(when_read DATETIME); INSERT INTO t VALUES ('2026-01-02 03:04:05')"); err != nil {
			testutil.FailErr(t, "exec context", err)
		}
		if private {
			if err := LimitRows(c, 1024); err != nil {
				testutil.FailErr(t, "limit rows", err)
			}
		}
		for _, n := range []int{511, 512, 513} {
			var val any
			var b []byte
			err := c.QueryRowContext(t.Context(), "SELECT printf('%0512d',0),zeroblob(?)", n).Scan(&val, &b)
			if private && n > 512 {
				if !errors.Is(err, sqlite.ErrRowLimit) || val != nil || b != nil {
					t.Fatalf("partial row %T %d %v", val, len(b), err)
				}
			} else if err != nil || len(b) != n {
				t.Fatalf("%d bytes %v", n, err)
			}
		}
		var val any
		if err := c.QueryRowContext(t.Context(), "SELECT when_read FROM t").Scan(&val); err != nil {
			testutil.FailErr(t, "query row context", err)
		}
		if _, raw := val.(string); raw != private {
			t.Fatalf("driver mode private=%v storage=%T", private, val)
		}
	}
}

func TestMeterWithClockEnforcesInjectedDeadline(t *testing.T) {
	c := connection(t, sqlite.NewPrivateDriver())
	if err := Limits(c); err != nil {
		testutil.FailErr(t, "apply limits", err)
	}

	var gotLimit time.Duration
	stopped := false
	err := MeterWithClock(t.Context(), c, StatementDeadline, func(limit time.Duration) (<-chan time.Time, func()) {
		gotLimit = limit
		ch := make(chan time.Time)
		return ch, func() { stopped = true }
	}, func(ctx context.Context) error {
		var n int
		return c.QueryRowContext(ctx, "SELECT 1").Scan(&n)
	})
	testutil.FailErr(t, "unfired clock query", err)
	if gotLimit != StatementDeadline {
		t.Fatalf("clock limit = %v, want %v", gotLimit, StatementDeadline)
	}
	if !stopped {
		t.Fatal("clock timer stop was not called")
	}

	fire := make(chan time.Time, 1)
	err = MeterWithClock(t.Context(), c, StatementDeadline, func(time.Duration) (<-chan time.Time, func()) {
		return fire, func() {}
	}, func(ctx context.Context) error {
		fire <- time.Time{}
		<-ctx.Done()
		var n int
		return c.QueryRowContext(ctx, "SELECT 1").Scan(&n)
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("fired clock err = %v, want %v", err, context.DeadlineExceeded)
	}
	checkUnmetered(t, c)
}

// A limit explains only a statement it stopped. One that failed or finished by
// itself keeps its result, however late the limit is noticed.
func TestMeterKeepsAStatementsOwnResult(t *testing.T) {
	c := connection(t, sqlite.NewPrivateDriver())
	testutil.FailErr(t, "apply limits", Limits(c))
	own := errors.New("the statement's own error")
	for _, want := range []error{nil, own} {
		fire := make(chan time.Time, 1)
		err := MeterWithClock(t.Context(), c, StatementDeadline, func(time.Duration) (<-chan time.Time, func()) {
			return fire, func() {}
		}, func(ctx context.Context) error {
			fire <- time.Time{}
			<-ctx.Done()
			return want
		})
		if !errors.Is(err, want) || errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("late deadline = %v, want %v", err, want)
		}
		ctx, cancel := context.WithCancel(t.Context())
		err = Meter(ctx, c, StatementDeadline, func(context.Context) error {
			cancel()
			return want
		})
		if !errors.Is(err, want) || errors.Is(err, context.Canceled) {
			t.Errorf("late cancellation = %v, want %v", err, want)
		}
	}
	checkUnmetered(t, c)
}

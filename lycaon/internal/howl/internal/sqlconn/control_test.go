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

	"github.com/lycaon/lycaon/internal/howl/hardening"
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
		err := testMeterTicks(context.Background(), c, 12, func(_ context.Context) error {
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
		var reached *hardening.Limit
		if !errors.As(err, &reached) || *reached != (hardening.Limit{Instructions: 12 * sqlite.ProgressInstructions}) || seen >= 50000 {
			t.Fatalf("%s fetched %d rows: %v", q, seen, err)
		}
		if q == "SELECT i FROM seq" && seen == 0 {
			t.Fatal("did not exercise repeated Next")
		}
		checkUnmetered(t, c)
	}
	if err := testMeter(t.Context(), c, func(ctx context.Context) error {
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
			var val any = "sentinel"
			b := []byte("keep")
			err := c.QueryRowContext(t.Context(), "SELECT printf('%0512d',0),zeroblob(?)", n).Scan(&val, &b)
			if private && n > 512 {
				if !errors.Is(err, sqlite.ErrRowLimit) || val != "sentinel" || string(b) != "keep" {
					t.Fatalf("partial row %#v %q %v", val, b, err)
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

func TestMeterStopsAtItsDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := connection(t, sqlite.NewPrivateDriver())
		testutil.FailErr(t, "apply limits", Limits(c))
		start := time.Now()
		err := testMeter(t.Context(), c, func(ctx context.Context) error {
			<-ctx.Done()
			var n int
			return c.QueryRowContext(ctx, "SELECT 1").Scan(&n)
		})
		var reached *hardening.Limit
		if waited := time.Since(start); !errors.As(err, &reached) || *reached != (hardening.Limit{Time: StatementDeadline}) || waited != StatementDeadline {
			t.Fatalf("stopped after %v with %v, want its own limit after %v", waited, err, StatementDeadline)
		}
		short, cancel := context.WithTimeout(t.Context(), StatementDeadline/2)
		defer cancel()
		err = testMeter(short, c, func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		})
		if errors.As(err, &reached) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("caller's time ended: %v, want %v", err, context.DeadlineExceeded)
		}
		// A limit reached after the commit does not turn it into a failure.
		testutil.FailErr(t, "work that finished before the deadline", MeterLimit(t.Context(), c, StatementDeadline, func(ctx context.Context) error {
			if _, err := c.ExecContext(ctx, "CREATE TABLE committed(n)"); err != nil {
				return err
			}
			<-ctx.Done()
			return nil
		}))
		checkUnmetered(t, c)
	})
}

// A limit explains only a statement it stopped. One that failed or finished by
// itself keeps its result, however late the limit is noticed.
func TestMeterKeepsAStatementsOwnResult(t *testing.T) {
	synctest.Test(t, meterKeepsAStatementsOwnResult)
}

func meterKeepsAStatementsOwnResult(t *testing.T) {
	c := connection(t, sqlite.NewPrivateDriver())
	testutil.FailErr(t, "apply limits", Limits(c))
	own := errors.New("the statement's own error")
	for _, want := range []error{nil, own} {
		err := testMeter(t.Context(), c, func(ctx context.Context) error {
			<-ctx.Done()
			return want
		})
		var reached *hardening.Limit
		if !errors.Is(err, want) || errors.Is(err, context.DeadlineExceeded) || errors.As(err, &reached) {
			t.Errorf("late deadline = %v, want %v without limit", err, want)
		}
		err = testMeterTicks(t.Context(), c, 1, func(context.Context) error {
			return want
		})
		if !errors.Is(err, want) || errors.As(err, &reached) {
			t.Errorf("late work limit = %v, want %v without limit", err, want)
		}
		ctx, cancel := context.WithCancel(t.Context())
		err = testMeter(ctx, c, func(context.Context) error {
			cancel()
			return want
		})
		if !errors.Is(err, want) || errors.Is(err, context.Canceled) || errors.As(err, &reached) {
			t.Errorf("late cancellation = %v, want %v without limit", err, want)
		}
	}
	checkUnmetered(t, c)
}

// A limit that passes while the work completes does not turn it into a failure:
// its effects are there.
func TestMeterKeepsFinishedWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := connection(t, sqlite.NewPrivateDriver())
		testutil.FailErr(t, "finished work", testMeter(t.Context(), c, func(ctx context.Context) error {
			_, err := c.ExecContext(ctx, "BEGIN")
			<-ctx.Done()
			return err
		}))
		checkUnmetered(t, c)
	})
}

// aliveOnce is a context that ends right after it was first asked.
type aliveOnce struct {
	context.Context
	asked bool
}

func (a *aliveOnce) Err() error {
	if a.asked {
		return context.Canceled
	}
	a.asked = true
	return nil
}

func (*aliveOnce) Done() <-chan struct{} {
	ended := make(chan struct{})
	close(ended)
	return ended
}

// Once begun, a statement that changes the connection takes effect and says so,
// whatever becomes of its context.
func TestChangeRunsToItsEnd(t *testing.T) {
	c := connection(t, sqlite.NewPrivateDriver())
	for _, step := range []struct {
		statement      string
		open, attached bool
	}{
		{"ATTACH DATABASE ':memory:' AS more", false, true},
		{"BEGIN", true, true},
		{"SAVEPOINT a", true, true},
		{"RELEASE a", true, true},
		{"COMMIT", false, true},
		{"SAVEPOINT a", true, true},
		{"ROLLBACK", false, true},
		{"DETACH DATABASE more", false, false},
	} {
		testutil.FailErr(t, step.statement, Change(&aliveOnce{Context: t.Context()}, c, step.statement))
		var open, attached bool
		testutil.FailErr(t, "read transaction", Access(c, func(raw Control) error { open = !raw.Autocommit(); return nil }))
		testutil.FailErr(t, "list databases", c.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM pragma_database_list WHERE name='more')").Scan(&attached))
		if open != step.open || attached != step.attached {
			t.Fatalf("after %q: transaction %t, attached %t", step.statement, open, attached)
		}
		if err := Change(&aliveOnce{Context: t.Context(), asked: true}, c, "BEGIN"); !errors.Is(err, context.Canceled) {
			t.Fatalf("statement of an ended context: %v", err)
		}
	}
}

func TestMeterJoinsInstructionLimitAndCallerCancellation(t *testing.T) {
	c := connection(t, sqlite.NewPrivateDriver())
	testutil.FailErr(t, "apply limits", Limits(c))

	// Hitting the tick budget joins *hardening.Limit with the expected instruction count.
	const tickBudget = 2
	err := testMeterTicks(t.Context(), c, tickBudget, func(ctx context.Context) error {
		var n int64
		return c.QueryRowContext(ctx, `WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt WHERE x < 10000000) SELECT sum(x) FROM cnt`).Scan(&n)
	})
	var reached *hardening.Limit
	if !errors.As(err, &reached) || reached.Instructions != int64(tickBudget)*sqlite.ProgressInstructions {
		t.Fatalf("tick-limited error = %v (limit=%+v), want Instructions=%d", err, reached, int64(tickBudget)*sqlite.ProgressInstructions)
	}

	// Canceling the caller context before ticks are exhausted joins context.Canceled without a limit.
	ctx, cancel := context.WithCancel(t.Context())
	err = testMeter(ctx, c, func(mctx context.Context) error {
		cancel()
		var n int64
		return c.QueryRowContext(mctx, `WITH RECURSIVE cnt(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM cnt WHERE x < 10000000) SELECT sum(x) FROM cnt`).Scan(&n)
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("caller-canceled error = %v, want context.Canceled", err)
	}
	reached = nil
	if errors.As(err, &reached) {
		t.Fatalf("caller-canceled error unexpectedly carried limit: %+v", reached)
	}
	checkUnmetered(t, c)
}

type emptySerializeConnector struct{}

func (emptySerializeConnector) Connect(context.Context) (driver.Conn, error) {
	return emptySerializeConn{}, nil
}

func (emptySerializeConnector) Driver() driver.Driver { return nil }

type emptySerializeConn struct{}

func (emptySerializeConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (emptySerializeConn) Close() error                        { return nil }
func (emptySerializeConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (emptySerializeConn) Serialize() ([]byte, error)          { return nil, nil }

func TestSerializeRejectsEmptyDatabaseContent(t *testing.T) {
	db := sql.OpenDB(emptySerializeConnector{})
	defer db.Close()

	content, err := Serialize(t.Context(), db)
	if err == nil || len(content) != 0 {
		t.Fatalf("Serialize on empty bytes = (%d bytes, %v), want error", len(content), err)
	}
}

func testMeter(ctx context.Context, c *sql.Conn, fn func(context.Context) error) error {
	return MeterLimit(ctx, c, StatementDeadline, fn)
}

func testMeterTicks(ctx context.Context, c *sql.Conn, ticks int32, fn func(context.Context) error) error {
	return meterWithClock(ctx, c, ticks, StatementDeadline, realClock{}, fn)
}

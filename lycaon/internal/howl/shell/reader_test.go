package shell

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

func executePeer(r *Reader, operand string) error {
	text := "DETACH DATABASE peer"
	var args Parameters
	if operand != "" {
		text = "ATTACH DATABASE ? AS peer"
		args.Positional = []any{operand}
	}
	c, err := r.Execute(text, args)
	if err != nil {
		return err
	}
	return c.Close()
}

func TestReader(t *testing.T) {
	h := graphHost(t)
	ctx := t.Context()
	r, err := OpenReader(ctx, Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
	testutil.FailErr(t, "open reader", err)
	defer r.Close()
	query := func(q string, p Parameters) *Cursor {
		t.Helper()
		c, err := r.Execute(q, p)
		if err != nil {
			var se *StatementError
			if errors.As(err, &se) {
				t.Fatalf("%q: %v", q, se.Err)
			}
			t.Fatalf("%q: %v", q, errors.Unwrap(err))
		}
		return c
	}
	if err := executePeer(r, "/db/peer.db"); err != nil {
		testutil.FailErr(t, "attach", err)
	}
	query("CREATE TEMP TABLE local(value)", Parameters{}).Close()
	query("INSERT INTO local VALUES(:user)", Parameters{Named: map[string]any{"user": "x"}}).Close()
	c := query("SELECT a.caller,b.callee FROM calls a JOIN peer.calls b ON a.site_id=b.site_id JOIN local ON a.caller=value WHERE a.callee=?", Parameters{Positional: []any{"work"}})
	v, err := c.Next()
	if err != nil || !reflect.DeepEqual(v, []any{"x", "work"}) {
		t.Fatalf("join %v %v", v, err)
	}
	if v, err = c.Next(); err != nil || v != nil {
		t.Fatalf("tail %v %v", v, err)
	}
	vals := []any{int64(-1 << 63), int64(1<<63 - 1), float64(1), "n\x00ul", []byte{0, 255}, nil}
	c = query("SELECT ? AS same, ? AS same, ?, ?, ?, ?", Parameters{Positional: vals})
	v, err = c.Next()
	if err != nil || !slices.Equal(c.Columns[:2], []string{"same", "same"}) || !reflect.DeepEqual(v, vals) {
		t.Fatalf("typed row %#v %v", v, err)
	}
	if _, err = r.Execute("SELECT 1", Parameters{}); err == nil {
		t.Fatal("active cursor reused")
	}
	if err = c.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	for _, suffix := range []string{"", ";", ";\n", "; \t\n\f\r", "\r\n"} {
		c := query("SELECT :value"+suffix, Parameters{Named: map[string]any{"value": "text; \n"}})
		got, err := c.Next()
		testutil.FailErr(t, "fetch formatted single statement", err)
		if !reflect.DeepEqual(got, []any{"text; \n"}) {
			t.Fatalf("changed bound data with suffix %q: %v", suffix, got)
		}
		testutil.FailErr(t, "close formatted statement", c.Close())
	}
	for _, q := range []string{"SELECT 1;\n SELECT 2;\n", "SELECT 1;\tDELETE FROM local", "SELECT 1;\x00SELECT 2", "ATTACH '/db/peer.db' AS p", ".tables", "CREATE TABLE t(n)", "SELECT ?", "SELECT :missing", "SELECT 1; SELECT 2", "DELETE FROM calls"} {
		if _, err = r.Execute(q, Parameters{}); err == nil {
			t.Errorf("admitted %s", q)
		}
	}
	if len(h.ready) != 0 {
		t.Fatal("persistent initialization")
	}
}
func TestReaderTermination(t *testing.T) {
	h := graphHost(t)
	h.facts["coverage"] = nil
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r, err := OpenReader(ctx, Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
	testutil.FailErr(t, "open reader", err)
	defer r.Close()
	if _, err := r.Execute("SELECT count(*) FROM calls WHERE 0", Parameters{}); !errors.Is(err, ErrPartial) {
		t.Fatalf("lost partial evidence %v", err)
	}
	for i := 0; i < 2; i++ {
		c, err := r.Execute("WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) SELECT x FROM n", Parameters{})
		testutil.FailErr(t, "execute", err)
		v, err := c.Next()
		if err != nil || v[0] != int64(1) {
			t.Fatalf("first row %v %v", v, err)
		}
		if i == 0 {
			if err := c.Close(); err != nil {
				testutil.FailErr(t, "close", err)
			}
		} else {
			cancel()
			if _, err = c.Next(); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel got %v", err)
			}
		}
	}
}

type blockingSource struct {
	*testHost
	started chan struct{}
}

func (b *blockingSource) Open(ctx context.Context, op string, ro bool) (*Lease, error) {
	l, err := b.testHost.Open(ctx, op, ro)
	if err == nil {
		l.Source = b
	}
	return l, err
}
func (b *blockingSource) Load(ctx context.Context, names []string) (relation.Snapshot, error) {
	close(b.started)
	<-ctx.Done()
	return relation.Snapshot{}, ctx.Err()
}

func TestReaderCloseBeforeHeader(t *testing.T) {
	b := &blockingSource{graphHost(t), make(chan struct{})}
	r, err := OpenReader(t.Context(), Invocation{Args: []string{mainPath}, Broker: b, Budget: b})
	testutil.FailErr(t, "open reader", err)
	completed := make(chan error, 1)
	go func() { _, err := r.Execute("SELECT * FROM calls", Parameters{}); completed <- err }()
	<-b.started
	if err := r.Close(); err != nil {
		testutil.FailErr(t, "close", err)
	}
	if err := <-completed; err == nil {
		t.Fatal("delivered after close")
	}
	if b.holds != 0 || b.bytes != 0 {
		t.Fatalf("leases %d bytes %d", b.holds, b.bytes)
	}
}

func TestReaderClosePreservesTimeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := graphHost(t)
		r, err := OpenReader(t.Context(), Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
		testutil.FailErr(t, "open reader", err)
		c, err := r.Execute("SELECT * FROM calls", Parameters{})
		testutil.FailErr(t, "execute", err)
		// Advance the bubble clock past StatementDeadline while the cursor is
		// open so the statement's own clock expires before Reader.Close.
		time.Sleep(sqlconn.StatementDeadline + time.Second)
		synctest.Wait()
		_ = c
		err = r.Close()
		var limit *hardening.Limit
		if !errors.As(err, &limit) || *limit != (hardening.Limit{Time: sqlconn.StatementDeadline}) {
			t.Fatalf("Reader.Close after time limit = %v, want hardening.Limit{Time: %v}", err, sqlconn.StatementDeadline)
		}
	})
}
func TestReaderRevokeAcrossDelivery(t *testing.T) {
	for _, boundary := range []string{"header", "first", "tail", "buffered"} {
		t.Run(boundary, func(t *testing.T) {
			h := graphHost(t)
			r, err := OpenReader(t.Context(), Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
			testutil.FailErr(t, "open reader", err)
			defer r.Close()
			if executePeer(r, mainPath) == nil || h.holds != 1 {
				t.Fatalf("duplicate root leaked leases %d", h.holds)
			}
			if err := executePeer(r, "/db/peer.db"); err != nil {
				testutil.FailErr(t, "attach", err)
			}
			c, err := r.Execute("SELECT caller FROM peer.calls", Parameters{})
			testutil.FailErr(t, "execute", err)
			if boundary == "tail" || boundary == "buffered" {
				if row, err := c.Next(); err != nil || len(row) != 1 {
					t.Fatalf("first row %v %v", row, err)
				}
			}
			if boundary == "buffered" {
				if row, err := c.Next(); err != nil || row != nil {
					t.Fatalf("tail %v %v", row, err)
				}
			}
			h.blocked["rootB"] = true
			if err := c.Guard(func() error { t.Fatal("page copy"); return nil }); err == nil {
				t.Fatal("unguarded delivery")
			}
			if boundary == "first" || boundary == "tail" {
				if row, err := c.Next(); err == nil || row != nil {
					t.Fatalf("revoked row %v %v", row, err)
				}
			}
			if err := c.Close(); err == nil {
				t.Error("unverified close")
			}
		})
	}
}
func TestReaderStatementAccounting(t *testing.T) {
	h := graphHost(t)
	r, err := OpenReader(t.Context(), Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
	testutil.FailErr(t, "open reader", err)
	defer r.Close()
	if err := executePeer(r, "/db/peer.db"); err != nil {
		testutil.FailErr(t, "attach", err)
	}
	if err := executePeer(r, ""); err != nil {
		testutil.FailErr(t, "detach", err)
	}
	for i := 2; i < MaxStatements; i++ {
		if i%2 == 0 {
			if _, err := r.Execute("SELECT :missing", Parameters{}); err == nil {
				t.Fatal("unbound value")
			}
			continue
		}
		c, err := r.Execute("SELECT ?", Parameters{Positional: []any{int64(i)}})
		if err != nil {
			t.Fatal(i, err)
		}
		if row, err := c.Next(); err != nil || row[0] != int64(i) {
			t.Fatal(i, row, err)
		}
		if err := c.Close(); err != nil {
			testutil.FailErr(t, "close", err)
		}
	}
	if _, err := r.Execute("SELECT 1", Parameters{}); Kind(err) != BudgetExceeded {
		t.Fatalf("statement cap %v", err)
	}
}

type pathHost struct {
	*testHost
	paths []string
}

func (p *pathHost) Open(ctx context.Context, operand string, ro bool) (*Lease, error) {
	l, err := p.testHost.Open(ctx, operand, ro)
	if err == nil {
		l.Source = p
	}
	return l, err
}
func (p *pathHost) LoadPath(ctx context.Context, tables []string, path string) (relation.Snapshot, error) {
	p.paths = append(p.paths, path)
	selected := map[string][][]any{"snapshot": p.facts["snapshot"], "coverage": p.facts["coverage"], "files": {}}
	for _, r := range p.facts["files"] {
		if r[0] == path {
			selected["files"] = append(selected["files"], r)
		}
	}
	return relation.Snapshot{ID: "pinned", Tables: selected}, ctx.Err()
}
func TestProvenPathDemandIsolation(t *testing.T) {
	h := &pathHost{testHost: graphHost(t)}
	h.facts["files"] = [][]any{{"a", "go", "1", nil}, {"A", "go", "2", nil}}
	h.facts["coverage"] = [][]any{{"a", "files", int64(1), int64(1), int64(0)}, {"A", "files", int64(1), int64(1), int64(0)}}
	r, err := OpenReader(t.Context(), Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
	testutil.FailErr(t, "open reader", err)
	defer r.Close()
	for _, tc := range []struct {
		q    string
		args []any
		want int
	}{
		{"SELECT * FROM files WHERE path='a'", nil, 1},
		{"SELECT * FROM files WHERE path=?", []any{"a"}, 1},
		{"SELECT * FROM files WHERE path=?", []any{"A"}, 1},
		{"SELECT * FROM files WHERE path=?", []any{"missing"}, 0},
		{"SELECT * FROM files WHERE 'path'='path'", nil, 2},
		{"SELECT * FROM files WHERE path='a' COLLATE NOCASE", nil, 2},
		{"SELECT * FROM files", nil, 2},
	} {
		c, err := r.Execute(tc.q, Parameters{Positional: tc.args})
		if err != nil {
			t.Fatal(tc.q, err)
		}
		got := 0
		for {
			v, err := c.Next()
			testutil.FailErr(t, "next", err)
			if v == nil {
				break
			}
			got++
		}
		if got != tc.want {
			t.Fatalf("%s yielded %d", tc.q, got)
		}
	}
	if !slices.Equal(h.paths, []string{"a", "A", "missing"}) || h.loads != 1 {
		t.Fatalf("paths=%q full=%d", h.paths, h.loads)
	}
}

func (*pathHost) TooLarge() error { return nil }

func (p *pathHost) LoadQuestion(ctx context.Context, _ []string, q relation.Question) (relation.Snapshot, bool, error) {
	if q.Callee == "" {
		return relation.Snapshot{}, false, ctx.Err()
	}
	p.paths = append(p.paths, q.Callee)
	selected := map[string][][]any{"snapshot": p.facts["snapshot"], "coverage": p.facts["coverage"], "calls": {}}
	for _, r := range p.facts["calls"] {
		if r[1] == q.Callee {
			selected["calls"] = append(selected["calls"], r)
		}
	}
	return relation.Snapshot{ID: "pinned", Tables: selected}, true, ctx.Err()
}

func TestCalleeLiteralDemandIsolation(t *testing.T) {
	h := &pathHost{testHost: graphHost(t)}
	r, err := OpenReader(t.Context(), Invocation{Args: []string{mainPath}, Broker: h, Budget: h})
	testutil.FailErr(t, "open reader", err)
	defer r.Close()
	for _, tc := range []struct {
		q    string
		args []any
		want int
	}{
		{"SELECT * FROM calls WHERE callee=?", []any{"other"}, 0},
		{"SELECT * FROM calls WHERE callee='work'", nil, 1},
		{"SELECT * FROM calls WHERE callee='work'", nil, 1},
		{"SELECT * FROM calls WHERE callee='WORK'", nil, 0},
		{"SELECT * FROM calls WHERE callee='WORK' COLLATE NOCASE", nil, 1},
		{"SELECT * FROM calls WHERE 'callee'='callee'", nil, 1},
		{"SELECT * FROM calls WHERE callee='other' OR 1", nil, 1},
		{"SELECT * FROM calls", nil, 1},
	} {
		c, err := r.Execute(tc.q, Parameters{Positional: tc.args})
		testutil.FailErr(t, "execute", err)
		n := 0
		for {
			v, err := c.Next()
			testutil.FailErr(t, "next", err)
			if v == nil {
				break
			}
			n++
		}
		if n != tc.want {
			t.Fatal(tc.q, n)
		}
	}
	if !slices.Equal(h.paths, []string{"other", "work", "WORK"}) || h.loads != 1 {
		t.Fatalf("callee=%q full=%d", h.paths, h.loads)
	}
}

func TestReaderViewObservations(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, `BEGIN;CREATE TABLE saved_a AS SELECT caller FROM calls;
        CREATE TABLE saved_b AS SELECT callee FROM calls;
        CREATE VIEW via_a AS SELECT caller FROM saved_a;
        CREATE VIEW combined AS SELECT caller,callee FROM via_a CROSS JOIN saved_b;
        COMMIT`)
	r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
	testutil.FailErr(t, "open reader", err)
	defer r.Close()
	read := func(sql string, complete bool) []any {
		t.Helper()
		c, err := r.Execute(sql, Parameters{})
		if err != nil {
			t.Fatal(sql, err)
		}
		row, err := c.Next()
		if err != nil {
			t.Fatal(sql, err)
		}
		if complete && row != nil {
			if next, err := c.Next(); err != nil || next != nil {
				t.Fatal(sql, next, err)
			}
		}
		if err := c.Close(); err != nil {
			testutil.FailErr(t, "close", err)
		}
		return row
	}
	check := func(want string) {
		t.Helper()
		got := read("SELECT coverage FROM catalog.investigations WHERE object_name='combined'", true)
		if !slices.Equal(got, []any{want}) {
			t.Fatal(got, want)
		}
	}
	check("unevaluated")
	const query = "SELECT * FROM combined"
	read(query, false)
	check("unevaluated")
	for _, change := range []func() error{
		func() error { return executePeer(r, "/db/peer.db") },
		func() error { return executePeer(r, "") },
		func() error { read("CREATE TEMP TABLE local(n)", true); return nil },
		func() error { read("BEGIN", true); return nil },
		func() error { read("ROLLBACK", true); return nil },
	} {
		if got := read(query, true); !slices.Equal(got, []any{"x", "work"}) {
			t.Fatal(got)
		}
		check("complete")
		if err := change(); err != nil {
			testutil.FailErr(t, "change", err)
		}
		check("unevaluated")
	}
}

// The reader shares the command's row ceiling. Reaching it exactly completes;
// a further row is a typed budget failure, never a clean end of rows.
func TestReaderRowCeiling(t *testing.T) {
	for _, n := range []int{maxRows, maxRows + 1} {
		h := graphHost(t)
		r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
		testutil.FailErr(t, "open reader", err)
		c, err := r.Execute(fmt.Sprintf("WITH RECURSIVE t(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM t WHERE x<%d) SELECT x FROM t", n), Parameters{})
		testutil.FailErr(t, "execute", err)
		rows := 0
		var end error
		for {
			v, err := c.Next()
			if err != nil || v == nil {
				end = err
				break
			}
			if rows++; v[0] != int64(rows) {
				t.Fatalf("row %d = %v", rows, v)
			}
		}
		if rows != maxRows || (n > maxRows) != (Kind(end) == BudgetExceeded) || n == maxRows && end != nil {
			t.Fatalf("n=%d delivered %d rows, end %v", n, rows, end)
		}
		if err := r.Close(); err != nil && n == maxRows {
			testutil.FailErr(t, "close reader", err)
		}
		if h.holds != 0 || h.bytes != 0 {
			t.Fatalf("n=%d leases %d bytes %d", n, h.holds, h.bytes)
		}
	}
}

// A reader names the size limit that a statement or a value passed.
func TestReaderNamesTheSizeLimit(t *testing.T) {
	for query, want := range map[string]hardening.Limit{
		"SELECT 1 --" + strings.Repeat("x", sqlconn.MaxSQL):  {Bound: hardening.BoundStatement, Max: sqlconn.MaxSQL},
		fmt.Sprintf("SELECT zeroblob(%d)", 2*ReaderRowLimit): {Bound: hardening.BoundValue, Max: ReaderRowLimit},
	} {
		h := graphHost(t)
		r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
		testutil.FailErr(t, "open reader", err)
		c, err := r.Execute(query, Parameters{})
		if err == nil {
			_, err = c.Next()
		}
		var got *hardening.Limit
		if !errors.As(err, &got) || *got != want || Kind(err) != BudgetExceeded {
			t.Fatalf("%.30s = %v, want %v", query, err, &want)
		}
		_ = r.Close()
	}
}

// After a query that failed, a reader stands where one stands whose queries
// all succeeded: nothing is locked, and it can open a transaction of its own.
func TestReaderEndsTheTransactionOfAFailedQuery(t *testing.T) {
	const overflow = "SELECT abs(-9223372036854775807 - 1)"
	for name, query := range map[string]string{
		"none":       "",
		"error":      overflow,
		"schema":     overflow + " FROM sqlite_schema",
		"value size": fmt.Sprintf("SELECT zeroblob(%d)", 2*ReaderRowLimit),
		"work limit": "WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) SELECT count(*) FROM n",
		"row count":  "WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) SELECT x FROM n",
	} {
		t.Run(name, func(t *testing.T) {
			h := graphHost(t)
			invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE saved(n); INSERT INTO saved VALUES(1)")
			r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
			testutil.FailErr(t, "open reader", err)
			defer r.Close()
			read := func(query string) error {
				c, err := r.Execute(query, Parameters{})
				if err != nil {
					return err
				}
				for {
					if row, err := c.Next(); err != nil || row == nil {
						return err
					}
				}
			}
			if query != "" && read(query) == nil {
				t.Fatal("the query succeeded")
			}
			testutil.FailErr(t, "begin", read("BEGIN"))
			testutil.FailErr(t, "roll back", r.Rollback())
			if query != "" && read(query) == nil {
				t.Fatal("the query succeeded")
			}
			invoke(t, h, "add", 0, "", mainPath, "INSERT INTO saved VALUES(2)")
			if err := read("SELECT n FROM saved"); Kind(err) != Stale {
				t.Fatalf("read after another write: %v, want %v", err, Stale)
			}
		})
	}
}

func TestReaderClosePreservesInnerTimeoutAndClosedPipe(t *testing.T) {
	for _, tc := range []struct {
		name     string
		innerErr error
		wantNil  bool
	}{
		{"inner_timeout", context.DeadlineExceeded, false},
		{"closed_pipe", io.ErrClosedPipe, false},
		{"reader_cancel", context.Canceled, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := graphHost(t)
			r, err := OpenReader(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}})
			testutil.FailErr(t, "open reader", err)
			done := make(chan struct{})
			close(done)
			r.mu.Lock()
			r.active = &Cursor{reader: r, done: done, err: tc.innerErr}
			r.mu.Unlock()

			closeErr := r.Close()
			if tc.wantNil {
				if closeErr != nil {
					t.Fatalf("Close() = %v, want nil", closeErr)
				}
				return
			}
			if !errors.Is(closeErr, tc.innerErr) {
				t.Fatalf("Close() = %v, want %v", closeErr, tc.innerErr)
			}
		})
	}
}

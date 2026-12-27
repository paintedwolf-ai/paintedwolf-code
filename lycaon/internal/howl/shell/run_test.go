package shell

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
)

func invoke(t *testing.T, h *testHost, id string, status int, want string, args ...string) Result {
	t.Helper()
	var out, stderr bytes.Buffer
	r, e := Run(t.Context(), Invocation{Args: args, Broker: h, Budget: h, OperationID: id, AdmitWrite: func(context.Context, Write) error { return nil }, Stdout: &out, Stderr: &stderr})
	if r.Status != status || (e != nil) != (status == 1) || out.String() != want {
		t.Fatalf("invocation %v got %+v %v stdout=%q stderr=%q, expected status %d and stdout %q", args, r, e, out.String(), stderr.String(), status, want)
	}
	return r
}
func graphHost(t *testing.T) *testHost {
	h := fixtureHost(t)
	h.facts = map[string][][]any{
		"snapshot": {{int64(1), "pinned", "root", nil, int64(0)}},
		"calls":    {{"x", "work", "a.py", int64(3), int64(0), "s", "x", "w", int64(1), "discarded", "python"}},
		"coverage": {{"a.py", "calls", int64(1), int64(1), int64(0)}},
	}
	return h
}

const mainPath = "/db/one.db"

func TestPersistentAnalysis(t *testing.T) {
	h := graphHost(t)
	result := invoke(t, h, "build", 0, "x\n", mainPath, `
 BEGIN;
 CREATE TABLE queue AS SELECT caller,0 AS reviewed FROM calls;
 CREATE UNIQUE INDEX caller ON queue(caller);
 CREATE VIEW live AS SELECT caller FROM calls;
 SAVEPOINT nested; DELETE FROM queue; ROLLBACK TO nested; RELEASE nested; COMMIT;
 SELECT caller FROM live;`)
	if len(result.Commits) != 1 || result.Commits[0].Generation != 1 {
		t.Fatalf("transaction publications %+v", result.Commits)
	}
	h.facts["calls"][0][0] = "y"
	invoke(t, h, "after", 0, "x|y\n", mainPath, "SELECT queue.caller,live.caller FROM queue,live;")
	invoke(t, h, "partial rollback", 1, "", mainPath, "UPDATE queue SET reviewed=1; BEGIN; DELETE FROM queue; DROP TABLE calls;")
	invoke(t, h, "verify", 0, "1\n", mainPath, "SELECT sum(reviewed) FROM queue;")
	invoke(t, h, "read only", 1, "", "-readonly", mainPath, "CREATE TABLE mischief(i)")
	invoke(t, h, "temp", 0, "y\n", "-readonly", mainPath, "CREATE TEMP TABLE t AS SELECT caller FROM calls; SELECT * FROM t;")
	invoke(t, h, "lost temp", 1, "", mainPath, "SELECT * FROM t")
	invoke(t, h, "views", 0, "live\nqueue\n", mainPath, "SELECT object_name FROM catalog.investigations WHERE object_type IN ('table','view') ORDER BY 1;")
}
func TestPartialAnalysis(t *testing.T) {
	h := graphHost(t)
	h.facts["coverage"] = nil
	r := invoke(t, h, "save", 3, "", mainPath, "CREATE TABLE missing AS SELECT NOT EXISTS(SELECT 1 FROM calls) AS absent")
	if len(r.Commits) != 1 || !r.Commits[0].Partial {
		t.Fatal("incomplete CTAS lost evidence")
	}
	invoke(t, h, "check", 3, "0\n", mainPath, "SELECT * FROM missing")
	invoke(t, h, "status", 0, "partial\n", mainPath, "SELECT coverage FROM catalog.investigations WHERE object_name='missing'")
}
func TestPeerRetention(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "join", 0, "1\n", mainPath, "ATTACH '/db/peer.db' AS Peer; CREATE TABLE seen AS SELECT count(*) AS n FROM Peer.calls; DETACH Peer; SELECT n FROM seen;")
	h.blocked["rootB"] = true
	for i, q := range []string{"SELECT n FROM seen", "SELECT count(*) FROM seen", "SELECT EXISTS(SELECT 1 FROM seen)", "PRAGMA table_info(seen)", "DELETE FROM seen"} {
		invoke(t, h, fmt.Sprint(i), 1, "", mainPath, q)
	}
	invoke(t, h, "hidden", 0, "0\n", mainPath, "SELECT count(*) FROM catalog.investigations WHERE object_name='seen'")
}

type stopWriter struct {
	writes int
	action func()
}

func (w *stopWriter) Write(b []byte) (int, error) { w.writes++; w.action(); return len(b), nil }
func TestStreamBoundary(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		h := graphHost(t)
		ctx, cancel := context.WithCancel(t.Context())
		sink := &stopWriter{action: func() {
			if revoke {
				h.blocked["rootA"] = true
			} else {
				cancel()
			}
		}}
		r, err := Run(ctx, Invocation{Args: []string{mainPath, "WITH RECURSIVE counter(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM counter) SELECT n FROM counter"}, Broker: h, Budget: h, Stdout: sink})
		cancel()
		if r.Status != 1 || err == nil || sink.writes != 1 || !revoke && !errors.Is(err, context.Canceled) {
			t.Errorf("revoke %v writes %d err %v", revoke, sink.writes, err)
		}
	}
}
func TestBatchInput(t *testing.T) {
	h := graphHost(t)
	var out strings.Builder
	r, err := Run(t.Context(), Invocation{Args: []string{mainPath}, Broker: h, Budget: h, Stdout: &out, Stderr: io.Discard, Stdin: strings.NewReader(".headers on\nSELECT 'literal;''quote' AS s; -- comment\nSELECT 3 AS n;\n")})
	if err != nil || r.Status != 0 || out.String() != "s\nliteral;'quote\nn\n3\n" {
		t.Fatalf("result: %+v %q %v", r, out.String(), err)
	}
}

// Each text ends where the shell looks one byte ahead. The input reports an
// error there, once, and then its end. The error is passed on and nothing runs.
func TestBrokenInputRunsNothing(t *testing.T) {
	for _, text := range []string{"SELECT 'a'", "SELECT 1 /* note *", "SELECT 1 /", "SELECT 1 -"} {
		h := graphHost(t)
		var out strings.Builder
		in := iotest.TimeoutReader(strings.NewReader(text))
		_, err := Run(t.Context(), Invocation{Args: []string{mainPath}, Broker: h, Budget: h, Stdout: &out, Stderr: io.Discard, Stdin: in})
		if !errors.Is(err, iotest.ErrTimeout) || out.Len() != 0 {
			t.Errorf("%q: %q %v", text, out.String(), err)
		}
	}
}

func TestScriptBoundaries(t *testing.T) {
	h := graphHost(t)
	s, err := openWorkspace(t.Context(), Invocation{Broker: h, Budget: h, OperationID: "adversarial", Stdout: io.Discard, Stderr: io.Discard}, mainPath, false)
	if err != nil {
		t.Fatalf("workspace: %v", err)
	}
	defer s.close(t.Context())
	s.opts = Options{format: format{mode: "list", sep: "|"}}
	text := "/*\nCREATE TABLE danger(id);\n.quit\n*/\nSELECT '" + strings.Repeat(";", 40000) + "';\n"
	b := batch{src: bufio.NewReader(strings.NewReader(text)), bol: true}
	if err := b.run(t.Context(), s); err != nil {
		t.Fatalf("adversarial input: %v", err)
	}
	if s.statements != 1 || s.output != (outputUsage{delivered: outputSize{bytes: 40001, rows: 1}}) {
		t.Fatalf("statements=%d output=%+v", s.statements, s.output)
	}
	invoke(t, h, "comments", 0, "a\r\nb\n", mainPath, "SELECT 'a\r\nb';")
	invoke(t, h, "verify", 1, "", mainPath, "SELECT * FROM danger")
}
func TestRetryReceipt(t *testing.T) {
	for _, tail := range []string{"", "CREATE TABLE incomplete AS SELECT count(*) FROM calls; SELECT * FROM missing;"} {
		h := graphHost(t)
		h.facts["coverage"] = nil
		sql := "CREATE TABLE q(n); INSERT INTO q VALUES(1);" + tail
		status, n := 0, 2
		if tail != "" {
			status, n = 1, 3
		}
		want := invoke(t, h, "retry", status, "", mainPath, sql)
		if len(want.Commits) != n || (n == 3) != want.Partial() {
			t.Fatalf("receipt %+v", want)
		}
		for i, c := range want.Commits {
			if c.Ordinal != i+1 || c.Generation != int64(i+1) || c.Partial != (i == 2) {
				t.Fatalf("unexpected publication %+v", c)
			}
		}
		for _, text := range []string{sql, "INSERT INTO q VALUES(1);"} {
			got, err := Run(t.Context(), Invocation{Args: []string{mainPath, text}, OperationID: "retry", Broker: h, Budget: h, AdmitWrite: func(context.Context, Write) error { t.Fatal("retried admission"); return nil }})
			var replay *AlreadyCommittedError
			if !errors.As(err, &replay) || !slices.Equal(got.Commits, want.Commits) || got.Partial() != want.Partial() || got.Status != 1 {
				t.Errorf("retry %+v err=%v vs original %+v", got, err, want)
			}
		}
		invoke(t, h, "verify", 0, "1\n", mainPath, "SELECT count(*) FROM q")
	}
}

func TestTransitiveMetadata(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, `
 CREATE TABLE q(n); CREATE INDEX by_n ON q(n);
 CREATE VIEW a AS SELECT * FROM q;
 CREATE VIEW b AS SELECT * FROM a;
 ATTACH '/db/peer.db' AS p;
 INSERT INTO q SELECT COUNT(*) FROM p.calls;
 DETACH p;`)
	invoke(t, h, "positive", 0, "1\n4\n", mainPath, "SELECT n FROM b; SELECT count(*) FROM catalog.investigations")
	h.blocked["rootB"] = true
	for i, q := range []string{"SELECT COUNT(*) FROM b", "PrAgMa main.table_info(a)", "PRAGMA index_info(by_n)", "CREATE VIEW linked AS SELECT * FROM q", "CREATE TEMP VIEW linked AS SELECT * FROM b"} {
		invoke(t, h, fmt.Sprint(i), 1, "", mainPath, q)
	}
	invoke(t, h, "catalog", 0, "0\n", mainPath, "SELECT count(*) FROM catalog.investigations")
	invoke(t, h, "hidden", 0, "", mainPath, ".schema b")
	h.blocked["rootB"] = false
	invoke(t, h, "visible", 0, "1\n", mainPath, "SELECT * FROM b")
	invoke(t, h, "retired", 1, "", mainPath, "ATTACH '/db/peer.db' AS p; CREATE TEMP VIEW v AS SELECT caller FROM p.calls; DETACH p; ATTACH '/db/peer.db' AS P")
}

func TestFailureDisposition(t *testing.T) {
	h := graphHost(t)
	rejected := errors.New("rejected by owner")
	for _, tc := range []struct {
		sql      string
		kind     ErrorKind
		readonly bool
	}{
		{"SELECT * FROM absent", UnknownObject, false},
		{"SELECT (", Syntax, false},
		{"DELETE FROM calls", Admission, false},
		{"CREATE TABLE blocked(n)", ReadOnly, true},
		{"CREATE TABLE q(n)", ReviewDenied, false},
		{".shell command", Unsupported, false},
	} {
		args := []string{mainPath, "SELECT 1;\n" + tc.sql}
		if tc.readonly {
			args = append([]string{"-readonly"}, args...)
		}
		r, err := Run(t.Context(), Invocation{Args: args, Broker: h, Budget: h, OperationID: "failure", AdmitWrite: func(context.Context, Write) error { return rejected }})
		var stmt *StatementError
		if Kind(err) != tc.kind || !errors.As(err, &stmt) || stmt.Index != 2 || len(r.Commits) != 0 || tc.kind == ReviewDenied && !errors.Is(err, rejected) {
			t.Errorf("failure %q kind=%v err=%v statement=%+v result=%+v", tc.sql, Kind(err), err, stmt, r)
		}
	}
}

func TestNeutralFailure(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "seed", 0, "", mainPath, "ATTACH '/db/peer.db' AS p; CREATE TABLE hidden AS SELECT caller FROM p.calls")
	h.blocked["rootB"] = true
	var control string
	for i, q := range []string{"SELECT * FROM missing", "SELECT * FROM hidden", "WITH names(n) AS (SELECT 1) SELECT nope FROM names", "WITH hidden(n) AS (SELECT 1) SELECT nope FROM hidden"} {
		var stderr strings.Builder
		r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath, q}, Stderr: &stderr})
		if r.Status != 1 || Kind(err) != UnknownObject || stderr.Len() == 0 {
			t.Fatalf("disposition %q %+v %v", q, r, err)
		}
		if relation, ok := Discovery(err); relation != "" || ok != (i < 2) {
			t.Fatalf("hidden or guessed target %q exposed by %q: %v", relation, q, ok)
		}
		if control == "" {
			control = stderr.String()
		} else if stderr.String() != control {
			t.Fatalf("error reveals query scope %q", stderr.String())
		}
	}
	invoke(t, h, "shadow", 0, "1\n", mainPath, "WITH hidden(n) AS (SELECT 1) SELECT n FROM hidden")
}

func TestStatementCountersExcludeHostWrites(t *testing.T) {
	h := graphHost(t)
	invoke(t, h, "counters", 0, "0|0\n2|99\n0|99\n1|99\n1|99\n", mainPath, `
 SELECT changes(),last_insert_rowid();
 CREATE TABLE review(id INTEGER PRIMARY KEY, owner TEXT);
 INSERT INTO review VALUES(77,NULL),(99,NULL);
 SELECT changes(),last_insert_rowid();
 UPDATE review SET owner='nobody' WHERE id=88;
 SELECT changes(),last_insert_rowid();
 BEGIN; UPDATE review SET owner='first' WHERE id=99 AND owner IS NULL;
 SELECT changes(),last_insert_rowid();
 COMMIT;
 SELECT changes(),last_insert_rowid();`)
	invoke(t, h, "second", 0, "0|0\n0|0\nfirst\n", mainPath, `
 SELECT changes(),last_insert_rowid();
 UPDATE review SET owner='second' WHERE id=99 AND owner IS NULL;
 SELECT changes(),last_insert_rowid();
 SELECT owner FROM review WHERE id=99;`)
}

func TestDiscoveryRequiresIsolatedNameLookup(t *testing.T) {
	h := graphHost(t)
	for _, tc := range []struct {
		q, table string
		lookup   bool
	}{
		{"SELECT unlisted FROM Calls;", "calls", true},
		{"select unlisted from definitions", "definitions", true},
		{"select * from absent", "", true},
		{"select missing from absent", "", true},
		{"select (", "", false},
		{"select unlisted from 'calls'", "", false},
		{"select unlisted from main.calls", "", false},
		{"select unlisted from calls;select 1", "", false},
		{"select 1;select unlisted from calls", "", false},
		{"create temp table invisible(n); select unknown from invisible", "", false},
		{"create table bad as select unlisted from calls", "", false},
		{"update absent set key=0", "", false},
		{".shell echo", "", false},
		{".tables\nselect unknown from calls", "", false},
	} {
		for _, stdin := range []bool{false, true} {
			in := Invocation{Args: []string{"-readonly", mainPath}, Broker: h, Budget: h}
			if stdin {
				in.Stdin = strings.NewReader(tc.q)
			} else {
				in.Args = append(in.Args, tc.q)
			}
			r, err := Run(t.Context(), in)
			table, ok := Discovery(err)
			if err == nil || r.Status != 1 || len(r.Commits) != 0 || ok != (tc.lookup && !stdin) || ok && table != tc.table {
				t.Fatalf("stdin=%v q=%q outcome=%+v err=%v discovery=%q,%v", stdin, tc.q, r, err, table, ok)
			}
			for _, additional := range []error{errors.Join(err, errors.New("close")), fmt.Errorf("other source: %w", err), &diagnostic{errors.Join(errors.Unwrap(err), errors.New("cleanup"))}} {
				if _, ok := Discovery(additional); ok {
					t.Fatal("non-isolated error authorized a next step")
				}
			}
		}
	}
}

func TestOutputAndSourceCompletenessAreIndependent(t *testing.T) {
	for _, source := range []string{"complete", "ambiguous_target"} {
		for _, n := range []int{maxRows - 1, maxRows, maxRows + 1} {
			h := callLedger(t, source)
			q := fmt.Sprintf("WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM c WHERE i<%d) SELECT (SELECT count(*) FROM calls) FROM c", n)
			var out bytes.Buffer
			r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{"-readonly", mainPath, q}, Stdout: &out})
			partial := n > maxRows || source != "complete"
			if err != nil || r.Partial() != partial || r.IncompleteEvidence != (source != "complete") || (r.Status == 3) != partial || r.OutputTruncated != (n > maxRows) || strings.Count(out.String(), "\n") != min(n, maxRows) {
				t.Fatalf("%s rows=%d got %+v err=%v", source, n, r, err)
			}
			reason := ""
			if source != "complete" {
				reason = source
			}
			verifyCallProof(t, r, reason)
		}
	}
}

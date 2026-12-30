package portablepython

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The guest request grammar accepts each action's exact fields once, typed
// cells, and execute parameters only; every other frame is refused whole.
func TestWorkspaceFrameGrammar(t *testing.T) {
	accepted := map[string]workspaceRequestFrame{
		`{"action":"connect","root":"@db/src.db"}`:                                                                 {Action: "connect", Root: "@db/src.db"},
		`{"action":"begin","connection":"c"}`:                                                                      {Action: "begin", Connection: "c"},
		`{"action":"begin","connection":"c","isolation":"IMMEDIATE"}`:                                              {Action: "begin", Connection: "c", Isolation: "IMMEDIATE"},
		`{"action":"rollback","connection":"c"}`:                                                                   {Action: "rollback", Connection: "c"},
		`{"action":"commit","connection":"c"}`:                                                                     {Action: "commit", Connection: "c"},
		`{"action":"execute","connection":"c","sql":"q","begin":true}`:                                             {Action: "execute", Connection: "c", SQL: "q", Begin: true},
		`{"action":"execute","connection":"c","sql":"q","begin":true,"isolation":"DEFERRED"}`:                      {Action: "execute", Connection: "c", SQL: "q", Begin: true, Isolation: "DEFERRED"},
		`{"action":"execute","connection":"c","begin":false,"sql":"q","values":[]}`:                                {Action: "execute", Connection: "c", SQL: "q"},
		`{"action":"executemany","connection":"c","sql":"q","rows":[]}`:                                            {Action: "executemany", Connection: "c", SQL: "q", Rows: []workspaceRowParams{}},
		`{"action":"executemany","connection":"c","sql":"q","begin":true,"rows":[{"values":[{"t":"i","v":"1"}]}]}`: {Action: "executemany", Connection: "c", SQL: "q", Begin: true, Rows: []workspaceRowParams{{Values: []wireValue{{"i", "1"}}}}},
		`{"action":"executemany","connection":"c","sql":"q","rows":[{"named":{"k":{"t":"s","v":"a"}}}]}`:           {Action: "executemany", Connection: "c", SQL: "q", Rows: []workspaceRowParams{{Named: map[string]wireValue{"k": {"s", "a"}}}}},
		`{"action":"many_open","connection":"c","sql":"q","begin":true,"isolation":"IMMEDIATE"}`:                   {Action: "many_open", Connection: "c", SQL: "q", Begin: true, Isolation: "IMMEDIATE"},
		`{"action":"many_step","connection":"c","values":[{"t":"i","v":"1"}]}`:                                     {Action: "many_step", Connection: "c", Values: []wireValue{{"i", "1"}}},
		`{"action":"many_step","connection":"c","named":{"k":{"t":"s","v":"a"}}}`:                                  {Action: "many_step", Connection: "c", Named: map[string]wireValue{"k": {"s", "a"}}},
		`{"action":"many_close","connection":"c"}`:                                                                 {Action: "many_close", Connection: "c"},
		`{"action":"close","connection":"c"}`:                                                                      {Action: "close", Connection: "c"},
		`{"action":"execute","connection":"c","sql":"q"}`:                                                          {Action: "execute", Connection: "c", SQL: "q"},
		`{"action":"fetch","connection":"c","cursor":"k","count":32}`:                                              {Action: "fetch", Connection: "c", Cursor: "k", Count: 32},
		`{"action":"close_cursor","connection":"c","cursor":"k"}`:                                                  {Action: "close_cursor", Connection: "c", Cursor: "k"},
		`{"action":"execute","connection":"c","sql":"q","values":[]}`:                                              {Action: "execute", Connection: "c", SQL: "q"},
		`{"action":"execute","connection":"c","sql":"q","named":{}}`:                                               {Action: "execute", Connection: "c", SQL: "q", Named: map[string]wireValue{}},
		`{"action":"execute","connection":"c","sql":"q","values":[{"t":"i","v":"1"},{"v":"x","t":"s"}]}`:           {Action: "execute", Connection: "c", SQL: "q", Values: []wireValue{{"i", "1"}, {"s", "x"}}},
	}
	for payload, want := range accepted {
		got, err := parseWorkspaceFrame([]byte(payload))
		if err != nil || got.Action != want.Action || got.Connection != want.Connection || got.Root != want.Root || got.SQL != want.SQL || got.Cursor != want.Cursor || got.Count != want.Count || got.Begin != want.Begin || !slices.Equal(got.Values, want.Values) || len(got.Named) != len(want.Named) {
			t.Errorf("%s = %+v, %v; want %+v", payload, got, err, want)
		}
	}
	refused := []string{
		``, `[]`, `"connect"`, "{\"action\":\"connect\",\"root\":\"\xff\"}", `{"action":"connect","root":"r"} {}`,
		`{"action":"connect","root":"r"`, `{"action":"connect"}`, `{"action":"open","root":"r"}`, `{"Action":"connect","root":"r"}`,
		`{"action":"connect","root":"r","connection":"c"}`, `{"action":"connect","root":1}`, `{"action":"connect","root":"r","extra":"x"}`,
		`{"action":"fetch","connection":"c","cursor":"k","count":0}`, `{"action":"fetch","connection":"c","cursor":"k","count":33}`,
		`{"action":"fetch","connection":"c","cursor":"k","count":"1"}`, `{"action":"fetch","connection":"c","cursor":"k"}`,
		`{"action":"close","connection":"c","sql":"q"}`, `{"action":"execute","connection":"c","sql":"q","values":{}}`,
		`{"action":"execute","connection":"c","sql":"q","values":[{"t":"i"}]}`, `{"action":"execute","connection":"c","sql":"q","values":[{"t":"i","x":"1"}]}`,
		`{"action":"execute","connection":"c","sql":"q","values":[1]}`, `{"action":"execute","connection":"c","sql":"q","values":[{"t":"i","v":"1"}}`,
		`{"action":"execute","connection":"c","sql":"q","named":{"x":{"t":"s"}}}`, `{"action":"rollback","connection":"c","values":[]}`,
		`{"action":"commit"}`, `{"action":"commit","connection":"c","begin":true}`, `{"action":"execute","connection":"c","sql":"q","begin":1}`,
		`{"action":"execute","connection":"c","sql":"q","begin":true,"begin":true}`, `{"action":"fetch","connection":"c","cursor":"k","count":1,"begin":true}`,
		`{"action":"execute","connection":"c","sql":"q","values":[` + strings.Repeat(`{"t":"n","v":""},`, 999) + `{"t":"n","v":""}]}`,
		`{"action":"executemany","connection":"c","sql":"q"}`,
		`{"action":"executemany","connection":"c","sql":"q","rows":{}}`,
		`{"action":"executemany","connection":"c","sql":"q","rows":[{}]}`,
		`{"action":"executemany","connection":"c","sql":"q","rows":[{"values":[],"named":{}}]}`,
		`{"action":"executemany","connection":"c","sql":"q","rows":[` + strings.Repeat(`{"values":[]},`, 256) + `{"values":[]}]}`,
		`{"action":"many_open","connection":"c"}`,
		`{"action":"many_step","connection":"c","values":[],"named":{}}`,
		`{"action":"many_close","connection":"c","sql":"q"}`,
		`{"action":"begin"}`,
		`{"action":"begin","connection":"c","sql":"q"}`,
		`{"action":"commit","connection":"c","isolation":"DEFERRED"}`,
		`{"action":"connect","root":"` + strings.Repeat("r", workspaceRequest) + `"}`,
	}
	for _, payload := range refused {
		if got, err := parseWorkspaceFrame([]byte(payload)); err == nil {
			t.Errorf("accepted %.80q as %+v", payload, got)
		}
	}
}

// Every value SQLite can return survives the wire with its type, and every
// cell the guest may bind decodes to exactly one admissible value.
func TestWorkspaceValuesRoundTrip(t *testing.T) {
	for _, value := range []any{nil, int64(-7), 1.5, "text é", []byte{0, 1, 2}} {
		cell, err := workspaceValue(value)
		testutil.FailErr(t, "encode", err)
		got, err := cell.decode()
		testutil.FailErr(t, "decode "+cell.Type, err)
		if b, ok := value.([]byte); ok {
			if g, ok := got.([]byte); !ok || !slices.Equal(g, b) {
				t.Errorf("blob %v = %v", b, got)
			}
		} else if got != value {
			t.Errorf("%T %v = %T %v", value, value, got, got)
		}
	}
	for _, value := range []any{math.NaN(), math.Inf(1), "\xff", strings.Repeat("x", shell.ReaderRowLimit+1), make([]byte, shell.ReaderRowLimit+1), int32(1), true} {
		if cell, err := workspaceValue(value); err == nil {
			t.Errorf("encoded %T as %+v", value, cell)
		}
	}
	for _, cell := range []wireValue{{"n", "x"}, {"i", "1.5"}, {"f", "NaN"}, {"f", "Inf"}, {"b", "%%"}, {"x", ""}} {
		if v, err := cell.decode(); err == nil {
			t.Errorf("decoded %+v as %v", cell, v)
		}
	}
	q := workspaceRequestFrame{Values: []wireValue{{"i", "3"}}, Named: map[string]wireValue{"x": {"s", "a"}}}
	p, err := q.parameters()
	if err != nil || !slices.Equal(p.Positional, []any{int64(3)}) || p.Named["x"] != "a" {
		t.Fatalf("parameters = %+v, %v", p, err)
	}
	for _, q := range []workspaceRequestFrame{{Values: []wireValue{{"f", "NaN"}}}, {Named: map[string]wireValue{"x": {"b", "!"}}}} {
		if _, err := q.parameters(); err == nil {
			t.Errorf("bound %+v", q)
		}
	}
}

// A session serves only a valid frozen view of uniquely named databases, and
// refuses every request on another one.
func TestWorkspaceSessionAcceptsOnlyAFrozenView(t *testing.T) {
	_, p := newDeviceProbe(t)
	valid := func(context.Context, ...string) error { return nil }
	view := func(edit func(*Databases)) Databases {
		d := Databases{Namespace: "db", Order: []string{"src.db"}, Roots: map[string]string{"src.db": "private"}, Broker: p, Budget: p, Validate: valid, Refusal: testRefusal}
		edit(&d)
		return d
	}
	for name, d := range map[string]Databases{
		"namespace": view(func(d *Databases) { d.Namespace = "a/b" }),
		"validator": view(func(d *Databases) { d.Validate = nil }),
		"empty":     view(func(d *Databases) { d.Order = nil }),
		"unmapped":  view(func(d *Databases) { d.Order = []string{"src.db", "other.db"} }),
		"suffix":    view(func(d *Databases) { d.Order, d.Roots = []string{"src.txt"}, map[string]string{"src.txt": "private"} }),
		"separator": view(func(d *Databases) { d.Order, d.Roots = []string{"a/src.db"}, map[string]string{"a/src.db": "private"} }),
		"duplicate": view(func(d *Databases) {
			d.Order, d.Roots = []string{"src.db", "src.db"}, map[string]string{"src.db": "private", "x.db": "x"}
		}),
		"folded duplicate": view(func(d *Databases) {
			d.Order, d.Roots = []string{"src.db", "SRC.db"}, map[string]string{"src.db": "private", "SRC.db": "x"}
		}),
		"invalid": view(func(d *Databases) {
			d.Validate = func(_ context.Context, _ ...string) error { return errors.New("revoked") }
		}),
	} {
		s := newWorkspaceSession(t.Context(), d, pythonruntime.NewStopLatch(nil), p)
		for _, request := range []string{`{"action":"list","root":"@db"}`, `{"action":"stat","root":"@db/src.db"}`, `{"action":"connect","root":"@db/src.db"}`} {
			data, _, refused := s.exchange([]byte(request))
			var reply workspaceReply
			testutil.FailErr(t, "decode", json.Unmarshal(data, &reply))
			if !refused || reply.Error == "" || p.leases.Load() != 0 {
				t.Errorf("%s view answered %s: %s", name, request, data)
			}
		}
		s.cancel()
	}
	d := view(func(*Databases) {})
	s := newWorkspaceSession(t.Context(), d, pythonruntime.NewStopLatch(nil), p)
	defer s.cancel()
	d.Roots["src.db"] = "replaced"
	resolves := func(public string) bool {
		private, err := s.access.operand(public)
		return err == nil && private == "private"
	}
	if s.access.Roots["src.db"] != "private" || !resolves("@db/src.db") || !resolves("$db/SRC.db") {
		t.Fatal("caller retained a handle on the frozen view")
	}
	for public, managed := range map[string]bool{"": false, "@": false, "@db": false, "@db/": false, "db/src.db": false, "@other/src.db": false, "@db/../src.db": false, "@db/src.db/": false, "@db/missing.db": true} {
		private, err := s.access.operand(public)
		if private != "" || !errors.Is(err, shell.ErrUnknownName) || errors.Is(err, shell.ErrUnmanagedOperand) == managed {
			t.Errorf("operand %q = %q, %v", public, private, err)
		}
	}
}

// Independent connections each hold at most one active cursor, addressed by
// their own handles; statements and fetches are counted and rows return typed.
func TestWorkspaceSessionProtocol(t *testing.T) {
	d, _ := newDeviceProbe(t)
	s := d.session
	call := func(q workspaceRequestFrame) (workspaceReply, error) {
		t.Helper()
		reply, _, err := s.handle(q)
		return reply, err
	}
	if _, err := call(workspaceRequestFrame{Action: "execute", Connection: "", SQL: "VALUES(1)"}); err == nil {
		t.Fatal("executed without a connection")
	}
	if _, err := call(workspaceRequestFrame{Action: "connect", Root: "@db/missing.db"}); err == nil {
		t.Fatal("connected to an unmapped database")
	}
	connected, err := call(workspaceRequestFrame{Action: "connect", Root: "@db/src.db"})
	testutil.FailErr(t, "connect", err)
	conn := connected.Connection
	secondConnReply, err := call(workspaceRequestFrame{Action: "connect", Root: "@db/src.db"})
	testutil.FailErr(t, "connect second", err)
	if secondConnReply.Connection == "" || secondConnReply.Connection == conn {
		t.Fatalf("second connection handle = %q, first = %q", secondConnReply.Connection, conn)
	}
	if _, err := call(workspaceRequestFrame{Action: "close", Connection: secondConnReply.Connection}); err != nil {
		t.Fatalf("close second connection: %v", err)
	}
	if _, err := call(workspaceRequestFrame{Action: "execute", Connection: "forged", SQL: "VALUES(1)"}); err == nil {
		t.Fatal("accepted a forged connection")
	}
	if _, err := call(workspaceRequestFrame{Action: "execute", Connection: conn, SQL: "SELECT ?", Values: []wireValue{{"f", "NaN"}}}); err == nil {
		t.Fatal("bound a nonfinite float")
	}
	if _, err := call(workspaceRequestFrame{Action: "execute", Connection: conn, SQL: "SELECT nonsense FROM"}); err == nil {
		t.Fatal("executed invalid SQL")
	}
	if _, err := call(workspaceRequestFrame{Action: "execute", Connection: conn, SQL: "SELECT ?, :x", Named: map[string]wireValue{"x": {"s", "a"}}}); err == nil {
		t.Fatal("bound fewer parameters than the statement names")
	}
	opened, err := call(workspaceRequestFrame{Action: "execute", Connection: conn, SQL: "SELECT ?, ?, NULL, 2.5, x'00ff'", Values: []wireValue{{"i", "7"}, {"s", "a"}}})
	testutil.FailErr(t, "execute", err)
	if len(opened.Columns) != 5 || opened.Cursor == "" {
		t.Fatalf("cursor = %+v", opened)
	}
	if _, err := call(workspaceRequestFrame{Action: "execute", Connection: conn, SQL: "VALUES(1)"}); err == nil {
		t.Fatal("executed while a cursor was open")
	}
	if _, err := call(workspaceRequestFrame{Action: "fetch", Connection: conn, Cursor: "forged", Count: 1}); err == nil {
		t.Fatal("fetched a forged cursor")
	}
	if refused := workspaceFetch(t, s, pythonruntime.WorkspaceFetchLimit+1); refused.Error == "" || len(refused.Rows) != 0 {
		t.Fatal("fetched past the page bound")
	}
	page := workspaceFetch(t, s, pythonruntime.WorkspaceFetchLimit)
	want := [][]wireValue{{{"i", "7"}, {"s", "a"}, {"n", ""}, {"f", "2.5"}, {"b", "AP8="}}}
	if !page.Done || len(page.Rows) != 1 || !slices.Equal(page.Rows[0], want[0]) || s.connections[conn].cursor != nil {
		t.Fatalf("page = %+v", page)
	}
	second, err := call(workspaceRequestFrame{Action: "execute", Connection: conn, SQL: "VALUES(1),(2)"})
	testutil.FailErr(t, "execute again", err)
	if _, err := call(workspaceRequestFrame{Action: "close_cursor", Connection: conn, Cursor: second.Cursor}); err != nil || s.connections[conn].cursor != nil {
		t.Fatalf("close cursor: %v", err)
	}
	if _, err := call(workspaceRequestFrame{Action: "close_cursor", Connection: conn, Cursor: second.Cursor}); err == nil {
		t.Fatal("closed a cursor twice")
	}
	if _, err := call(workspaceRequestFrame{Action: "rollback", Connection: conn}); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if s.usage.Statements != 7 || s.usage.Rows != 1 {
		t.Fatalf("usage = %+v, want 7 statements and 1 row", s.usage)
	}
	if _, err := call(workspaceRequestFrame{Action: "close", Connection: conn}); err != nil || len(s.connections) != 0 {
		t.Fatalf("close: %v", err)
	}
	if _, err := call(workspaceRequestFrame{Action: "rollback", Connection: conn}); err == nil {
		t.Fatal("used a closed connection")
	}
}

// Exchange refuses a malformed frame, the request after the session's count
// bound, and a reply beyond its byte account, each as a typed guest error.
func TestWorkspaceExchangeBounds(t *testing.T) {
	d, p := newDeviceProbe(t)
	s := d.session
	reply := func(b []byte) workspaceReply {
		t.Helper()
		data, _, _ := s.exchange(b)
		var out workspaceReply
		testutil.FailErr(t, "reply", json.Unmarshal(data, &out))
		return out
	}
	if got := reply([]byte(`{"action":"open"}`)); got.Error == "" || s.usage.Refused != 1 {
		t.Fatalf("malformed frame = %+v usage %+v", got, s.usage)
	}
	connect := []byte(`{"action":"connect","root":"@db/src.db"}`)
	s.usage.Bytes = workspaceTotal - 4
	if got := reply(connect); got.Error != "limit" || len(s.connections) != 0 {
		t.Fatalf("over byte account = %+v", got)
	}
	s.usage.Bytes, s.usage.Requests = 0, 32768
	if got := reply(connect); got.Error == "" || len(s.connections) != 0 {
		t.Fatalf("over request bound = %+v", got)
	}
	s.usage.Requests = 0
	if got := reply(connect); got.Error != "" || got.Connection == "" || s.usage.Bytes == 0 || p.responses == 0 {
		t.Fatalf("connect = %+v usage %+v", got, s.usage)
	}
}

// testRefusal stands in for the host's database stop.
func testRefusal(err error) (code, text string) {
	return "TEST_REFUSED", "TEST_REFUSED: " + string(shell.Kind(err))
}

// A guest whose statement reaches a limit of the host reads which one, with its
// value, wherever the limit is reached.
func TestWorkspaceNamesTheStatementLimit(t *testing.T) {
	const endless = "WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n) SELECT "
	work, elapsed := pythoncatalog.DatabaseLimit(0, 25_000_000), pythoncatalog.DatabaseLimit(15, 0)
	for name, c := range map[string]struct {
		sql, want string
		wait      time.Duration
	}{
		"work before the first row": {sql: endless + "count(*) FROM n", want: work},
		"work between rows":         {sql: endless + "x FROM n WHERE x%1000000=1", want: work},
		"time between rows":         {sql: endless + "x FROM n", want: elapsed, wait: time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d, _ := newDeviceProbe(t)
				call := func(q map[string]any) (out workspaceReply) {
					t.Helper()
					b, err := json.Marshal(q)
					testutil.FailErr(t, "request", err)
					data, _, _ := d.session.exchange(b)
					testutil.FailErr(t, "reply", json.Unmarshal(data, &out))
					return out
				}
				conn := call(map[string]any{"action": "connect", "root": "@db/src.db"}).Connection
				out := call(map[string]any{"action": "execute", "connection": conn, "sql": c.sql})
				time.Sleep(c.wait)
				for cursor := out.Cursor; out.Error == "" && !out.Done; {
					out = call(map[string]any{"action": "fetch", "connection": conn, "cursor": cursor, "count": 32})
				}
				if out.Error != c.want {
					t.Fatalf("guest reads %q, want %q", out.Error, c.want)
				}
				testutil.FailErr(t, "close", d.close())
			})
		})
	}
}

type fetchedRows struct {
	Rows       [][]wireValue
	Done       bool
	Incomplete bool
	Error      string
}

func workspaceFetch(t *testing.T, s *workspaceSession, count int) fetchedRows {
	t.Helper()
	request, err := json.Marshal(map[string]any{"action": "fetch", "connection": s.connectionID, "cursor": s.cursorID, "count": count})
	testutil.FailErr(t, "encode fetch", err)
	before := s.usage.Bytes
	data, guard, refused := s.exchange(request)
	var page fetchedRows
	testutil.FailErr(t, "decode page", json.Unmarshal(data, &page))
	if len(data) > workspaceResponse || !refused && (guard == nil || len(data) != s.usage.Bytes-before) {
		t.Fatalf("sent %d bytes, charged %d, guarded=%t", len(data), s.usage.Bytes-before, guard != nil)
	}
	return page
}

func TestWorkspaceFetchPages(t *testing.T) {
	open := func(t *testing.T, sql string) (*workspaceSession, *deviceProbe) {
		t.Helper()
		d, p := newDeviceProbe(t)
		s := d.session
		_, _, err := s.handle(workspaceRequestFrame{Action: "connect", Root: "@db/src.db"})
		testutil.FailErr(t, "connect", err)
		_, _, err = s.handle(workspaceRequestFrame{Action: "execute", Connection: s.connectionID, SQL: sql})
		testutil.FailErr(t, "execute", err)
		return s, p
	}
	t.Run("mixed blobs", func(t *testing.T) {
		s, _ := open(t, "VALUES (zeroblob(15000)), (zeroblob(120000))")
		page := workspaceFetch(t, s, pythonruntime.WorkspaceFetchLimit)
		if !page.Done || len(page.Rows) != 2 || s.usage.Rows != 2 {
			t.Fatalf("rows=%d error=%q usage=%+v", len(page.Rows), page.Error, s.usage)
		}
	})

	// Each row fits alone. Escaping the ampersands takes their combined
	// size over a page, so the second row must survive until the next fetch.
	const escaped = "SELECT 1, replace(hex(zeroblob(50000)), '0', '&') UNION ALL SELECT 2, replace(hex(zeroblob(50000)), '0', '&')"
	for _, finish := range []string{"fetch", "close", "revoke"} {
		t.Run(finish, func(t *testing.T) {
			s, p := open(t, escaped)
			first := workspaceFetch(t, s, 2)
			if first.Done || len(first.Rows) != 1 || first.Rows[0][0].Data != "1" || s.usage.Rows != 1 {
				t.Fatalf("first rows=%d error=%q usage=%+v", len(first.Rows), first.Error, s.usage)
			}
			switch finish {
			case "revoke":
				p.invalid.Store(true)
				if page := workspaceFetch(t, s, 1); page.Error == "" || len(page.Rows) != 0 || s.reader != nil {
					t.Fatalf("revoked rows=%d error=%q", len(page.Rows), page.Error)
				}
				return
			case "close":
				_, _, err := s.handle(workspaceRequestFrame{Action: "close_cursor", Connection: s.connectionID, Cursor: s.cursorID})
				testutil.FailErr(t, "close with pending row", err)
				_, _, err = s.handle(workspaceRequestFrame{Action: "execute", Connection: s.connectionID, SQL: "SELECT 3"})
				testutil.FailErr(t, "replace cursor", err)
			}
			last := workspaceFetch(t, s, 2)
			want := []wireValue{{"i", "2"}, {"s", strings.Repeat("&", 100000)}}
			if finish == "close" {
				want = []wireValue{{"i", "3"}}
			}
			if !last.Done || len(last.Rows) != 1 || !slices.Equal(last.Rows[0], want) || s.usage.Rows != 2 {
				t.Fatalf("last rows=%d error=%q usage=%+v", len(last.Rows), last.Error, s.usage)
			}
		})
	}
	t.Run("remaining allowance", func(t *testing.T) {
		s, _ := open(t, "VALUES(7),(8)")
		s.usage.Bytes = workspaceTotal - len(`{"rows":[[{"t":"i","v":"7"}]]}`)
		first := workspaceFetch(t, s, 2)
		if len(first.Rows) != 1 || first.Rows[0][0].Data != "7" || s.usage.Bytes != workspaceTotal {
			t.Fatalf("exact fit: %+v usage=%+v", first, s.usage)
		}
		if page := workspaceFetch(t, s, 1); page.Error != "limit" || s.reader != nil || s.usage.Rows != 1 {
			t.Fatalf("over limit: %+v usage=%+v", page, s.usage)
		}
	})
}

func TestWorkspacePageBoundary(t *testing.T) {
	row, err := encodeWorkspaceRow([]any{"&"})
	testutil.FailErr(t, "encode escaped row", err)
	const exact = `{"rows":[[{"t":"s","v":"\u0026"}]],"incomplete":true}`
	for _, limit := range []int{len(exact) - 1, len(exact)} {
		reply := workspaceReply{Incomplete: true}
		fits, err := reply.addRow(row, true, limit)
		testutil.FailErr(t, "add row", err)
		if fits != (limit == len(exact)) {
			t.Fatalf("row fits at %d bytes = %t", limit, fits)
		}
		if fits {
			done, err := reply.addRow(nil, true, limit)
			testutil.FailErr(t, "mark end", err)
			if done {
				t.Fatal("accepted end marker beyond the limit")
			}
		}
		data, ok := reply.encode(limit)
		if ok != fits || ok && string(data) != exact {
			t.Fatalf("page at %d bytes = %s, accepted=%t", limit, data, ok)
		}
	}
}

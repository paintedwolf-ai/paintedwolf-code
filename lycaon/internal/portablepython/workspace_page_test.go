package portablepython

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pythoncatalog"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

type fetchedRows struct {
	Rows       [][]wireValue
	Done       bool
	Incomplete bool
	Error      string
}

func workspaceFetch(t *testing.T, s *workspaceSession, id string, count int) fetchedRows {
	t.Helper()
	request, err := json.Marshal(map[string]any{"action": "fetch", "connection": id, "cursor": s.connections[id].cursorID, "count": count})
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
	query := func(t *testing.T, s *workspaceSession, sql string) string {
		t.Helper()
		connected, _, err := s.handle(workspaceRequestFrame{Action: "connect", Root: "@db/src.db"})
		testutil.FailErr(t, "connect", err)
		id := connected.Connection
		_, _, err = s.handle(workspaceRequestFrame{Action: "execute", Connection: id, SQL: sql})
		testutil.FailErr(t, "execute", err)
		return id
	}
	open := func(t *testing.T, sql string) (*workspaceSession, *deviceProbe, string) {
		t.Helper()
		d, p := newDeviceProbe(t)
		return d.session, p, query(t, d.session, sql)
	}
	t.Run("mixed blobs", func(t *testing.T) {
		s, _, id := open(t, "VALUES (zeroblob(15000)), (zeroblob(120000))")
		page := workspaceFetch(t, s, id, pythonruntime.WorkspaceFetchLimit)
		if !page.Done || len(page.Rows) != 2 || s.usage.Rows != 2 {
			t.Fatalf("rows=%d error=%q usage=%+v", len(page.Rows), page.Error, s.usage)
		}
	})

	// Each row fits alone. Escaping the ampersands takes their combined
	// size over a page, so the second row must survive until the next fetch.
	const escaped = "SELECT 1, replace(hex(zeroblob(50000)), '0', '&') UNION ALL SELECT 2, replace(hex(zeroblob(50000)), '0', '&')"
	t.Run("independent connections", func(t *testing.T) {
		s, _, first := open(t, escaped)
		second := query(t, s, strings.Replace(escaped, "SELECT 2", "SELECT 3", 1))
		for _, id := range []string{first, second} {
			page := workspaceFetch(t, s, id, 2)
			if page.Done || len(page.Rows) != 1 || page.Rows[0][0].Data != "1" {
				t.Fatalf("expected one row with another pending, got %d rows, done=%t", len(page.Rows), page.Done)
			}
		}
		for id, want := range map[string]string{first: "2", second: "3"} {
			page := workspaceFetch(t, s, id, 2)
			if !page.Done || len(page.Rows) != 1 || page.Rows[0][0].Data != want {
				t.Fatalf("expected final row %s, got %d rows, done=%t", want, len(page.Rows), page.Done)
			}
		}
	})
	for _, finish := range []string{"fetch", "close", "revoke"} {
		t.Run(finish, func(t *testing.T) {
			s, p, id := open(t, escaped)
			first := workspaceFetch(t, s, id, 2)
			if first.Done || len(first.Rows) != 1 || first.Rows[0][0].Data != "1" || s.usage.Rows != 1 {
				t.Fatalf("first rows=%d error=%q usage=%+v", len(first.Rows), first.Error, s.usage)
			}
			switch finish {
			case "revoke":
				p.invalid.Store(true)
				if page := workspaceFetch(t, s, id, 1); page.Error == "" || len(page.Rows) != 0 || len(s.connections) != 0 {
					t.Fatalf("revoked rows=%d error=%q", len(page.Rows), page.Error)
				}
				return
			case "close":
				_, _, err := s.handle(workspaceRequestFrame{Action: "close_cursor", Connection: id, Cursor: s.connections[id].cursorID})
				testutil.FailErr(t, "close with pending row", err)
				_, _, err = s.handle(workspaceRequestFrame{Action: "execute", Connection: id, SQL: "SELECT 3"})
				testutil.FailErr(t, "replace cursor", err)
			}
			last := workspaceFetch(t, s, id, 2)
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
		s, _, id := open(t, "VALUES(7),(8)")
		s.usage.Bytes = workspaceTotal - len(`{"rows":[[{"t":"i","v":"7"}]]}`)
		first := workspaceFetch(t, s, id, 2)
		if len(first.Rows) != 1 || first.Rows[0][0].Data != "7" || s.usage.Bytes != workspaceTotal {
			t.Fatalf("exact fit: %+v usage=%+v", first, s.usage)
		}
		if page := workspaceFetch(t, s, id, 1); page.Error != pythoncatalog.DatabaseReplyLimit(workspaceTotal, true) || len(s.connections) != 0 || s.usage.Rows != 1 {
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
		fits, err := reply.addRow(row, true, nil, limit)
		testutil.FailErr(t, "add row", err)
		if fits != (limit == len(exact)) {
			t.Fatalf("row fits at %d bytes = %t", limit, fits)
		}
		if fits {
			done, err := reply.addRow(nil, true, nil, limit)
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

package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// streamAudit observes both the broker boundary and the bytes the sink
// actually receives. A lease validation is not itself a publication.
type streamAudit struct {
	*testHost
	guards  int
	roots   []string
	writes  int
	checked int
	body    bytes.Buffer
	after   func([]byte)
}

func (a *streamAudit) Guard(ctx context.Context, ids []string, publish func() error) error {
	return a.testHost.Guard(ctx, ids, func() error {
		a.guards++
		a.roots = slices.Clone(ids)
		return publish()
	})
}

func (a *streamAudit) Write(b []byte) (int, error) {
	if a.checked == a.guards || len(b) > deliveryBytes || len(b) == 0 {
		return 0, errors.New("unverified or out-of-budget stream write")
	}
	a.checked = a.guards
	a.writes++
	if a.after != nil {
		a.after(b)
	}
	return a.body.Write(b)
}

func TestDeliveryWorkAndByteBoundaries(t *testing.T) {
	for _, mode := range []string{"-list", "-column"} {
		overhead := -1
		for _, n := range []int{1, 2, deliveryRows + 1, deliveryRows + 2, maxRows, maxRows + 1} {
			h := &streamAudit{testHost: graphHost(t)}
			h.after = func(b []byte) {
				rows := bytes.Count(b, []byte("\n"))
				if rows > deliveryRows || h.writes == 1 && rows != 1 {
					t.Fatalf("%s write %d contained %d rows", mode, h.writes, rows)
				}
			}
			q := fmt.Sprintf("WITH RECURSIVE t(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM t WHERE x<%d) SELECT 7 FROM t", n)
			r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mode, "-noheader", mainPath, q}, Stdout: h})
			rows := min(n, maxRows)
			writes := 1 + (rows-1+deliveryRows-1)/deliveryRows
			if overhead < 0 {
				overhead = h.guards - 1
			}
			if err != nil || h.writes != writes || h.guards != overhead+writes || h.body.String() != strings.Repeat("7\n", rows) || r.OutputTruncated != (n > maxRows) || (r.Status == 3) != (n > maxRows) {
				t.Fatalf("%s %d rows: writes=%d want=%d guards=%d overhead=%d status=%d bytes=%d err=%v", mode, n, h.writes, writes, h.guards, overhead, r.Status, h.body.Len(), err)
			}
		}
	}
}

func TestDeliveryChecksAllDependenciesAtEveryChunk(t *testing.T) {
	for _, wide := range []bool{false, true} {
		for _, revoke := range []int{0, 1, 2} {
			h := &streamAudit{testHost: graphHost(t)}
			width := 2
			if wide {
				width = deliveryBytes + 7
			}
			h.after = func(b []byte) {
				if !slices.Equal(h.roots, []string{"rootA", "rootB"}) {
					t.Fatalf("missing publication proof: %v", h.roots)
				}
				if h.writes == revoke {
					h.blocked["rootB"] = true
				}
			}
			n := 2*deliveryRows + 2
			if wide {
				n = 3
			}
			q := fmt.Sprintf("ATTACH '/db/peer.db' AS peer; WITH RECURSIVE t(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM t WHERE x<%d) SELECT printf('%%0*d',%d,(SELECT count(*) FROM peer.calls)) FROM t", n, width)
			r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath, q}, Stdout: h})
			want := strings.Repeat(strings.Repeat("0", width-1)+"1\n", n)
			if revoke == 0 {
				if err != nil || r.Status != 0 || h.body.String() != want {
					t.Fatalf("width=%d status=%d bytes=%d err=%v", width, r.Status, h.body.Len(), err)
				}
			} else if err == nil || r.Status != 1 || h.writes != revoke || h.body.Len() == 0 || h.body.Len() >= len(want) || !strings.HasPrefix(want, h.body.String()) {
				t.Fatalf("width=%d revoke=%d status=%d writes=%d bytes=%d err=%v", width, revoke, r.Status, h.writes, h.body.Len(), err)
			}
		}
	}
}

func TestDeliveryFormatBoundaries(t *testing.T) {
	for _, n := range []int{1, 2, deliveryRows + 1, deliveryRows + 2, maxRows + 1} {
		rows := min(n, maxRows)
		for _, tc := range []struct{ mode, want string }{
			{"list", strings.Repeat("7\n", rows)},
			{"column", strings.Repeat("7\n", rows)},
			{"csv", strings.Repeat("7\r\n", rows)},
			{"line", "n: 7\n" + strings.Repeat("\nn: 7\n", rows-1)},
			{"json", "[{\"n\":7}" + strings.Repeat(",\n{\"n\":7}", rows-1) + "]\n"},
		} {
			h := &streamAudit{testHost: fixtureHost(t)}
			q := fmt.Sprintf("WITH RECURSIVE t(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM t WHERE x<%d) SELECT 7 AS n FROM t", n)
			r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Stdout: h, Args: []string{"-" + tc.mode, "-noheader", mainPath, q}})
			if err != nil || (r.Status == 3) != (n > maxRows) || h.body.String() != tc.want {
				t.Fatalf("%s n=%d status=%d got %d bytes want %d err=%v", tc.mode, n, r.Status, h.body.Len(), len(tc.want), err)
			}
		}
	}
}

// Bytes, not rows, end this result. Each format stops on a complete row with
// its tail, reports truncation and keeps every write guarded and bounded.
// At width 4086 a JSON row plus separator is 4096 bytes, so the last row
// fits only if the tail is reserved.
func TestDeliveryByteCapEndsOnCompleteRows(t *testing.T) {
	for _, width := range []int{4096, 4086} {
		deliveryByteCap(t, strings.Repeat("0", width))
	}
}

func deliveryByteCap(t *testing.T, v string) {
	n := maxOutput/len(v) + 64
	if n >= maxRows {
		t.Fatal("fixture reaches the row cap first")
	}
	q := fmt.Sprintf("WITH RECURSIVE t(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM t WHERE x<%d) SELECT hex(zeroblob(%d)) AS n FROM t", n, len(v)/2)
	for _, tc := range []struct {
		mode, head, row, sep, tail string
		maximal                    bool
	}{
		{"list", "", v + "\n", "", "", true},
		{"csv", "", v + "\r\n", "", "", true},
		{"line", "", "n: " + v + "\n", "\n", "", true},
		{"json", "[", `{"n":"` + v + `"}`, ",\n", "]\n", true},
		// Column layout also charges per-cell overhead before it renders.
		{"column", "", v + "\n", "", "", false},
	} {
		render := func(k int) string {
			if k == 0 {
				return ""
			}
			return tc.head + strings.Repeat(tc.row+tc.sep, k-1) + tc.row + tc.tail
		}
		h := &streamAudit{testHost: fixtureHost(t)}
		r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Stdout: h, Args: []string{"-" + tc.mode, "-noheader", mainPath, q}})
		got := h.body.String()
		k := strings.Count(got, v)
		if err != nil || r.Status != 3 || !r.OutputTruncated || k == 0 || k >= n || got != render(k) || len(got) > maxOutput || tc.maximal && len(render(k+1)) <= maxOutput {
			t.Fatalf("%s width %d: status=%d truncated=%t rows=%d bytes=%d writes=%d err=%v", tc.mode, len(v), r.Status, r.OutputTruncated, k, len(got), h.writes, err)
		}
	}
}

func TestDeliveryStagesAllChunksUntilCommit(t *testing.T) {
	n := deliveryRows + 2
	for _, finish := range []string{"COMMIT", "ROLLBACK"} {
		h := fixtureHost(t)
		invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE log(n)")
		host := &publicationBarrier{testHost: h}
		out := &claimOutput{host: host}
		q := fmt.Sprintf("BEGIN; WITH RECURSIVE t(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM t WHERE x<%d) INSERT INTO log SELECT 7 FROM t RETURNING n; %s", n, finish)
		r, err := Run(t.Context(), Invocation{Broker: host, Budget: host, Stdout: out, Args: []string{"-json", mainPath, q}, OperationID: finish, AdmitWrite: func(context.Context, Write) error { return nil }})
		want := ""
		if finish == "COMMIT" {
			want = "[{\"n\":7}" + strings.Repeat(",\n{\"n\":7}", n-1) + "]\n"
		}
		count := "0\n"
		if finish == "COMMIT" {
			count = fmt.Sprintf("%d\n", n)
		}
		invoke(t, h, "persisted", 0, count, mainPath, "SELECT count(*) FROM log")
		if err != nil || r.Status != 0 || out.String() != want || host.committed != (finish == "COMMIT") || host.bytes != 0 {
			t.Fatalf("finish=%s status=%d bytes=%d want=%d committed=%t retained=%d err=%v", finish, r.Status, out.Len(), len(want), host.committed, host.bytes, err)
		}
	}
}

// filled lets the session open, then refuses every later reservation, as
// an account that analysis filled to its last byte would.
type filled struct {
	*testHost
	opened bool
}

func (h *filled) Reserve(ctx context.Context, root string, n int64) (func(), error) {
	if h.opened {
		return nil, ErrQuota
	}
	h.opened = true
	return h.testHost.Reserve(ctx, root, n)
}

// Rows reach the caller whatever room statements left in the account.
func TestDeliveryNeedsNoRoomAfterOpen(t *testing.T) {
	for _, n := range []int{1, 2, deliveryRows + 1} {
		h := &filled{testHost: fixtureHost(t)}
		var out bytes.Buffer
		q := fmt.Sprintf("WITH RECURSIVE t(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM t WHERE x<%d) SELECT 1 FROM t", n)
		r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Stdout: &out, Args: []string{mainPath, q}})
		if err != nil || r.Status != 0 || out.String() != strings.Repeat("1\n", n) || h.bytes != 0 {
			t.Fatalf("%d rows: status=%d bytes=%d retained=%d err=%v", n, r.Status, out.Len(), h.bytes, err)
		}
	}
}

func TestDeliveryRowLimitAcrossSavepoint(t *testing.T) {
	h := fixtureHost(t)
	sql := fmt.Sprintf(`CREATE TABLE work(id INTEGER);
SELECT 1;
BEGIN;
INSERT INTO work VALUES (2) RETURNING id;
SAVEPOINT s;
INSERT INTO work VALUES (3) RETURNING id;
ROLLBACK TO s;
INSERT INTO work VALUES (4) RETURNING id;
COMMIT;
WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x<%d) SELECT 5 FROM n;`, maxRows)
	want := "1\n2\n4\n" + strings.Repeat("5\n", maxRows-3)
	r := invoke(t, h, "limited", 3, want, mainPath, sql)
	if !r.OutputTruncated || len(r.Commits) != 2 || r.Commits[1].Affected != 2 {
		t.Fatalf("row limit after commit: %+v", r)
	}
}

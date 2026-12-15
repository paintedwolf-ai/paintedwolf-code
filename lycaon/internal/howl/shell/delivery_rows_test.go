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
			r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mode, mainPath, q}, Stdout: h})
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

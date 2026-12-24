package shell

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

// What an INSERT returns is what a query of the same list reads from the new
// rows, the numbers and defaults the host fills in among them. What the commit
// itself fills in comes later, so every column is compared inside a transaction.
func TestReturningReadsTheRowsTheInsertMade(t *testing.T) {
	const insert = "INSERT INTO shared_findings"
	for _, c := range []struct {
		name, insert, list string
		params             []any
		rows               int
	}{
		{name: "the host's number", insert: insert + "(summary, body) VALUES ('s', 'b')", list: "finding_id", rows: 1},
		{name: "every column", insert: insert + "(summary, body) VALUES ('s', 'b')", list: "*", rows: 1},
		{name: "several rows", insert: insert + "(summary, body) VALUES ('s', 'b'), ('RETURNING', 'c')", list: "finding_id, summary", rows: 2},
		{name: "a query's rows", insert: insert + "(summary, body) SELECT 's' || value, 'b' FROM (SELECT 1 AS value UNION ALL SELECT 2)", list: "finding_id || summary AS name", rows: 2},
		{name: "no rows", insert: insert + "(summary, body) SELECT 's', 'b' WHERE 0", list: "finding_id"},
		{name: "an alias", insert: insert + " AS f(summary, body) VALUES ('s', 'b')", list: "shared_findings.finding_id", rows: 1},
		{name: "values on both sides", insert: insert + "(summary, body) VALUES (?, ?)", list: "finding_id, ?", params: []any{"s", "b", "after"}, rows: 1},
	} {
		for _, transaction := range []bool{false, true} {
			if c.list == "*" && !transaction {
				continue
			}
			t.Run(fmt.Sprintf("%s/transaction=%t", c.name, transaction), func(t *testing.T) {
				h := newRecordsHost(t)
				conn := h.session(t, "op", h.requests(recordcommitstest.Relations()).Begin("call"))
				defer func() { testutil.FailErr(t, "close", conn.Close()) }()
				if transaction {
					_, err := executeAll(conn, "BEGIN")
					testutil.FailErr(t, "begin", err)
					_, err = executeAll(conn, insert+"(summary, body) VALUES ('earlier', 'b')")
					testutil.FailErr(t, "earlier row", err)
				}
				got, err := executeAll(conn, c.insert+" RETURNING "+c.list, c.params...)
				testutil.FailErr(t, c.insert, err)
				var after []any
				if len(c.params) > 2 {
					after = c.params[2:]
				}
				want, err := executeAll(conn, "SELECT "+c.list+" FROM shared_findings WHERE summary <> 'earlier' ORDER BY rowid", after...)
				testutil.FailErr(t, "read back", err)
				if len(got) != c.rows || fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("returned %v, want %v", got, want)
				}
			})
		}
	}
}

// Every insert the product declares returns the key that the host gives its row,
// or declares that the key is known only once the row has applied.
func TestEveryDeclaredInsertReturnsItsKeyOrSaysWhen(t *testing.T) {
	inserted := 0
	for _, rel := range recordrelations.All() {
		if rel.Write == nil {
			continue
		}
		for _, op := range rel.Write.Operations {
			inserts := slices.ContainsFunc(op.Forms, func(f recordrelations.WriteFormSpec) bool { return f.Kind == recordrelations.WriteFormInsert })
			key := slices.IndexFunc(op.StableKey, func(col string) bool {
				return rel.Write.Columns[col].Authority == recordrelations.ColumnHost
			})
			if !inserts || key < 0 {
				continue
			}
			inserted++
			t.Run(op.ID, func(t *testing.T) {
				owner := op.Owner[0]
				h := newRecordsHost(t)
				h.reach.WriteKinds = recordrelations.AllKinds()
				if owner.Role == recordrelations.OwnerWorkerLeg {
					h.reach.Topology = recordrelations.Topology{SessionID: "s", RootSessionID: "root", WorkerID: "w", LegID: "leg", IsWorker: true}
				}
				h.more = func(r *recordrelations.Readers) {
					r.Workers = recordrelations.CompleteReader(func(context.Context, recordrelations.Request) ([]recordrelations.WorkersRow, error) { return nil, nil })
					r.Plan = recordrelations.CompleteReader(func(context.Context, recordrelations.Request) ([]recordrelations.PlanRow, error) { return nil, nil })
					r.PlanChecks = recordrelations.CompleteReader(func(context.Context, recordrelations.Request) ([]recordrelations.PlanChecksRow, error) {
						return nil, nil
					})
				}
				var columns, values []string
				for _, col := range rel.Columns {
					spec := rel.Write.Columns[col]
					if spec.Authority != recordrelations.ColumnAgent || spec.References != nil || slices.Contains(owner.ForbiddenColumns, col) {
						continue
					}
					value := "'text'"
					switch {
					case len(spec.Values) > 0:
						value = "'" + spec.Values[0] + "'"
					case spec.Shape == recordrelations.ShapeInteger:
						value = "1"
					}
					columns, values = append(columns, col), append(values, value)
				}
				reqs := h.requests(nil)
				var minted any
				reqs.IDMinter = func(_ context.Context, relation, _ string) (any, error) {
					minted = "id-7"
					if relation == string(recordrelations.Plan) || relation == string(recordrelations.PlanChecks) {
						minted = int64(7)
					}
					return minted, nil
				}
				conn := h.session(t, "op", reqs.Begin("call"))
				defer func() { testutil.FailErr(t, "close", conn.Close()) }()
				_, err := executeAll(conn, "BEGIN")
				testutil.FailErr(t, "begin", err)
				got, err := executeAll(conn, fmt.Sprintf("INSERT INTO %s(%s) VALUES (%s) RETURNING %s", rel.Name, strings.Join(columns, ", "), strings.Join(values, ", "), op.StableKey[key]))
				testutil.FailErr(t, "insert", err)
				if len(got) != 1 || (got[0][0] == nil) != op.KeyAtCommit || got[0][0] != minted {
					t.Fatalf("returned %v for the number %v, key_at_commit %t", got, minted, op.KeyAtCommit)
				}
				_, err = executeAll(conn, "ROLLBACK")
				testutil.FailErr(t, "rollback", err)
			})
		}
	}
	if inserted == 0 {
		t.Fatal("the product declares no insert with a key of the host")
	}
}

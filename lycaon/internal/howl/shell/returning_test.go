package shell

import (
	"fmt"
	"testing"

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

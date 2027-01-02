package shell

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordcommits"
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
		{name: "only in the list", insert: insert + "(summary, body) VALUES ('s', 'b')", list: "finding_id, ?", params: []any{"after"}, rows: 1},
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
				if n := strings.Count(c.insert, "?"); len(c.params) > n {
					after = c.params[n:]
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

// A temporary table hides the relation whose name it has, and its inserts return
// its own rows.
func TestReturningReadsATemporaryTableOfTheSameName(t *testing.T) {
	h := newRecordsHost(t)
	conn := h.session(t, "op", h.requests(recordcommitstest.Relations()).Begin("call"))
	defer func() { testutil.FailErr(t, "close", conn.Close()) }()
	_, err := executeAll(conn, "CREATE TEMP TABLE shared_findings(summary TEXT)")
	testutil.FailErr(t, "create", err)
	for _, table := range []string{"shared_findings", "temp.shared_findings"} {
		got, err := executeAll(conn, "INSERT INTO "+table+" VALUES ('mine') RETURNING summary")
		testutil.FailErr(t, table, err)
		if fmt.Sprint(got) != "[[mine]]" {
			t.Errorf("%s returned %v", table, got)
		}
	}
}

// A row is found by its rowid whether it was saved before or is new in this
// transaction, also when the statement asks for one row.
func TestARowIsFoundByItsRowid(t *testing.T) {
	h := newRecordsHost(t)
	const insert = "INSERT INTO shared_findings(summary, body) VALUES "
	_, _, err := h.run("seed", recordcommitstest.Relations(), recordsPath, insert+"('one', 'b'), ('two', 'b')")
	testutil.FailErr(t, "seed", err)
	conn := h.session(t, "op", h.requests(recordcommitstest.Relations()).Begin("call"))
	defer func() { testutil.FailErr(t, "close", conn.Close()) }()
	for _, sql := range []string{"BEGIN", insert + "('three', 'b'), ('four', 'b')"} {
		_, err := executeAll(conn, sql)
		testutil.FailErr(t, sql, err)
	}
	rows, err := executeAll(conn, "SELECT rowid, summary, body FROM shared_findings")
	testutil.FailErr(t, "read all", err)
	if len(rows) != 4 {
		t.Fatalf("rows = %v, want four", rows)
	}
	for _, row := range rows {
		got, err := executeAll(conn, "SELECT rowid, summary, body FROM shared_findings WHERE rowid = ? LIMIT 1", row[0])
		testutil.FailErr(t, "read one", err)
		if fmt.Sprint(got) != fmt.Sprint([][]any{row}) {
			t.Errorf("rowid %v found %v, want %v", row[0], got, row)
		}
	}
}

// productInsert is one insert that the product's catalog declares.
type productInsert struct {
	relation recordrelations.Relation
	op       recordrelations.WriteOperation
}

func productInserts(t *testing.T) []productInsert {
	t.Helper()
	var out []productInsert
	for _, rel := range recordrelations.All() {
		if rel.Write == nil {
			continue
		}
		for _, op := range rel.Write.Operations {
			if slices.ContainsFunc(op.Forms, func(f recordrelations.WriteFormSpec) bool { return f.Kind == recordrelations.WriteFormInsert }) {
				out = append(out, productInsert{rel, op})
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("the product declares no insert")
	}
	return out
}

// hostKey is the column of the row's key that the host gives, if there is one.
func (p productInsert) hostKey() (string, bool) {
	at := slices.IndexFunc(p.op.StableKey, func(col string) bool {
		return p.relation.Write.Columns[col].Authority == recordrelations.ColumnHost
	})
	if at < 0 {
		return "", false
	}
	return p.op.StableKey[at], true
}

const (
	readableTask = "task-1"
	ownWorker    = "w"
)

// statement inserts one row, with a value in every column its author may write.
func (p productInsert) statement() string {
	var columns, values []string
	for _, col := range p.relation.Columns {
		spec := p.relation.Write.Columns[col]
		owner := p.op.Owner[0]
		if spec.Authority != recordrelations.ColumnAgent || slices.Contains(owner.ForbiddenColumns, col) || slices.Contains(owner.HostColumns, col) {
			continue
		}
		value := "'text'"
		switch d := p.op.Discriminator; {
		case d != nil && d.Column == col:
			value = "'" + d.Values[0] + "'"
		case col == "worker_id":
			value = "'" + ownWorker + "'"
		case spec.References != nil && spec.References.Relation == recordrelations.Tasks:
			value = "'" + readableTask + "'"
		case len(spec.Values) > 0:
			value = "'" + spec.Values[0] + "'"
		case spec.Shape == recordrelations.ShapeInteger:
			value = "1"
		case spec.Shape == recordrelations.ShapeJSON:
			value = "'{}'"
		}
		columns, values = append(columns, col), append(values, value)
	}
	return fmt.Sprintf("INSERT INTO records.%s(%s) VALUES (%s)", p.relation.Name, strings.Join(columns, ", "), strings.Join(values, ", "))
}

// host lets the session that the operation belongs to write the row.
func (p productInsert) host(t *testing.T) *writableRecordsHost {
	t.Helper()
	h := newRecordsHost(t)
	h.bench.Services = map[string]recordcommits.Service{p.op.Service: h.bench.Service(recordcommitstest.Findings)}
	h.bench.Open()
	h.more = func(r *recordrelations.Readers) {
		r.Workers = func(context.Context, recordrelations.Request) ([]recordrelations.WorkersRow, []recordrelations.Incomplete, error) {
			return nil, nil, nil
		}
		r.Plan = func(context.Context, recordrelations.Request) ([]recordrelations.PlanRow, []recordrelations.Incomplete, error) {
			return nil, nil, nil
		}
		r.PlanChecks = func(context.Context, recordrelations.Request) ([]recordrelations.PlanChecksRow, []recordrelations.Incomplete, error) {
			return nil, nil, nil
		}
		r.ResultAcknowledgements = func(context.Context, recordrelations.Request) ([]recordrelations.ResultAcknowledgementsRow, []recordrelations.Incomplete, error) {
			return nil, nil, nil
		}
		r.Landings = func(context.Context, recordrelations.Request) ([]recordrelations.LandingsRow, []recordrelations.Incomplete, error) {
			return nil, nil, nil
		}
		r.Rejections = func(context.Context, recordrelations.Request) ([]recordrelations.RejectionsRow, []recordrelations.Incomplete, error) {
			return nil, nil, nil
		}
		r.Shelvings = func(context.Context, recordrelations.Request) ([]recordrelations.ShelvingsRow, []recordrelations.Incomplete, error) {
			return nil, nil, nil
		}
		r.StandingWatches = func(context.Context, recordrelations.Request) ([]recordrelations.StandingWatchesRow, []recordrelations.Incomplete, error) {
			return nil, nil, nil
		}
		r.WorkerRounds = func(context.Context, recordrelations.Request) ([]recordrelations.WorkerRoundsRow, []recordrelations.Incomplete, error) {
			overlay := "text"
			return []recordrelations.WorkerRoundsRow{{WorkerId: ownWorker, OverlayId: &overlay}}, nil, nil
		}
		r.DecisionRequests = func(context.Context, recordrelations.Request) ([]recordrelations.DecisionRequestsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.DecisionRequestsRow{{RequestId: "text"}}, nil, nil
		}
		r.UserQuestions = func(context.Context, recordrelations.Request) ([]recordrelations.UserQuestionsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.UserQuestionsRow{{QuestionId: "text"}}, nil, nil
		}
		r.Tasks = func(context.Context, recordrelations.Request) ([]recordrelations.TasksRow, []recordrelations.Incomplete, error) {
			ref := readableTask
			return []recordrelations.TasksRow{{Id: readableTask, ResultRef: &ref}}, nil, nil
		}
	}
	return h
}

func (p productInsert) authorize(h *writableRecordsHost) {
	h.reach.WriteOperations = map[string]bool{p.op.ID: true}
	if p.op.Owner[0].Role == recordrelations.OwnerWorkerLeg {
		h.reach.Topology = recordrelations.Topology{SessionID: "s", RootSessionID: "root", WorkerID: ownWorker, LegID: "leg", IsWorker: true}
	}
	if p.op.Owner[0].Role == recordrelations.OwnerCoordinatorWorkers {
		h.reach.Topology.ChildWorkerSessions = map[string]string{ownWorker: "child"}
	}
}

// requests numbers rows as the product does: the plan's by number, others by text.
func (p productInsert) requests(h *writableRecordsHost, minted *any) *RecordRequestHost {
	reqs := h.requests(nil)
	reqs.IDMinter = func(_ context.Context, relation, _ string) (any, error) {
		*minted = "id-7"
		if relation == string(recordrelations.Plan) || relation == string(recordrelations.PlanChecks) {
			*minted = int64(7)
		}
		return *minted, nil
	}
	return reqs
}

// Every insert the product declares returns the key that the host gives its row,
// or declares that the key is known only once the row has applied.
func TestEveryDeclaredInsertReturnsItsKeyOrSaysWhen(t *testing.T) {
	for _, p := range productInserts(t) {
		key, ok := p.hostKey()
		if !ok {
			continue
		}
		t.Run(p.op.ID, func(t *testing.T) {
			h := p.host(t)
			p.authorize(h)
			var minted any
			conn := h.session(t, "op", p.requests(h, &minted).Begin("call"))
			defer func() { testutil.FailErr(t, "close", conn.Close()) }()
			_, err := executeAll(conn, "BEGIN")
			testutil.FailErr(t, "begin", err)
			got, err := executeAll(conn, strings.Replace(p.statement(), "records.", "", 1)+" RETURNING "+key)
			testutil.FailErr(t, "insert", err)
			if len(got) != 1 || got[0][0] != minted || (got[0][0] == nil) != p.op.KeyAtCommit {
				t.Fatalf("returned %v for the number %v, key_at_commit %t", got, minted, p.op.KeyAtCommit)
			}
			_, err = executeAll(conn, "ROLLBACK")
			testutil.FailErr(t, "rollback", err)
		})
	}
}

// Saved text that an insert's RETURNING list reads counts as read, in every
// relation the product writes: it cannot be kept in a project table afterwards.
// The new row's own values are no saved text.
func TestSavedTextInAReturningListCannotBeKept(t *testing.T) {
	for _, p := range productInserts(t) {
		for list, refused := range map[string]bool{
			"(SELECT body FROM records.shared_findings LIMIT 1)": true,
			p.op.StableKey[0]: false,
		} {
			t.Run(fmt.Sprintf("%s/saved=%t", p.op.ID, refused), func(t *testing.T) {
				h := p.host(t)
				_, _, err := h.run("seed", recordcommitstest.Relations(), recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('saved', 'text')")
				testutil.FailErr(t, "seed", err)
				_, _, err = h.run("table", recordcommitstest.Relations(), mainPath, "CREATE TABLE kept(body TEXT)")
				testutil.FailErr(t, "project table", err)
				p.authorize(h)
				var minted any
				_, _, err = h.runWith("keep", p.requests(h, &minted), mainPath,
					"ATTACH '"+recordsPath+"' AS records; BEGIN; "+p.statement()+" RETURNING "+list+"; ROLLBACK; INSERT INTO main.kept VALUES ('text')")
				if got := Kind(err) == RecordsCopyRefused; got != refused || !refused && err != nil {
					t.Fatalf("saving after it: %v, want refused = %t", err, refused)
				}
			})
		}
	}
}

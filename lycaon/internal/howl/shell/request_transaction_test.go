package shell

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type writableRecordsHost struct {
	*testHost
	bench             *recordcommitstest.Bench
	reach             *recordrelations.Reach
	forceReadOnlyMain bool
	// more adds readers to the bench's.
	more func(*recordrelations.Readers)
	// unpublished fails the publication of a project commit.
	unpublished error
}

func (h *writableRecordsHost) Open(ctx context.Context, op string, ro bool) (*Lease, error) {
	if op != recordsPath {
		l, err := h.testHost.Open(ctx, op, ro || h.forceReadOnlyMain)
		if err != nil || l == nil {
			return l, err
		}
		if h.forceReadOnlyMain {
			l.ReadOnly = true
		}
		if h.unpublished != nil {
			l.Publish = func(context.Context, int64, func() error) error { return h.unpublished }
		}
		l.Reach = h.reach
		return l, nil
	}
	h.holds++
	valid := func(ctx context.Context, id string) error {
		return h.Guard(ctx, []string{id}, func() error { return nil })
	}
	readers := h.bench.Readers()
	if h.more != nil {
		h.more(readers)
	}
	return &Lease{
		RootID:        "records",
		New:           true,
		Memory:        true,
		ReadOnly:      true,
		Records:       true,
		RecordReaders: readers,
		Reach:         h.reach,
		Validate:      func(ctx context.Context) error { return valid(ctx, "records") },
		Close:         func() error { h.holds--; return nil },
	}, nil
}

// editFinding is the test catalog with another declaration of its finding write.
func editFinding(edit func(*recordrelations.WriteOperation)) []recordrelations.Relation {
	return recordcommitstest.Relations(func(specs map[recordrelations.Name]*recordrelations.WriteSpec) {
		edit(&specs[recordrelations.SharedFindings].Operations[0])
	})
}

func newRecordsHost(t *testing.T) *writableRecordsHost {
	t.Helper()
	return &writableRecordsHost{testHost: graphHost(t), bench: recordcommitstest.New(t, "s"), reach: recordcommitstest.Reach("s")}
}

func (h *writableRecordsHost) requests(relations []recordrelations.Relation) *RecordRequestHost {
	return &RecordRequestHost{
		Store: h.bench.Store, SessionID: "s", Principal: "worker", IDMinter: h.bench.Mint,
		Context: recordrelations.WriteContextForegroundSQLite, Mode: recordrelations.WriteModeNormal, Relations: relations,
	}
}

// run executes one tool call made of one program.
func (h *writableRecordsHost) run(op string, relations []recordrelations.Relation, args ...string) (Result, string, error) {
	return h.runWith(op, h.requests(relations), args...)
}

func (h *writableRecordsHost) runWith(op string, reqs *RecordRequestHost, args ...string) (Result, string, error) {
	records := reqs.Begin("call-" + op)
	var out bytes.Buffer
	res, err := Run(context.Background(), Invocation{Args: args, Broker: h, Budget: h.testHost, OperationID: op, Records: records, Stdout: &out})
	if _, endErr := records.End(context.Background()); err == nil {
		err = endErr
	}
	return res, strings.TrimSpace(out.String()), err
}

func (h *writableRecordsHost) session(t *testing.T, op string, records *RecordRequests) *Reader {
	t.Helper()
	conn, err := OpenSession(t.Context(), Invocation{Args: []string{recordsPath}, Broker: h, Budget: h.testHost, OperationID: op, Records: records}, false)
	testutil.FailErr(t, "open session", err)
	return conn
}

func executeAll(conn *Reader, sql string, params ...any) ([][]any, error) {
	cur, err := conn.Execute(sql, Parameters{Positional: params})
	if err != nil {
		return nil, err
	}
	var out [][]any
	for {
		row, err := cur.Next()
		if err != nil || row == nil {
			if closeErr := cur.Close(); err == nil {
				err = closeErr
			}
			return out, err
		}
		out = append(out, row)
	}
}

func TestRecordsTransactionStagingReadBackSavepointRollbackAndCommit(t *testing.T) {
	h := newRecordsHost(t)
	records := h.requests(recordcommitstest.Relations()).Begin("call")
	conn := h.session(t, "op", records)
	defer func() { testutil.FailErr(t, "close", conn.Close()) }()
	do := func(sql string) [][]any {
		t.Helper()
		rows, err := executeAll(conn, sql)
		testutil.FailErr(t, sql, err)
		return rows
	}
	staged := func(want ...string) {
		t.Helper()
		var got []string
		for _, row := range do("SELECT finding_id, summary FROM shared_findings ORDER BY finding_id") {
			got = append(got, fmt.Sprint(row[0], "=", row[1]))
		}
		if !slices.Equal(got, want) {
			t.Fatalf("visible rows %v, want %v", got, want)
		}
	}
	applied := func(want ...string) {
		t.Helper()
		if got := h.bench.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, want) {
			t.Fatalf("applied %v, want %v", got, want)
		}
	}

	do("BEGIN")
	do("INSERT INTO shared_findings(summary, body, ref) VALUES ('s1', 'b1', 'r1')")
	applied()
	staged("id-1=s1")
	do("SAVEPOINT sp1")
	do("INSERT INTO shared_findings(summary, body) VALUES ('s2', 'b2')")
	do("ROLLBACK TO sp1")
	do("RELEASE sp1")
	staged("id-1=s1")
	do("INSERT INTO shared_findings(summary, body) VALUES ('s3', 'b3')")
	do("COMMIT")
	applied("s1", "s3")
	do("BEGIN")
	do("INSERT INTO shared_findings(summary, body) VALUES ('discarded', 'b')")
	do("ROLLBACK")
	applied("s1", "s3")
}

// Each connection of a call has its own transaction. What one commits, rolls
// back or undoes to a savepoint leaves the open rows of the other alone.
func TestRecordsTransactionBelongsToItsConnection(t *testing.T) {
	h := newRecordsHost(t)
	records := h.requests(recordcommitstest.Relations()).Begin("call")
	a, b := h.session(t, "op-a", records), h.session(t, "op-b", records)
	defer func() { testutil.FailErr(t, "close", errors.Join(a.Close(), b.Close())) }()
	insert := func(name string) string {
		return "INSERT INTO shared_findings(summary, body) VALUES ('" + name + "', 'b')"
	}
	for i, step := range []struct {
		conn    *Reader
		sql     string
		applied []string
	}{
		{a, "BEGIN", nil},
		{a, insert("a1"), nil},
		{b, "BEGIN", nil},
		{b, insert("b1"), nil},
		{b, "COMMIT", []string{"b1"}},
		{b, "BEGIN", []string{"b1"}},
		{b, insert("b2"), []string{"b1"}},
		{b, "ROLLBACK", []string{"b1"}},
		{a, "COMMIT", []string{"b1", "a1"}},
	} {
		_, err := executeAll(step.conn, step.sql)
		testutil.FailErr(t, step.sql, err)
		if got := h.bench.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, step.applied) {
			t.Fatalf("after step %d applied %v, want %v", i, got, step.applied)
		}
	}
}

// Rows that share a transaction with project tables exist only if the project's
// commit does.
func TestRecordsTransactionFollowsItsProjectCommit(t *testing.T) {
	h := newRecordsHost(t)
	_, _, err := h.run("table", recordcommitstest.Relations(), mainPath, "CREATE TABLE kept(n)")
	testutil.FailErr(t, "project table", err)
	both := "ATTACH '" + recordsPath + "' AS records; BEGIN; INSERT INTO main.kept VALUES (1); INSERT INTO records.shared_findings(summary, body) VALUES ('s', 'b'); COMMIT"
	h.unpublished = errors.New("revoked")
	if _, _, err := h.run("lost", recordcommitstest.Relations(), mainPath, both); !errors.Is(err, h.unpublished) {
		t.Fatalf("unpublished commit: %v", err)
	}
	h.unpublished = nil
	if got := h.bench.Effects(recordcommitstest.Findings, ""); len(got) != 0 {
		t.Fatalf("applied %v without its project commit", got)
	}
	_, _, err = h.run("kept", recordcommitstest.Relations(), mainPath, both)
	testutil.FailErr(t, "published commit", err)
	if got := h.bench.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, []string{"s"}) {
		t.Fatalf("applied %v", got)
	}
}

// While nobody knows whether a commit's record was kept, its connection takes no
// write by any way in.
func TestAnUnknownRecordCommitEndsItsConnection(t *testing.T) {
	h := newRecordsHost(t)
	_, _, err := h.run("table", recordcommitstest.Relations(), mainPath, "CREATE TABLE kept(n)")
	testutil.FailErr(t, "project table", err)
	records := h.requests(recordcommitstest.Relations()).Begin("call")
	conn, err := OpenSession(t.Context(), Invocation{Args: []string{mainPath}, Broker: h, Budget: h.testHost, OperationID: "unknown", Records: records}, false)
	testutil.FailErr(t, "open session", err)
	many, err := conn.OpenMany("INSERT INTO main.kept VALUES (2)")
	testutil.FailErr(t, "open executemany", err)
	for _, sql := range []string{
		"ATTACH '" + recordsPath + "' AS records", "BEGIN", "INSERT INTO main.kept VALUES (1)",
		"INSERT INTO records.shared_findings(summary, body) VALUES ('s', 'b')",
	} {
		_, err := executeAll(conn, sql)
		testutil.FailErr(t, sql, err)
	}
	h.bench.Faults.Arm(2, recordcommitstest.LoseAnswerAndRead)
	if _, err := executeAll(conn, "COMMIT"); Kind(err) != Uncertain {
		t.Fatalf("commit without an answer: %v", err)
	}
	for way, enter := range map[string]func() error{
		"begin":            func() error { return conn.Begin("") },
		"implicit begin":   func() error { return conn.BeginImplicitMode("INSERT INTO main.kept VALUES (3)", "") },
		"executemany":      func() error { _, err := conn.OpenMany("INSERT INTO main.kept VALUES (3)"); return err },
		"executemany step": func() error { _, err := many.Step(Parameters{}); return err },
	} {
		if err := enter(); Kind(err) != Uncertain {
			t.Errorf("%s: %v, want %s", way, err, Uncertain)
		}
	}
	_ = conn.Close()
	if _, out, err := h.run("read", recordcommitstest.Relations(), "-readonly", mainPath, "SELECT count(*) FROM kept"); err != nil || out != "1" {
		t.Fatalf("kept %q rows, %v", out, err)
	}
}

func TestRecordsTransactionShellRunAutocommitAndAttachedRecords(t *testing.T) {
	h := newRecordsHost(t)
	relations := recordcommitstest.Relations()
	res, out, err := h.run("direct", relations, recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('auto1', 'b1'); SELECT finding_id, summary FROM shared_findings")
	testutil.FailErr(t, "direct write", err)
	if out != "id-1|auto1" || len(res.Records) != 1 || !res.Records[0].Changed() || res.Confirmed() != 1 {
		t.Fatalf("stdout=%q records=%+v", out, res.Records)
	}

	h.forceReadOnlyMain = true
	_, _, err = h.run("attached", relations, mainPath, "ATTACH '"+recordsPath+"' AS records; INSERT INTO records.shared_findings(summary, body) VALUES ('attached1', 'b2')")
	testutil.FailErr(t, "attached write", err)
	if got := h.bench.Effects(recordcommitstest.Findings, "attached"); !slices.Equal(got, []string{"attached1"}) {
		t.Fatalf("attached write applied %v", got)
	}
	if _, _, err := h.run("root", relations, mainPath, "CREATE TABLE main.should_fail(x INT)"); Kind(err) != ReadOnly {
		t.Fatalf("root write in a read-only session: %q %v", Kind(err), err)
	}
	if _, _, err := h.runWith("ask", nil, recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('no', 'no')"); Kind(err) != RecordsReadOnly {
		t.Fatalf("write without record requests: %q %v", Kind(err), err)
	}
}

func TestRecordsTransactionSharedRefusals(t *testing.T) {
	h := newRecordsHost(t)
	runSQL := func(relations []recordrelations.Relation, sql string) error {
		_, _, err := h.run("refusal-op", relations, recordsPath, sql)
		return err
	}

	base := recordcommitstest.Relations()

	for _, tc := range []struct {
		name    string
		spec    []recordrelations.Relation
		sql     string
		wantCol string
	}{
		{"insert_host_col", base, "INSERT INTO shared_findings(finding_id, summary, body) VALUES (NULL, 's', 'b')", "finding_id"},
		{"insert_host_seq", base, "INSERT INTO shared_findings(seq, summary, body) VALUES (1, 's', 'b')", "seq"},
		{"insert_positional", base, "INSERT INTO shared_findings VALUES ('x', 1, NULL, 's', 'b', 'r', 'now')", "finding_id"},
		{"insert_rowid", base, "INSERT INTO shared_findings(rowid, summary, body) VALUES (1, 's', 'b')", "rowid"},
		{"insert_oid", base, "INSERT INTO shared_findings(oid, summary, body) VALUES (1, 's', 'b')", "oid"},
		{"insert__rowid_", base, "INSERT INTO shared_findings(_rowid_, summary, body) VALUES (1, 's', 'b')", "_rowid_"},
		{"update_host_col", base, "UPDATE shared_findings SET seq = 9", "seq"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runSQL(tc.spec, tc.sql)
			if Kind(err) != DatabaseHostOwned {
				t.Fatalf("got kind=%q err=%v, want DatabaseHostOwned", Kind(err), err)
			}
			ho, ok := DatabaseHostOwnedRefusal(err)
			if !ok || ho.Table != "shared_findings" || ho.Column != tc.wantCol {
				t.Fatalf("refusal=%+v ok=%v, want table=shared_findings col=%s", ho, ok, tc.wantCol)
			}
		})
	}

	immutable := editFinding(func(op *recordrelations.WriteOperation) { op.ImmutableRows = true })

	for _, tc := range []struct {
		name       string
		spec       []recordrelations.Relation
		sql        string
		wantReason recordrelations.WriteRefusalReason
	}{
		{"delete_permanent", base, "DELETE FROM shared_findings", recordrelations.ReasonRowsArePermanent},
		{"update_insert_only_permanent", base, "UPDATE shared_findings SET summary = 'x'", recordrelations.ReasonRowsArePermanent},
		{"update_check_immutable", immutable, "UPDATE shared_findings SET summary = 'x'", recordrelations.ReasonCheckImmutable},
		{"insert_or_replace", base, "INSERT OR REPLACE INTO shared_findings(summary, body) VALUES ('s', 'b')", recordrelations.ReasonConflictClause},
		{"insert_or_ignore", base, "INSERT OR IGNORE INTO shared_findings(summary, body) VALUES ('s', 'b')", recordrelations.ReasonConflictClause},
		{"replace_into", base, "REPLACE INTO shared_findings(summary, body) VALUES ('s', 'b')", recordrelations.ReasonConflictClause},
		{"upsert_on_conflict", base, "INSERT INTO shared_findings(summary, body) VALUES ('s', 'b') ON CONFLICT DO NOTHING", recordrelations.ReasonConflictClause},
		{"ddl_create_table_records", base, "CREATE TABLE main.extra(x INT)", recordrelations.ReasonSchemaProtected},
		{"ddl_drop_record_table", base, "DROP TABLE shared_findings", recordrelations.ReasonSchemaProtected},
		{"ddl_alter_record_table", base, "ALTER TABLE shared_findings ADD COLUMN z TEXT", recordrelations.ReasonSchemaProtected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runSQL(tc.spec, tc.sql)
			if Kind(err) != PlanInvalid {
				t.Fatalf("got kind=%q err=%v, want PlanInvalid", Kind(err), err)
			}
			inv, ok := PlanInvalidRefusal(err)
			if !ok || inv.Reason != string(tc.wantReason) {
				t.Fatalf("PlanInvalidRefusal=%+v ok=%v, want reason=%s", inv, ok, tc.wantReason)
			}
		})
	}

	// A trigger of the program may copy between its own tables and never writes a record.
	trigger := func(write string) (string, error) {
		_, out, err := h.run("trigger", base, recordsPath, "CREATE TEMP TABLE t1(x TEXT); CREATE TEMP TABLE t2(x TEXT); CREATE TEMP TRIGGER copy AFTER INSERT ON t1 BEGIN "+write+"; END; INSERT INTO t1 VALUES ('x'); SELECT x FROM t2")
		return out, err
	}
	if _, err := trigger("INSERT INTO shared_findings(summary,body) VALUES(NEW.x,'b')"); Kind(err) != PlanInvalid || h.bench.Records("trigger") != 0 {
		t.Fatalf("trigger that writes a record: %v, persisted %d records", err, h.bench.Records("trigger"))
	}
	if out, err := trigger("INSERT INTO t2 VALUES(NEW.x)"); err != nil || out != "x" {
		t.Fatalf("trigger between the program's tables: %q, %v", out, err)
	}
	_, out, err := h.run("temp", base, recordsPath, "CREATE TEMP TABLE t1(x TEXT); CREATE TEMP TABLE t2(x TEXT); INSERT INTO t1 VALUES ('ok'); INSERT INTO t2 SELECT x FROM t1; SELECT x FROM t2")
	if err != nil || out != "ok" {
		t.Fatalf("direct TEMP copy: %q, %v", out, err)
	}
}

// Records may refer to and quote one another: whatever a call has read, and
// whatever a statement takes from a record, it may write another record with it.
func TestARecordMayBeWrittenFromOtherRecords(t *testing.T) {
	for name, statements := range map[string][]string{
		"own text after a read":       {"SELECT body FROM messages", "INSERT INTO shared_findings(summary, body) VALUES ('new', 'mine')"},
		"text of another relation":    {"INSERT INTO shared_findings(summary, body) SELECT 'new', body FROM messages"},
		"value of a subquery":         {"INSERT INTO shared_findings(summary, body) VALUES ('new', (SELECT body FROM messages LIMIT 1))"},
		"through a TEMP table":        {"CREATE TEMP TABLE seen AS SELECT body FROM messages", "INSERT INTO shared_findings(summary, body) SELECT 'new', body FROM seen"},
		"read and write in one batch": {"BEGIN", "SELECT body FROM messages", "INSERT INTO shared_findings(summary, body) VALUES ('new', 'mine')", "COMMIT"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecordsHost(t)
			conn := h.session(t, "op", h.requests(recordcommitstest.Relations()).Begin("call"))
			defer func() { testutil.FailErr(t, "close", conn.Close()) }()
			for _, sql := range statements {
				_, err := executeAll(conn, sql)
				testutil.FailErr(t, sql, err)
			}
			if got := h.bench.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, []string{"new"}) {
				t.Fatalf("applied %v, want the new record", got)
			}
		})
	}
}

// Saved text that a write hands back has the consequence it has after a SELECT:
// the program may not keep it in a project table. What a write only looks up to
// find its rows, and text the agent has just written itself, stays without consequence.
func TestTextAWriteReturnsIsReadLikeASelect(t *testing.T) {
	relations := editFinding(func(op *recordrelations.WriteOperation) {
		op.PermanentRows = false
		op.Forms = append(op.Forms, recordrelations.WriteFormSpec{Kind: recordrelations.WriteFormUpdate, Columns: []string{"summary", "body", "ref"}})
	})
	const saved = "(SELECT body FROM records.shared_findings WHERE summary = 'saved')"
	for name, tc := range map[string]struct {
		sql     string
		refused bool
	}{
		"select":                  {"SELECT " + saved, true},
		"insert returning saved":  {"INSERT INTO records.shared_findings(summary, body) VALUES ('new', 'b') RETURNING " + saved, true},
		"insert, then select":     {"BEGIN; INSERT INTO records.shared_findings(summary, body) SELECT 'copy', body FROM records.shared_findings WHERE summary = 'saved'; SELECT body FROM records.shared_findings WHERE finding_id = 'id-3'; COMMIT", true},
		"update, then select":     {"BEGIN; INSERT INTO records.shared_findings(summary, body) VALUES ('new', 'b'); UPDATE records.shared_findings SET body = " + saved + " WHERE finding_id = 'id-3'; SELECT body FROM records.shared_findings WHERE finding_id = 'id-3'; COMMIT", true},
		"its own text":            {"BEGIN; INSERT INTO records.shared_findings(summary, body) VALUES ('new', 'b'); SELECT body FROM records.shared_findings WHERE finding_id = 'id-3'; COMMIT", false},
		"insert returning its id": {"INSERT INTO records.shared_findings(summary, body) VALUES ('new', 'b') RETURNING finding_id", false},
		"update":                  {"UPDATE records.shared_findings SET summary = 'x' WHERE summary = 'saved'", false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecordsHost(t)
			_, _, err := h.run("seed", relations, recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('saved', 'text'); INSERT INTO shared_findings(summary, body) VALUES ('other', 'text')")
			testutil.FailErr(t, "seed", err)
			_, _, err = h.run("table", relations, mainPath, "CREATE TABLE kept(body TEXT)")
			testutil.FailErr(t, "project table", err)
			_, _, err = h.run("keep", relations, mainPath, "ATTACH '"+recordsPath+"' AS records; "+tc.sql+"; INSERT INTO main.kept VALUES ('text')")
			if refused := Kind(err) == RecordsCopyRefused; refused != tc.refused || !refused && err != nil {
				t.Fatalf("saving after it: %q %v, want refused = %v", Kind(err), err, tc.refused)
			}
		})
	}
}

// approvedBy admits every commit and lets decide approve it.
func approvedBy(decide func([]recordrelations.WriteRequest) error) func() recordcommits.Admission {
	return func() recordcommits.Admission {
		return recordcommits.Admission{Approve: func(_ context.Context, requests []recordrelations.WriteRequest, _ recordcommits.Answered) error {
			return decide(requests)
		}}
	}
}

// A service is told whether a row's text may be another's, because the call read
// text this app did not author.
func TestARequestSaysWhetherItsTextIsCopied(t *testing.T) {
	const own = "INSERT INTO records.shared_findings(summary, body) VALUES ('new', 'mine')"
	for name, tc := range map[string]struct {
		sql    string
		copied []bool
		// trusted means that the saved rows are in the session's own words.
		trusted bool
	}{
		"its own words":            {sql: own, copied: []bool{false}},
		"from a trusted column":    {sql: "INSERT INTO records.shared_findings(summary, body) SELECT 'new', finding_id FROM records.shared_findings", copied: []bool{false}},
		"after untrusted text":     {sql: "INSERT INTO records.shared_findings(summary, body) SELECT 'copy', body FROM records.shared_findings; " + own, copied: []bool{true, true}},
		"from the relation itself": {sql: "INSERT INTO records.shared_findings(summary, body) SELECT 'new', body FROM records.shared_findings", copied: []bool{true}},
		"each statement its own":   {sql: "BEGIN; " + own + "; INSERT INTO records.shared_findings(summary, body) SELECT 'copy', body FROM records.shared_findings WHERE summary = 'saved'; COMMIT", copied: []bool{false, true}},
		"from its own saved rows":  {sql: "INSERT INTO records.shared_findings(summary, body) SELECT 'new', body FROM records.shared_findings", copied: []bool{false}, trusted: true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecordsHost(t)
			h.bench.Untrusted = !tc.trusted
			_, _, err := h.run("seed", recordcommitstest.Relations(), recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('saved', 'text')")
			testutil.FailErr(t, "seed", err)
			var copied []bool
			reqs := h.requests(recordcommitstest.Relations())
			reqs.Admission = approvedBy(func(requests []recordrelations.WriteRequest) error {
				for _, r := range requests {
					copied = append(copied, r.Copied)
				}
				return nil
			})
			_, _, err = h.runWith("write", reqs, mainPath, "ATTACH '"+recordsPath+"' AS records; "+tc.sql)
			testutil.FailErr(t, "write", err)
			if !slices.Equal(copied, tc.copied) {
				t.Fatalf("copied = %v, want %v", copied, tc.copied)
			}
		})
	}
}

// End-of-call requests wait for the end of the call, through a later error and
// through every connection the call opens, and then run once in commit order.
func TestRecordsTransactionEndOfCallRequestsWaitForTheCall(t *testing.T) {
	h := newRecordsHost(t)
	relations := recordcommitstest.Relations()
	res, _, err := h.run("mixed", relations, recordsPath,
		"BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('c1', 'b1'); INSERT INTO host_resources(name) VALUES ('d1'); COMMIT; "+
			"INSERT INTO host_resources(name) VALUES ('d2'); "+
			"BEGIN; INSERT INTO host_resources(name) VALUES ('rolled-back'); ROLLBACK; DELETE FROM shared_findings")
	if Kind(err) != PlanInvalid || len(res.Records) != 2 {
		t.Fatalf("trailing refusal: %q %v records=%+v", Kind(err), err, res.Records)
	}
	if got := h.bench.Effects(recordcommitstest.Resources, "mixed"); !slices.Equal(got, []string{"d1", "d2"}) {
		t.Fatalf("end-of-call effects %v", got)
	}

	records := h.requests(relations).Begin("guest")
	for _, name := range []string{"g1", "g2"} {
		conn := h.session(t, "guest", records)
		_, err := executeAll(conn, "INSERT INTO host_resources(name) VALUES ('"+name+"')")
		testutil.FailErr(t, "insert "+name, err)
		testutil.FailErr(t, "close "+name, conn.Close())
		if got := h.bench.Effects(recordcommitstest.Resources, "guest"); len(got) != 0 {
			t.Fatalf("closing a connection settled %v", got)
		}
	}
	settled, err := records.End(t.Context())
	testutil.FailErr(t, "end call", err)
	again, err := records.End(t.Context())
	testutil.FailErr(t, "end call again", err)
	if got := h.bench.Effects(recordcommitstest.Resources, "guest"); len(settled) != 2 || len(again) != 0 || !slices.Equal(got, []string{"g1", "g2"}) {
		t.Fatalf("settled %+v then %+v, effects %v", settled, again, got)
	}
}

func TestRecordsTransactionUpdateDeleteStagedOnlyAndApprovalDecline(t *testing.T) {
	h := newRecordsHost(t)
	relations := editFinding(func(op *recordrelations.WriteOperation) {
		op.PermanentRows = false
		op.Forms = append(op.Forms, recordrelations.WriteFormSpec{Kind: recordrelations.WriteFormUpdate, Columns: []string{"summary", "body", "ref"}}, recordrelations.WriteFormSpec{Kind: recordrelations.WriteFormDelete})
	})
	effects := func(want ...string) {
		t.Helper()
		if got := h.bench.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, want) {
			t.Fatalf("applied %v, want %v", got, want)
		}
	}

	_, _, err := h.run("insert", relations, recordsPath, "INSERT INTO shared_findings(summary, body, ref) VALUES ('v1', 'b1', 'r1')")
	testutil.FailErr(t, "insert", err)
	// An explicit NULL is a value, on update as on insert.
	_, out, err := h.run("update", relations, recordsPath, "BEGIN; UPDATE shared_findings SET summary='v2', body=NULL WHERE finding_id='id-1'; SELECT summary, body IS NULL FROM shared_findings; COMMIT")
	testutil.FailErr(t, "update", err)
	if out != "v2|1" {
		t.Fatalf("staged update reads back %q", out)
	}
	_, out, err = h.run("read", relations, recordsPath, "SELECT summary, ref, body IS NULL FROM shared_findings")
	testutil.FailErr(t, "read", err)
	if out != "v2|r1|1" {
		t.Fatalf("saved update reads back %q", out)
	}
	_, _, err = h.run("delete", relations, recordsPath, "DELETE FROM shared_findings WHERE finding_id='id-1'")
	testutil.FailErr(t, "delete", err)
	effects("v1", "v2", "v2")

	declined := h.requests(relations)
	declined.Admission = approvedBy(func([]recordrelations.WriteRequest) error {
		return errors.New("declined")
	})
	if _, _, err := h.runWith("declined", declined, recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('declined', 'b')"); Kind(err) != Admission {
		t.Fatalf("declined write: %q %v", Kind(err), err)
	}
	if n := h.bench.Records("declined"); n != 0 {
		t.Fatalf("a declined write left %d records", n)
	}
	// A write names the call that asked for it.
	records := h.requests(relations).Begin("")
	if _, err := Run(t.Context(), Invocation{Args: []string{recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('no call', 'b')"}, Broker: h, Budget: h.testHost, OperationID: "no-call", Records: records}); Kind(err) != Admission {
		t.Fatalf("write without a tool call: %q %v", Kind(err), err)
	}

	stagedOnly := editFinding(func(op *recordrelations.WriteOperation) { op.ReadBackStagedOnly = true })
	_, _, err = h.run("existing", relations, recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('existing', 'b')")
	testutil.FailErr(t, "existing", err)
	_, out, err = h.run("staged-only", stagedOnly, recordsPath, "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('new-only', 'b'); SELECT summary FROM shared_findings; ROLLBACK")
	testutil.FailErr(t, "staged only", err)
	if out != "new-only" {
		t.Fatalf("staged-only read-back %q", out)
	}
	effects("v1", "v2", "v2", "existing")
}

// A refusal inside one commit undoes that whole commit, names itself, and keeps
// the commits before it.
func TestRecordsTransactionServiceRefusalUndoesItsCommit(t *testing.T) {
	h := newRecordsHost(t)
	h.bench.Refuse = func(service string, requests []recordrelations.WriteRequest) error {
		if service == recordcommitstest.Resources && requests[0].Values["name"] == "bad" {
			return &recordrelations.RequestInvalidError{Table: "host_resources", Reason: "too_many_rows"}
		}
		return nil
	}
	res, _, err := h.run("refused", recordcommitstest.Relations(), recordsPath,
		"INSERT INTO shared_findings(summary, body) VALUES ('kept', 'b'); BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('undone', 'b'); INSERT INTO host_resources(name) VALUES ('bad'); COMMIT")
	invalid, ok := PlanInvalidRefusal(err)
	if !ok || invalid.Reason != "too_many_rows" || res.Confirmed() != 1 {
		t.Fatalf("refusal %+v from %v, confirmed %d", invalid, err, res.Confirmed())
	}
	if got := h.bench.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, []string{"kept"}) || h.bench.Records("refused") != 1 {
		t.Fatalf("applied %v, records %d", got, h.bench.Records("refused"))
	}
}

// A second run under a finished operation ID applies nothing.
func TestRecordsTransactionReusedOperationIsRefused(t *testing.T) {
	h := newRecordsHost(t)
	insert := "INSERT INTO shared_findings(summary, body) VALUES ('once', 'b')"
	_, _, err := h.run("op", recordcommitstest.Relations(), recordsPath, insert)
	testutil.FailErr(t, "first run", err)
	if _, _, err := h.run("op", recordcommitstest.Relations(), recordsPath, insert); Kind(err) != Stale {
		t.Fatalf("second run: %q %v", Kind(err), err)
	}
	if got := h.bench.Effects(recordcommitstest.Findings, "op"); !slices.Equal(got, []string{"once"}) {
		t.Fatalf("applied %v", got)
	}
}

// An omitted column takes the host's default. An explicit NULL is the agent's
// own value: a nullable column keeps it and a required one refuses it.
func TestRecordsTransactionExplicitNullIsNotTheDefault(t *testing.T) {
	h := newRecordsHost(t)
	relations := recordcommitstest.Relations(func(w map[recordrelations.Name]*recordrelations.WriteSpec) {
		w[recordrelations.SharedFindings].Operations[0].Defaults["body"] = "default"
	})
	bodies := map[any]any{}
	h.bench.Refuse = func(_ string, requests []recordrelations.WriteRequest) error {
		for _, r := range requests {
			bodies[r.Values["summary"]] = r.Values["body"]
		}
		return nil
	}
	_, _, err := h.run("null", relations, recordsPath, "INSERT INTO shared_findings(summary) VALUES ('omitted'); INSERT INTO shared_findings(summary, body) VALUES ('null', NULL)")
	testutil.FailErr(t, "insert", err)
	if len(bodies) != 2 || bodies["omitted"] != "default" || bodies["null"] != nil {
		t.Fatalf("bodies %v", bodies)
	}
	_, _, err = h.run("required", relations, recordsPath, "INSERT INTO host_resources(name, kind) VALUES ('no kind', NULL)")
	refused, ok := RecordsCodedReject(err)
	if !ok || refused.RejectCode() != policycode.ToolArgsInvalid || refused.RejectData()["field"] != "kind" || h.bench.Records("required") != 0 {
		t.Fatalf("NULL in a required column: %v with %d records", err, h.bench.Records("required"))
	}
}

// A staged insert can still leave a required column to the service after
// another statement edits the row. Naming a NULL makes it the caller's value.
func TestRecordsTransactionStagedInsertKeepsHostDefaults(t *testing.T) {
	h := newRecordsHost(t)
	relations := editFinding(func(op *recordrelations.WriteOperation) {
		delete(op.Defaults, "ref")
		op.HostDefaults = []string{"ref"}
		op.Forms = append(op.Forms, recordrelations.WriteFormSpec{Kind: recordrelations.WriteFormUpdate, Columns: []string{"summary", "body", "ref"}})
	})
	const insert = "BEGIN; INSERT INTO shared_findings(summary) VALUES ('draft'); "
	_, _, err := h.run("explicit", relations, recordsPath, insert+"UPDATE shared_findings SET ref = NULL; COMMIT")
	refused, ok := RecordsCodedReject(err)
	if !ok || refused.RejectCode() != policycode.ToolArgsInvalid || refused.RejectData()["field"] != "ref" || refused.RejectData()["database_row"] != 1 || h.bench.Records("explicit") != 0 {
		t.Fatalf("explicit NULL in a staged insert: %v with %d records", err, h.bench.Records("explicit"))
	}
	var committed []recordrelations.WriteRequest
	h.bench.Refuse = func(_ string, requests []recordrelations.WriteRequest) error {
		committed = requests
		return nil
	}
	_, _, err = h.run("omitted", relations, recordsPath, insert+"UPDATE shared_findings SET summary = 'final', body = NULL; COMMIT")
	testutil.FailErr(t, "edit a staged finding", err)
	if len(committed) != 1 || committed[0].Op != recordrelations.RequestInsert || !slices.Equal(committed[0].Columns, []string{"summary", "body"}) {
		t.Fatalf("service received %+v, want one insert naming summary and body", committed)
	}
	if got := h.bench.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, []string{"final"}) {
		t.Fatalf("service applied %v, want only the final finding", got)
	}
}

// The declaration and the actor's reach decide every row with its own values. A
// refused row leaves nothing of its statement behind.
func TestRecordsTransactionAuthorizesEachRow(t *testing.T) {
	h := newRecordsHost(t)
	relations := recordcommitstest.Relations(func(specs map[recordrelations.Name]*recordrelations.WriteSpec) {
		w := specs[recordrelations.HostResources]
		shared := w.Operations[0]
		shared.ID, shared.Settles = "host_resources.share", recordrelations.SettleCommit
		w.Operations[0].Discriminator = &recordrelations.WriteDiscriminator{Column: "kind", Values: []string{"deferred"}}
		shared.Discriminator = &recordrelations.WriteDiscriminator{Column: "kind", Values: []string{"shared"}}
		w.Operations = append(w.Operations, shared)
	})
	const rows = "INSERT INTO host_resources(name, kind) VALUES ('first', 'deferred'), ('second', 'shared')"
	resources := func(op string, want ...string) {
		t.Helper()
		if got := h.bench.Effects(recordcommitstest.Resources, op); !slices.Equal(got, want) {
			t.Fatalf("%s applied %v, want %v", op, got, want)
		}
	}
	res, _, err := h.run("both", relations, recordsPath, rows)
	testutil.FailErr(t, "both operations", err)
	// The shared row settles at the commit and the other at the end of the call.
	resources("both", "second", "first")
	if len(res.Records) != 1 {
		t.Fatalf("records %+v", res.Records)
	}

	delete(h.reach.WriteOperations, "host_resources.share")
	_, _, err = h.run("denied", relations, recordsPath, rows)
	if invalid, ok := PlanInvalidRefusal(err); !ok || invalid.Reason != string(recordrelations.ReasonOperationDenied) || h.bench.Records("denied") != 0 {
		t.Fatalf("denied second row: %v with %d records", err, h.bench.Records("denied"))
	}
	resources("denied")
	h.reach.WriteOperations["host_resources.share"] = true

	_, _, err = h.run("unknown", relations, recordsPath, "INSERT INTO host_resources(name, kind) VALUES ('other', 'other')")
	if invalid, ok := PlanInvalidRefusal(err); !ok || invalid.Reason != string(recordrelations.ReasonUnknownOperation) {
		t.Fatalf("row that is no operation: %v", err)
	}
}

// Once a call has written the row that decides its turn, no statement runs on a
// database, and the row stands unless a second one of its kind is sent.
func TestNothingRunsAfterTheRowThatDecidesTheTurn(t *testing.T) {
	relations := recordcommitstest.Relations(func(specs map[recordrelations.Name]*recordrelations.WriteSpec) {
		specs[recordrelations.HostResources].Operations[0].Turn = api.TurnEffectKindParks
	})
	const row = "INSERT INTO host_resources(name) VALUES ('asked')"
	for _, c := range []struct {
		name, after string
		code        policycode.Code
		applied     []string
	}{
		{"nothing", "", policycode.Code{}, []string{"asked"}},
		{"a read", "SELECT finding_id FROM shared_findings", policycode.RecordAfterTurnEnd, []string{"asked"}},
		{"a change to records", "INSERT INTO shared_findings(summary) VALUES ('late')", policycode.RecordAfterTurnEnd, []string{"asked"}},
		{"a second one", "INSERT INTO host_resources(name) VALUES ('again')", policycode.RecordTurnEndRepeated, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newRecordsHost(t)
			_, _, err := h.run("op", relations, recordsPath, row+"; "+c.after)
			coded, refused := RecordsCodedReject(err)
			if refused != !c.code.IsZero() || (err != nil) != refused || refused && coded.RejectCode() != c.code {
				t.Fatalf("got %v, want %q", err, c.code)
			}
			got := slices.Concat(h.bench.Effects(recordcommitstest.Findings, ""), h.bench.Effects(recordcommitstest.Resources, ""))
			if !slices.Equal(got, c.applied) {
				t.Fatalf("applied %v, want %v", got, c.applied)
			}
		})
	}
}

// Without a grant, or in a call or a mode that writes nothing, every record
// relation is read-only.
func TestRecordsAreReadOnlyWithoutWriteAuthority(t *testing.T) {
	h := newRecordsHost(t)
	granted := h.reach
	for name, change := range map[string]func(*RecordRequestHost){
		"no_grant": func(*RecordRequestHost) {
			h.reach = &recordrelations.Reach{Kinds: granted.Kinds, Topology: granted.Topology}
		},
		"no_reach":         func(*RecordRequestHost) { h.reach = nil },
		"background_job":   func(r *RecordRequestHost) { r.Context = recordrelations.WriteContextBackgroundJob },
		"ask_mode":         func(r *RecordRequestHost) { r.Mode = recordrelations.WriteModeAsk },
		"unstated_context": func(r *RecordRequestHost) { r.Context = "" },
		"unstated_mode":    func(r *RecordRequestHost) { r.Mode = "" },
		// The compiled catalog lets only a worker add a finding.
		"coordinator": func(r *RecordRequestHost) { r.Relations = nil },
	} {
		h.reach = granted
		requests := h.requests(recordcommitstest.Relations())
		change(requests)
		_, _, err := h.runWith(name, requests, recordsPath, "INSERT INTO shared_findings(summary) VALUES ('no')")
		if Kind(err) != RecordsReadOnly || h.bench.Records(name) != 0 {
			t.Errorf("%s: %q %v with %d records", name, Kind(err), err, h.bench.Records(name))
		}
	}

	h.reach = recordcommitstest.Reach("s")
	h.reach.Topology.IsWorker, h.reach.Topology.WorkerID = true, "w"
	const finding = "INSERT INTO shared_findings(summary) VALUES ('yes')"
	// The store has no service that applies the compiled catalog's findings.
	if _, _, err := h.runWith("unserved", h.requests(nil), recordsPath, finding); Kind(err) != RecordsReadOnly {
		t.Fatalf("finding without a service: %q %v", Kind(err), err)
	}
	service, err := recordrelations.WriteService(recordrelations.SharedFindings)
	testutil.FailErr(t, "service of findings", err)
	testutil.FailErr(t, "bind findings", h.bench.Store.Bind(service, h.bench.Service(recordcommitstest.Findings)))
	_, _, err = h.runWith("worker", h.requests(nil), recordsPath, finding)
	testutil.FailErr(t, "worker's finding", err)
	if got := h.bench.Effects(recordcommitstest.Findings, "worker"); len(got) != 1 {
		t.Fatalf("worker's finding applied %v", got)
	}
}

// A refused write says what the table takes from this actor, without the
// operations that the actor does not have.
func TestARefusedWriteNamesWhatItsActorMayWrite(t *testing.T) {
	relations := editFinding(func(op *recordrelations.WriteOperation) { op.Forms = op.Forms[:1] })
	for i := range relations {
		if relations[i].Name == recordrelations.SharedFindings {
			edit := relations[i].Write.Operations[0]
			edit.ID, edit.Forms = "shared_findings.edit", []recordrelations.WriteFormSpec{{Kind: recordrelations.WriteFormUpdate, Columns: []string{"ref"}}}
			relations[i].Write.Operations = append(relations[i].Write.Operations, edit)
		}
	}
	for name, want := range map[string][]string{
		"without the edit": {"`INSERT`"},
		"with the edit":    {"`INSERT`", "`UPDATE (ref)`"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRecordsHost(t)
			h.reach.WriteOperations["shared_findings.edit"] = len(want) > 1
			_, _, err := h.run("refused", relations, recordsPath, "DELETE FROM shared_findings")
			invalid, ok := PlanInvalidRefusal(err)
			if !ok || !slices.Equal(invalid.Accepts, want) {
				t.Fatalf("accepts %+v, want %v: %v", invalid, want, err)
			}
		})
	}
}

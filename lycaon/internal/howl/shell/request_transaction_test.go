package shell

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
)

type writableRecordsHost struct {
	*testHost
	bench             *recordcommitstest.Bench
	forceReadOnlyMain bool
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
		return l, nil
	}
	h.holds++
	valid := func(ctx context.Context, id string) error {
		return h.Guard(ctx, []string{id}, func() error { return nil })
	}
	return &Lease{
		RootID:        "records",
		New:           true,
		Memory:        true,
		ReadOnly:      true,
		Records:       true,
		RecordReaders: h.bench.Readers(),
		Authorize:     valid,
		Validate:      func(ctx context.Context) error { return valid(ctx, "records") },
		Close:         func() error { h.holds--; return nil },
	}, nil
}

func newRecordsHost(t *testing.T) *writableRecordsHost {
	t.Helper()
	return &writableRecordsHost{testHost: graphHost(t), bench: recordcommitstest.New(t, "s")}
}

func (h *writableRecordsHost) requests(specs map[string]recordrelations.WriteSpec) *RecordRequestHost {
	return &RecordRequestHost{
		Store: h.bench.Store, SessionID: "s", Principal: "worker", WritableRecords: specs, IDMinter: h.bench.Mint,
		ReservedRequestNames: []string{"plan", "plan_checks", "result_acknowledgements", "shared_findings"},
	}
}

// run executes one tool call made of one program.
func (h *writableRecordsHost) run(op string, specs map[string]recordrelations.WriteSpec, args ...string) (Result, string, error) {
	return h.runWith(op, h.requests(specs), args...)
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

func executeAll(conn *Reader, sql string) ([][]any, error) {
	cur, err := conn.Execute(sql, Parameters{})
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
	records := h.requests(recordcommitstest.Specs()).Begin("call")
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

func TestRecordsTransactionShellRunAutocommitAndAttachedRecords(t *testing.T) {
	h := newRecordsHost(t)
	specs := recordcommitstest.Specs()
	res, out, err := h.run("direct", specs, recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('auto1', 'b1'); SELECT finding_id, summary FROM shared_findings")
	testutil.FailErr(t, "direct write", err)
	if out != "id-1|auto1" || len(res.Records) != 1 || !res.Records[0].Changed() || res.Confirmed() != 1 {
		t.Fatalf("stdout=%q records=%+v", out, res.Records)
	}

	h.forceReadOnlyMain = true
	_, _, err = h.run("attached", specs, mainPath, "ATTACH '"+recordsPath+"' AS records; INSERT INTO records.shared_findings(summary, body) VALUES ('attached1', 'b2')")
	testutil.FailErr(t, "attached write", err)
	if got := h.bench.Effects(recordcommitstest.Findings, "attached"); !slices.Equal(got, []string{"attached1"}) {
		t.Fatalf("attached write applied %v", got)
	}
	if _, _, err := h.run("root", specs, mainPath, "CREATE TABLE main.should_fail(x INT)"); Kind(err) != ReadOnly {
		t.Fatalf("root write in a read-only session: %q %v", Kind(err), err)
	}
	if _, _, err := h.runWith("ask", nil, recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('no', 'no')"); Kind(err) != RecordsReadOnly {
		t.Fatalf("write without record requests: %q %v", Kind(err), err)
	}
}

func TestRecordsTransactionSharedRefusals(t *testing.T) {
	h := newRecordsHost(t)
	runSQL := func(spec recordrelations.WriteSpec, sql string) error {
		_, _, err := h.run("refusal-op", map[string]recordrelations.WriteSpec{"shared_findings": spec}, recordsPath, sql)
		return err
	}

	base := recordcommitstest.Specs()["shared_findings"]

	for _, tc := range []struct {
		name    string
		spec    recordrelations.WriteSpec
		sql     string
		wantCol string
	}{
		{"insert_host_col", base, "INSERT INTO shared_findings(finding_id, summary, body) VALUES (NULL, 's', 'b')", "finding_id"},
		{"insert_host_seq", base, "INSERT INTO shared_findings(seq, summary, body) VALUES (1, 's', 'b')", "seq"},
		{"insert_positional", base, "INSERT INTO shared_findings VALUES ('x', 1, NULL, NULL, 's', 'b', NULL, 'now')", "finding_id"},
		{"insert_rowid", base, "INSERT INTO shared_findings(rowid, summary, body) VALUES (1, 's', 'b')", "rowid"},
		{"insert_oid", base, "INSERT INTO shared_findings(oid, summary, body) VALUES (1, 's', 'b')", "oid"},
		{"insert__rowid_", base, "INSERT INTO shared_findings(_rowid_, summary, body) VALUES (1, 's', 'b')", "_rowid_"},
		{"update_host_col", recordrelations.WriteSpec{
			Relation:    recordrelations.SharedFindings,
			Forms:       []recordrelations.WriteForm{recordrelations.WriteFormInsert, recordrelations.WriteFormUpdate},
			HostColumns: []string{"finding_id", "seq"},
		}, "UPDATE shared_findings SET seq = 9", "seq"},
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

	immutableSpec := recordcommitstest.Specs()["shared_findings"]
	immutableSpec.ImmutableRows = true

	for _, tc := range []struct {
		name        string
		spec        recordrelations.WriteSpec
		sql         string
		wantReason  string
		wantTrigger string
	}{
		{"delete_permanent", base, "DELETE FROM shared_findings", admit.ReasonRowsArePermanent, ""},
		{"update_insert_only_permanent", base, "UPDATE shared_findings SET summary = 'x'", admit.ReasonRowsArePermanent, ""},
		{"update_check_immutable", immutableSpec, "UPDATE shared_findings SET summary = 'x'", admit.ReasonCheckImmutable, ""},
		{"insert_or_replace", base, "INSERT OR REPLACE INTO shared_findings(summary, body) VALUES ('s', 'b')", admit.ReasonConflictClause, ""},
		{"insert_or_ignore", base, "INSERT OR IGNORE INTO shared_findings(summary, body) VALUES ('s', 'b')", admit.ReasonConflictClause, ""},
		{"replace_into", base, "REPLACE INTO shared_findings(summary, body) VALUES ('s', 'b')", admit.ReasonConflictClause, ""},
		{"upsert_on_conflict", base, "INSERT INTO shared_findings(summary, body) VALUES ('s', 'b') ON CONFLICT DO NOTHING", admit.ReasonConflictClause, ""},
		{"ddl_create_table_records", base, "CREATE TABLE main.extra(x INT)", admit.ReasonSchemaProtected, ""},
		{"ddl_drop_record_table", base, "DROP TABLE shared_findings", admit.ReasonSchemaProtected, ""},
		{"ddl_alter_record_table", base, "ALTER TABLE shared_findings ADD COLUMN z TEXT", admit.ReasonSchemaProtected, ""},
		{"name_reserved_temp_table", base, "CREATE TEMP TABLE plan(id INT)", admit.ReasonNameReserved, ""},
		{"name_reserved_temp_view", base, "CREATE TEMP VIEW plan_checks AS SELECT 1", admit.ReasonNameReserved, ""},
		{"name_reserved_temp_trigger", base, "CREATE TEMP TABLE t(x INT); CREATE TEMP TRIGGER result_acknowledgements AFTER INSERT ON t BEGIN SELECT 1; END", admit.ReasonNameReserved, ""},
		{"trigger_writes_request_table", base, "CREATE TEMP TABLE t(x TEXT); CREATE TEMP TRIGGER sneak AFTER INSERT ON t BEGIN INSERT INTO shared_findings(summary, body) VALUES (NEW.x, 'b'); END; INSERT INTO t VALUES ('hi')", admit.ReasonSchemaProtected, "sneak"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := runSQL(tc.spec, tc.sql)
			if Kind(err) != PlanInvalid {
				t.Fatalf("got kind=%q err=%v, want PlanInvalid", Kind(err), err)
			}
			inv, ok := PlanInvalidRefusal(err)
			if !ok || inv.Reason != tc.wantReason {
				t.Fatalf("PlanInvalidRefusal=%+v ok=%v, want reason=%s", inv, ok, tc.wantReason)
			}
			if tc.wantTrigger != "" && inv.Trigger != tc.wantTrigger {
				t.Fatalf("Trigger=%q, want %q", inv.Trigger, tc.wantTrigger)
			}
		})
	}

	if err := runSQL(base, "CREATE TEMP TABLE t1(x TEXT); CREATE TEMP TABLE t2(x TEXT); CREATE TEMP TRIGGER ok_trig AFTER INSERT ON t1 BEGIN INSERT INTO t2 VALUES (NEW.x); END; INSERT INTO t1 VALUES ('ok')"); err != nil {
		t.Fatalf("TEMP trigger to TEMP table failed: %v", err)
	}
}

func TestRecordsTransactionCopyRefusalDiscardsOpenTxPreservesPriorCommit(t *testing.T) {
	h := newRecordsHost(t)
	conn := h.session(t, "op", h.requests(recordcommitstest.Specs()).Begin("call"))
	defer func() { testutil.FailErr(t, "close", conn.Close()) }()
	for _, sql := range []string{
		"INSERT INTO shared_findings(summary, body) VALUES ('before', 'b1')",
		"BEGIN",
		"INSERT INTO shared_findings(summary, body) VALUES ('uncommitted', 'b2')",
		"SELECT body FROM messages",
	} {
		_, err := executeAll(conn, sql)
		testutil.FailErr(t, sql, err)
	}
	if _, err := executeAll(conn, "INSERT INTO shared_findings(summary, body) VALUES ('leaked', 'b3')"); Kind(err) != RecordsCopyRefused {
		t.Fatalf("write after a protected read: %q %v", Kind(err), err)
	}
	if got := h.bench.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, []string{"before"}) {
		t.Fatalf("applied %v, want only the earlier commit", got)
	}
}

// End-of-call requests wait for the end of the call, through a later error and
// through every connection the call opens, and then run once in commit order.
func TestRecordsTransactionEndOfCallRequestsWaitForTheCall(t *testing.T) {
	h := newRecordsHost(t)
	specs := recordcommitstest.Specs()
	res, _, err := h.run("mixed", specs, recordsPath,
		"BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('c1', 'b1'); INSERT INTO host_resources(name) VALUES ('d1'); COMMIT; "+
			"INSERT INTO host_resources(name) VALUES ('d2'); "+
			"BEGIN; INSERT INTO host_resources(name) VALUES ('rolled-back'); ROLLBACK; DELETE FROM shared_findings")
	if Kind(err) != PlanInvalid || len(res.Records) != 2 {
		t.Fatalf("trailing refusal: %q %v records=%+v", Kind(err), err, res.Records)
	}
	if got := h.bench.Effects(recordcommitstest.Resources, "mixed"); !slices.Equal(got, []string{"d1", "d2"}) {
		t.Fatalf("end-of-call effects %v", got)
	}

	records := h.requests(specs).Begin("guest")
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
	edit := recordcommitstest.Specs()["shared_findings"]
	edit.PermanentRows = false
	edit.Forms = append(edit.Forms, recordrelations.WriteFormUpdate, recordrelations.WriteFormDelete)
	specs := map[string]recordrelations.WriteSpec{"shared_findings": edit}
	effects := func(want ...string) {
		t.Helper()
		if got := h.bench.Effects(recordcommitstest.Findings, ""); !slices.Equal(got, want) {
			t.Fatalf("applied %v, want %v", got, want)
		}
	}

	_, _, err := h.run("insert", specs, recordsPath, "INSERT INTO shared_findings(summary, body, ref) VALUES ('v1', 'b1', 'r1')")
	testutil.FailErr(t, "insert", err)
	// An explicit NULL is a value, on update as on insert.
	_, out, err := h.run("update", specs, recordsPath, "BEGIN; UPDATE shared_findings SET summary='v2', ref=NULL WHERE finding_id='id-1'; SELECT summary, ref IS NULL FROM shared_findings; COMMIT")
	testutil.FailErr(t, "update", err)
	if out != "v2|1" {
		t.Fatalf("staged update reads back %q", out)
	}
	_, out, err = h.run("read", specs, recordsPath, "SELECT summary, body, ref IS NULL FROM shared_findings")
	testutil.FailErr(t, "read", err)
	if out != "v2|b1|1" {
		t.Fatalf("saved update reads back %q", out)
	}
	_, _, err = h.run("delete", specs, recordsPath, "DELETE FROM shared_findings WHERE finding_id='id-1'")
	testutil.FailErr(t, "delete", err)
	effects("v1", "v2", "v2")

	declined := h.requests(specs)
	declined.Approve = func(context.Context, []recordrelations.WriteRequest) error {
		return fmt.Errorf("%w: declined", ErrReviewDenied)
	}
	if _, _, err := h.runWith("declined", declined, recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('declined', 'b')"); Kind(err) != ReviewDenied {
		t.Fatalf("declined write: %q %v", Kind(err), err)
	}
	if n := h.bench.Records("declined"); n != 0 {
		t.Fatalf("a declined write left %d records", n)
	}
	// A write names the call that asked for it.
	records := h.requests(specs).Begin("")
	if _, err := Run(t.Context(), Invocation{Args: []string{recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('no call', 'b')"}, Broker: h, Budget: h.testHost, OperationID: "no-call", Records: records}); Kind(err) != Admission {
		t.Fatalf("write without a tool call: %q %v", Kind(err), err)
	}

	stagedOnly := recordcommitstest.Specs()["shared_findings"]
	stagedOnly.ReadBackStagedOnly = true
	_, _, err = h.run("existing", specs, recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('existing', 'b')")
	testutil.FailErr(t, "existing", err)
	_, out, err = h.run("staged-only", map[string]recordrelations.WriteSpec{"shared_findings": stagedOnly}, recordsPath, "BEGIN; INSERT INTO shared_findings(summary, body) VALUES ('new-only', 'b'); SELECT summary FROM shared_findings; ROLLBACK")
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
	res, _, err := h.run("refused", recordcommitstest.Specs(), recordsPath,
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
	_, _, err := h.run("op", recordcommitstest.Specs(), recordsPath, insert)
	testutil.FailErr(t, "first run", err)
	if _, _, err := h.run("op", recordcommitstest.Specs(), recordsPath, insert); Kind(err) != Stale {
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
	specs := recordcommitstest.Specs()
	specs["shared_findings"].Defaults["ref"] = "default"
	refs := map[any]any{}
	h.bench.Refuse = func(_ string, requests []recordrelations.WriteRequest) error {
		for _, r := range requests {
			refs[r.Values["summary"]] = r.Values["ref"]
		}
		return nil
	}
	_, _, err := h.run("null", specs, recordsPath, "INSERT INTO shared_findings(summary, body) VALUES ('omitted', 'b'); INSERT INTO shared_findings(summary, body, ref) VALUES ('null', 'b', NULL)")
	testutil.FailErr(t, "insert", err)
	if len(refs) != 2 || refs["omitted"] != "default" || refs["null"] != nil {
		t.Fatalf("refs %v", refs)
	}
	if _, _, err := h.run("required", specs, recordsPath, "INSERT INTO host_resources(name, kind) VALUES ('no kind', NULL)"); err == nil || h.bench.Records("required") != 0 {
		t.Fatalf("NULL in a required column: %v with %d records", err, h.bench.Records("required"))
	}
}

package shell

import (
	"context"
	"io"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

func statementReads(t *testing.T, readers *recordrelations.Readers, args ...string) []api.CommandDatabaseStatement {
	t.Helper()
	h := creditRecordsHost{testHost: graphHost(t), readers: readers}
	h.records = readers
	res, err := Run(t.Context(), Invocation{
		Args: args, Broker: h, Budget: h, OperationID: "reads",
		Stdout: io.Discard, Stderr: io.Discard,
	})
	testutil.FailErr(t, "run statements", err)
	reads := res.Reads()
	if len(reads.Statements) == 0 {
		t.Fatalf("no statement was recorded: %+v", res)
	}
	return reads.Statements
}

// Each statement keeps its own facts, so what one read or lacked never speaks
// for another.
func TestStatementReadsNameTheirOwnRelations(t *testing.T) {
	credited := api.CommandDatabaseStatement{Relations: []string{"messages"}, Rows: 2}
	observations := func(rows int, reshaped, limited bool) []api.CommandDatabaseStatement {
		return []api.CommandDatabaseStatement{{Relations: []string{"observations"}, Rows: rows, Reshaped: reshaped, Limited: limited}}
	}
	for _, tc := range []struct {
		name string
		sql  string
		want []api.CommandDatabaseStatement
	}{
		{"plain read", "SELECT message_id, body FROM messages", []api.CommandDatabaseStatement{credited}},
		{"two statements", "SELECT message_id, body FROM messages; SELECT handle_id FROM observations", []api.CommandDatabaseStatement{credited, {Relations: []string{"observations"}, Rows: 2}}},
		{"aggregate", "SELECT count(*) FROM observations", observations(1, true, false)},
		{"asked only in a condition", "SELECT 1 WHERE (SELECT count(handle_id) FROM observations) = 2", observations(1, true, false)},
		{"asked only in an expression", "SELECT (SELECT handle_id FROM observations)", observations(1, true, false)},
		{"asked only in an order", "SELECT 1 ORDER BY (SELECT handle_id FROM observations)", observations(1, true, false)},
		{"supplies the rows and a condition", "SELECT handle_id FROM observations WHERE handle_id = (SELECT max(handle_id) FROM observations)", observations(1, false, false)},
		{"joined with itself", "SELECT a.handle_id FROM observations a, observations b", observations(4, true, false)},
		{"limited", "SELECT handle_id FROM observations LIMIT 1", observations(1, false, true)},
		{"limited to nothing", "SELECT handle_id FROM observations LIMIT 5 OFFSET 9", observations(0, false, true)},
		{"limited in a derived table", "SELECT handle_id FROM (SELECT handle_id FROM observations LIMIT 1)", observations(1, false, true)},
		{"limited only in a condition", "SELECT handle_id FROM observations WHERE handle_id = (SELECT handle_id FROM observations LIMIT 1)", observations(1, false, false)},
		{"join of two relations", "SELECT o.handle_id, l.line_no FROM observations o JOIN observation_lines l ON l.handle_id = o.handle_id", []api.CommandDatabaseStatement{{Relations: []string{"observation_lines", "observations"}, Reshaped: true, Uncredited: []api.CommandRelationGap{{Relation: "observation_lines", Reason: UncreditedTransformed}}, Rows: 1}}},
		{"other table", "CREATE TEMP TABLE mine(id TEXT); INSERT INTO mine VALUES('m1'); SELECT m.message_id, m.body FROM messages m JOIN mine ON mine.id = m.message_id", nil},
		{"no table", "SELECT 1", []api.CommandDatabaseStatement{{Reshaped: true, Rows: 1}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := statementReads(t, seededRecordReaders(), recordsPath, tc.sql)
			if tc.want == nil {
				last := got[len(got)-1]
				if !last.OtherTables || !reflect.DeepEqual(last.Relations, []string{"messages"}) {
					t.Fatalf("mixed read = %+v", last)
				}
				return
			}
			for i := range tc.want {
				tc.want[i].Index = i + 1
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("reads = %+v\nwant  %+v", got, tc.want)
			}
		})
	}
}

func scanTotalsReaders(whole int64, incomplete ...recordrelations.Incomplete) *recordrelations.Readers {
	text := func(s string) *string { return &s }
	level := func(l api.FindingLevel) *api.FindingLevel { return &l }
	status := func(s api.CodeScanStatus) *api.CodeScanStatus { return &s }
	return &recordrelations.Readers{
		ScanTotals: func(context.Context, recordrelations.Request) ([]recordrelations.ScanTotalsRow, []recordrelations.Incomplete, error) {
			return []recordrelations.ScanTotalsRow{
				{Scanner: text("gosec"), Severity: level(api.FindingLevelCritical), State: status(api.CodeScanStatusComplete), FindingCount: 1, ScopeComplete: 1},
				{Scanner: text("gosec"), Severity: level(api.FindingLevelHigh), State: status(api.CodeScanStatusComplete), FindingCount: 2, ScopeComplete: whole},
			}, incomplete, nil
		},
	}
}

// A total is stated only by rows that all say they count their whole scope.
func TestStatementTotalsNeedEveryRowWhole(t *testing.T) {
	const sql = "SELECT scan_id, scanner, severity, state, finding_count, scope_complete FROM scan_totals('scan-1')"
	if got := statementReads(t, scanTotalsReaders(1), mainPath, sql)[0].Totals; !reflect.DeepEqual(got, map[string]int64{"critical": 1, "high": 2}) {
		t.Fatalf("whole totals = %v", got)
	}
	if got := statementReads(t, scanTotalsReaders(0), mainPath, sql)[0].Totals; got != nil {
		t.Errorf("a subtotal was stated as a total: %v", got)
	}
	if got := statementReads(t, scanTotalsReaders(1), mainPath, "SELECT scan_id, scanner, severity, state, finding_count FROM scan_totals('scan-1')")[0].Totals; got != nil {
		t.Errorf("a total was stated without its scope: %v", got)
	}
}

// A partial read stays partial on its receipt, and its neighbour stays whole.
func TestStatementReadsKeepPartialness(t *testing.T) {
	readers := seededRecordReaders()
	messages := readers.Messages
	readers.Messages = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.MessagesRow, []recordrelations.Incomplete, error) {
		rows, _, err := messages(ctx, req)
		return rows, []recordrelations.Incomplete{{Reason: recordrelations.ReasonNotRetained, Subject: "older", Count: 3}}, err
	}
	got := statementReads(t, readers, recordsPath, "SELECT message_id, body FROM messages; SELECT handle_id FROM observations")
	if want := []api.CommandRelationGap{{Relation: "messages", Reason: string(recordrelations.ReasonNotRetained), Count: 3}}; !reflect.DeepEqual(got[0].Missing, want) {
		t.Fatalf("missing = %+v, want %+v", got[0].Missing, want)
	}
	if len(got) == 2 && toolcontract.PartialRead(got[1]) {
		t.Fatalf("a whole statement was marked partial: %+v", got[1])
	}
}

package invocation_test

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// settleDatabaseRead settles the fixture's child as one sqlite3 execution.
func settleDatabaseRead(t *testing.T, f programReceiptFixture, result toolcontract.ProducerResult) string {
	t.Helper()
	child := f.child(t)
	f.start(t, child)
	id := child.Invocation().Identity.ExecutionID
	_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_program_executions SET operation_id='sqlite3',native_command='sqlite3',owner='' WHERE id=?`, id)
	testutil.FailErr(t, "make the child a database read", err)
	testutil.FailErr(t, "settle database read", f.recorder.SettleChild(t.Context(), id, toolcontract.ProgramChildSettlement{Result: result, OwnerInvoked: true, DetailReference: "output:done"}))
	return id
}

func onlyActivity(t *testing.T, f programReceiptFixture) wire.CommandActivity {
	t.Helper()
	summary, err := f.recorder.ActivitySummary(t.Context(), f.session, f.program)
	testutil.FailErr(t, "read activity summary", err)
	if len(summary.Activities) != 1 {
		t.Fatalf("activities = %+v", summary.Activities)
	}
	return summary.Activities[0]
}

func databaseResult(certainty toolcontract.EffectCertainty, statements ...wire.CommandDatabaseStatement) toolcontract.ProducerResult {
	reads := &wire.CommandDatabaseReads{Statements: append([]wire.CommandDatabaseStatement{}, statements...)}
	return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: certainty, DatabaseReads: reads}
}

// A settled record read has its reader's card. Everything else a database
// command does stays a command, and only a complete read states a number.
func TestDatabaseReadCardFollowsItsStatements(t *testing.T) {
	read := wire.CommandDatabaseStatement{Index: 1, Relations: []string{"observations"}, Rows: 3}
	partial, joined := read, read
	partial.Missing = []wire.CommandRelationGap{{Relation: "observations", Reason: "shallow_history"}}
	joined.OtherTables = true
	stopped := databaseResult(toolcontract.EffectNone, read)
	stopped.Status = 1
	recall := toolpresentation.Label("recall")
	for _, tc := range []struct {
		name   string
		result toolcontract.ProducerResult
		label  string
		found  int
	}{
		{"complete read", databaseResult(toolcontract.EffectNone, read), recall, 3},
		{"stopped after a complete statement", stopped, recall, -1},
		{"partial read", databaseResult(toolcontract.EffectNone, partial), recall, -1},
		{"joined with another table", databaseResult(toolcontract.EffectNone, joined), "Run SQL", -1},
		{"read that also wrote", databaseResult(toolcontract.EffectCompleted, read), "Run SQL", -1},
		{"nothing completed", databaseResult(toolcontract.EffectNone), "Run SQL", -1},
		{"not recorded", toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, "Run SQL", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgramReceiptFixture(t)
			id := settleDatabaseRead(t, f, tc.result)
			got := onlyActivity(t, f)
			found := -1
			if got.Found != nil {
				found = got.Found.Count
			}
			if got.Label != tc.label || found != tc.found {
				t.Errorf("card = %q found %d, want %q found %d", got.Label, found, tc.label, tc.found)
			}
			page, err := f.recorder.ReadProgramPage(t.Context(), f.session, f.program, "", 10)
			testutil.FailErr(t, "read receipt page", err)
			at := slices.IndexFunc(page.Executions, func(e wire.CommandExecutionReceipt) bool { return e.ID == id })
			if at < 0 || !reflect.DeepEqual(page.Executions[at].DatabaseReads, tc.result.DatabaseReads) {
				t.Errorf("receipt lost what the statements read: %+v", page.Executions)
			}
		})
	}
}

// Repetitions share a card only when all of them read the same kind of record,
// and no single number speaks for them.
func TestRepeatedDatabaseReadsAllDecideTheCard(t *testing.T) {
	for other, label := range map[string]string{
		`{"statements":[{"index":1,"relations":["messages"],"rows":1}]}`:                     toolpresentation.Label("recall"),
		`{"statements":[{"index":1,"relations":["messages"],"other_tables":true,"rows":1}]}`: "Run SQL",
		`{"statements":[]}`: "Run SQL",
		``:                  "Run SQL",
	} {
		f := newProgramReceiptFixture(t)
		id := settleDatabaseRead(t, f, databaseResult(toolcontract.EffectNone, wire.CommandDatabaseStatement{Index: 1, Relations: []string{"observations"}, Rows: 3}))
		repeatExecutions(t, f, id, 2)
		_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_program_executions SET statements_json=? WHERE id='repeat-2'`, other)
		testutil.FailErr(t, "record the other repetition", err)
		if got := onlyActivity(t, f); got.Label != label || got.Found != nil {
			t.Errorf("with %q the card is %q, found %+v; want %q without a number", other, got.Label, got.Found, label)
		}
	}
}

// The receipt document of a scope lists every range credited to its own
// executions, at every page boundary, and none of another activity.
func TestReceiptDocumentListsTheCreditedRangesOfItsScope(t *testing.T) {
	f := newProgramReceiptFixture(t)
	quota := &outputQuota{}
	store := f.recorder.ProgramBlobStore(t.Context(), blobstore.Store{Root: t.TempDir(), Dir: tooloutput.ToolOutputSpillDir})
	lifetime, err := invocation.NewProgramOutputRetention(t.Context(), f.recorder, store, f.session, "", quota)
	testutil.FailErr(t, "admit output lifetime", err)
	read, write := f.child(t).Invocation().Identity.ExecutionID, f.childFor(t, "write").Invocation().Identity.ExecutionID
	attachStream(t, f, lifetime, store, quota, read, "stdout", "output:read", "a\nb\nc\n", 64)
	attachStream(t, f, lifetime, store, quota, write, "stdout", "output:write", "d\ne\nf\n", 64)
	var whole []string
	byReference := map[string][]string{}
	for i := range 6 {
		reference, at := []string{"output:read", "output:write"}[i%2], i/2
		source := fmt.Sprintf("record:messages/m%d", i)
		whole, byReference[reference] = append(whole, source), append(byReference[reference], source)
		mapping, err := json.Marshal([]toolcontract.StreamSourceMapping{{Source: toolcontract.SourcePin{SourceID: source}, OutputStartByte: int64(2 * at), OutputEndByte: int64(2*at + 1)}})
		testutil.FailErr(t, "encode mapping", err)
		_, err = f.database.ExecContext(t.Context(), `INSERT INTO invocation_program_deliveries(id,output_id,response_id,delivery_id,start_byte,end_byte,source_owner_ref,mappings_json,created_at) SELECT ?,id,'response',?,?,?,'evidence:1',?,'2026-12-24T00:00:00Z' FROM invocation_program_outputs WHERE program_id=? AND reference=?`, uuid.NewString(), source, 2*at, 2*at+1, string(mapping), f.program, reference)
		testutil.FailErr(t, "record delivery", err)
	}
	reads, writes := invocation.ReceiptScope{ProgramID: f.program, ActivityID: read}, invocation.ReceiptScope{ProgramID: f.program, ActivityID: write}
	for name, tc := range map[string]struct {
		scopes []invocation.ReceiptScope
		want   []string
	}{
		"whole program":  {[]invocation.ReceiptScope{{ProgramID: f.program}}, whole},
		"one activity":   {[]invocation.ReceiptScope{writes}, byReference["output:write"]},
		"two activities": {[]invocation.ReceiptScope{reads, writes}, slices.Concat(byReference["output:read"], byReference["output:write"])},
	} {
		for _, limit := range []int{1, 2, 64} {
			if got := creditedSources(t, f, tc.scopes, limit); !slices.Equal(got, tc.want) {
				t.Errorf("%s: pages of %d rows credit %q, want %q", name, limit, got, tc.want)
			}
		}
	}
}

// creditedSources reads a receipt in pages of limit rows.
func creditedSources(t *testing.T, f programReceiptFixture, scopes []invocation.ReceiptScope, limit int) (got []string) {
	t.Helper()
	for offset, complete := 0, false; !complete; {
		page := readReceipt(t, f, scopes, offset, limit)
		for _, row := range page.Rows {
			var record struct {
				Type     string `json:"type"`
				Credited struct {
					SourceID string `json:"source_id"`
				} `json:"credited"`
			}
			testutil.FailErr(t, "decode record", json.Unmarshal([]byte(row.Text), &record))
			if record.Type == "credited" {
				got = append(got, record.Credited.SourceID)
			}
		}
		offset, complete = page.EndOffset, page.Complete
	}
	return got
}

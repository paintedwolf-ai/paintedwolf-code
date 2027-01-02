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
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// startDatabaseStep starts the fixture's child as one sqlite3 execution whose
// review names the database it opened.
func startDatabaseStep(t *testing.T, f programReceiptFixture, database recordrelations.Database) string {
	t.Helper()
	child := f.child(t)
	f.startReviewed(t, child, map[string]any{toolcontract.DatabaseArgument: string(database)})
	id := child.Invocation().Identity.ExecutionID
	_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_program_executions SET operation_id='sqlite3',native_command='sqlite3',owner='' WHERE id=?`, id)
	testutil.FailErr(t, "make the child a database step", err)
	return id
}

func settleDatabaseStep(t *testing.T, f programReceiptFixture, id string, result toolcontract.ProducerResult) {
	t.Helper()
	testutil.FailErr(t, "settle database step", f.recorder.SettleChild(t.Context(), id, toolcontract.ProgramChildSettlement{Result: result, OwnerInvoked: true, DetailReference: "output:done"}))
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

// A step on one of the host's databases is named by what it asked for, from
// before it runs until it settled, and only a complete read states a number.
func TestDatabaseStepIsNamedByItsStatements(t *testing.T) {
	records := recordrelations.RecordsDatabase
	general := func(d recordrelations.Database) string { return recordrelations.UseLabel(d).Label }
	changed := func(d recordrelations.Database) string { return recordrelations.ChangeLabel(d, nil).Label }
	relationLabel := func(name string) string {
		relation, ok := recordrelations.Lookup(name)
		if !ok {
			t.Fatalf("no relation %s", name)
		}
		return relation.Label
	}
	read := wire.CommandDatabaseStatement{Index: 1, Relations: []string{"observations"}, Rows: 3}
	plan := wire.CommandDatabaseStatement{Index: 2, Relations: []string{"plan"}, Rows: 1}
	partial, joined := read, read
	partial.Missing = []wire.CommandRelationGap{{Relation: "observations", Reason: "shallow_history"}}
	joined.OtherTables = true
	stopped := databaseResult(toolcontract.EffectNone, read)
	stopped.Status = 1
	asked := func(certainty toolcontract.EffectCertainty, writes ...wire.CommandDatabaseWrite) toolcontract.ProducerResult {
		out := databaseResult(certainty, read)
		out.DatabaseReads.Writes = writes
		return out
	}
	insert := wire.CommandDatabaseWrite{Operation: "plan.insert", Rows: 1}
	insertLabel := recordrelations.ChangeLabel(records, []wire.CommandDatabaseWrite{insert}).Label
	mixed := recordrelations.ReadLabel(records, []string{"observations", "plan"}).Label
	for _, tc := range []struct {
		name     string
		database recordrelations.Database
		result   toolcontract.ProducerResult
		label    string
		found    int
	}{
		{"complete read", records, databaseResult(toolcontract.EffectNone, read), relationLabel("observations"), 3},
		{"stopped after a complete statement", records, stopped, relationLabel("observations"), -1},
		{"partial read", records, databaseResult(toolcontract.EffectNone, partial), relationLabel("observations"), -1},
		{"several relations", records, databaseResult(toolcontract.EffectNone, read, plan), mixed, -1},
		{"joined with another table", records, databaseResult(toolcontract.EffectNone, joined), mixed, -1},
		{"change", records, asked(toolcontract.EffectCompleted, insert), insertLabel, -1},
		{"refused change", records, asked(toolcontract.EffectNone, insert), insertLabel, -1},
		{"changes of two relations", records, asked(toolcontract.EffectCompleted, insert, wire.CommandDatabaseWrite{Operation: "notes.insert", Rows: 1}), changed(records), -1},
		{"change of other tables", recordrelations.RootDatabase, databaseResult(toolcontract.EffectCompleted, read), changed(recordrelations.RootDatabase), -1},
		{"nothing completed", records, databaseResult(toolcontract.EffectNone), general(records), -1},
		{"not recorded", records, toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, general(records), -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgramReceiptFixture(t)
			id := startDatabaseStep(t, f, tc.database)
			if got := onlyActivity(t, f); got.Label != general(tc.database) {
				t.Errorf("running step is called %q, want %q", got.Label, general(tc.database))
			}
			settleDatabaseStep(t, f, id, tc.result)
			got := onlyActivity(t, f)
			found := -1
			if got.Found != nil {
				found = got.Found.Count
			}
			if got.Label != tc.label || found != tc.found {
				t.Errorf("step = %q found %d, want %q found %d", got.Label, found, tc.label, tc.found)
			}
			page, err := f.recorder.ReadProgramPage(t.Context(), f.session, f.program, "", 10)
			testutil.FailErr(t, "read receipt page", err)
			at := slices.IndexFunc(page.Executions, func(e wire.CommandExecutionReceipt) bool { return e.ID == id })
			if at < 0 || !reflect.DeepEqual(page.Executions[at].DatabaseReads, tc.result.DatabaseReads) {
				t.Errorf("receipt lost what the statements did: %+v", page.Executions)
			}
		})
	}
}

// Repetitions are named by what all of them did, and no single number speaks
// for them. One that still runs does not take the name away.
func TestRepeatedDatabaseStepsAllDecideTheName(t *testing.T) {
	records := recordrelations.RecordsDatabase
	observations := recordrelations.ReadLabel(records, []string{"observations"}).Label
	several := recordrelations.ReadLabel(records, nil).Label
	general := recordrelations.UseLabel(records).Label
	for _, tc := range []struct {
		name, statements string
		settled          bool
		label            string
	}{
		{"same relation", `{"statements":[{"index":1,"relations":["observations"],"rows":1}]}`, true, observations},
		{"another relation", `{"statements":[{"index":1,"relations":["plan"],"rows":1}]}`, true, several},
		{"nothing completed", `{"statements":[]}`, true, general},
		{"not recorded", ``, true, general},
		{"still running", ``, false, observations},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgramReceiptFixture(t)
			id := startDatabaseStep(t, f, records)
			settleDatabaseStep(t, f, id, databaseResult(toolcontract.EffectNone, wire.CommandDatabaseStatement{Index: 1, Relations: []string{"observations"}, Rows: 3}))
			repeatExecutions(t, f, id, 2)
			_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_program_executions SET statements_json=?,settled_at=CASE WHEN ? THEN started_at END WHERE id='repeat-2'`, tc.statements, tc.settled)
			testutil.FailErr(t, "record the other repetition", err)
			if !tc.settled {
				_, err = f.database.ExecContext(t.Context(), `UPDATE invocation_program_executions SET state='running' WHERE id='repeat-2'`)
				testutil.FailErr(t, "leave the other repetition running", err)
			}
			if got := onlyActivity(t, f); got.Label != tc.label || got.Found != nil {
				t.Errorf("step is called %q, found %+v; want %q without a number", got.Label, got.Found, tc.label)
			}
		})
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

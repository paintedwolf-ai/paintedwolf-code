package invocation_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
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
		{"joined with another table", databaseResult(toolcontract.EffectNone, joined), "Run command", -1},
		{"read that also wrote", databaseResult(toolcontract.EffectCompleted, read), "Run command", -1},
		{"nothing completed", databaseResult(toolcontract.EffectNone), "Run command", -1},
		{"not recorded", toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, "Run command", -1},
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
		`{"statements":[{"index":1,"relations":["messages"],"other_tables":true,"rows":1}]}`: "Run command",
		``: "Run command",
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

// The receipt document lists every credited range of a read, at every page
// boundary.
func TestReceiptDocumentListsEveryCreditedRange(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	quota := &outputQuota{}
	store := f.recorder.ProgramBlobStore(t.Context(), blobstore.Store{Root: t.TempDir(), Dir: tooloutput.ToolOutputSpillDir})
	lifetime, err := invocation.NewProgramOutputRetention(t.Context(), f.recorder, store, f.session, quota)
	testutil.FailErr(t, "admit output lifetime", err)
	testutil.FailErr(t, "restore empty output set", lifetime.Restore(t.Context()))
	spill, err := tooloutput.RetainScreenedStream(t.Context(), tooloutput.ScreenedReader(io.NopCloser(bytes.NewBufferString("a\nb\nc\n"))), tooloutput.StreamSpillOptions{Store: store, ClaimID: child.Invocation().Identity.ExecutionID, MaximumBytes: 1024, PreviewBytes: 64, Admission: quota, WorkingMemory: quota, RetainedState: quota})
	testutil.FailErr(t, "retain stream", err)
	_, err = lifetime.Attach(t.Context(), f.program, invocation.RetainedOutput{ExecutionID: child.Invocation().Identity.ExecutionID, Stream: "stdout", Reference: "output:rows", Complete: true}, spill)
	testutil.FailErr(t, "attach stream", err)
	var want []string
	for i := range 3 {
		source := fmt.Sprintf("record:messages/m%d", i)
		want = append(want, source)
		mapping, err := json.Marshal([]toolcontract.StreamSourceMapping{{Source: toolcontract.SourcePin{SourceID: source}, OutputStartByte: int64(2 * i), OutputEndByte: int64(2*i + 1)}})
		testutil.FailErr(t, "encode mapping", err)
		_, err = f.database.ExecContext(t.Context(), `INSERT INTO invocation_program_deliveries(id,output_id,response_id,delivery_id,start_byte,end_byte,source_owner_ref,mappings_json,created_at) SELECT ?,id,'response',?,?,?,'evidence:1',?,'2026-12-24T00:00:00Z' FROM invocation_program_outputs WHERE program_id=? AND reference='output:rows'`, uuid.NewString(), source, 2*i, 2*i+1, string(mapping), f.program)
		testutil.FailErr(t, "record delivery", err)
	}
	for _, limit := range []int{1, 2, 64} {
		var got []string
		for offset, complete := 0, false; !complete; {
			page := readReceipt(t, f, []invocation.ReceiptScope{{ProgramID: f.program}}, offset, limit)
			for _, row := range page.Rows {
				var record struct {
					Type     string                    `json:"type"`
					Credited wire.CommandCreditedRange `json:"credited"`
				}
				testutil.FailErr(t, "decode record", json.Unmarshal([]byte(row.Text), &record))
				if record.Type == "credited" {
					got = append(got, record.Credited.SourceID)
				}
			}
			offset, complete = page.EndOffset, page.Complete
		}
		if !slices.Equal(got, want) {
			t.Errorf("pages of %d rows credit %q, want %q", limit, got, want)
		}
	}
}

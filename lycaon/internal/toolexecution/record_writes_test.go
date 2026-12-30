package toolexecution

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func recordCall(writes RecordWrites) (tools.ToolContext, *Records) {
	records := &Records{}
	writes.Store = &recordcommits.Store{}
	records.SetWrites(writes)
	return tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}, records
}

// A call that changes the plan by rows reports what update_progress reports for
// the same change: work moved on, or an item was completed. Rows of other
// relations say nothing about the plan, whatever became of them.
func TestACommitTellsItsCallWhatItDidToThePlan(t *testing.T) {
	relations := []recordrelations.Name{recordrelations.Plan, recordrelations.ResultAcknowledgements, recordrelations.SharedFindings}
	for outcome, want := range map[progress.WriteOutcome]struct{ advanced, completed bool }{
		progress.WriteUnchanged:    {},
		progress.WriteAdded:        {},
		progress.WriteUpdated:      {},
		progress.WriteStateChanged: {advanced: true},
		progress.WriteAccounted:    {advanced: true},
		progress.WriteCompleted:    {advanced: true, completed: true},
	} {
		for _, relation := range relations {
			tc, records := recordCall(RecordWrites{})
			records.requests(tc).Applied(recordcommits.Record{CommitOutcome: &recordcommits.Outcome{
				Rows: []recordcommits.RowResult{{Relation: relation, Outcome: string(outcome)}},
			}})
			expected := want
			if relation == recordrelations.SharedFindings {
				expected.advanced, expected.completed = false, false
			}
			advanced := tc.Effects.Out.Facts.WorkflowAdvanced
			if got := advanced != nil && *advanced; got != expected.advanced {
				t.Errorf("%s %s: advanced = %t", relation, outcome, got)
			}
			if got := tc.Effects.Out.PlanItemCompleted(); got != expected.completed {
				t.Errorf("%s %s: completed = %t", relation, outcome, got)
			}
		}
	}
}

// A row's ID comes from the service that numbers its relation, for the session
// of the call. Every other relation gets a UUID.
func TestARowIsNumberedByTheServiceOfItsRelation(t *testing.T) {
	tc, records := recordCall(RecordWrites{Minters: map[recordrelations.Name]func(context.Context, string) (int64, error){
		recordrelations.Plan: func(_ context.Context, session string) (int64, error) { return int64(len(session)) + 6, nil },
	}})
	host := records.requests(tc)
	id, err := host.IDMinter(t.Context(), string(recordrelations.Plan), "id")
	testutil.FailErr(t, "number a plan row", err)
	if id != int64(7) {
		t.Errorf("a plan row is numbered %v", id)
	}
	id, err = host.IDMinter(t.Context(), string(recordrelations.SharedFindings), "id")
	testutil.FailErr(t, "number a finding", err)
	if text, _ := id.(string); uuid.Validate(text) != nil {
		t.Errorf("a finding is numbered %v", id)
	}
}

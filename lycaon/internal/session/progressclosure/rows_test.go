package progressclosure_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/planrows"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/testutil"
)

func acknowledgement(task string) recordrelations.WriteRequest {
	return recordrelations.WriteRequest{
		Relation: recordrelations.ResultAcknowledgements, Service: "acknowledgements", Op: recordrelations.RequestInsert, ID: task,
		Values: map[string]any{"task_id": task}, Settles: recordrelations.SettleCommit,
	}
}

func (f *ackFixture) commitRows(t *testing.T, op string, requests ...recordrelations.WriteRequest) (recordcommits.Record, error) {
	t.Helper()
	store := recordcommits.New(f.sqlDB, db.New(f.sqlDB), recordcommits.Options{Services: map[string]recordcommits.Service{
		"acknowledgements": &progressclosure.AcknowledgementRows{Closure: f.closure},
		"plan":             &planrows.Service{Plans: f.store},
	}})
	call := store.Begin("session", "call-"+op, "session")
	p, err := call.Propose(t.Context(), op, requests, map[string]recordcommits.Preparer{"plan": planrows.Preparer{TurnID: "turn"}})
	testutil.FailErr(t, "propose", err)
	record, err := call.Commit(t.Context(), p)
	_, endErr := call.End(t.Context())
	return record, errors.Join(err, record.Err(), endErr)
}

// A row accounts for a worker's result together with the plan change beside it,
// and accounting for it again changes nothing.
func TestAnAcknowledgementRowAccountsForAResultOnce(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t, progress.RowSpec{Label: "Deliver"})
	_, h1 := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	_, h2 := f.seedWorkerResult(t, "session", "docs", "child-2", "job-2")
	f.closure.Arm(t.Context(), "session", "job-1")
	f.closure.Arm(t.Context(), "session", "job-2")
	for i, changed := range []bool{true, false} {
		record, err := f.commitRows(t, fmt.Sprint("op", i), acknowledgement("job-1"))
		testutil.FailErr(t, "acknowledge", err)
		if rows := record.CommitOutcome.Rows; len(rows) != 1 || rows[0].Changed != changed {
			t.Fatalf("time %d: %+v", i+1, rows)
		}
		if got := unaccountedHandles(f.closure, "session"); !slices.Equal(got, []string{h2}) {
			t.Fatalf("still unaccounted %v, want [%s] without %s", got, h2, h1)
		}
	}
}

// A task without a result, or another session's, refuses the whole commit.
func TestAnUnknownResultRefusesTheWholeCommit(t *testing.T) {
	for _, task := range []string{"job-nowhere", "job-foreign"} {
		t.Run(task, func(t *testing.T) {
			f := newAckFixture(t)
			before := f.seedRows(t, progress.RowSpec{Label: "Deliver"})
			_, handle := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
			f.seedWorkerResult(t, "foreign", "foreigner", "child-foreign", "job-foreign")
			f.closure.Arm(t.Context(), "session", "job-1")
			id, err := f.store.MintItem(t.Context(), "session")
			testutil.FailErr(t, "number item", err)
			item := recordrelations.WriteRequest{
				Relation: recordrelations.Plan, Service: "plan", Op: recordrelations.RequestInsert, ID: id,
				Values: map[string]any{"id": id, "label": "must not stay", "state": "pending"}, Settles: recordrelations.SettleCommit,
			}
			_, err = f.commitRows(t, "op", acknowledgement("job-1"), item, acknowledgement(task))
			var refused *recordrelations.RequestInvalidError
			if !errors.As(err, &refused) || refused.RowID != task {
				t.Fatalf("refused with %v", err)
			}
			after, err := f.store.Snapshot(t.Context(), "session")
			testutil.FailErr(t, "read plan", err)
			if got := unaccountedHandles(f.closure, "session"); !slices.Equal(got, []string{handle}) || len(after.Rows) != len(before.Rows) {
				t.Fatalf("refused commit left plan %+v, unaccounted %v", after.Rows, got)
			}
		})
	}
}

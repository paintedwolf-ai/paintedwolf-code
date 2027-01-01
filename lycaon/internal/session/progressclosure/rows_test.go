package progressclosure_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/planrows"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/recordcommitstest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func acknowledgement(result string) recordrelations.WriteRequest {
	return recordrelations.WriteRequest{
		Relation: recordrelations.ResultAcknowledgements, Service: "acknowledgements", Op: recordrelations.RequestInsert, ID: result,
		Values: map[string]any{"result_ref": result}, Settles: recordrelations.SettleCommit,
	}
}

func (f *ackFixture) commitRows(t *testing.T, op string, requests ...recordrelations.WriteRequest) (recordcommits.Record, error) {
	t.Helper()
	store := recordcommits.New(f.sqlDB, db.New(f.sqlDB), recordcommits.Options{Services: map[string]recordcommits.Service{
		"acknowledgements": &progressclosure.AcknowledgementRows{Closure: f.closure},
		"plan":             &planrows.Service{Plans: f.store.SQLStore},
	}})
	call := store.Begin("session", "call-"+op, "session")
	p, err := call.Propose(t.Context(), op, requests, recordcommitstest.Admit(map[string]recordcommits.Preparer{
		"plan": planrows.Preparer{TurnID: "turn"}, "acknowledgements": progressclosure.AcknowledgementPreparer{Closure: f.closure, Database: f.sqlDB},
	}))
	if err != nil {
		_, endErr := call.End(t.Context())
		return recordcommits.Record{}, errors.Join(err, endErr)
	}
	record, err := call.Commit(t.Context(), p)
	_, endErr := call.End(t.Context())
	return record, errors.Join(err, record.Err(), endErr)
}

// A row accounts for a worker's result together with the plan change beside it,
// and accounting for it again changes nothing.
func TestAnAcknowledgementRowAccountsForAResultOnce(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t, progresstest.Item{Label: "Deliver"})
	_, h1 := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	_, h2 := f.seedWorkerResult(t, "session", "docs", "child-2", "job-2")
	f.closure.Arm(t.Context(), "session", "job-1")
	f.closure.Arm(t.Context(), "session", "job-2")
	for i, changed := range []bool{true, false} {
		record, err := f.commitRows(t, fmt.Sprint("op", i), acknowledgement("fixer#1"))
		testutil.FailErr(t, "acknowledge", err)
		if rows := record.CommitOutcome.Rows; len(rows) != 1 || rows[0].Changed != changed {
			t.Fatalf("time %d: %+v", i+1, rows)
		}
		if got := unaccountedHandles(f.closure, "session"); !slices.Equal(got, []string{h2}) {
			t.Fatalf("still unaccounted %v, want [%s] without %s", got, h2, h1)
		}
	}
}

// A handle without a result, or one of another session's, refuses the whole commit.
func TestAnUnknownResultRefusesTheWholeCommit(t *testing.T) {
	for _, result := range []string{"nowhere#1", "foreigner#1"} {
		t.Run(result, func(t *testing.T) {
			f := newAckFixture(t)
			before := f.seedRows(t, progresstest.Item{Label: "Deliver"})
			_, handle := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
			f.seedWorkerResult(t, "foreign", "foreigner", "child-foreign", "job-foreign")
			f.closure.Arm(t.Context(), "session", "job-1")
			id, err := f.store.MintItem(t.Context(), "session")
			testutil.FailErr(t, "number item", err)
			item := recordrelations.WriteRequest{
				Relation: recordrelations.Plan, Service: "plan", Op: recordrelations.RequestInsert, ID: id,
				Values: map[string]any{"id": id, "label": "must not stay", "state": "pending"}, Settles: recordrelations.SettleCommit,
			}
			_, err = f.commitRows(t, "op", acknowledgement("fixer#1"), item, acknowledgement(result))
			var refused *recordrelations.RequestInvalidError
			if !errors.As(err, &refused) || refused.RowID != result {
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

// Accounting for a result says that its worker stopped with work left,
// and accounts for nothing when that cannot be read.
func TestAnAcknowledgementRowKeepsThatItsWorkerStopped(t *testing.T) {
	f := newAckFixture(t)
	f.seedRows(t, progresstest.Item{Label: "Deliver"})
	_, stopped := f.seedWorkerResult(t, "session", "fixer", "child-1", "job-1")
	_, finished := f.seedWorkerResult(t, "session", "docs", "child-2", "job-2")
	f.closure.Arm(t.Context(), "session", "job-1")
	f.closure.Arm(t.Context(), "session", "job-2")

	unreadable := errors.New("the worker cannot be read")
	f.closure.SetStoppedWithWorkLeft(func(context.Context, workerrecords.Actor, string) (string, bool, error) { return "", false, unreadable })
	if _, err := f.commitRows(t, "unread", acknowledgement("fixer#1")); !errors.Is(err, unreadable) {
		t.Fatalf("acknowledged with an unreadable worker: %v", err)
	}
	if got := unaccountedHandles(f.closure, "session"); len(got) != 2 {
		t.Fatalf("still unaccounted %v, want %s and %s", got, stopped, finished)
	}

	f.closure.SetStoppedWithWorkLeft(func(_ context.Context, actor workerrecords.Actor, handle string) (string, bool, error) {
		if actor.SessionID != "session" || actor.Role != workerrecords.RoleCoordinator {
			return "", false, fmt.Errorf("asked as %+v", actor)
		}
		return map[string]string{stopped: "fixer", finished: "docs"}[handle], handle == stopped, nil
	})
	record, err := f.commitRows(t, "both", acknowledgement("fixer#1"), acknowledgement("docs#1"))
	testutil.FailErr(t, "acknowledge", err)
	rows := record.CommitOutcome.Rows
	var state api.ResultWorkerState
	testutil.FailErr(t, "decode the facts of the stopped worker's row", json.Unmarshal(rows[0].Facts, &state))
	if want := (api.ResultWorkerState{Worker: "fixer", WorkerStoppedWithWorkLeft: true}); state != want || rows[1].Facts != nil {
		t.Fatalf("rows state %+v and %s, want %+v and nothing", state, rows[1].Facts, want)
	}
}

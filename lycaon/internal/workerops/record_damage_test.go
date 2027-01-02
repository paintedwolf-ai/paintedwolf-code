package workerops_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/progressclosure"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDamagedWorkerInstructions(t *testing.T) {
	for _, tc := range []struct{ field, value string }{
		{"files", `{}`}, {"files", `["x",42]`}, {"files", `["x",null]`}, {"files", `[" "]`},
		{"criteria", `{}`}, {"criteria", `["x",42]`}, {"criteria", `["x",null]`}, {"criteria", `[" "]`},
		{"charter", `[]`}, {"charter", `{"goal":42}`}, {"charter", `{"goal":null}`},
		{"charter", `{"done_when":["x",null]}`}, {"charter", `{"constraints":{}}`},
	} {
		t.Run(tc.field+"/"+tc.value, func(t *testing.T) {
			ctx := t.Context()
			f := newFixture(t)
			healthy, err := f.records.CreateWorker(ctx, f.coord, op("peer"), workerrecords.WorkerSpec{Name: "peer", AgentType: "implementer", ScopeMode: "write", Files: []string{"good"}})
			testutil.FailErr(t, "create peer", err)
			f.job(t, "active", api.WorkerStatusRunning, "")
			_, err = f.records.AdmitRound(ctx, f.coord, op("active"), f.workerID, workerrecords.RoundSpec{JobID: "active", ExecutionTarget: "local"})
			testutil.FailErr(t, "start active round", err)
			_, err = f.db.ExecContext(ctx, "UPDATE workers SET "+tc.field+"_json=? WHERE id=?", tc.value, f.workerID)
			testutil.FailErr(t, "damage instructions", err)
			worker := workerrecords.Actor{SessionID: "child", Role: workerrecords.RoleWorker, PrincipalID: "child"}
			_, selfErr := f.records.Self(ctx, worker)
			_, resolveErr := f.records.Resolve(ctx, f.coord, "surveyor")
			_, byIDErr := f.records.Worker(ctx, f.coord, f.workerID)
			for _, err := range []error{selfErr, resolveErr, byIDErr} {
				var d *workerrecords.InstructionDamage
				if !errors.Is(err, db.ErrDamaged) || !errors.As(err, &d) || d.WorkerID != f.workerID || d.Field != tc.field {
					t.Errorf("read without damage: %v", err)
				}
			}
			workers, err := f.records.Workers(ctx, f.coord)
			testutil.FailErr(t, "list workers", err)
			if len(workers) != 2 {
				t.Fatalf("roster length=%d", len(workers))
			}
			for _, w := range workers {
				snap, err := f.svc.Reader.ReadBounded(ctx, f.coord, w, 1)
				testutil.FailErr(t, "read roster", err)
				switch w.ID {
				case healthy.WorkerID:
					if len(w.Files) != 1 || w.Files[0] != "good" || !snap.View.Admits(workerstate.OpInstruct) {
						t.Errorf("peer lost instructions: %+v", snap)
					}
				case f.workerID:
					if snap.View.State != api.WorkerStateWorking || snap.View.Reason != workerstate.ReasonUnreadable || len(snap.View.Ops) != 2 || !snap.View.Admits(workerstate.OpHistory) || !snap.View.Admits(workerstate.OpCancel) {
						t.Errorf("damaged state %+v", snap.View)
					}
				default:
					t.Fatalf("unknown worker %s", w.ID)
				}
			}
			_, err = f.instruct(t, "instruction", workerops.Instruction{Worker: "surveyor", Instructions: "inspect", Observed: onRound(1)}, f.enqueue("other"))
			var refused *workerops.Refusal
			if !errors.As(err, &refused) || refused.View.Reason != workerstate.ReasonUnreadable || len(f.enqueued) != 0 {
				t.Errorf("instruct error=%v enqueued=%d", err, len(f.enqueued))
			}
			history, err := f.svc.HistoryPaged(ctx, f.coord, "surveyor", workerops.HistoryQuery{})
			testutil.FailErr(t, "read damaged worker history", err)
			if len(history.Rounds) != 1 || history.Rounds[0].JobID != "active" {
				t.Fatalf("damaged worker history %+v", history.Rounds)
			}
			stop, err := f.stop(t, "stop", f.workerID, "", func(jobID string) { f.settle(t, jobID, "", "") })
			testutil.FailErr(t, "stop", err)
			if stop.JobID != "active" {
				t.Fatalf("stopped %q", stop.JobID)
			}
			f.job(t, "new", api.WorkerStatusPending, "")
			_, err = f.records.AdmitRound(ctx, f.coord, op("another"), f.workerID, workerrecords.RoundSpec{JobID: "new", ExecutionTarget: "local"})
			var d *workerrecords.InstructionDamage
			if !errors.Is(err, db.ErrDamaged) || !errors.As(err, &d) || d.WorkerID != f.workerID || d.Field != tc.field {
				t.Fatalf("another round error=%v", err)
			}
			withdraw, err := f.stop(t, "close", f.workerID, "", nil)
			testutil.FailErr(t, "withdraw", err)
			if !withdraw.Withdrawn {
				t.Fatal("worker remained open")
			}
			_, err = f.svc.HistoryPaged(ctx, f.coord, "surveyor", workerops.HistoryQuery{})
			testutil.FailErr(t, "history after closure", err)
		})
	}
}

// A result that nobody accounted for still waits when its job cannot be read,
// whatever later rounds delivered.
func TestADamagedEarlierResultIsNotIdle(t *testing.T) {
	f := newFixture(t)
	f.round(t, "earlier", "complete", "")
	f.round(t, "later", "complete", "")
	_, err := f.records.AccountResult(t.Context(), f.coord, op("account"), "result-later")
	testutil.FailErr(t, "account for the later result", err)
	f.jobs["earlier"] = &api.WorkerTask{ID: "earlier", WorkspaceKind: api.WorkerWorkspaceKindUnreadable}
	if v := f.state(t); v.State != api.WorkerStateRecovering || v.Reason != workerstate.ReasonResultUnread || !v.Admits(workerstate.OpWithdraw) {
		t.Fatalf("damaged result left %+v", v)
	}
	_, err = f.instruct(t, "more", workerops.Instruction{Worker: "surveyor", Instructions: "go on", Observed: onRound(2)}, nil)
	var refused *workerops.Refusal
	if !errors.As(err, &refused) || !slices.Equal(refused.ClearableResults, []string{"result-earlier"}) {
		t.Fatalf("an instruction past the damaged result: %v", err)
	}
	_, err = f.records.AccountResult(t.Context(), f.coord, op("account-damaged"), "result-earlier")
	testutil.FailErr(t, "account for the damaged result", err)
	if v := f.state(t); v.State != api.WorkerStateIdle {
		t.Fatalf("accounted result left %+v", v)
	}
}

type damagedJobs struct{ jobs }

func (j damagedJobs) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := j.Get(id)
	if !found {
		return nil, false, nil
	}
	return nil, false, &jobstate.DamagedError{Task: task, Err: errors.New("date cannot be read")}
}

// A session can account for a result whose job is damaged, or it waits for that
// result for good.
func TestAResultOfADamagedJobCanBeAccountedFor(t *testing.T) {
	for _, status := range []api.WorkerStatus{api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled} {
		t.Run(string(status), func(t *testing.T) {
			f := newFixture(t)
			f.round(t, "done", "complete", "")
			f.jobs["done"].Status = status
			f.svc.Reader.Jobs = damagedJobs{f.jobs}
			closure := progressclosure.New(f.records)
			closure.SetStoppedWithWorkLeft(f.svc.WorkerStoppedWithWorkLeft)
			rows := []recordrelations.WriteRequest{{
				Relation: recordrelations.ResultAcknowledgements, Op: recordrelations.RequestInsert, ID: "result-done",
				Values: map[string]any{"result_ref": "result-done"},
			}}
			prepared, err := progressclosure.AcknowledgementPreparer{Closure: closure, Database: f.db}.Prepare(t.Context(),
				recordcommits.Commit{SessionID: f.coord.SessionID, Principal: f.coord.PrincipalID}, rows)
			testutil.FailErr(t, "prepare the acknowledgement", err)
			if len(prepared) != 1 || prepared[0] != nil {
				t.Fatalf("stated %s of a worker whose job cannot be read", prepared)
			}
		})
	}
}

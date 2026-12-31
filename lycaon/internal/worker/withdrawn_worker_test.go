package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

var errStoppedMidWithdrawal = errors.New("the host ended during the withdrawal")

// holdRound gives the worker a round that waits for its paused run.
func (f *settlementFixture) holdRound(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "insert held job", f.q.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "implementer", Brief: "Ship the parser", Prompt: "Implement part 1", ExecutionTarget: api.ExecutionTargetLocal,
		Status: api.WorkerStatusHeld, HoldReason: pauseHold(api.WorkerStatusHeld), Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}))
	_, err := f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: "job-1", StartedBy: api.WorkerRoundStartedByDispatch, ExecutionTarget: string(api.ExecutionTargetLocal),
	})
	testutil.FailErr(t, "admit round", err)
}

func (f *settlementFixture) withdraw(t *testing.T, cancel func(context.Context, string) error) (workerops.Stop, error) {
	t.Helper()
	return newOpsForFixture(f).Stop(t.Context(), f.coord, workerrecords.Op{ID: "withdraw"}, f.worker.Name, stopReason, cancel)
}

func (f *settlementFixture) cancelRound(ctx context.Context, jobID string) error {
	_, err := (&CancelService{Queue: f.q, Tasks: f.q.reads}).CancelForSession(ctx, "coord", jobID, stopReason)
	return err
}

func (f *settlementFixture) assertWithdrawn(t *testing.T) {
	t.Helper()
	w, err := f.records.Worker(t.Context(), f.coord, f.worker.WorkerID)
	testutil.FailErr(t, "read worker", err)
	if w.ClosedAt == "" || w.ClosedReason != stopReason {
		t.Fatalf("withdrawn worker = %+v", w)
	}
	unexpected := func(_ context.Context, jobID string) error {
		t.Errorf("repeating the withdrawal stopped %s again", jobID)
		return nil
	}
	if stop, err := f.withdraw(t, unexpected); err != nil || !stop.Withdrawn {
		t.Fatalf("repeated withdrawal = %+v, %v", stop, err)
	}
}

// A withdrawal asked for once is finished by whatever settles the round it
// stops: the call itself, the same call again, or the host after a restart.
func TestAWithdrawalFinishesHoweverItsRoundSettles(t *testing.T) {
	interrupted := func(context.Context, string) error { return errStoppedMidWithdrawal }
	for name, finish := range map[string]func(*testing.T, *settlementFixture){
		"same call": func(t *testing.T, f *settlementFixture) {
			stop, err := f.withdraw(t, f.cancelRound)
			testutil.FailErr(t, "withdraw", err)
			if !stop.Withdrawn || stop.JobID != "job-1" {
				t.Fatalf("stop = %+v", stop)
			}
		},
		"repeated call": func(t *testing.T, f *settlementFixture) {
			if _, err := f.withdraw(t, interrupted); !errors.Is(err, errStoppedMidWithdrawal) {
				t.Fatalf("interrupted withdrawal: %v", err)
			}
			stop, err := f.withdraw(t, f.cancelRound)
			testutil.FailErr(t, "withdraw again", err)
			if !stop.Withdrawn || stop.JobID != "job-1" {
				t.Fatalf("stop = %+v", stop)
			}
		},
		"settled before the answer": func(t *testing.T, f *settlementFixture) {
			if _, err := f.withdraw(t, func(ctx context.Context, jobID string) error {
				testutil.FailErr(t, "stop round", f.cancelRound(ctx, jobID))
				return errStoppedMidWithdrawal
			}); !errors.Is(err, errStoppedMidWithdrawal) {
				t.Fatalf("interrupted withdrawal: %v", err)
			}
		},
		"restart": func(t *testing.T, f *settlementFixture) {
			if _, err := f.withdraw(t, interrupted); !errors.Is(err, errStoppedMidWithdrawal) {
				t.Fatalf("interrupted withdrawal: %v", err)
			}
			f.q = NewSQLServices(f.db, 4).Queue
			f.records = workerrecords.New(f.db)
			SetSettlementContinuation(f.q, f.records, func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
				return "", nil
			})
			_, err := f.q.RecoverExpiredClaims(t.Context())
			testutil.FailErr(t, "recover after the restart", err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			f.holdRound(t)
			finish(t, f)
			f.assertNoNextRound(t, "")
			f.assertWithdrawn(t)
		})
	}

	t.Run("planned worker", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		planned, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "plan"}, workerrecords.WorkerSpec{
			Name: "planned", AgentType: "implementer", ScopeMode: "write", DelegationID: "delegation", LegID: "leg",
		})
		testutil.FailErr(t, "plan worker", err)
		f.worker = planned
		stop, err := f.withdraw(t, func(context.Context, string) error { return errStoppedMidWithdrawal })
		if err != nil || !stop.Withdrawn || stop.JobID != "" {
			t.Fatalf("stop = %+v, %v", stop, err)
		}
		f.assertWithdrawn(t)
	})
}

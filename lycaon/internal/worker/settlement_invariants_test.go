package worker

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Invariant I2: injecting a failure at every write inside CompleteJob leaves
// one of the four allowed outcomes (here, cleanly rolled back with no partial
// next round), and settling again after the fault clears produces exactly one
// next round.
func TestSettlementWriteFaultInjectionAndRetry(t *testing.T) {
	faults := []struct {
		name    string
		trigger string
	}{
		{
			name: "complete_worker_job",
			trigger: `CREATE TRIGGER fail_step BEFORE UPDATE OF status ON worker_jobs
				WHEN NEW.id = 'job-1' AND NEW.status = 'complete'
				BEGIN SELECT RAISE(ABORT, 'injected complete_worker_job'); END`,
		},
		{
			name: "complete_worker_attempt",
			trigger: `CREATE TRIGGER fail_step BEFORE UPDATE OF status ON worker_attempts
				WHEN NEW.worker_job_id = 'job-1' AND NEW.status = 'succeeded'
				BEGIN SELECT RAISE(ABORT, 'injected complete_worker_attempt'); END`,
		},
		{
			name: "insert_worker_result",
			trigger: `CREATE TRIGGER fail_step BEFORE INSERT ON worker_results
				WHEN NEW.worker_job_id = 'job-1'
				BEGIN SELECT RAISE(ABORT, 'injected insert_worker_result'); END`,
		},
		{
			name: "settle_worker_round",
			trigger: `CREATE TRIGGER fail_step BEFORE UPDATE OF settled_at ON worker_rounds
				WHEN NEW.job_id = 'job-1' AND NEW.settled_at IS NOT NULL
				BEGIN SELECT RAISE(ABORT, 'injected settle_worker_round'); END`,
		},
		{
			name: "insert_next_job",
			trigger: `CREATE TRIGGER fail_step BEFORE INSERT ON worker_jobs
				WHEN NEW.id != 'job-1'
				BEGIN SELECT RAISE(ABORT, 'injected insert_next_job'); END`,
		},
		{
			name: "admit_next_round",
			trigger: `CREATE TRIGGER fail_step BEFORE INSERT ON worker_rounds
				WHEN NEW.ordinal = 2
				BEGIN SELECT RAISE(ABORT, 'injected admit_next_round'); END`,
		},
	}

	partialResult := api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusPartial),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		Summary:          "part 1",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial", Brief: "part 1"},
	}

	for _, tc := range faults {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
			_, err := f.db.ExecContext(t.Context(), tc.trigger)
			testutil.FailErr(t, "install trigger", err)

			comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialResult, claimed.ClaimToken, "", false, "", "", "")
			if err == nil || comp.Committed {
				t.Fatalf("fault %s: comp=%+v err=%v, want rollback error", tc.name, comp, err)
			}

			// Verify one of the four allowed outcomes: fully rolled back to running/unsettled.
			job1, ok := f.q.Get("job-1")
			if !ok || job1.Status != api.WorkerStatusRunning {
				t.Fatalf("after fault %s: job-1 = %+v, want running", tc.name, job1)
			}
			wantNextID := NextRoundJobID("job-1")
			if nextJob, exists := f.q.Get(wantNextID); exists || nextJob != nil {
				t.Fatalf("after fault %s: partial next job persisted: %+v", tc.name, nextJob)
			}
			rounds, err := f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "rounds after fault", err)
			if len(rounds) != 1 || rounds[0].SettledAt != "" || rounds[0].NextRound != 0 || rounds[0].NextRefused != "" {
				t.Fatalf("after fault %s: rounds = %+v", tc.name, rounds)
			}

			// Clear fault, settle again, and assert exactly one next round.
			_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER fail_step`)
			testutil.FailErr(t, "drop trigger", err)

			comp, err = f.q.store.CompleteJob(t.Context(), claimed.ID, partialResult, claimed.ClaimToken, "", false, "", "", "")
			testutil.FailErr(t, "retry settle after fault", err)
			if !comp.Committed || comp.NextJobID != wantNextID || comp.NextRound != 2 || comp.NextRefused != "" {
				t.Fatalf("retry settle = %+v, want next=%s round=2", comp, wantNextID)
			}
			rounds, err = f.records.Rounds(t.Context(), f.coord, f.worker.WorkerID)
			testutil.FailErr(t, "rounds after retry", err)
			if len(rounds) != 2 || rounds[0].NextRound != 2 || rounds[1].Ordinal != 2 || rounds[1].JobID != wantNextID {
				t.Fatalf("rounds after retry = %+v, want exactly 2 rounds", rounds)
			}
		})
	}
}

// Invariant I3: across generated interleavings of completion, delivery, claim,
// and coordinator reads, no reader ever sees the worker neither working nor
// stopped, and no dependent job is ever claimed.
func TestSettlementInterleavingsPreserveWorkingStateAndBlockDependents(t *testing.T) {
	// Generate all interleavings of:
	//   'S' (settle CompleteJob), 'D' (MarkOutcomeDelivered), 'C' (ClaimNext),
	//   and 'R' (coordinator state read) at every position where causal order
	//   holds (S precedes D).
	type step rune
	const (
		stepSettle  step = 'S'
		stepDeliver step = 'D'
		stepClaim   step = 'C'
		stepRead    step = 'R'
	)

	var schedules [][]step
	var gen func(cur []step, settled, delivered, claimed int, reads int)
	gen = func(cur []step, settled, delivered, claimed, reads int) {
		if settled == 1 && delivered == 1 && claimed == 2 && reads == 2 {
			cp := append([]step(nil), cur...)
			schedules = append(schedules, cp)
			return
		}
		if settled == 0 {
			gen(append(cur, stepSettle), 1, delivered, claimed, reads)
		}
		if settled == 1 && delivered == 0 {
			gen(append(cur, stepDeliver), settled, 1, claimed, reads)
		}
		if claimed < 2 {
			gen(append(cur, stepClaim), settled, delivered, claimed+1, reads)
		}
		if reads < 2 {
			gen(append(cur, stepRead), settled, delivered, claimed, reads+1)
		}
	}
	gen(nil, 0, 0, 0, 0)
	if len(schedules) == 0 {
		t.Fatal("no schedules generated")
	}

	partialResult := api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusPartial),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		Summary:          "part 1",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial", Brief: "part 1"},
	}
	wantNextID := NextRoundJobID("job-1")

	for idx, sched := range schedules {
		t.Run(fmt.Sprintf("schedule_%02d_%s", idx, string(sched)), func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			claimed1 := f.seedAndClaim(t, api.WorkerTask{
				ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
			}, nil)
			testutil.FailErr(t, "insert dependent", f.q.store.InsertTask(t.Context(), api.WorkerTask{
				ID: "job-dep", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord",
				AgentType: "repo-researcher", Prompt: "downstream", Brief: "downstream",
				ExecutionTarget: api.ExecutionTargetLocal,
				Scope:           &api.TaskScope{Mode: api.TaskScopeModeRead},
				AfterWorkers:    []string{"job-1"},
			}))

			delivered := false
			round2Claimed := false

			checkCoordinatorView := func(at string) {
				t.Helper()
				sum, err := f.records.ReadStateSummary(t.Context(), f.coord, f.worker.WorkerID)
				testutil.FailErr(t, "read state summary "+at, err)
				if sum.LatestRound == nil {
					t.Fatalf("%s: missing latest round", at)
				}
				job, ok := f.q.Get(sum.LatestRound.JobID)
				if !ok || job == nil {
					t.Fatalf("%s: missing job %s", at, sum.LatestRound.JobID)
				}
				view := workerstate.Derive(workerstate.Facts{
					Latest: &workerstate.Round{
						Settled: sum.LatestRound.SettledAt != "",
						Queued:  job.Status == api.WorkerStatusPending,
					},
				})
				if view.State != workerstate.Working {
					t.Fatalf("%s: coordinator observed state=%s (reason=%s), want working", at, view.State, view.Reason)
				}
			}

			for pos, op := range sched {
				switch op {
				case stepSettle:
					comp, err := f.q.store.CompleteJob(t.Context(), claimed1.ID, partialResult, claimed1.ClaimToken, "", false, "", "", "")
					testutil.FailErr(t, "settle", err)
					if !comp.Committed || comp.NextJobID != wantNextID {
						t.Fatalf("settle = %+v, want next=%s", comp, wantNextID)
					}
				case stepDeliver:
					testutil.FailErr(t, "deliver", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))
					delivered = true
				case stepClaim:
					got, err := f.q.ClaimNext(t.Context(), ClaimRequest{
						ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
					})
					if got != nil && got.ID == "job-dep" {
						t.Fatalf("step %d: dependent job-dep was claimed!", pos)
					}
					if !delivered || round2Claimed {
						if !errors.Is(err, ErrNoPendingJobs) {
							t.Fatalf("step %d: claim (delivered=%v round2Claimed=%v) = (%+v, %v), want ErrNoPendingJobs", pos, delivered, round2Claimed, got, err)
						}
					} else {
						testutil.FailErr(t, "claim round 2", err)
						if got.ID != wantNextID {
							t.Fatalf("step %d: claimed %s, want %s", pos, got.ID, wantNextID)
						}
						round2Claimed = true
					}
				case stepRead:
					checkCoordinatorView(fmt.Sprintf("step_%d", pos))
				}
			}
			checkCoordinatorView("final")
		})
	}
}

// Item 2: ClaimNext returns errors from Retry and Fail rather than dropping
// them and leaving the claimed job stranded in running.
func TestClaimNextReturnsRetryAndFailErrors(t *testing.T) {
	partialResult := api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusPartial),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		Summary:          "part 1",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial", Brief: "part 1"},
	}

	t.Run("retry_error_is_returned", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialResult, claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete", err)
		testutil.FailErr(t, "deliver", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))

		checkErr := errors.New("admission store unavailable")
		f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
			return "", checkErr
		}
		_, err = f.db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER fail_retry BEFORE UPDATE OF status ON worker_jobs
			WHEN NEW.id = '%s' AND NEW.status = 'pending'
			BEGIN SELECT RAISE(ABORT, 'injected retry write error'); END`, comp.NextJobID))
		testutil.FailErr(t, "install retry trigger", err)

		_, err = f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		if !errors.Is(err, checkErr) || err == nil {
			t.Fatalf("ClaimNext retry error = %v, want joined checkErr + retry write error", err)
		}
		if err.Error() == checkErr.Error() {
			t.Fatalf("ClaimNext dropped Retry error: got only %q", err.Error())
		}
	})

	t.Run("fail_error_is_returned", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		claimed := f.seedAndClaim(t, api.WorkerTask{ID: "job-1", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}, nil)
		comp, err := f.q.store.CompleteJob(t.Context(), claimed.ID, partialResult, claimed.ClaimToken, "", false, "", "", "")
		testutil.FailErr(t, "complete", err)
		testutil.FailErr(t, "deliver", f.q.MarkOutcomeDelivered(t.Context(), "job-1"))

		f.check = func(context.Context, SettlementAdmissionRequest) (api.WorkerRoundNextRefused, error) {
			return api.WorkerRoundNextRefusedApprovalWithdrawn, nil
		}
		_, err = f.db.ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER fail_refuse BEFORE UPDATE OF status ON worker_jobs
			WHEN NEW.id = '%s' AND NEW.status = 'failed'
			BEGIN SELECT RAISE(ABORT, 'injected fail write error'); END`, comp.NextJobID))
		testutil.FailErr(t, "install fail trigger", err)

		_, err = f.q.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		if err == nil || errors.Is(err, ErrNoPendingJobs) {
			t.Fatalf("ClaimNext dropped Fail error: got %v", err)
		}
	})
}

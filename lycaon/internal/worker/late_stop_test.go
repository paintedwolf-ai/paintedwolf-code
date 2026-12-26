package worker

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *settlementFixture) claimContinuation(t *testing.T) (*api.WorkerTask, *api.WorkerTask) {
	t.Helper()
	// Round 1 (A): partial leg settles and admits continuation round 2 (B).
	claimedA := f.seedAndClaim(t, api.WorkerTask{
		ID: "job-a", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
	}, nil)
	compA, err := f.q.store.CompleteJob(t.Context(), claimedA.ID, partialDeliveredResult("part 1"), claimedA.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete job-a", err)
	if !compA.Committed || compA.NextJobID == "" || compA.NextRound != 2 {
		t.Fatalf("job-a completion = %+v, want continuation round 2", compA)
	}
	testutil.FailErr(t, "deliver job-a", f.q.MarkOutcomeDelivered(t.Context(), "job-a"))

	claimedB, err := f.q.ClaimNext(t.Context(), ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim job-b", err)
	return claimedA, claimedB
}

func (f *settlementFixture) openUnrelatedRound(t *testing.T, claimedB *api.WorkerTask) {
	t.Helper()
	compB, err := f.q.store.CompleteJob(t.Context(), claimedB.ID, api.WorkerResult{
		Status:           string(api.WorkerSummaryStatusComplete),
		Provenance:       api.WorkerResultProvenanceCompleteLeg,
		CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete, Brief: "done"},
	}, claimedB.ClaimToken, "", false, "", "", "")
	testutil.FailErr(t, "complete job-b", err)
	if !compB.Committed || compB.NextRound != 0 {
		t.Fatalf("job-b completion = %+v, want terminal round with no successor", compB)
	}
	testutil.FailErr(t, "deliver job-b", f.q.MarkOutcomeDelivered(t.Context(), claimedB.ID))

	// Round 3 (C): opened separately by a new instruction after the gap.
	testutil.FailErr(t, "insert job-c", f.q.store.InsertTask(t.Context(), api.WorkerTask{
		ID: "job-c", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: "child",
		AgentType: "implementer", Prompt: "new task", Brief: "Separate work", ExecutionTarget: api.ExecutionTargetLocal,
	}))
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-c"}, f.worker.WorkerID, workerrecords.RoundSpec{
		JobID: "job-c", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "separate work",
	})
	testutil.FailErr(t, "admit round 3", err)
}

type stopReserve struct {
	*workspace.Manager
	release func()
}

func (r stopReserve) ReleaseSpaceReserve() bool {
	r.release()
	return true
}

func TestLateStopEndsAtSettlementGap(t *testing.T) {
	for _, timing := range []string{"before stop", "after rollback"} {
		t.Run(timing, func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			first, next := f.claimContinuation(t)
			stop := askedByPerson()
			if timing == "before stop" {
				f.openUnrelatedRound(t, next)
			} else {
				// Force SQLITE_FULL on the stop insert without filling the volume.
				_, err := f.db.ExecContext(t.Context(), "PRAGMA max_page_count=1")
				testutil.FailErr(t, "cap the store at its current size", err)
				stop.Reason = strings.Repeat("x", 1<<20)
				f.q.Branches.SetWorkerWorkspaceManager(stopReserve{Manager: &workspace.Manager{}, release: func() {
					_, err := f.db.ExecContext(t.Context(), "PRAGMA max_page_count=1048576")
					testutil.FailErr(t, "release reserve", err)
					f.openUnrelatedRound(t, next)
				}})
			}

			// Reading B would mean a rolled-back stop had selected a target.
			svc := CancelService{Queue: f.q, Tasks: unreadableJob{WorkerTasks: f.q.reads, id: next.ID}}
			_, err := svc.cancelImmediate(t.Context(), first, "coord", stop)
			roundsAssertRejectCode(t, err, policycode.WorkerCancelTerminal.String())
			for _, id := range []string{next.ID, "job-c"} {
				if _, ok, err := f.q.reads.ReadTask(t.Context(), id); err != nil || !ok {
					t.Fatalf("expected %s to exist, err=%v", id, err)
				}
				if got, err := workerrecords.ReadJobStop(t.Context(), db.New(f.db), id); err != nil || got != nil {
					t.Fatalf("stop on %s = %+v, err=%v", id, got, err)
				}
			}
		})
	}
}

func TestLateStopFailedCommitDoesNotWinClaim(t *testing.T) {
	f := newSettlementFixture(t, 4)
	_, next := f.claimContinuation(t)
	_, err := f.db.ExecContext(t.Context(), `CREATE TABLE stop_check (
		job TEXT REFERENCES worker_jobs(id) DEFERRABLE INITIALLY DEFERRED
	);
	CREATE TRIGGER fail_stop_commit AFTER INSERT ON worker_stops
	BEGIN INSERT INTO stop_check VALUES ('absent'); END;`)
	testutil.FailErr(t, "defer failure until commit", err)
	won, err := f.q.RequestClaimCancellation(t.Context(), next)
	if err == nil || won {
		t.Fatalf("failed claim cancellation = (%v, %v), want false and a commit error", won, err)
	}
}

type missingJob struct {
	WorkerTasks
	id string
}

func (r missingJob) ReadTask(ctx context.Context, id string) (*api.WorkerTask, bool, error) {
	if id == r.id {
		return nil, false, nil
	}
	return r.WorkerTasks.ReadTask(ctx, id)
}

func TestLateStopReportsMissingContinuation(t *testing.T) {
	f := newSettlementFixture(t, 4)
	first, next := f.claimContinuation(t)
	svc := CancelService{Queue: f.q, Tasks: missingJob{WorkerTasks: f.q.reads, id: next.ID}}
	_, err := svc.cancelImmediate(t.Context(), first, "coord", askedByPerson())
	roundsAssertRejectCode(t, err, policycode.WorkerCancelNotFound.String())
}

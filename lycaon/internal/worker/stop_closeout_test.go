package worker

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const stopReason = "no longer needed"

func (f *settlementFixture) requestedStop(t *testing.T) (string, bool) {
	t.Helper()
	reason, requested, err := f.records.RequestedStop(t.Context(), "child")
	testutil.FailErr(t, "read requested stop", err)
	return reason, requested
}

// A coordinator's stop of a running worker holds until its round settles, also
// when the host restarts in between. A person's stop asks for no closeout.
func TestARequestedStopHoldsUntilItsRoundSettles(t *testing.T) {
	t.Run("coordinator", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		if _, requested := f.requestedStop(t); requested {
			t.Fatal("a stop is requested before anyone asked")
		}
		f.requestStop(t)
		expireCancellationClaim(t, f.q, "job-1")
		restarted := NewSQLServices(f.db, 4).Queue
		_, err := restarted.RecoverExpiredClaims(t.Context())
		testutil.FailErr(t, "recover after restart", err)
		if reason, requested := f.requestedStop(t); !requested || reason != stopReason {
			t.Fatalf("stop after restart = %q %v", reason, requested)
		}
		testutil.FailErr(t, "settle", restarted.FinishCanceled(t.Context(), "job-1", nil))
		if _, requested := f.requestedStop(t); requested {
			t.Fatal("the stop outlived its round")
		}
	})
	t.Run("person", func(t *testing.T) {
		f := newSettlementFixture(t, 4)
		f.startReadRound(t)
		f.fence(t)
		if _, requested := f.requestedStop(t); requested {
			t.Fatal("a person's stop asked for a closeout")
		}
	})
}

// A stopped round that no executor holds never runs again. After a restart its
// host settles it with the coordinator's reason.
func TestAStoppedIdleRoundIsSettledAfterARestart(t *testing.T) {
	for _, status := range []api.WorkerStatus{api.WorkerStatusPending, api.WorkerStatusWaiting, api.WorkerStatusHeld} {
		t.Run(string(status), func(t *testing.T) {
			f := newSettlementFixture(t, 4)
			f.startReadRound(t)
			_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status = ?, lease_expires_at = NULL WHERE id = 'job-1'`, string(status))
			testutil.FailErr(t, "leave the round idle", err)
			f.requestStop(t)

			restarted := NewSQLServices(f.db, 4).Queue
			if _, err := restarted.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}); err == nil {
				t.Fatal("a stopped round was claimed")
			}
			_, err = restarted.RecoverExpiredClaims(t.Context())
			testutil.FailErr(t, "recover after restart", err)
			job, ok := restarted.reads.Get("job-1")
			if !ok || job.Status != api.WorkerStatusCanceled || job.Result == nil || !strings.Contains(job.Result.Summary, stopReason) {
				t.Fatalf("stopped round = %+v", job)
			}
		})
	}
}

// A worker that is started again after its stop closes out instead of working.
func TestAStoppedWorkerClosesOutWhenItRunsAgain(t *testing.T) {
	mgr, queue, exec, _ := newExecutionStack(t)
	parent, err := mgr.Chats.CreateForProject(t.Context(), testdbseed.DefaultProjectID, api.SessionPostureBuild)
	testutil.FailErr(t, "create parent", err)
	coordinator := workerrecords.Actor{SessionID: parent.ID, Role: workerrecords.RoleCoordinator, PrincipalID: parent.ID}
	jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(),
		AgentType: "repo-researcher", Prompt: "survey", Brief: "survey", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue", err)
	w, err := mgr.WorkerRecords.CreateWorker(t.Context(), coordinator, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{Name: "surveyor", AgentType: "repo-researcher", ScopeMode: "read"})
	testutil.FailErr(t, "create worker", err)
	_, err = mgr.WorkerRecords.AdmitRound(t.Context(), coordinator, workerrecords.Op{ID: "admit"}, w.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: string(api.ExecutionTargetLocal)})
	testutil.FailErr(t, "admit round", err)
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	_, err = mgr.WorkerRecords.RequestStop(t.Context(), coordinator, w.WorkerID, stopReason)
	testutil.FailErr(t, "stop", err)

	result, err := exec.Execute(t.Context(), *claimed, WorkerRunContext{ProjectDir: claimed.WorkspacePath})
	testutil.FailErr(t, "run the stopped worker", err)
	if result.Status != string(api.WorkerStatusCanceled) {
		t.Fatalf("result = %+v, want a canceled round", result)
	}
}

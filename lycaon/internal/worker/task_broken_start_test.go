package worker_test

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestTaskStartBrokenOffAtEveryStepLeavesNameUsableAndKeepsPlannedWorker verifies
// that a real task call with a name leaves no orphan worker occupying its name
// when interrupted before worker_jobs insert, before worker_rounds insert, or
// before ReleaseAdmitted, and that a worker planned beforehand stays intact.
func TestTaskStartBrokenOffAtEveryStepLeavesNameUsableAndKeepsPlannedWorker(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	sqlDB := taskStore(t, dir, "parent-1")
	records := workerrecords.New(sqlDB)
	coord := workerrecords.Actor{SessionID: "parent-1", Role: workerrecords.RoleCoordinator, PrincipalID: "parent-1"}

	planned, err := records.CreateWorker(ctx, coord, workerrecords.Op{ID: "plan-1"}, workerrecords.WorkerSpec{
		Name:      "planned-one",
		AgentType: "repo-researcher",
		ScopeMode: workerrecords.ScopeRead,
		Charter:   api.WorkerTaskCharter{Goal: "planned work", DoneWhen: []string{"done"}},
	})
	testutil.FailErr(t, "create planned worker", err)

	var sqlQueue *worker.SQLQueue
	reg := taskTool(t, sqlDB, func(q worker.WorkerQueue) worker.WorkerQueue {
		sqlQueue = q.(*worker.SQLQueue)
		return q
	}, worker.TaskToolDeps{})

	execSQL := func(stmt string) {
		t.Helper()
		_, err := sqlDB.ExecContext(ctx, stmt)
		testutil.FailErr(t, stmt, err)
	}
	assertPlannedStillThere := func(stage string) {
		t.Helper()
		got, err := records.Worker(ctx, coord, planned.WorkerID)
		testutil.FailErr(t, "planned worker after "+stage, err)
		if got.Name != "planned-one" {
			t.Fatalf("planned worker after %s = %q, want planned-one", stage, got.Name)
		}
	}
	callTask := func(callID, name string) (string, error) {
		tctx := toolContext("parent-1", dir)
		tctx.Identity.ToolCallID = callID
		args := map[string]any{
			"name":       name,
			"agent_type": "repo-researcher",
			"brief":      taskBrief("inspect " + name),
			"scope":      map[string]any{"mode": "read"},
		}
		return reg.Run(ctx, "task", args, tctx)
	}

	// Step 1: break off before worker_jobs insert (simulating process death so
	// no in-process Discard cleanup can run).
	execSQL(`CREATE TEMP TRIGGER block_worker_delete BEFORE DELETE ON workers BEGIN SELECT RAISE(ABORT, 'process died before discard'); END;`)
	execSQL(`CREATE TEMP TRIGGER crash_before_job BEFORE INSERT ON worker_jobs BEGIN SELECT RAISE(ABORT, 'crash before job'); END;`)
	if _, err := callTask("call-before-job-1", "alpha"); err == nil {
		t.Fatal("task call succeeded despite crash_before_job trigger")
	}
	execSQL(`DROP TRIGGER crash_before_job;`)
	execSQL(`DROP TRIGGER block_worker_delete;`)
	testutil.FailErr(t, "restart settle after crash_before_job", sqlQueue.SettleLeftHeldJobs(ctx))
	if _, err := callTask("call-before-job-2", "alpha"); err != nil {
		t.Fatalf("reusing name alpha after crash before job failed: %v", err)
	}
	assertPlannedStillThere("crash_before_job")

	// Step 2: break off after worker_jobs insert, before worker_rounds insert
	// (simulating process death between job and round so Discard never runs).
	execSQL(`CREATE TEMP TRIGGER block_worker_delete BEFORE DELETE ON workers BEGIN SELECT RAISE(ABORT, 'process died before discard'); END;`)
	execSQL(`CREATE TEMP TRIGGER crash_before_round BEFORE INSERT ON worker_rounds BEGIN SELECT RAISE(ABORT, 'crash before round'); END;`)
	if _, err := callTask("call-before-round-1", "beta"); err == nil {
		t.Fatal("task call succeeded despite crash_before_round trigger")
	}
	execSQL(`DROP TRIGGER crash_before_round;`)
	execSQL(`DROP TRIGGER block_worker_delete;`)
	testutil.FailErr(t, "restart settle after crash_before_round", sqlQueue.SettleLeftHeldJobs(ctx))
	if _, err := callTask("call-before-round-2", "beta"); err != nil {
		t.Fatalf("reusing name beta after crash before round failed: %v", err)
	}
	assertPlannedStillThere("crash_before_round")

	// Step 3: break off after worker + held job + round are committed, before
	// ReleaseAdmitted flips the job from held to pending (blocking in-process
	// cancel too to simulate process death). Restart releases it to pending.
	execSQL(`CREATE TEMP TRIGGER crash_before_release BEFORE UPDATE OF status ON worker_jobs WHEN NEW.status IN ('pending', 'canceled') BEGIN SELECT RAISE(ABORT, 'process died before release'); END;`)
	if _, err := callTask("call-before-release-1", "gamma"); err == nil {
		t.Fatal("task call succeeded despite crash_before_release trigger")
	}
	execSQL(`DROP TRIGGER crash_before_release;`)
	testutil.FailErr(t, "restart settle after crash_before_release", sqlQueue.SettleLeftHeldJobs(ctx))

	gammaWorker, err := records.Resolve(ctx, coord, "gamma")
	testutil.FailErr(t, "gamma worker after restart", err)
	rounds, err := records.Rounds(ctx, coord, gammaWorker.ID)
	testutil.FailErr(t, "gamma rounds after restart", err)
	if len(rounds) != 1 {
		t.Fatalf("gamma rounds = %d, want 1", len(rounds))
	}
	job, ok := worker.NewSQLServices(sqlDB, 4).Tasks.Get(rounds[0].JobID)
	if !ok {
		t.Fatalf("gamma job %s not found after restart", rounds[0].JobID)
	}
	if job.Status != api.WorkerStatusPending {
		t.Fatalf("gamma job status after restart = %s, want pending", job.Status)
	}
	assertPlannedStillThere("crash_before_release")

	// Sanity: a fresh named task after all three crashes returns valid JSON naming its worker.
	raw, err := callTask("call-clean-delta", "delta")
	testutil.FailErr(t, "clean delta task", err)
	var out map[string]any
	testutil.FailErr(t, "decode task output", json.Unmarshal([]byte(raw), &out))
	if out["worker"] != "delta" {
		t.Fatalf("delta output worker = %v, want delta", out["worker"])
	}
}

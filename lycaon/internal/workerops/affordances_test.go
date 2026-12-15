package workerops_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func addWorker(t *testing.T, f *fixture, name, childID string) string {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', 'repo-researcher', ?, ?, ?, 'coord', NULL)`, childID, testdbseed.DefaultProjectID, now(), now(), now())
	testutil.FailErr(t, "insert child "+childID, err)
	w, err := f.records.CreateWorker(t.Context(), f.coord, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
		Name: name, AgentType: "repo-researcher", ScopeMode: "read", ChildSessionID: childID,
	})
	testutil.FailErr(t, "create worker "+name, err)
	return w.WorkerID
}

func admitAndSettleForWorker(t *testing.T, f *fixture, workerID, childID, jobID, legStatus string) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, 'coord', ?, 'repo-researcher', 'running', 'p', 'b', ?)`, jobID, testdbseed.DefaultProjectID, childID, now())
	testutil.FailErr(t, "insert job "+jobID, err)
	f.jobs[jobID] = &api.WorkerTask{ID: jobID, Status: api.WorkerStatusRunning}
	_, err = f.records.AdmitRound(t.Context(), f.coord, workerrecords.Op{ID: "admit-" + jobID}, workerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit "+jobID, err)
	f.settle(t, jobID, legStatus, "")
}

func TestSessionAffordancesDerivedFromWorkerState(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("no workers yields empty affordances", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		// Close the default fixture worker so the session has no active/reusable workers.
		_, err := f.records.Close(ctx, f.coord, op("close-default"), f.workerID, "done")
		testutil.FailErr(t, "close default", err)
		aff, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{})
		testutil.FailErr(t, "affordances", err)
		if got := aff.ToolNames(); len(got) != 0 {
			t.Fatalf("empty session affordances = %v, want none", got)
		}
	})

	t.Run("acknowledged partial worker in active plan-free intent offers instruct_worker and worker_history", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		intentStart := time.Now().UTC().Add(-time.Second)
		f.round(t, "job-1", "partial", "")
		_, err := f.records.AccountResult(ctx, f.coord, op("acct-1"), "result-job-1")
		testutil.FailErr(t, "account partial", err)

		aff, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{
			ActiveIntentSince:  intentStart,
			ActiveIntentJobIDs: []string{"job-1"},
		})
		testutil.FailErr(t, "affordances", err)
		if got := aff.ToolNames(); !slices.Equal(got, []string{"instruct_worker", "worker_history"}) {
			t.Fatalf("acknowledged partial affordances = %v, want [instruct_worker worker_history]", got)
		}
		if aff.ObservedRounds["surveyor"] != 1 {
			t.Fatalf("observed round = %d, want 1", aff.ObservedRounds["surveyor"])
		}
	})

	t.Run("old partial or failed worker resolved directly by terminal plan clears affordances", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.round(t, "job-1", "partial", "")
		_, err := f.records.AccountResult(ctx, f.coord, op("acct-1"), "result-job-1")
		testutil.FailErr(t, "account partial", err)

		wf := addWorker(t, f, "rev-failed", "child-f")
		admitAndSettleForWorker(t, f, wf, "child-f", "job-2", "")

		resolved, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{
			HasPlan:            true,
			HasPendingPlan:     false,
			ActiveIntentJobIDs: []string{"job-1", "job-2"},
		})
		testutil.FailErr(t, "resolved plan affordances", err)
		if got := resolved.ToolNames(); len(got) != 0 {
			t.Fatalf("directly resolved plan must clear affordances, got %v", got)
		}
	})

	t.Run("superseded assignment and unrelated new progress cannot inherit stale partial worker", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.round(t, "job-old", "partial", "")
		_, err := f.records.AccountResult(ctx, f.coord, op("acct-old"), "result-job-old")
		testutil.FailErr(t, "account old", err)

		newIntentTime := time.Now().UTC().Add(time.Second)
		superseded, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{
			ActiveIntentSince: newIntentTime,
			HasPlan:           true,
			HasPendingPlan:    true,
		})
		testutil.FailErr(t, "superseded affordances", err)
		if got := superseded.ToolNames(); len(got) != 0 {
			t.Fatalf("superseded intent with unrelated progress must not inherit stale worker: %v", got)
		}
	})

	t.Run("settled complete worker clears affordances unless assignment is resumed", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.round(t, "job-1", "complete", "")
		_, err := f.records.AccountResult(ctx, f.coord, op("acct-1"), "result-job-1")
		testutil.FailErr(t, "account complete", err)

		settled, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{})
		testutil.FailErr(t, "settled affordances", err)
		if got := settled.ToolNames(); len(got) != 0 {
			t.Fatalf("settled affordances = %v, want none", got)
		}

		resumed, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{
			ActiveIntentJobIDs: []string{"job-1"},
			ResumedAssignment:  true,
		})
		testutil.FailErr(t, "resumed affordances", err)
		if got := resumed.ToolNames(); !slices.Equal(got, []string{"instruct_worker", "worker_history"}) {
			t.Fatalf("resumed assignment affordances = %v", got)
		}

		// Empty scope must not revive settled workers even with ResumedAssignment=true.
		emptyResumed, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{ResumedAssignment: true})
		testutil.FailErr(t, "empty resumed affordances", err)
		if got := emptyResumed.ToolNames(); len(got) != 0 {
			t.Fatalf("empty scope must not revive settled worker: %v", got)
		}
	})

	t.Run("closed worker clears affordances and is excluded from observed rounds", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.round(t, "job-1", "partial", "")
		_, err := f.records.Close(ctx, f.coord, op("close-1"), f.workerID, "done")
		testutil.FailErr(t, "close worker", err)

		aff, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{ResumedAssignment: true})
		testutil.FailErr(t, "closed affordances", err)
		if got := aff.ToolNames(); len(got) != 0 || len(aff.ObservedRounds) != 0 {
			t.Fatalf("closed worker affordances = %+v, want empty", aff)
		}
	})
}

func TestSessionAffordancesLiveWorkerControls(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("parked working worker includes wait and worker_cancel", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.job(t, "job-1", api.WorkerStatusWaiting, "")
		_, err := f.records.AdmitRound(ctx, f.coord, op("admit-1"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
		testutil.FailErr(t, "admit", err)

		aff, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{})
		testutil.FailErr(t, "parked affordances", err)
		want := []string{"instruct_worker", "wait", "worker_cancel", "worker_history"}
		if got := aff.ToolNames(); !slices.Equal(got, want) {
			t.Fatalf("parked affordances = %v, want %v", got, want)
		}
	})

	t.Run("asking worker includes answer_decision wait and worker_cancel", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.job(t, "job-1", api.WorkerStatusHeld, "")
		_, err := f.records.AdmitRound(ctx, f.coord, op("admit-1"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
		testutil.FailErr(t, "admit", err)
		f.dec["child"] = api.WorkerDecisionRequest{WorkerID: "job-1"}

		aff, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{})
		testutil.FailErr(t, "asking affordances", err)
		want := []string{"answer_decision", "wait", "worker_cancel", "worker_history"}
		if got := aff.ToolNames(); !slices.Equal(got, want) {
			t.Fatalf("asking affordances = %v, want %v", got, want)
		}
	})

	t.Run("prerequisite held worker offers cancel and history but not wait or instruct", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		f.job(t, "job-1", api.WorkerStatusHeld, "")
		_, err := f.records.AdmitRound(ctx, f.coord, op("admit-1"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
		testutil.FailErr(t, "admit", err)

		aff, err := f.svc.Reader.SessionAffordances(ctx, f.coord, workerops.AffordanceScope{})
		testutil.FailErr(t, "held affordances", err)
		want := []string{"worker_cancel", "worker_history"}
		if got := aff.ToolNames(); !slices.Equal(got, want) {
			t.Fatalf("held affordances = %v, want %v", got, want)
		}
	})
}

func TestBatchFiveDirectionsReplaySiblingRejectionClosedMidBatchAndNewerRound(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	_, err := f.records.Close(ctx, f.coord, op("close-default"), f.workerID, "done")
	testutil.FailErr(t, "close default", err)

	// Create 6 settled partial workers (w1..w6); w6 will be closed mid-batch.
	workerIDs := make([]string, 6)
	for i := range 6 {
		name := fmt.Sprintf("w%d", i+1)
		childID := fmt.Sprintf("child-%d", i+1)
		wid := addWorker(t, f, name, childID)
		admitAndSettleForWorker(t, f, wid, childID, fmt.Sprintf("job-r1-%d", i+1), "partial")
		workerIDs[i] = wid
	}

	enqueued := map[string]int{}
	makeEnqueue := func(nextJob string) workerops.Enqueuer {
		return func(ctx context.Context, job workerops.RoundJob) (string, string, error) {
			enqueued[job.Worker.Name]++
			if _, ok := f.jobs[nextJob]; !ok {
				_, err := f.db.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
					VALUES (?, ?, 'coord', ?, ?, 'running', 'p', 'b', ?)`, nextJob, testdbseed.DefaultProjectID, job.Worker.ChildSessionID, job.Worker.AgentType, now())
				if err != nil {
					return "", "", err
				}
				f.jobs[nextJob] = &api.WorkerTask{ID: nextJob, Status: api.WorkerStatusRunning}
			}
			return nextJob, "local", nil
		}
	}

	// 1. Five valid directions in a single response batch.
	receipts := make([]workerops.Receipt, 5)
	for i := range 5 {
		name := fmt.Sprintf("w%d", i+1)
		r, err := f.svc.Instruct(ctx, f.coord, op(fmt.Sprintf("batch-call-%d", i+1)), workerops.Instruction{
			Worker:        name,
			Instructions:  fmt.Sprintf("finish gap %d", i+1),
			RoundCheck:    workerops.RoundCheckExact,
			ExpectedRound: 1,
		}, makeEnqueue(fmt.Sprintf("job-r2-%d", i+1)))
		testutil.FailErr(t, "instruct "+name, err)
		receipts[i] = r
		if r.Outcome != workerops.OutcomeStarted || r.Round != 2 || r.JobID != fmt.Sprintf("job-r2-%d", i+1) {
			t.Fatalf("unexpected receipt for %s: %+v", name, r)
		}
	}

	// 2. Repeat one operation ID: idempotent replay returns original receipt without re-enqueuing or double-accounting.
	replayed, err := f.svc.Instruct(ctx, f.coord, op("batch-call-1"), workerops.Instruction{
		Worker:        "w1",
		Instructions:  "finish gap 1",
		RoundCheck:    workerops.RoundCheckExact,
		ExpectedRound: 1,
	}, makeEnqueue("job-should-not-enqueue"))
	testutil.FailErr(t, "replay batch-call-1", err)
	if replayed != receipts[0] {
		t.Fatalf("replay receipt = %+v, want %+v", replayed, receipts[0])
	}
	if enqueued["w1"] != 1 {
		t.Fatalf("w1 enqueued %d times, want 1", enqueued["w1"])
	}

	// 3. Rejected sibling (empty instructions) does not affect admitted calls.
	if _, err := f.svc.Instruct(ctx, f.coord, op("batch-bad-sibling"), workerops.Instruction{
		Worker:       "w2",
		Instructions: "   ",
	}, makeEnqueue("unused")); !errors.Is(err, workerrecords.ErrInvalidMessage) {
		t.Fatalf("rejected sibling err = %v, want ErrInvalidMessage", err)
	}

	// 4. Close w6 mid-batch -> Instruct refused with *workerops.Refusal, admitted w1..w5 untouched.
	_, err = f.records.Close(ctx, f.coord, op("close-w6"), workerIDs[5], "done")
	testutil.FailErr(t, "close w6", err)
	var ref *workerops.Refusal
	if _, err := f.svc.Instruct(ctx, f.coord, op("batch-call-6"), workerops.Instruction{
		Worker:       "w6",
		Instructions: "too late",
	}, makeEnqueue("unused-w6")); !errors.As(err, &ref) {
		t.Fatalf("closed worker err = %v, want *workerops.Refusal", err)
	}
	if enqueued["w6"] != 0 {
		t.Fatalf("closed worker enqueued %d times, want 0", enqueued["w6"])
	}

	// 5. Newer round (w1 is on round 2) with a new op expecting round 1 -> StaleRoundError.
	var stale *workerops.StaleRoundError
	if _, err := f.svc.Instruct(ctx, f.coord, op("batch-stale-op"), workerops.Instruction{
		Worker:        "w1",
		Instructions:  "stale round direction",
		RoundCheck:    workerops.RoundCheckExact,
		ExpectedRound: 1,
	}, makeEnqueue("unused-stale")); !errors.As(err, &stale) || stale.ExpectedRound != 1 || stale.ActualRound != 2 {
		t.Fatalf("stale round err = %v, want StaleRoundError(expected=1, actual=2)", err)
	}
	if enqueued["w1"] != 1 {
		t.Fatalf("stale round must not enqueue a new job; w1 enqueued %d", enqueued["w1"])
	}

	// Silence unused import check for db.
	_ = db.NullString
}

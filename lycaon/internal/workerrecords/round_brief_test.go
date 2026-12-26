package workerrecords_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Each round keeps the standing brief it was admitted with, after any change
// its admission made, whichever way the brief changed; a later change never
// rewrites an earlier round.
func TestEachRoundKeepsTheBriefItWasAdmittedWith(t *testing.T) {
	f := newFixture(t)
	f.childActor(t, "child-1")
	w := f.createWorker(t, "create-fixer", workerrecords.WorkerSpec{Name: "fixer", ChildSessionID: "child-1", Charter: api.WorkerTaskCharter{Goal: "Charter A"}})
	admit := func(jobID string) {
		t.Helper()
		f.insertJob(t, jobID, coordSession, "child-1", "pending")
		_, err := f.store.AdmitRound(t.Context(), f.coord, op("admit-"+jobID), w.WorkerID, workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit "+jobID, err)
	}
	start := func(jobID, brief string) {
		t.Helper()
		f.insertJob(t, jobID, coordSession, "child-1", "pending")
		_, err := f.store.AdmitRound(t.Context(), f.coord, op("start-"+jobID), w.WorkerID,
			workerrecords.RoundSpec{JobID: jobID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "continue", Goal: brief})
		testutil.FailErr(t, "start "+jobID, err)
	}
	setBrief := func(id, brief string) {
		t.Helper()
		_, err := f.store.SetCharter(t.Context(), f.coord, op(id), w.WorkerID, api.WorkerTaskCharter{Goal: brief})
		testutil.FailErr(t, "set brief "+id, err)
	}

	admit("job-1")                       // admitted with the brief the worker was created with
	setBrief("brief-mid-1", "Charter B") // changed while round 1 runs
	f.settle(t, "job-1", "")
	admit("job-2") // admitted after a standalone change
	f.settle(t, "job-2", "")
	start("job-3", "Charter C") // the start itself replaces the brief
	f.settle(t, "job-3", "")
	start("job-4", "") // a start that leaves the brief as it is

	want := map[string]string{"job-1": "Charter A", "job-2": "Charter B", "job-3": "Charter C", "job-4": "Charter C"}
	rounds, err := f.store.Rounds(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "rounds", err)
	hist, err := f.store.ReadWorkerHistory(t.Context(), f.coord, w.WorkerID, workerrecords.HistoryReadSpec{
		RoundLimit: workerrecords.MaxPageRounds, SkipMessages: true,
	})
	testutil.FailErr(t, "rounds page", err)
	page := hist.Rounds
	if len(rounds) != len(want) || len(page) != len(want) {
		t.Fatalf("rounds = %d, page = %d, want %d", len(rounds), len(page), len(want))
	}
	for _, round := range append(rounds, page...) {
		if round.Brief != want[round.JobID] {
			t.Fatalf("round %d (%s) brief = %q, want %q", round.Ordinal, round.JobID, round.Brief, want[round.JobID])
		}
		byJob, ok, err := f.store.RoundByJob(t.Context(), round.JobID)
		testutil.FailErr(t, "round by job", err)
		if !ok || byJob.Brief != want[round.JobID] {
			t.Fatalf("round by job %s = %+v ok=%v", round.JobID, byJob, ok)
		}
	}
}

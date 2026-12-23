package workerops_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInstructOversizedBodyRefusedAndStoresNothing(t *testing.T) {
	f := newFixture(t)
	f.job(t, "job-1", api.WorkerStatusRunning, "")
	_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)

	oversized := strings.Repeat("x", workerrecords.MaxMessageBodyBytes+1)
	_, err = f.svc.Instruct(t.Context(), f.coord, op("over-running"), workerops.Instruction{
		Worker: "surveyor", Instructions: oversized, Goal: "Should not apply",
	}, f.enqueue("unused"))
	if !errors.Is(err, workerrecords.ErrMessageTooLarge) {
		t.Fatalf("working worker oversized err = %v, want ErrMessageTooLarge", err)
	}
	w, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker", err)
	if w.Charter.Goal != "" {
		t.Fatalf("brief mutated on oversized instruct: %q", w.Charter.Goal)
	}
	msgs, err := f.records.History(t.Context(), f.coord, f.workerID, 0, 10)
	testutil.FailErr(t, "history", err)
	if len(msgs) != 0 {
		t.Fatalf("oversized instruct stored messages: %+v", msgs)
	}

	// Stopped worker also refuses oversized body in StartRound and stores no round or message.
	f.settle(t, "job-1", "complete", "")
	_, err = f.svc.Instruct(t.Context(), f.coord, op("over-stopped"), workerops.Instruction{
		Worker: "surveyor", Instructions: oversized, Goal: "Should not start",
	}, f.enqueue("job-2"))
	if !errors.Is(err, workerrecords.ErrMessageTooLarge) {
		t.Fatalf("stopped worker oversized err = %v, want ErrMessageTooLarge", err)
	}
	if len(f.released) != 0 {
		t.Fatalf("oversized instruct released a job: %+v", f.released)
	}
	rounds, err := f.records.Rounds(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "rounds", err)
	if len(rounds) != 1 {
		t.Fatalf("oversized instruct stored a round: %+v", rounds)
	}
}

func TestInstructBriefChangeAndMessageAreOneTransaction(t *testing.T) {
	f := newFixture(t)
	f.job(t, "job-1", api.WorkerStatusRunning, "")
	_, err := f.records.AdmitRound(t.Context(), f.coord, op("admit"), f.workerID, workerrecords.RoundSpec{JobID: "job-1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit", err)
	_, err = f.records.SetCharter(t.Context(), f.coord, op("orig-brief"), f.workerID, api.WorkerTaskCharter{Goal: "Original goal"})
	testutil.FailErr(t, "set original brief", err)

	// Inject a fault between the brief update and the message insert.
	_, err = f.db.ExecContext(t.Context(), `
		CREATE TRIGGER fail_instruct_message_insert
		BEFORE INSERT ON worker_messages
		BEGIN
			SELECT RAISE(ABORT, 'injected brief-message fault');
		END;
	`)
	testutil.FailErr(t, "create fault trigger", err)

	_, err = f.svc.Instruct(t.Context(), f.coord, op("instruct-atomic"), workerops.Instruction{
		Worker: "surveyor", Instructions: "pivot to the decoder", Goal: "Fix the decoder",
	}, f.enqueue("unused"))
	if err == nil || !strings.Contains(err.Error(), "injected brief-message fault") {
		t.Fatalf("expected injected fault, got %v", err)
	}

	// Neither the brief change nor the message committed.
	w, err := f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker after fault", err)
	if w.Charter.Goal != "Original goal" {
		t.Fatalf("brief changed despite message fault: got %q, want %q", w.Charter.Goal, "Original goal")
	}
	msgs, err := f.records.History(t.Context(), f.coord, f.workerID, 0, 10)
	testutil.FailErr(t, "history after fault", err)
	if len(msgs) != 0 {
		t.Fatalf("message stored despite fault: %+v", msgs)
	}

	// Clearing the fault and retrying the same operation commits both atomically.
	_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER fail_instruct_message_insert`)
	testutil.FailErr(t, "drop fault trigger", err)

	first, err := f.svc.Instruct(t.Context(), f.coord, op("instruct-atomic"), workerops.Instruction{
		Worker: "surveyor", Instructions: "pivot to the decoder", Goal: "Fix the decoder",
	}, f.enqueue("unused"))
	testutil.FailErr(t, "retry instruct", err)
	if first.Outcome != api.WorkerInstructOutcomeQueued || first.Round != 1 || first.InstructionSeq != 1 || first.JobID != "job-1" {
		t.Fatalf("first receipt = %+v", first)
	}

	w, err = f.records.Worker(t.Context(), f.coord, f.workerID)
	testutil.FailErr(t, "worker after commit", err)
	if w.Charter.Goal != "Fix the decoder" {
		t.Fatalf("brief = %q, want %q", w.Charter.Goal, "Fix the decoder")
	}

	// Even after round 1 settles and round 2 starts, replaying op("instruct-atomic")
	// returns the first outcome including round 1 and sequence 1.
	f.settle(t, "job-1", "complete", "")
	_, err = f.svc.Instruct(t.Context(), f.coord, op("start-round-2"), workerops.Instruction{
		Worker: "surveyor", Instructions: "start round two",
	}, f.enqueue("job-2"))
	testutil.FailErr(t, "start round 2", err)

	replay, err := f.svc.Instruct(t.Context(), f.coord, op("instruct-atomic"), workerops.Instruction{
		Worker: "surveyor", Instructions: "pivot to the decoder", Goal: "Fix the decoder",
	}, f.enqueue("unused"))
	testutil.FailErr(t, "replay after round 2", err)
	if replay != first {
		t.Fatalf("replay = %+v, want %+v", replay, first)
	}

	// Reusing either operation ID against a different worker is refused.
	_, err = f.records.CreateWorker(t.Context(), f.coord, op("create-other"), workerrecords.WorkerSpec{
		Name: "other", AgentType: "repo-researcher", ScopeMode: "read",
	})
	testutil.FailErr(t, "create other worker", err)
	for _, reusedOp := range []string{"instruct-atomic", "start-round-2"} {
		_, err = f.svc.Instruct(t.Context(), f.coord, op(reusedOp), workerops.Instruction{
			Worker: "other", Instructions: "cross-worker reuse",
		}, f.enqueue("unused"))
		if !errors.Is(err, workerrecords.ErrOperationConflict) {
			t.Fatalf("reused %s on other worker = %v, want ErrOperationConflict", reusedOp, err)
		}
	}
}

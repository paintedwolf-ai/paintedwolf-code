package workerrecords_test

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// A coordinator instructs only a running round; a stopped worker is started
// with AdmitRound.
func TestInstructionsNeedARunningRound(t *testing.T) {
	f := newFixture(t)
	w, _ := f.workerWithRound(t, "fixer", "child-1", "job-1")
	f.settle(t, "job-1", "")
	_, err := f.store.AppendMessage(t.Context(), f.coord, op("late"), w.WorkerID, workerrecords.MessageSpec{Body: "also the caller"})
	wantErr(t, "instruct a stopped worker", err, workerrecords.ErrNoRunningRound)
}

// An instruction not shown before its round settles stays outstanding and opens
// the next round alongside any new instruction; non-opening instructions travel
// through ListOutstanding(ExcludeRoundOpenings: true).
func TestUnshownInstructionsOpenTheNextRound(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "fixer", "child-1", "job-1")
	m1, err := f.store.AppendMessage(t.Context(), f.coord, op("queued"), w.WorkerID, workerrecords.MessageSpec{Body: "check the encoder too"})
	testutil.FailErr(t, "queue instruction", err)
	f.settle(t, "job-1", "")

	outstanding, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes})
	testutil.FailErr(t, "outstanding between rounds", err)
	if len(outstanding.Messages) != 1 || outstanding.Messages[0].Seq != m1.Seq || outstanding.Messages[0].Body != "check the encoder too" {
		t.Fatalf("outstanding = %+v", outstanding.Messages)
	}
	page, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes, ExcludeRoundOpenings: true})
	testutil.FailErr(t, "page between rounds", err)
	if len(page.Messages) != 0 {
		t.Fatalf("stopped worker got a page: %+v", page.Messages)
	}

	f.insertJob(t, "job-2", coordSession, "child-1", "pending")
	start, err := f.store.AdmitRound(t.Context(), f.coord, op("start-2"), w.WorkerID, workerrecords.RoundSpec{JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "add empty-input coverage"})
	testutil.FailErr(t, "start round", err)
	if start.Ordinal != 2 || start.InstructionSeq != 2 {
		t.Fatalf("start = %+v", start)
	}
	// AdmitRound records no read; both opening instructions stay outstanding until read.
	readsBefore, err := f.store.Messages.Reads(t.Context(), child, w.WorkerID, child.SessionID)
	testutil.FailErr(t, "reads after start", err)
	if len(readsBefore) != 0 {
		t.Fatalf("AdmitRound recorded reads: %+v", readsBefore)
	}
	frame, ok, err := f.store.RoundFrame(t.Context(), child)
	testutil.FailErr(t, "round 2 frame", err)
	if !ok || len(frame.Instructions) != 2 || frame.Instructions[0].Seq != m1.Seq || frame.Instructions[1].Seq != start.InstructionSeq {
		t.Fatalf("round 2 frame instructions = %+v, want [%d, %d]", frame.Instructions, m1.Seq, start.InstructionSeq)
	}
	_, err = f.store.AppendMessage(t.Context(), f.coord, op("follow-up"), w.WorkerID, workerrecords.MessageSpec{Body: "keep the old test name"})
	testutil.FailErr(t, "queue follow-up", err)
	page, err = f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes, ExcludeRoundOpenings: true})
	testutil.FailErr(t, "round 2 page", err)
	if len(page.Messages) != 1 || page.Messages[0].Body != "keep the old test name" || page.Messages[0].RoundOrdinal != 2 {
		t.Fatalf("round 2 page = %+v", page.Messages)
	}
	_, err = f.store.Messages.RecordOutcomes(t.Context(), child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{
		{WorkerID: w.WorkerID, Seq: m1.Seq},
		{WorkerID: w.WorkerID, Seq: start.InstructionSeq},
		{WorkerID: w.WorkerID, Seq: page.Messages[0].Seq},
	}}, "resp-r2")
	testutil.FailErr(t, "record round 2 reads", err)
	f.settle(t, "job-2", "")
	remaining, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes})
	testutil.FailErr(t, "round 2 remaining outstanding", err)
	if len(remaining.Messages) != 0 {
		t.Fatalf("delivered instructions still outstanding: %+v", remaining.Messages)
	}
}

// A brief or agent change commits with the round, and the child session's
// agent changes with the worker's.
func TestAdmitRoundAppliesProfileChanges(t *testing.T) {
	f := newFixture(t)
	w, _ := f.workerWithRound(t, "fixer", "child-1", "job-1")
	f.settle(t, "job-1", "")
	f.insertJob(t, "job-2", coordSession, "child-1", "pending")
	start := workerrecords.RoundSpec{JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "implement what you found",
		Goal: "Survey the parser", AgentType: "repo-researcher", ScopeMode: "read"}
	first, err := f.store.AdmitRound(t.Context(), f.coord, op("start-2"), w.WorkerID, start)
	testutil.FailErr(t, "start", err)
	again, err := f.store.AdmitRound(t.Context(), f.coord, op("start-2"), w.WorkerID, start)
	testutil.FailErr(t, "replay", err)
	if again != first {
		t.Fatalf("replay = %+v, first = %+v", again, first)
	}
	got, err := f.store.Worker(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "worker", err)
	if got.AgentType != "repo-researcher" || got.ScopeMode != "read" || got.Charter.Goal != "Survey the parser" {
		t.Fatalf("worker = %+v", got)
	}
	if n := countRows(t, f.db, `SELECT COUNT(*) FROM sessions WHERE id = 'child-1' AND agent_type = 'repo-researcher'`); n != 1 {
		t.Fatal("child session kept its old agent")
	}
	f.insertJob(t, "job-3", coordSession, "child-1", "pending")
	_, err = f.store.AdmitRound(t.Context(), f.coord, op("start-3"), w.WorkerID, workerrecords.RoundSpec{JobID: "job-3", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "x"})
	wantErr(t, "second round while one runs", err, workerrecords.ErrRoundUnsettled)
	_, err = f.store.AdmitRound(t.Context(), f.coord, op("start-4"), w.WorkerID, workerrecords.RoundSpec{JobID: "job-3", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "x", AgentType: "implementer"})
	wantErr(t, "agent without scope", err, workerrecords.ErrInvalidProfile)
}

// A job names its worker from admission and its result handle once settled;
// a job that runs no worker round names nothing.
func TestNamesByJobFollowsTheRound(t *testing.T) {
	f := newFixture(t)
	f.workerWithRound(t, "fixer", "child-1", "job-1")
	names, ok, err := f.store.NamesByJob(t.Context(), "job-1")
	testutil.FailErr(t, "names while running", err)
	if !ok || names.Worker != "fixer" || names.Handle != "" {
		t.Fatalf("running names = %+v ok=%v", names, ok)
	}
	f.insertResult(t, "result-1", "job-1")
	f.settle(t, "job-1", "")
	names, ok, err = f.store.NamesByJob(t.Context(), "job-1")
	testutil.FailErr(t, "names once settled", err)
	if !ok || names.Worker != "fixer" || names.Handle != "result-1" {
		t.Fatalf("settled names = %+v ok=%v", names, ok)
	}
	if _, ok, err := f.store.NamesByJob(t.Context(), "job-other"); ok || err != nil {
		t.Fatalf("job without a round: ok=%v err=%v", ok, err)
	}
}

// A round after one that kept nothing says so when its workspace had to be
// prepared for it.
func TestRoundFrameNamesAWorkspacePreparedForIt(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "fixer", "child-1", "job-1")
	prepare := func(id, ref string, generation int64) {
		_, err := f.store.RecordPreparation(t.Context(), f.coord, op(id), w.WorkerID, workerrecords.Preparation{PreparationRef: ref, BindingGeneration: generation})
		testutil.FailErr(t, id, err)
	}
	prepare("prep-1", "/lanes/fixer.1", 1)
	f.insertResult(t, "result-1", "job-1")
	f.settle(t, "job-1", "")
	f.insertJob(t, "job-2", coordSession, "child-1", "pending")
	_, err := f.store.AdmitRound(t.Context(), f.coord, op("start-2"), w.WorkerID, workerrecords.RoundSpec{JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "go on"})
	testutil.FailErr(t, "start round 2", err)
	workspace := func() string {
		frame, ok, err := f.store.RoundFrame(t.Context(), child)
		if err != nil || !ok {
			t.Fatalf("frame: ok=%v err=%v", ok, err)
		}
		return frame.Workspace
	}
	if got := workspace(); got != workerrecords.WorkspaceRetained {
		t.Fatalf("workspace of the kept lane = %q", got)
	}
	prepare("prep-2", "/lanes/fixer.2", 2)
	if got := workspace(); got != workerrecords.WorkspaceRestarted {
		t.Fatalf("workspace prepared for the round = %q", got)
	}
}

// A later round's frame carries the charter, every instruction the round has
// received, how its workspace was prepared and what became of its last
// changes; a first round's frame carries its charter alone. A new goal
// replaces the whole charter.
func TestRoundFrameCarriesTheRoundsStartingPoint(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "fixer", "child-1", "job-1")
	charter := api.WorkerTaskCharter{Goal: "Fix the parser", DoneWhen: []string{"The parser tests pass"}}
	_, err := f.store.SetCharter(t.Context(), f.coord, op("charter"), w.WorkerID, charter)
	testutil.FailErr(t, "set charter", err)
	first, ok, err := f.store.RoundFrame(t.Context(), child)
	testutil.FailErr(t, "first frame", err)
	if !ok || first.Ordinal != 1 || !reflect.DeepEqual(first.Charter, charter) || first.Workspace != "" || len(first.Instructions) != 0 || len(first.EarlierResults) != 0 {
		t.Fatalf("first frame = %+v ok=%v", first, ok)
	}
	f.insertResult(t, "result-1", "job-1")
	f.settle(t, "job-1", "cp-1")
	_, err = f.store.SetChange(t.Context(), f.coord, op("reject-1"), "result-1", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject", err)
	f.insertJob(t, "job-2", coordSession, "child-1", "pending")
	_, err = f.store.AdmitRound(t.Context(), f.coord, op("start-2"), w.WorkerID, workerrecords.RoundSpec{JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "try the other parser", Goal: "Switch parsers"})
	testutil.FailErr(t, "start round 2", err)
	_, err = f.store.RecordPreparation(t.Context(), f.coord, op("prep-2"), w.WorkerID, workerrecords.Preparation{PreparationRef: "/lanes/fixer.2", BindingGeneration: 2})
	testutil.FailErr(t, "prepare", err)
	_, err = f.store.AppendMessage(t.Context(), f.coord, op("mid-round"), w.WorkerID, workerrecords.MessageSpec{Body: "keep the old tests"})
	testutil.FailErr(t, "mid-round instruction", err)
	frame, ok, err := f.store.RoundFrame(t.Context(), child)
	testutil.FailErr(t, "second frame", err)
	if !ok || frame.Ordinal != 2 || !reflect.DeepEqual(frame.Charter, api.WorkerTaskCharter{Goal: "Switch parsers"}) || frame.PriorChange != workerrecords.ChangeRejected || frame.Workspace != workerrecords.WorkspaceReset {
		t.Fatalf("second frame = %+v ok=%v", frame, ok)
	}
	if len(frame.Instructions) != 1 || frame.Instructions[0].Body != "try the other parser" {
		t.Fatalf("instructions = %+v, want only opening instruction", frame.Instructions)
	}
	// A settled result stays citable whatever became of its changes.
	if len(frame.EarlierResults) != 1 || frame.EarlierResults[0] != "result-1" {
		t.Fatalf("earlier results in frame = %v", frame.EarlierResults)
	}
	earlier, err := f.store.EarlierResults(t.Context(), child)
	testutil.FailErr(t, "earlier results", err)
	if len(earlier) != 1 || earlier[0] != "result-1" {
		t.Fatalf("earlier results = %v", earlier)
	}
}

func TestRoundProvenanceNamesTheWorkersLatestMessageToItsCoordinator(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "fixer", "child-1", "job-1")
	prov, ok, err := f.store.RoundProvenanceByJob(t.Context(), "job-1")
	testutil.FailErr(t, "provenance before any message", err)
	if !ok || prov.Worker != "fixer" || prov.LatestSentSeq != 0 {
		t.Fatalf("provenance = %+v ok=%v before the worker sent anything", prov, ok)
	}
	_, err = f.store.AppendMessage(t.Context(), f.coord, op("instruct-1"), w.WorkerID, workerrecords.MessageSpec{Body: "start with the parser"})
	testutil.FailErr(t, "instruct", err)
	sent, err := f.store.AppendMessage(t.Context(), child, op("report-1"), w.WorkerID, workerrecords.MessageSpec{Body: "the parser drops trailing commas"})
	testutil.FailErr(t, "worker message", err)
	_, err = f.store.AppendMessage(t.Context(), f.coord, op("instruct-2"), w.WorkerID, workerrecords.MessageSpec{Body: "fix it"})
	testutil.FailErr(t, "later instruction", err)
	prov, _, err = f.store.RoundProvenanceByJob(t.Context(), "job-1")
	testutil.FailErr(t, "provenance", err)
	if prov.LatestSentSeq != sent.Seq {
		t.Fatalf("latest sent = %d, want the worker's message %d", prov.LatestSentSeq, sent.Seq)
	}
}

func TestAdmitRoundTxContinuationAndValidation(t *testing.T) {
	f := newFixture(t)
	w, _ := f.workerWithRound(t, "fixer", "child-1", "job-1")
	f.settle(t, "job-1", "")
	f.insertJob(t, "job-2", coordSession, "child-1", "pending")

	host := workerrecords.Actor{SessionID: coordSession, Role: workerrecords.RoleHost, PrincipalID: "settlement:job-1"}
	tx, err := f.db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin tx", err)
	defer func() { _ = tx.Rollback() }()

	// Host continuation may not write a coordinator message or change profile.
	_, err = f.store.AdmitRoundTx(t.Context(), tx, host, "settle-bad-1", w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-2", StartedBy: api.WorkerRoundStartedByContinuation, ExecutionTarget: "local", Instruction: "forbidden",
	})
	wantErr(t, "continuation with instruction", err, workerrecords.ErrInvalidRound)
	_, err = f.store.AdmitRoundTx(t.Context(), tx, host, "settle-bad-2", w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-2", StartedBy: api.WorkerRoundStartedByContinuation, ExecutionTarget: "local", Goal: "forbidden",
	})
	wantErr(t, "continuation with goal", err, workerrecords.ErrInvalidRound)

	rec, err := f.store.AdmitRoundTx(t.Context(), tx, host, "settle-ok", w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-2", StartedBy: api.WorkerRoundStartedByContinuation, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit continuation tx", err)
	if rec.Ordinal != 2 || rec.InstructionSeq != 0 {
		t.Fatalf("receipt = %+v", rec)
	}
	testutil.FailErr(t, "commit tx", tx.Commit())

	rounds, err := f.store.Rounds(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "rounds", err)
	if len(rounds) != 2 || rounds[1].StartedBy != api.WorkerRoundStartedByContinuation {
		t.Fatalf("rounds = %+v", rounds)
	}
}

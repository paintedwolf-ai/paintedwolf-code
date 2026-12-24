package workerrecords_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func bodyForFramedSize(seq int64, workerName string, targetBytes int, fill byte) string {
	overhead := workerrecords.FramedMessageBytes(workerrecords.Message{Seq: seq}, workerName)
	return strings.Repeat(string(fill), targetBytes-overhead)
}

func TestBodyLimitRefusesOversizedUTF8AndStoresNothing(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "fixer", "child-1", "job-1")

	// Exact framed limit (ASCII) is accepted and stored whole.
	exactASCII := bodyForFramedSize(1, "", workerrecords.MaxMessageBodyBytes, 'a')
	r1, err := f.store.AppendMessage(t.Context(), f.coord, op("exact-ascii"), w.WorkerID, workerrecords.MessageSpec{Body: exactASCII})
	testutil.FailErr(t, "exact ASCII framed limit", err)
	if r1.Seq != 1 || r1.RoundOrdinal != 1 || r1.JobID != "job-1" {
		t.Fatalf("receipt = %+v", r1)
	}

	// Exact framed limit (multi-byte UTF-8) from worker (includes worker name prefix) is accepted and stored whole.
	workerOverhead := workerrecords.FramedMessageBytes(workerrecords.Message{Seq: 2}, "fixer")
	rem := workerrecords.MaxMessageBodyBytes - workerOverhead
	exactMultiByte := strings.Repeat("é", rem/2) + strings.Repeat("a", rem%2)
	r2, err := f.store.AppendMessage(t.Context(), child, op("exact-utf8"), w.WorkerID, workerrecords.MessageSpec{Body: exactMultiByte})
	testutil.FailErr(t, "exact UTF-8 framed limit", err)
	if r2.Seq != 2 {
		t.Fatalf("receipt = %+v", r2)
	}
	stored, err := f.store.Messages.History(t.Context(), f.coord, w.WorkerID, 0, 10)
	testutil.FailErr(t, "history after exact-limit sends", err)
	if len(stored) != 2 || stored[0].Body != exactMultiByte || stored[1].Body != exactASCII {
		t.Fatalf("stored messages did not preserve whole bodies: count=%d", len(stored))
	}

	msgsBefore := countRows(t, f.db, `SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, w.WorkerID)
	opsBefore := countRows(t, f.db, `SELECT COUNT(*) FROM worker_operations`)

	for _, tc := range []struct {
		name  string
		actor workerrecords.Actor
		spec  workerrecords.MessageSpec
	}{
		{"ascii over framed limit by 1", f.coord, workerrecords.MessageSpec{Body: bodyForFramedSize(3, "", workerrecords.MaxMessageBodyBytes+1, 'a'), Goal: "Should not commit"}},
		{"multibyte over framed limit with fewer runes", child, workerrecords.MessageSpec{Body: strings.Repeat("é", workerrecords.MaxMessageBodyBytes/2)}},
		{"oversized artifact_ref", f.coord, workerrecords.MessageSpec{Body: "see ref", ArtifactRef: strings.Repeat("r", workerrecords.MaxMessageBodyBytes)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.store.AppendMessage(t.Context(), tc.actor, op("over-"+tc.name), w.WorkerID, tc.spec)
			wantErr(t, "oversized append", err, workerrecords.ErrMessageTooLarge)
			var tooLarge *workerrecords.MessageTooLargeError
			if !errors.As(err, &tooLarge) || tooLarge.Bytes <= workerrecords.MaxMessageBodyBytes || tooLarge.Cap != workerrecords.MaxMessageBodyBytes || tooLarge.Error() == "" {
				t.Fatalf("err = %v, want *MessageTooLargeError over %d", err, workerrecords.MaxMessageBodyBytes)
			}
		})
	}

	if got := countRows(t, f.db, `SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, w.WorkerID); got != msgsBefore {
		t.Fatalf("oversized append stored a message: before=%d after=%d", msgsBefore, got)
	}
	if got := countRows(t, f.db, `SELECT COUNT(*) FROM worker_operations`); got != opsBefore {
		t.Fatalf("oversized append recorded an operation: before=%d after=%d", opsBefore, got)
	}

	// AdmitRound also enforces the framed limit (accepts exact, refuses +1 and stores nothing).
	f.settle(t, "job-1", "")
	f.insertJob(t, "job-2", coordSession, "child-1", "pending")
	_, err = f.store.AdmitRound(t.Context(), f.coord, op("start-over"), w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: bodyForFramedSize(3, "", workerrecords.MaxMessageBodyBytes+1, 'x'),
	})
	wantErr(t, "oversized admit round", err, workerrecords.ErrMessageTooLarge)
	if got := countRows(t, f.db, `SELECT COUNT(*) FROM worker_rounds WHERE worker_id = ?`, w.WorkerID); got != 1 {
		t.Fatalf("oversized AdmitRound created a round: count=%d", got)
	}

	exactStart := bodyForFramedSize(3, "", workerrecords.MaxMessageBodyBytes, 'y')
	started, err := f.store.AdmitRound(t.Context(), f.coord, op("start-exact"), w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: exactStart,
	})
	testutil.FailErr(t, "exact framed AdmitRound", err)
	if started.Ordinal != 2 || started.InstructionSeq != 3 {
		t.Fatalf("started = %+v", started)
	}
}

func TestHardPageAndFrameBoundsCountFramingOverhead(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "fixer", "child-1", "job-1")

	m1Body := bodyForFramedSize(1, "", workerrecords.MaxMessageBodyBytes, 'm')
	m2Body := bodyForFramedSize(2, "", workerrecords.MaxMessageBodyBytes, 'n')
	_, err := f.store.AppendMessage(t.Context(), f.coord, op("m1"), w.WorkerID, workerrecords.MessageSpec{Body: m1Body})
	testutil.FailErr(t, "m1", err)
	_, err = f.store.AppendMessage(t.Context(), f.coord, op("m2"), w.WorkerID, workerrecords.MessageSpec{Body: m2Body})
	testutil.FailErr(t, "m2", err)

	// ListOutstanding with a budget smaller than the first message's framed size
	// returns nothing with More=true and records no read.
	tiny, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{Limit: 10, MaxBytes: workerrecords.MaxMessageBodyBytes - 1})
	testutil.FailErr(t, "tiny budget", err)
	if len(tiny.Messages) != 0 || !tiny.More {
		t.Fatalf("tiny budget page = %+v, want empty with More=true", tiny)
	}
	if n := countRows(t, f.db, `SELECT COUNT(*) FROM worker_message_reads WHERE worker_id = ?`, w.WorkerID); n != 0 {
		t.Fatalf("tiny budget recorded a read row: %d", n)
	}

	// Settle round 1 with both 8 KiB instructions still unshown and admit round 2:
	// round 2's opening set keeps only instructions whose framed bytes fit strictly
	// within MaxFrameInstructionBytes (two 8 KiB framed instructions + header + "\n" exceed 16 KiB).
	f.settle(t, "job-1", "")
	f.insertJob(t, "job-2", coordSession, "child-1", "pending")
	_, err = f.store.AdmitRound(t.Context(), f.coord, op("admit-2"), w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 2", err)

	frame, ok, err := f.store.RoundFrame(t.Context(), child)
	testutil.FailErr(t, "round frame", err)
	if !ok || len(frame.Instructions) != 1 || frame.Instructions[0].Seq != 1 {
		t.Fatalf("frame instructions = %+v, want only seq 1 within hard budget", frame.Instructions)
	}
	frameBytes := len("Instructions this round:\n") + renderedPageBytes(frame.Instructions, "")
	if frameBytes > workerrecords.MaxFrameInstructionBytes {
		t.Fatalf("frame bytes = %d > %d", frameBytes, workerrecords.MaxFrameInstructionBytes)
	}

	// Two 8 KiB framed messages plus "\n" separator exceed MaxHistoryPageBytes (16 KiB),
	// so page 1 lists only the first message and never exceeds the budget.
	page1, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{Limit: 10, MaxBytes: workerrecords.MaxHistoryPageBytes})
	testutil.FailErr(t, "page 1", err)
	if len(page1.Messages) != 1 || !page1.More {
		t.Fatalf("page1 len=%d more=%v, want 1 with more", len(page1.Messages), page1.More)
	}
	if got := renderedPageBytes(page1.Messages, ""); got > workerrecords.MaxHistoryPageBytes {
		t.Fatalf("page1 framed bytes = %d > %d", got, workerrecords.MaxHistoryPageBytes)
	}
	_, err = f.store.Messages.RecordOutcomes(t.Context(), child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: page1.Messages[0].Seq}}}, "resp-1")
	testutil.FailErr(t, "record page 1", err)

	page2, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{Limit: 10, MaxBytes: workerrecords.MaxHistoryPageBytes})
	testutil.FailErr(t, "page 2", err)
	if len(page2.Messages) != 1 || page2.More {
		t.Fatalf("page2 len=%d more=%v, want 1 without more", len(page2.Messages), page2.More)
	}
}

func renderedPageBytes(msgs []workerrecords.Message, workerName string) int {
	total := 0
	for i, m := range msgs {
		if i > 0 {
			total++
		}
		total += workerrecords.FramedMessageBytes(m, workerName)
	}
	return total
}

func TestAppendMessageBriefChangeIsAtomicAndIdempotent(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "fixer", "child-1", "job-1")
	_, err := f.store.SetCharter(t.Context(), f.coord, op("initial-brief"), w.WorkerID, api.WorkerTaskCharter{Goal: "Original brief"})
	testutil.FailErr(t, "initial brief", err)

	// Workers cannot change the standing brief.
	_, err = f.store.AppendMessage(t.Context(), child, op("worker-goal"), w.WorkerID, workerrecords.MessageSpec{Body: "hi", Goal: "Hijack"})
	wantErr(t, "worker setting goal", err, workerrecords.ErrCoordinatorOnly)

	// Inject a fault between the brief update and the message insert.
	_, err = f.db.ExecContext(t.Context(), `
		CREATE TRIGGER fail_worker_message_insert
		BEFORE INSERT ON worker_messages
		BEGIN
			SELECT RAISE(ABORT, 'injected message fault');
		END;
	`)
	testutil.FailErr(t, "create fault trigger", err)

	_, err = f.store.AppendMessage(t.Context(), f.coord, op("atomic-op"), w.WorkerID, workerrecords.MessageSpec{
		Body: "switch to the streaming parser",
		Goal: "Use the streaming parser",
	})
	if err == nil || !strings.Contains(err.Error(), "injected message fault") {
		t.Fatalf("expected injected fault, got %v", err)
	}

	gotWorker, err := f.store.Worker(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "worker after fault", err)
	if gotWorker.Charter.Goal != "Original brief" {
		t.Fatalf("brief leaked after fault: got %q, want %q", gotWorker.Charter.Goal, "Original brief")
	}
	if n := countRows(t, f.db, `SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, w.WorkerID); n != 0 {
		t.Fatalf("message leaked after fault: count=%d", n)
	}

	// Drop the trigger and retry with the same operation ID: both commit together.
	_, err = f.db.ExecContext(t.Context(), `DROP TRIGGER fail_worker_message_insert`)
	testutil.FailErr(t, "drop fault trigger", err)

	first, err := f.store.AppendMessage(t.Context(), f.coord, op("atomic-op"), w.WorkerID, workerrecords.MessageSpec{
		Body: "switch to the streaming parser",
		Goal: "Use the streaming parser",
	})
	testutil.FailErr(t, "retry after fault", err)
	if first.Seq != 1 || first.RoundOrdinal != 1 || first.JobID != "job-1" {
		t.Fatalf("first receipt = %+v", first)
	}

	// Replaying the same operation ID returns the exact first receipt.
	replay, err := f.store.AppendMessage(t.Context(), f.coord, op("atomic-op"), w.WorkerID, workerrecords.MessageSpec{
		Body: "switch to the streaming parser",
		Goal: "Use the streaming parser",
	})
	testutil.FailErr(t, "replay", err)
	if replay != first {
		t.Fatalf("replay = %+v, want %+v", replay, first)
	}
	if n := countRows(t, f.db, `SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, w.WorkerID); n != 1 {
		t.Fatalf("replay duplicated message: count=%d", n)
	}

	// Reusing the operation ID with a different goal is refused.
	_, err = f.store.AppendMessage(t.Context(), f.coord, op("atomic-op"), w.WorkerID, workerrecords.MessageSpec{
		Body: "switch to the streaming parser",
		Goal: "Different goal",
	})
	wantErr(t, "conflicting replay", err, workerrecords.ErrOperationConflict)

	// Hook failure rolls back both brief and message.
	hookErr := errors.New("hook failed")
	_, err = f.store.AppendMessage(t.Context(), f.coord, workerrecords.Op{
		ID: "hook-fail-op",
		Hook: func(context.Context, *sql.Tx, any) error {
			return hookErr
		},
	}, w.WorkerID, workerrecords.MessageSpec{Body: "second", Goal: "Rolled back brief"})
	if !errors.Is(err, hookErr) {
		t.Fatalf("err = %v, want hookErr", err)
	}
	gotWorker, err = f.store.Worker(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "worker after hook fail", err)
	if gotWorker.Charter.Goal != "Use the streaming parser" {
		t.Fatalf("brief leaked after hook fail: %q", gotWorker.Charter.Goal)
	}
	if n := countRows(t, f.db, `SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, w.WorkerID); n != 1 {
		t.Fatalf("message leaked after hook fail: count=%d", n)
	}
}

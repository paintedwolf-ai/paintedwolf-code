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

func TestBodyLimitRefusesOversizedUTF8AndStoresNothing(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "fixer", "child-1", "job-1")

	exactASCII := strings.Repeat("a", workerrecords.MaxMessageBodyBytes)
	r1, err := f.store.AppendMessage(t.Context(), f.coord, op("exact-ascii"), w.WorkerID, workerrecords.MessageSpec{Body: exactASCII})
	testutil.FailErr(t, "exact ASCII limit", err)
	if r1.Seq != 1 || r1.RoundOrdinal != 1 || r1.JobID != "job-1" {
		t.Fatalf("receipt = %+v", r1)
	}

	// 2,730 * 3-byte runes = 8,190 bytes + 2 ASCII bytes = 8,192 UTF-8 bytes.
	exactMultiByte := strings.Repeat("é", 4096) // 4096 * 2 = 8192 bytes
	r2, err := f.store.AppendMessage(t.Context(), child, op("exact-utf8"), w.WorkerID, workerrecords.MessageSpec{Body: exactMultiByte})
	testutil.FailErr(t, "exact UTF-8 limit", err)
	if r2.Seq != 2 {
		t.Fatalf("receipt = %+v", r2)
	}

	msgsBefore := countRows(t, f.db, `SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, w.WorkerID)
	opsBefore := countRows(t, f.db, `SELECT COUNT(*) FROM worker_operations`)

	for _, tc := range []struct {
		name  string
		actor workerrecords.Actor
		body  string
	}{
		{"ascii over by 1", f.coord, strings.Repeat("a", workerrecords.MaxMessageBodyBytes+1)},
		{"multibyte over by 2 bytes with fewer runes", child, strings.Repeat("é", 4097)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := f.store.AppendMessage(t.Context(), tc.actor, op("over-"+tc.name), w.WorkerID, workerrecords.MessageSpec{Body: tc.body, Goal: "Should not commit"})
			wantErr(t, "oversized append", err, workerrecords.ErrMessageTooLarge)
		})
	}

	if got := countRows(t, f.db, `SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, w.WorkerID); got != msgsBefore {
		t.Fatalf("oversized append stored a message: before=%d after=%d", msgsBefore, got)
	}
	if got := countRows(t, f.db, `SELECT COUNT(*) FROM worker_operations`); got != opsBefore {
		t.Fatalf("oversized append recorded an operation: before=%d after=%d", opsBefore, got)
	}

	// StartRound also enforces the limit and stores nothing.
	f.settle(t, "job-1", "")
	f.insertJob(t, "job-2", coordSession, "child-1", "pending")
	_, err = f.store.StartRound(t.Context(), f.coord, op("start-over"), w.WorkerID, workerrecords.RoundStart{
		JobID: "job-2", ExecutionTarget: "local", Instruction: strings.Repeat("x", workerrecords.MaxMessageBodyBytes+1),
	})
	wantErr(t, "oversized start round", err, workerrecords.ErrMessageTooLarge)
	if got := countRows(t, f.db, `SELECT COUNT(*) FROM worker_rounds WHERE worker_id = ?`, w.WorkerID); got != 1 {
		t.Fatalf("oversized StartRound created a round: count=%d", got)
	}
}

func TestHardPageAndFrameBoundsCountFramingOverhead(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "fixer", "child-1", "job-1")

	maxBody := strings.Repeat("m", workerrecords.MaxMessageBodyBytes)
	_, err := f.store.AppendMessage(t.Context(), f.coord, op("m1"), w.WorkerID, workerrecords.MessageSpec{Body: maxBody})
	testutil.FailErr(t, "m1", err)
	_, err = f.store.AppendMessage(t.Context(), f.coord, op("m2"), w.WorkerID, workerrecords.MessageSpec{Body: maxBody})
	testutil.FailErr(t, "m2", err)

	// OpenPageBounded with a budget smaller than the first message's framed size
	// returns nothing with More=true and opens no delivery page.
	tiny, err := f.store.OpenPageBounded(t.Context(), child, w.WorkerID, 0, 10, workerrecords.MaxMessageBodyBytes)
	testutil.FailErr(t, "tiny budget", err)
	if tiny.ID != "" || len(tiny.Messages) != 0 || !tiny.More {
		t.Fatalf("tiny budget page = %+v, want empty with More=true", tiny)
	}
	if n := countRows(t, f.db, `SELECT COUNT(*) FROM worker_message_deliveries WHERE worker_id = ?`, w.WorkerID); n != 0 {
		t.Fatalf("tiny budget opened a delivery row: %d", n)
	}

	// Two 8 KiB messages plus framing exceed MaxHistoryPageBytes (16 KiB), so
	// page 1 delivers only the first message and never exceeds the budget.
	page1, err := f.store.OpenPageBounded(t.Context(), child, w.WorkerID, 0, 10, workerrecords.MaxHistoryPageBytes)
	testutil.FailErr(t, "page 1", err)
	if len(page1.Messages) != 1 || !page1.More {
		t.Fatalf("page1 len=%d more=%v, want 1 with more", len(page1.Messages), page1.More)
	}
	if got := renderedPageBytes(page1.Messages, ""); got > workerrecords.MaxHistoryPageBytes {
		t.Fatalf("page1 framed bytes = %d > %d", got, workerrecords.MaxHistoryPageBytes)
	}
	testutil.FailErr(t, "commit page 1", f.store.CommitPage(t.Context(), child, w.WorkerID, 0, page1.ID))

	page2, err := f.store.OpenPageBounded(t.Context(), child, w.WorkerID, 0, 10, workerrecords.MaxHistoryPageBytes)
	testutil.FailErr(t, "page 2", err)
	if len(page2.Messages) != 1 || page2.More {
		t.Fatalf("page2 len=%d more=%v, want 1 without more", len(page2.Messages), page2.More)
	}

	// RoundFrame keeps only instructions whose framed bytes fit strictly within
	// MaxFrameInstructionBytes (two 8 KiB instructions + framing exceed 16 KiB).
	frame, ok, err := f.store.RoundFrame(t.Context(), child)
	testutil.FailErr(t, "round frame", err)
	if !ok || len(frame.Instructions) != 1 || frame.Instructions[0].Seq != 1 {
		t.Fatalf("frame instructions = %+v, want only seq 1 within hard budget", frame.Instructions)
	}
	frameBytes := len("Instructions this round:\n") + renderedPageBytes(frame.Instructions, "")
	if frameBytes > workerrecords.MaxFrameInstructionBytes {
		t.Fatalf("frame bytes = %d > %d", frameBytes, workerrecords.MaxFrameInstructionBytes)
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

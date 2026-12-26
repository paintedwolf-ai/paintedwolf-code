package workerrecords_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// Invariant I2 and store enforcement: every read must name an existing message
// addressed to the actor's session, uses host time, cannot be written on behalf
// of another session, and once written is never changed by a repeat.
func TestMessageReadsEnforcementFirstReadStandsAndOutstandingAgreement(t *testing.T) {
	f := newFixture(t)
	clock := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	f.store.SetClock(func() time.Time { return clock })

	w, child := f.workerWithRound(t, "alpha", "child-1", "job-1")
	m1, err := f.store.AppendMessage(t.Context(), f.coord, op("c-1"), w.WorkerID, workerrecords.MessageSpec{Body: "first instruction"})
	testutil.FailErr(t, "append c-1", err)
	m2, err := f.store.AppendMessage(t.Context(), child, op("w-1"), w.WorkerID, workerrecords.MessageSpec{Body: "worker note"})
	testutil.FailErr(t, "append w-1", err)

	// Store enforcement: missing message, wrong recipient, foreign session.
	_, err = f.store.Messages.RecordOutcomes(t.Context(), child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: 999}}}, "resp-bad")
	wantErr(t, "missing message", err, workerrecords.ErrMessageNotFound)
	_, err = f.store.Messages.RecordOutcomes(t.Context(), f.coord, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: m1.Seq}}}, "resp-wrong-side")
	wantErr(t, "coordinator reading worker instruction", err, workerrecords.ErrNotRecipient)
	_, err = f.store.Messages.RecordOutcomes(t.Context(), child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: m2.Seq}}}, "resp-wrong-side")
	wantErr(t, "worker reading coordinator message", err, workerrecords.ErrNotRecipient)
	_, err = f.store.Messages.RecordOutcomes(t.Context(), f.other, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: m1.Seq}}}, "resp-foreign")
	wantErr(t, "foreign session reading", err, workerrecords.ErrWorkerNotFound)

	// Atomic batch: one invalid ref rolls back the whole batch.
	_, err = f.store.Messages.RecordOutcomes(t.Context(), child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{
		{WorkerID: w.WorkerID, Seq: m1.Seq},
		{WorkerID: w.WorkerID, Seq: m2.Seq},
	}}, "resp-atomic")
	wantErr(t, "mixed batch", err, workerrecords.ErrNotRecipient)
	reads, err := f.store.Messages.Reads(t.Context(), child, w.WorkerID, child.SessionID)
	testutil.FailErr(t, "reads after rolled back batch", err)
	if len(reads) != 0 {
		t.Fatalf("rolled back batch wrote reads: %+v", reads)
	}

	// First read records host time and ref; repeat after clock advance is a no-op.
	clock = clock.Add(5 * time.Second)
	wantReadAt := timelayout.Format(clock)
	n, err := f.store.Messages.RecordOutcomes(t.Context(), child, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: m1.Seq}}}, "resp-1")
	testutil.FailErr(t, "first read", err)
	if n != 1 {
		t.Fatalf("first read inserted = %d, want 1", n)
	}
	clock = clock.Add(10 * time.Minute)
	n, err = f.store.Messages.RecordOutcomes(t.Context(), child, workerrecords.MessageOutcomes{Queried: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: m1.Seq}}}, "resp-2")
	testutil.FailErr(t, "repeat read", err)
	if n != 0 {
		t.Fatalf("repeat read inserted = %d, want 0", n)
	}
	reads, err = f.store.Messages.Reads(t.Context(), child, w.WorkerID, child.SessionID)
	testutil.FailErr(t, "reads after repeat", err)
	got := reads[m1.Seq]
	if got.ReadAt != wantReadAt || got.Source != workerrecords.ReadSourcePresented || got.Ref != "resp-1" {
		t.Fatalf("first read mutated: got %+v, want read_at=%s source=presented ref=resp-1", got, wantReadAt)
	}

	// Trigger forbids in-place UPDATE on worker_message_reads.
	if _, err := f.db.ExecContext(t.Context(), `UPDATE worker_message_reads SET ref = 'mutated' WHERE worker_id = ? AND seq = ?`, w.WorkerID, m1.Seq); err == nil {
		t.Fatal("worker_message_reads updated in place")
	}

	// Hard byte bound: a message larger than MaxBytes is not returned, and More is true.
	bigBody := strings.Repeat("x", 500)
	big, err := f.store.AppendMessage(t.Context(), f.coord, op("c-big"), w.WorkerID, workerrecords.MessageSpec{Body: bigBody})
	testutil.FailErr(t, "append big", err)
	bigFramed := workerrecords.FramedMessageBytes(workerrecords.Message{Seq: big.Seq, Body: bigBody}, "")
	bounded, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{Limit: 10, MaxBytes: bigFramed - 1})
	testutil.FailErr(t, "hard byte bound", err)
	if len(bounded.Messages) != 0 || !bounded.More {
		t.Fatalf("hard byte bound returned %d messages (more=%v), want 0 (more=true)", len(bounded.Messages), bounded.More)
	}
	fit, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{Limit: 10, MaxBytes: bigFramed})
	testutil.FailErr(t, "exact byte bound", err)
	if len(fit.Messages) != 1 || fit.Messages[0].Seq != big.Seq || fit.More {
		t.Fatalf("exact byte bound returned %+v", fit)
	}

	// Block excludes from outstanding across all queries; a later read supersedes the block.
	_, err = f.store.Messages.RecordOutcomes(t.Context(), f.coord, workerrecords.MessageOutcomes{Screened: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: m2.Seq}}}, "")
	testutil.FailErr(t, "record block", err)
	coordOut, err := f.store.Messages.ListOutstanding(t.Context(), f.coord, w.WorkerID, workerrecords.OutstandingOptions{Limit: 10, MaxBytes: workerrecords.MaxHistoryPageBytes})
	testutil.FailErr(t, "coord outstanding after block", err)
	unreadCount, err := f.store.Messages.UnreadCoordinatorCount(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "unread count after block", err)
	pendingWorkers, err := f.store.Messages.PendingCoordinatorMessageWorkers(t.Context(), f.coord)
	testutil.FailErr(t, "pending workers after block", err)
	if len(coordOut.Messages) != 0 || unreadCount != 0 || len(pendingWorkers) != 0 {
		t.Fatalf("blocked message still outstanding: list=%d count=%d pending=%d", len(coordOut.Messages), unreadCount, len(pendingWorkers))
	}
	clock = clock.Add(time.Minute)
	n, err = f.store.Messages.RecordOutcomes(t.Context(), f.coord, workerrecords.MessageOutcomes{Queried: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: m2.Seq}}}, "cmd-1")
	testutil.FailErr(t, "read supersedes block", err)
	if n != 1 {
		t.Fatalf("read after block inserted = %d, want 1", n)
	}
	coordReads, err := f.store.Messages.Reads(t.Context(), f.coord, w.WorkerID, f.coord.SessionID)
	testutil.FailErr(t, "coord reads", err)
	if coordReads[m2.Seq].Ref != "cmd-1" {
		t.Fatalf("read after block = %+v", coordReads[m2.Seq])
	}
}

// Generated state machine over sends, reads, repeats, and blocks verifies I2
// and that ListOutstanding, UnreadCoordinatorCount, and
// PendingCoordinatorMessageWorkers always agree with the model.
func TestMessageReadsGeneratedSequenceInvariant(t *testing.T) {
	f := newFixture(t)
	clock := time.Date(2026, 12, 21, 11, 0, 0, 0, time.UTC)
	f.store.SetClock(func() time.Time { return clock })

	w, child := f.workerWithRound(t, "gen", "child-1", "job-1")
	rng := rand.New(rand.NewPCG(42, 99))

	type msgModel struct {
		toCoord bool
		read    bool
		readAt  string
		readRef string
		blocked bool
	}
	model := map[int64]*msgModel{}
	var seqs []int64

	for step := range 80 {
		clock = clock.Add(time.Second)
		action := rng.IntN(5)
		if len(seqs) == 0 {
			action = 0
		}
		switch action {
		case 0: // send message
			toCoord := rng.IntN(2) == 0
			sender := f.coord
			if toCoord {
				sender = child
			}
			rec, err := f.store.AppendMessage(t.Context(), sender, op(fmt.Sprintf("send-%d", step)), w.WorkerID, workerrecords.MessageSpec{
				Body: fmt.Sprintf("msg-%d", step),
			})
			testutil.FailErr(t, "send", err)
			model[rec.Seq] = &msgModel{toCoord: toCoord}
			seqs = append(seqs, rec.Seq)
		case 1, 2: // read (or repeat read)
			seq := seqs[rng.IntN(len(seqs))]
			m := model[seq]
			reader := child
			if m.toCoord {
				reader = f.coord
			}
			ref := fmt.Sprintf("resp-%d", step)
			n, err := f.store.Messages.RecordOutcomes(t.Context(), reader, workerrecords.MessageOutcomes{Presented: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: seq}}}, ref)
			testutil.FailErr(t, "record read", err)
			if m.read {
				if n != 0 {
					t.Fatalf("step %d: repeat read on seq %d inserted %d rows", step, seq, n)
				}
			} else {
				if n != 1 {
					t.Fatalf("step %d: first read on seq %d inserted %d rows", step, seq, n)
				}
				m.read = true
				m.readAt = timelayout.Format(clock)
				m.readRef = ref
			}
		case 3: // block
			seq := seqs[rng.IntN(len(seqs))]
			m := model[seq]
			reader := child
			if m.toCoord {
				reader = f.coord
			}
			_, err := f.store.Messages.RecordOutcomes(t.Context(), reader, workerrecords.MessageOutcomes{Screened: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: seq}}}, "")
			testutil.FailErr(t, "record block", err)
			m.blocked = true
		case 4: // verify agreement
			wantCoordOut := 0
			wantWorkerOut := 0
			for _, m := range model {
				if m.read || m.blocked {
					continue
				}
				if m.toCoord {
					wantCoordOut++
				} else {
					wantWorkerOut++
				}
			}
			cOut, err := f.store.Messages.ListOutstanding(t.Context(), f.coord, w.WorkerID, workerrecords.OutstandingOptions{Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes})
			testutil.FailErr(t, "list coord outstanding", err)
			wOut, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes})
			testutil.FailErr(t, "list worker outstanding", err)
			cCount, err := f.store.Messages.UnreadCoordinatorCount(t.Context(), f.coord, w.WorkerID)
			testutil.FailErr(t, "coord unread count", err)
			pending, err := f.store.Messages.PendingCoordinatorMessageWorkers(t.Context(), f.coord)
			testutil.FailErr(t, "pending workers", err)
			if len(cOut.Messages) != wantCoordOut || cCount != wantCoordOut || (wantCoordOut > 0) != (len(pending) == 1) {
				t.Fatalf("step %d: coordinator outstanding mismatch: list=%d count=%d pending=%d want=%d", step, len(cOut.Messages), cCount, len(pending), wantCoordOut)
			}
			if len(wOut.Messages) != wantWorkerOut {
				t.Fatalf("step %d: worker outstanding mismatch: list=%d want=%d", step, len(wOut.Messages), wantWorkerOut)
			}
		}
	}

	// Verify every recorded read retained its first read_at and ref.
	coordReads, err := f.store.Messages.Reads(t.Context(), f.coord, w.WorkerID, f.coord.SessionID)
	testutil.FailErr(t, "final coord reads", err)
	workerReads, err := f.store.Messages.Reads(t.Context(), child, w.WorkerID, child.SessionID)
	testutil.FailErr(t, "final worker reads", err)
	for seq, m := range model {
		table := workerReads
		if m.toCoord {
			table = coordReads
		}
		got, ok := table[seq]
		if ok != m.read {
			t.Fatalf("seq %d: stored read=%v, want %v", seq, ok, m.read)
		}
		if ok && (got.ReadAt != m.readAt || got.Ref != m.readRef) {
			t.Fatalf("seq %d: read mutated: got (%s, %s), want (%s, %s)", seq, got.ReadAt, got.Ref, m.readAt, m.readRef)
		}
	}
}

// Per-request lookups must use indexes and never scan worker_messages.
func TestOutstandingLookupsUseIndexes(t *testing.T) {
	f := newFixture(t)
	queries := []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "ListOutstandingWorkerMessages",
			sql: `EXPLAIN QUERY PLAN
				SELECT m.id, m.seq FROM worker_messages m
				WHERE m.worker_id = ? AND m.recipient_role = ?
				  AND NOT EXISTS (SELECT 1 FROM worker_message_reads r WHERE r.worker_id = m.worker_id AND r.seq = m.seq AND r.reader_session_id = ?)
				  AND NOT EXISTS (SELECT 1 FROM worker_message_blocks b WHERE b.worker_id = m.worker_id AND b.seq = m.seq AND b.reader_session_id = ?)
				ORDER BY m.seq LIMIT 10`,
			args: []any{"w1", "worker", "child-1", "child-1"},
		},
		{
			name: "CountUnreadWorkerMessagesByRole",
			sql: `EXPLAIN QUERY PLAN
				SELECT COUNT(*) FROM worker_messages m
				WHERE m.worker_id = ? AND m.recipient_role = ?
				  AND NOT EXISTS (SELECT 1 FROM worker_message_reads r WHERE r.worker_id = m.worker_id AND r.seq = m.seq AND r.reader_session_id = ?)
				  AND NOT EXISTS (SELECT 1 FROM worker_message_blocks b WHERE b.worker_id = m.worker_id AND b.seq = m.seq AND b.reader_session_id = ?)`,
			args: []any{"w1", "coordinator", "coord", "coord"},
		},
		{
			name: "ListPendingCoordinatorMessageWorkers",
			sql: `EXPLAIN QUERY PLAN
				SELECT w.id, w.name, MIN(m.created_at)
				FROM workers w JOIN worker_messages m ON m.worker_id = w.id
				WHERE w.session_id = ? AND m.recipient_role = 'coordinator'
				  AND NOT EXISTS (SELECT 1 FROM worker_message_reads r WHERE r.worker_id = m.worker_id AND r.seq = m.seq AND r.reader_session_id = ?)
				  AND NOT EXISTS (SELECT 1 FROM worker_message_blocks b WHERE b.worker_id = m.worker_id AND b.seq = m.seq AND b.reader_session_id = ?)
				GROUP BY w.id, w.name, w.created_at`,
			args: []any{"coord", "coord", "coord"},
		},
	}
	for _, tc := range queries {
		plan := func() []string {
			rows, err := f.db.QueryContext(t.Context(), tc.sql, tc.args...)
			testutil.FailErr(t, tc.name, err)
			defer func() { _ = rows.Close() }()
			var out []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				testutil.FailErr(t, "scan plan", rows.Scan(&id, &parent, &notused, &detail))
				out = append(out, detail)
			}
			testutil.FailErr(t, "plan rows err", rows.Err())
			return out
		}()
		joined := strings.Join(plan, "\n")
		if strings.Contains(joined, "SCAN m") || strings.Contains(joined, "SCAN worker_messages") {
			t.Fatalf("%s performs full scan on worker_messages:\n%s", tc.name, joined)
		}
	}
}

// A message at the 8,192-byte framed send limit fits whole inside the delivery
// page budget under ListOutstanding's hard byte bound.
func TestListOutstandingFitsMaxFramedMessage(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "bounded", "child-1", "job-1")

	const maxFramedBytes = workerrecords.MaxMessageBodyBytes
	artifactRef := "artifacts/note-001.md"
	overhead := workerrecords.FramedMessageBytes(workerrecords.Message{Seq: 1, Body: "a", ArtifactRef: artifactRef}, "") - 1
	body := strings.Repeat("a", maxFramedBytes-overhead)
	rec, err := f.store.AppendMessage(t.Context(), f.coord, op("max-framed"), w.WorkerID, workerrecords.MessageSpec{
		Body:        body,
		ArtifactRef: artifactRef,
	})
	testutil.FailErr(t, "append max framed message", err)

	for _, budget := range []int{workerrecords.MaxHistoryPageBytes, maxFramedBytes} {
		page, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{
			Limit:    workerrecords.MaxPageMessages,
			MaxBytes: budget,
		})
		testutil.FailErr(t, fmt.Sprintf("list outstanding budget=%d", budget), err)
		if len(page.Messages) != 1 || page.Messages[0].Seq != rec.Seq || page.More {
			t.Fatalf("budget=%d returned len=%d more=%v, want 1 message (seq %d) whole", budget, len(page.Messages), page.More, rec.Seq)
		}
		if got := workerrecords.FramedMessageBytes(page.Messages[0], ""); got != maxFramedBytes {
			t.Fatalf("budget=%d returned framed %d bytes, want %d", budget, got, maxFramedBytes)
		}
	}

	under, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{
		Limit:    workerrecords.MaxPageMessages,
		MaxBytes: maxFramedBytes - 1,
	})
	testutil.FailErr(t, "list outstanding under framed size", err)
	if len(under.Messages) != 0 || !under.More {
		t.Fatalf("budget=%d returned len=%d more=%v, want 0 (more=true)", maxFramedBytes-1, len(under.Messages), under.More)
	}
}

// CountUnreadWorkerMessagesByRole agrees with len(ListOutstandingWorkerMessages)
// over read, blocked, and unread messages on both coordinator and worker sides,
// including when read inside ReadWorkerHistory's single transaction.
func TestUnreadCountMatchesOutstandingBothSides(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	w, child := f.workerWithRound(t, "counts-parity", "child-1", "job-1")

	// Send 3 messages to the worker (1 read, 1 blocked, 1 new) and 3 to the
	// coordinator (1 read, 1 blocked, 1 new).
	wRead, err := f.store.AppendMessage(ctx, f.coord, op("w-read"), w.WorkerID, workerrecords.MessageSpec{Body: "to worker 1"})
	testutil.FailErr(t, "append w-read", err)
	wBlock, err := f.store.AppendMessage(ctx, f.coord, op("w-block"), w.WorkerID, workerrecords.MessageSpec{Body: "to worker 2"})
	testutil.FailErr(t, "append w-block", err)
	_, err = f.store.AppendMessage(ctx, f.coord, op("w-new"), w.WorkerID, workerrecords.MessageSpec{Body: "to worker 3"})
	testutil.FailErr(t, "append w-new", err)

	cRead, err := f.store.AppendMessage(ctx, child, op("c-read"), w.WorkerID, workerrecords.MessageSpec{Body: "to coord 1"})
	testutil.FailErr(t, "append c-read", err)
	cBlock, err := f.store.AppendMessage(ctx, child, op("c-block"), w.WorkerID, workerrecords.MessageSpec{Body: "to coord 2"})
	testutil.FailErr(t, "append c-block", err)
	_, err = f.store.AppendMessage(ctx, child, op("c-new"), w.WorkerID, workerrecords.MessageSpec{Body: "to coord 3"})
	testutil.FailErr(t, "append c-new", err)

	_, err = f.store.Messages.RecordOutcomes(ctx, child, workerrecords.MessageOutcomes{
		Queried:  []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: wRead.Seq}},
		Screened: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: wBlock.Seq}},
	}, "worker-read")
	testutil.FailErr(t, "record worker outcomes", err)
	_, err = f.store.Messages.RecordOutcomes(ctx, f.coord, workerrecords.MessageOutcomes{
		Queried:  []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: cRead.Seq}},
		Screened: []workerrecords.MessageRef{{WorkerID: w.WorkerID, Seq: cBlock.Seq}},
	}, "coord-read")
	testutil.FailErr(t, "record coord outcomes", err)

	opts := workerrecords.OutstandingOptions{Limit: workerrecords.MaxPageMessages, MaxBytes: workerrecords.MaxHistoryPageBytes}
	for _, tc := range []struct {
		name  string
		actor workerrecords.Actor
		pick  func(workerrecords.MessageCounts) int
	}{
		{"coordinator", f.coord, func(c workerrecords.MessageCounts) int { return c.UnreadCoordinatorCount }},
		{"worker", child, func(c workerrecords.MessageCounts) int { return c.UnreadWorkerCount }},
	} {
		out, err := f.store.Messages.ListOutstanding(ctx, tc.actor, w.WorkerID, opts)
		testutil.FailErr(t, tc.name+" list outstanding", err)
		counts, err := f.store.MessageCounts(ctx, tc.actor, w.WorkerID)
		testutil.FailErr(t, tc.name+" MessageCounts", err)
		hist, err := f.store.ReadWorkerHistory(ctx, tc.actor, w.WorkerID, workerrecords.HistoryReadSpec{
			SkipMessages:         true,
			IncludeMessageCounts: true,
		})
		testutil.FailErr(t, tc.name+" ReadWorkerHistory", err)
		if want := len(out.Messages); want != 1 || tc.pick(counts) != want || tc.pick(hist.MessageCounts) != want {
			t.Fatalf("%s: outstanding=%d MessageCounts=%d ReadWorkerHistory=%d, want all 1",
				tc.name, want, tc.pick(counts), tc.pick(hist.MessageCounts))
		}
	}
}

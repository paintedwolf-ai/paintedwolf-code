package workerrecords_test

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

func TestWorkerSnapshotAndHistoryIsolateConcurrentAnswer(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	child := f.childActor(t, "child-snap-ans")
	w, err := f.store.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-snap-ans"}, workerrecords.WorkerSpec{
		Name: "snap-ans", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child.SessionID,
	})
	testutil.FailErr(t, "create worker", err)
	f.insertJob(t, "job-snap-ans", coordSession, child.SessionID, "running")
	_, err = f.store.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-snap-ans"}, w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-snap-ans", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round", err)

	q, err := f.store.AppendMessage(ctx, child, workerrecords.Op{ID: "q-1"}, w.WorkerID, workerrecords.MessageSpec{
		Body: "which option?", NeedsReply: true,
	})
	testutil.FailErr(t, "append question", err)

	// Commit an answer between the message-page read and attachReplyMetadata.
	// Because WorkerSnapshot holds one BeginReadTx, it must show neither the
	// answer nor an answered reply state on the question.
	committed := false
	f.store.SetSnapshotHook(func(step string) {
		if step != "before_reply_metadata" || committed {
			return
		}
		committed = true
		_, aErr := f.store.AppendMessage(ctx, f.coord, workerrecords.Op{ID: "ans-1"}, w.WorkerID, workerrecords.MessageSpec{
			Body: "use option A", ReplyTo: []int64{q.Seq},
		})
		testutil.FailErr(t, "concurrent answer", aErr)
	})
	snap, err := f.store.WorkerSnapshot(ctx, f.coord, w.WorkerID)
	f.store.SetSnapshotHook(nil)
	testutil.FailErr(t, "snapshot during concurrent answer", err)
	if !committed {
		t.Fatal("snapshot hook never ran before_reply_metadata")
	}
	if len(snap.Messages) != 1 || snap.Messages[0].Seq != q.Seq || snap.Messages[0].ReplyState != workerrecords.ReplyStateWaiting {
		t.Fatalf("in-flight snapshot showed inconsistent answer/reply_state: %+v", snap.Messages)
	}

	// Next snapshot after the write sees both the answer and answered state together.
	after, err := f.store.WorkerSnapshot(ctx, f.coord, w.WorkerID)
	testutil.FailErr(t, "snapshot after answer", err)
	if len(after.Messages) != 2 {
		t.Fatalf("post-write snapshot has %d messages, want 2", len(after.Messages))
	}
	var gotQ *workerrecords.Message
	for i := range after.Messages {
		if after.Messages[i].Seq == q.Seq {
			gotQ = &after.Messages[i]
		}
	}
	if gotQ == nil || gotQ.ReplyState != workerrecords.ReplyStateAnswered {
		t.Fatalf("post-write question reply state = %+v, want answered", gotQ)
	}

	// Same check on ReadWorkerHistory with bounded messages for a second question.
	q2, err := f.store.AppendMessage(ctx, child, workerrecords.Op{ID: "q-2"}, w.WorkerID, workerrecords.MessageSpec{
		Body: "second question?", NeedsReply: true,
	})
	testutil.FailErr(t, "append q2", err)
	committed2 := false
	f.store.SetSnapshotHook(func(step string) {
		if step != "before_reply_metadata" || committed2 {
			return
		}
		committed2 = true
		_, aErr := f.store.AppendMessage(ctx, f.coord, workerrecords.Op{ID: "ans-2"}, w.WorkerID, workerrecords.MessageSpec{
			Body: "answer 2", ReplyTo: []int64{q2.Seq},
		})
		testutil.FailErr(t, "concurrent answer 2", aErr)
	})
	boundedSnap, err := f.store.ReadWorkerHistory(ctx, f.coord, w.WorkerID, workerrecords.HistoryReadSpec{
		RoundLimit: 1, MessageLimit: 10, MaxMessageBytes: workerrecords.MaxHistoryPageBytes,
	})
	f.store.SetSnapshotHook(nil)
	testutil.FailErr(t, "ReadWorkerHistory during concurrent answer", err)
	if !committed2 {
		t.Fatal("ReadWorkerHistory hook never ran before_reply_metadata")
	}
	for _, m := range boundedSnap.Messages {
		if m.Seq == q2.Seq && m.ReplyState != workerrecords.ReplyStateWaiting {
			t.Fatalf("ReadWorkerHistory showed q2 as %q without its answer in the page", m.ReplyState)
		}
	}
}

func TestWorkerSnapshotIsolatesConcurrentRoundSettlement(t *testing.T) {
	ctx := t.Context()
	f := newFixture(t)
	child := f.childActor(t, "child-snap-round")
	w, err := f.store.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-snap-round"}, workerrecords.WorkerSpec{
		Name: "snap-round", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child.SessionID,
	})
	testutil.FailErr(t, "create worker", err)
	f.insertJob(t, "job-snap-r1", coordSession, child.SessionID, "running")
	_, err = f.store.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-r1"}, w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-snap-r1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	_, err = f.store.AppendMessage(ctx, f.coord, workerrecords.Op{ID: "in-1"}, w.WorkerID, workerrecords.MessageSpec{Body: "round 1 instruction"})
	testutil.FailErr(t, "append round 1 instruction", err)

	// Settle round 1 and open round 2 with a new message right after Rounds
	// is read inside WorkerSnapshot.
	settled := false
	f.store.SetSnapshotHook(func(step string) {
		if step != "after_rounds" || settled {
			return
		}
		settled = true
		n, sErr := db.New(f.db).SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(stamp()), JobID: "job-snap-r1",
		})
		testutil.FailErr(t, "concurrent settle round 1", sErr)
		if n != 1 {
			t.Fatalf("settle touched %d rows", n)
		}
		f.insertJob(t, "job-snap-r2", coordSession, child.SessionID, "running")
		_, aErr := f.store.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-r2"}, w.WorkerID, workerrecords.RoundSpec{
			JobID: "job-snap-r2", ExecutionTarget: "local",
		})
		testutil.FailErr(t, "concurrent admit round 2", aErr)
		_, mErr := f.store.AppendMessage(ctx, f.coord, workerrecords.Op{ID: "in-2"}, w.WorkerID, workerrecords.MessageSpec{Body: "round 2 instruction"})
		testutil.FailErr(t, "concurrent round 2 message", mErr)
	})
	snap, err := f.store.WorkerSnapshot(ctx, f.coord, w.WorkerID)
	f.store.SetSnapshotHook(nil)
	testutil.FailErr(t, "snapshot during concurrent settlement", err)
	if !settled {
		t.Fatal("snapshot hook never ran after_rounds")
	}
	if len(snap.Rounds) != 1 || snap.Rounds[0].SettledAt != "" {
		t.Fatalf("in-flight snapshot rounds = %+v, want 1 unsettled round", snap.Rounds)
	}
	if len(snap.Messages) != 1 || snap.Messages[0].RoundOrdinal != 1 {
		t.Fatalf("in-flight snapshot leaked post-settlement messages: %+v", snap.Messages)
	}

	// Next snapshot sees both round 1 settled and round 2 with its message.
	after, err := f.store.WorkerSnapshot(ctx, f.coord, w.WorkerID)
	testutil.FailErr(t, "snapshot after settlement", err)
	if len(after.Rounds) != 2 || after.Rounds[0].SettledAt == "" || len(after.Messages) != 2 {
		t.Fatalf("post-settlement snapshot = %d rounds (r1 settled=%q), %d messages", len(after.Rounds), after.Rounds[0].SettledAt, len(after.Messages))
	}
}

func TestMessageCountsIsolatesConcurrentQuestion(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	child := f.childActor(t, "child-counts")
	w, err := f.store.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-counts"}, workerrecords.WorkerSpec{
		Name: "counts", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: child.SessionID,
	})
	testutil.FailErr(t, "create worker", err)
	f.insertJob(t, "job-counts", coordSession, child.SessionID, "running")
	_, err = f.store.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-counts"}, w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-counts", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round", err)

	injected := false
	var injectErr error
	f.store.SetSnapshotHook(func(step string) {
		if step != "after_unread" || injected {
			return
		}
		injected = true
		done := make(chan error, 1)
		go func() {
			_, err := f.store.AppendMessage(context.Background(), child, workerrecords.Op{ID: "q-counts"}, w.WorkerID, workerrecords.MessageSpec{
				Body: "first question", NeedsReply: true,
			})
			done <- err
		}()
		injectErr = <-done
	})
	defer f.store.SetSnapshotHook(nil)

	counts, err := f.store.MessageCounts(ctx, f.coord, w.WorkerID)
	testutil.FailErr(t, "MessageCounts during concurrent question", err)
	testutil.FailErr(t, "concurrent question append", injectErr)
	if !injected {
		t.Fatal("snapshot hook never ran after_unread")
	}
	if counts.UnreadCoordinatorCount != 0 || counts.RepliesWaiting != 0 {
		t.Fatalf("MessageCounts saw split state: %+v, want 0 unread and 0 waiting", counts)
	}

	after, err := f.store.MessageCounts(ctx, f.coord, w.WorkerID)
	testutil.FailErr(t, "MessageCounts after concurrent question", err)
	if after.UnreadCoordinatorCount != 1 || after.RepliesWaiting != 1 || after.MessageHistoryRevision <= counts.MessageHistoryRevision {
		t.Fatalf("MessageCounts after = %+v, want 1 unread, 1 waiting, rev > %d", after, counts.MessageHistoryRevision)
	}
}

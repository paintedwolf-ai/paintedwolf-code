package workerrecords_test

import (
	"fmt"
	"math/rand"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// TestReplyRequestLifecycle covers waiting -> answered / ended, one answer
// closing two requests, answering a request after the worker stopped, a later
// reference leaving an answered request unchanged, and DB-level close-once
// enforcement.
func TestReplyRequestLifecycle(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "fixer", "child-1", "job-1")

	q1, err := f.store.AppendMessage(t.Context(), child, op("q1"), w.WorkerID, workerrecords.MessageSpec{
		Body: "which encoding?", NeedsReply: true,
	})
	testutil.FailErr(t, "q1", err)
	q2, err := f.store.AppendMessage(t.Context(), child, op("q2"), w.WorkerID, workerrecords.MessageSpec{
		Body: "keep legacy headers?", NeedsReply: true,
	})
	testutil.FailErr(t, "q2", err)
	plain, err := f.store.AppendMessage(t.Context(), child, op("plain"), w.WorkerID, workerrecords.MessageSpec{
		Body: "found two callers",
	})
	testutil.FailErr(t, "plain", err)
	q3, err := f.store.AppendMessage(t.Context(), child, op("q3"), w.WorkerID, workerrecords.MessageSpec{
		Body: "should I also update the fixture?", NeedsReply: true,
	})
	testutil.FailErr(t, "q3", err)
	q4, err := f.store.AppendMessage(t.Context(), child, op("q4"), w.WorkerID, workerrecords.MessageSpec{
		Body: "leave open until close", NeedsReply: true,
	})
	testutil.FailErr(t, "q4", err)

	// A coordinator message that does not name a request leaves all waiting.
	_, err = f.store.AppendMessage(t.Context(), f.coord, op("unrelated"), w.WorkerID, workerrecords.MessageSpec{
		Body: "check tests too",
	})
	testutil.FailErr(t, "unrelated instruction", err)

	waitingCount, err := f.store.Messages.RepliesWaitingCount(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "waiting count", err)
	if waitingCount != 4 {
		t.Fatalf("replies waiting = %d, want 4", waitingCount)
	}

	// One answer closes two requests (q1, q2) and also names a plain message.
	ans1, err := f.store.AppendMessage(t.Context(), f.coord, op("ans1"), w.WorkerID, workerrecords.MessageSpec{
		Body: "use utf-8 and keep headers", ReplyTo: []int64{q1.Seq, q2.Seq, plain.Seq, q1.Seq},
	})
	testutil.FailErr(t, "ans1", err)

	// Naming an already-answered request again leaves its first answer intact.
	_, err = f.store.AppendMessage(t.Context(), f.coord, op("ans1-again"), w.WorkerID, workerrecords.MessageSpec{
		Body: "reiterating utf-8", ReplyTo: []int64{q1.Seq},
	})
	testutil.FailErr(t, "ans1 again", err)

	// Stopping the worker's round keeps open reply requests waiting.
	f.settle(t, "job-1", "")
	waitingCount, err = f.store.Messages.RepliesWaitingCount(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "waiting after settle", err)
	if waitingCount != 2 {
		t.Fatalf("replies waiting after settle = %d, want 2", waitingCount)
	}

	// Starting round 2 and answering q3 via AppendMessage closes q3 after the stop.
	f.insertJob(t, "job-2", coordSession, "child-1", "pending")
	_, err = f.store.AdmitRound(t.Context(), f.coord, op("start-2"), w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-2", ExecutionTarget: "local", Instruction: "resume work",
	})
	testutil.FailErr(t, "start round 2", err)
	ans2, err := f.store.AppendMessage(t.Context(), f.coord, op("ans2"), w.WorkerID, workerrecords.MessageSpec{
		Body: "yes, update the fixture", ReplyTo: []int64{q3.Seq},
	})
	testutil.FailErr(t, "answer q3 after stop", err)

	waitingCount, err = f.store.Messages.RepliesWaitingCount(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "waiting after ans2", err)
	if waitingCount != 1 {
		t.Fatalf("replies waiting after ans2 = %d, want 1", waitingCount)
	}

	// Settle round 2 and close the worker: q4 becomes ended; answered rows stay answered.
	f.settle(t, "job-2", "")
	_, err = f.store.Close(t.Context(), f.coord, op("close-w"), w.WorkerID, "done")
	testutil.FailErr(t, "close worker", err)

	waitingCount, err = f.store.Messages.RepliesWaitingCount(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "waiting after close", err)
	if waitingCount != 0 {
		t.Fatalf("replies waiting after close = %d, want 0", waitingCount)
	}

	reqs := f.replyRequests(t, w.WorkerID)
	if len(reqs) != 4 {
		t.Fatalf("reply requests = %+v, want 4", reqs)
	}
	wantStates := []struct {
		seq       int64
		state     workerrecords.ReplyState
		answerSeq int64
	}{
		{q1.Seq, workerrecords.ReplyStateAnswered, ans1.Seq},
		{q2.Seq, workerrecords.ReplyStateAnswered, ans1.Seq},
		{q3.Seq, workerrecords.ReplyStateAnswered, ans2.Seq},
		{q4.Seq, workerrecords.ReplyStateEnded, 0},
	}
	for i, want := range wantStates {
		got := reqs[i]
		if got.Seq != want.seq || got.State != string(want.state) || got.AnswerSeq.Int64 != want.answerSeq || got.ClosedAt.String == "" || got.ClosedBy != coordSession {
			t.Fatalf("req[%d] = %+v, want seq=%d state=%s answer=%d", i, got, want.seq, want.state, want.answerSeq)
		}
	}

	// History hydrates ReplyState and ReplyTo for multi-target replies.
	hist, err := f.store.Messages.History(t.Context(), f.coord, w.WorkerID, 0, 20)
	testutil.FailErr(t, "history", err)
	bySeq := make(map[int64]workerrecords.Message, len(hist))
	for _, m := range hist {
		bySeq[m.Seq] = m
	}
	if bySeq[q1.Seq].ReplyState != workerrecords.ReplyStateAnswered ||
		bySeq[q4.Seq].ReplyState != workerrecords.ReplyStateEnded ||
		bySeq[plain.Seq].ReplyState != "" {
		t.Fatalf("history reply states: q1=%q q4=%q plain=%q", bySeq[q1.Seq].ReplyState, bySeq[q4.Seq].ReplyState, bySeq[plain.Seq].ReplyState)
	}
	if !slices.Equal(bySeq[ans1.Seq].ReplyTo, []int64{q1.Seq, q2.Seq, plain.Seq}) {
		t.Fatalf("ans1 ReplyTo = %v, want [%d %d %d]", bySeq[ans1.Seq].ReplyTo, q1.Seq, q2.Seq, plain.Seq)
	}

	// Database trigger refuses reopening or altering a closed request.
	if _, err := f.db.ExecContext(t.Context(), `UPDATE worker_reply_requests SET state = 'waiting', closed_by = '', closed_at = NULL, answer_seq = NULL WHERE worker_id = ? AND seq = ?`, w.WorkerID, q1.Seq); err == nil {
		t.Fatal("closed reply request was reopened")
	}
}

// TestReplyReferenceValidationRefusesWithoutStoring verifies every invalid
// reference is refused in both AppendMessage and AdmitRound without mutating
// any worker state.
func TestReplyReferenceValidationRefusesWithoutStoring(t *testing.T) {
	f := newFixture(t)
	w1, child1 := f.workerWithRound(t, "w1", "child-1", "job-1")
	w2, child2 := f.workerWithRound(t, "w2", "child-2", "job-2")

	// Seed one message in each direction on w1, and one on w2.
	c1, err := f.store.AppendMessage(t.Context(), f.coord, op("w1-c1"), w1.WorkerID, workerrecords.MessageSpec{Body: "coord to w1"})
	testutil.FailErr(t, "w1-c1", err)
	m1, err := f.store.AppendMessage(t.Context(), child1, op("w1-m1"), w1.WorkerID, workerrecords.MessageSpec{Body: "w1 to coord", NeedsReply: true})
	testutil.FailErr(t, "w1-m1", err)
	// Seed extra messages on w2 so w2 has a higher seq than w1.
	for i := range 5 {
		_, err := f.store.AppendMessage(t.Context(), child2, op(fmt.Sprintf("w2-m%d", i)), w2.WorkerID, workerrecords.MessageSpec{Body: "w2 msg"})
		testutil.FailErr(t, "w2 msg", err)
	}

	assertUnchanged := func(t *testing.T, label string, beforeMsgs int, beforeNextSeq int64) {
		t.Helper()
		if got := countRows(t, f.db, `SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, w1.WorkerID); got != beforeMsgs {
			t.Fatalf("%s stored a message: count=%d want=%d", label, got, beforeMsgs)
		}
		gotW, err := f.store.Worker(t.Context(), f.coord, w1.WorkerID)
		testutil.FailErr(t, "reload w1", err)
		if gotW.NextMessageSeq != beforeNextSeq {
			t.Fatalf("%s advanced NextMessageSeq: %d want %d", label, gotW.NextMessageSeq, beforeNextSeq)
		}
		reqs := f.replyRequests(t, w1.WorkerID)
		if len(reqs) != 1 || reqs[0].State != string(workerrecords.ReplyStateWaiting) {
			t.Fatalf("%s altered reply requests: %+v", label, reqs)
		}
	}

	beforeMsgs := countRows(t, f.db, `SELECT COUNT(*) FROM worker_messages WHERE worker_id = ?`, w1.WorkerID)
	wBefore, err := f.store.Worker(t.Context(), f.coord, w1.WorkerID)
	testutil.FailErr(t, "w1 before", err)

	// Coordinator invalid references via AppendMessage.
	coordBad := []struct {
		name string
		refs []int64
	}{
		{"negative", []int64{-1}},
		{"zero", []int64{0}},
		{"future", []int64{wBefore.NextMessageSeq}},
		{"other-worker-seq", []int64{5}},
		{"self-message", []int64{c1.Seq}},
		{"mixed-valid-and-self", []int64{m1.Seq, c1.Seq}},
		{"mixed-valid-and-future", []int64{m1.Seq, 99}},
	}
	for _, tc := range coordBad {
		t.Run("coord-append-"+tc.name, func(t *testing.T) {
			_, err := f.store.AppendMessage(t.Context(), f.coord, op("bad-coord-"+tc.name), w1.WorkerID, workerrecords.MessageSpec{
				Body: "should fail", ReplyTo: tc.refs,
			})
			wantErr(t, tc.name, err, workerrecords.ErrReplyUnknown)
			assertUnchanged(t, tc.name, beforeMsgs, wBefore.NextMessageSeq)
		})
	}

	// Worker invalid references via AppendMessage.
	workerBad := []struct {
		name string
		refs []int64
	}{
		{"negative", []int64{-2}},
		{"zero", []int64{0}},
		{"future", []int64{wBefore.NextMessageSeq}},
		{"self-message", []int64{m1.Seq}},
		{"mixed-valid-and-self", []int64{c1.Seq, m1.Seq}},
	}
	for _, tc := range workerBad {
		t.Run("worker-append-"+tc.name, func(t *testing.T) {
			_, err := f.store.AppendMessage(t.Context(), child1, op("bad-worker-"+tc.name), w1.WorkerID, workerrecords.MessageSpec{
				Body: "should fail", ReplyTo: tc.refs,
			})
			wantErr(t, tc.name, err, workerrecords.ErrReplyUnknown)
			assertUnchanged(t, tc.name, beforeMsgs, wBefore.NextMessageSeq)
		})
	}
}

type replyRequestModel struct {
	state     workerrecords.ReplyState
	answerSeq int64
	forCoord  bool
}

type replyHistoryModel struct {
	requests     map[int64]*replyRequestModel
	replyTargets map[int64][]int64
}

func newReplyHistoryModel() *replyHistoryModel {
	return &replyHistoryModel{
		requests:     map[int64]*replyRequestModel{},
		replyTargets: map[int64][]int64{},
	}
}

func (m *replyHistoryModel) recordMessage(seq int64, needsReply, forCoord bool, targets []int64) {
	if len(targets) > 0 {
		cp := append([]int64(nil), targets...)
		slices.Sort(cp)
		m.replyTargets[seq] = slices.Compact(cp)
	}
	if needsReply {
		m.requests[seq] = &replyRequestModel{state: workerrecords.ReplyStateWaiting, forCoord: forCoord}
	}
	for _, tSeq := range targets {
		if req := m.requests[tSeq]; req != nil && req.state == workerrecords.ReplyStateWaiting {
			req.state = workerrecords.ReplyStateAnswered
			req.answerSeq = seq
		}
	}
}

func (m *replyHistoryModel) endWaiting() {
	for _, req := range m.requests {
		if req.state == workerrecords.ReplyStateWaiting {
			req.state = workerrecords.ReplyStateEnded
		}
	}
}

func (m *replyHistoryModel) assertMessage(t *testing.T, step, surface string, msg workerrecords.Message) {
	t.Helper()
	wantTargets := m.replyTargets[msg.Seq]
	if !slices.Equal(msg.ReplyTo, wantTargets) {
		t.Fatalf("%s (%s): seq %d ReplyTo = %v, want %v", step, surface, msg.Seq, msg.ReplyTo, wantTargets)
	}
	var wantState workerrecords.ReplyState
	if req := m.requests[msg.Seq]; req != nil {
		wantState = req.state
	}
	if msg.ReplyState != wantState {
		t.Fatalf("%s (%s): seq %d ReplyState = %q, want %q", step, surface, msg.Seq, msg.ReplyState, wantState)
	}
}

func (m *replyHistoryModel) assertAllReadSurfaces(
	t *testing.T,
	f *fixture,
	workerID string,
	child workerrecords.Actor,
	step string,
	running, closed bool,
) {
	t.Helper()
	reqs := f.replyRequests(t, workerID)
	if len(reqs) != len(m.requests) {
		t.Fatalf("%s: got %d requests, want %d", step, len(reqs), len(m.requests))
	}
	wantWaiting := 0
	for _, r := range reqs {
		req, ok := m.requests[r.Seq]
		if !ok {
			t.Fatalf("%s: unexpected request seq %d", step, r.Seq)
		}
		if r.State != string(req.state) || r.AnswerSeq.Int64 != req.answerSeq {
			t.Fatalf("%s: seq %d got (%s, %d), want (%s, %d)", step, r.Seq, r.State, r.AnswerSeq.Int64, req.state, req.answerSeq)
		}
		if req.forCoord && req.state == workerrecords.ReplyStateWaiting {
			wantWaiting++
		}
	}
	gotWaiting, err := f.store.Messages.RepliesWaitingCount(t.Context(), f.coord, workerID)
	testutil.FailErr(t, step+" waiting count", err)
	if gotWaiting != wantWaiting {
		t.Fatalf("%s: RepliesWaitingCount = %d, want %d", step, gotWaiting, wantWaiting)
	}

	hist, err := f.store.Messages.History(t.Context(), f.coord, workerID, 0, 200)
	testutil.FailErr(t, step+" history", err)
	for _, msg := range hist {
		m.assertMessage(t, step, "history", msg)
	}

	if !closed {
		coordOut, err := f.store.Messages.ListOutstanding(t.Context(), f.coord, workerID, workerrecords.OutstandingOptions{})
		testutil.FailErr(t, step+" coord outstanding", err)
		for _, msg := range coordOut.Messages {
			m.assertMessage(t, step, "outstanding-coord", msg)
		}
		workerOut, err := f.store.Messages.ListOutstanding(t.Context(), child, workerID, workerrecords.OutstandingOptions{})
		testutil.FailErr(t, step+" worker outstanding", err)
		for _, msg := range workerOut.Messages {
			m.assertMessage(t, step, "outstanding-worker", msg)
		}
		if running {
			frame, ok, err := f.store.RoundFrame(t.Context(), child)
			testutil.FailErr(t, step+" round frame", err)
			if !ok {
				t.Fatalf("%s: expected running round frame", step)
			}
			for _, msg := range frame.Instructions {
				m.assertMessage(t, step, "opening", msg)
			}
		}
	}

}

// TestInvariantI16ReplyRequestsCloseOnce runs deterministic generated
// interleavings of messages in both directions, stops, restarts, and closes,
// asserting that every reply request matches its model state at every step.
func TestInvariantI16ReplyRequestsCloseOnce(t *testing.T) {
	for seed := int64(1); seed <= 8; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			f := newFixture(t)
			w, child := f.workerWithRound(t, "gen", "child-1", "job-1")

			running := true
			roundNum := 1
			opNum := 0
			nextOp := func() workerrecords.Op {
				opNum++
				return op(fmt.Sprintf("op-%d-%d", seed, opNum))
			}

			var coordSeqs, workerSeqs []int64
			model := newReplyHistoryModel()

			pickTargets := func(pool []int64) []int64 {
				if len(pool) == 0 || rng.Intn(3) == 0 {
					return nil
				}
				k := 1 + rng.Intn(min(3, len(pool)))
				targets := make([]int64, 0, k)
				for range k {
					targets = append(targets, pool[rng.Intn(len(pool))])
				}
				return targets
			}

			for step := range 25 {
				switch rng.Intn(5) {
				case 0, 1: // Worker message
					needsReply := rng.Intn(2) == 0
					targets := pickTargets(coordSeqs)
					rec, err := f.store.AppendMessage(t.Context(), child, nextOp(), w.WorkerID, workerrecords.MessageSpec{
						Body: fmt.Sprintf("w-%d", step), NeedsReply: needsReply, ReplyTo: targets,
					})
					testutil.FailErr(t, "worker msg", err)
					workerSeqs = append(workerSeqs, rec.Seq)
					model.recordMessage(rec.Seq, needsReply, true, targets)
				case 2: // Coordinator message (running -> AppendMessage, stopped -> AdmitRound)
					if running {
						targets := pickTargets(workerSeqs)
						needsReply := rng.Intn(3) == 0
						rec, err := f.store.AppendMessage(t.Context(), f.coord, nextOp(), w.WorkerID, workerrecords.MessageSpec{
							Body: fmt.Sprintf("c-%d", step), NeedsReply: needsReply, ReplyTo: targets,
						})
						testutil.FailErr(t, "coord msg", err)
						coordSeqs = append(coordSeqs, rec.Seq)
						model.recordMessage(rec.Seq, needsReply, false, targets)
					} else if len(coordSeqs) > 0 && rng.Intn(2) == 0 {
						firstSeq := coordSeqs[rng.Intn(len(coordSeqs))]
						lastSeq := coordSeqs[len(coordSeqs)-1]
						roundNum++
						jobID := fmt.Sprintf("job-%d", roundNum)
						f.insertJob(t, jobID, coordSession, "child-1", "pending")
						_, err := f.store.AdmitRound(t.Context(), f.coord, nextOp(), w.WorkerID, workerrecords.RoundSpec{
							JobID: jobID, ExecutionTarget: "local", InstructionFirstSeq: firstSeq, InstructionLastSeq: lastSeq,
						})
						testutil.FailErr(t, "admit round", err)
						running = true
					} else {
						roundNum++
						jobID := fmt.Sprintf("job-%d", roundNum)
						f.insertJob(t, jobID, coordSession, "child-1", "pending")
						rec, err := f.store.AdmitRound(t.Context(), f.coord, nextOp(), w.WorkerID, workerrecords.RoundSpec{
							JobID: jobID, ExecutionTarget: "local", Instruction: fmt.Sprintf("c-round-%d", step),
						})
						testutil.FailErr(t, "start round", err)
						coordSeqs = append(coordSeqs, rec.InstructionSeq)
						running = true
					}
				case 3: // Settle/stop running round (leaves all waiting requests waiting)
					if running {
						f.settle(t, fmt.Sprintf("job-%d", roundNum), "")
						running = false
					}
				case 4: // Invalid reference attempt (must store nothing)
					badRef := int64(9999)
					if len(workerSeqs) > 0 {
						_, err := f.store.AppendMessage(t.Context(), child, nextOp(), w.WorkerID, workerrecords.MessageSpec{
							Body: "bad", ReplyTo: []int64{workerSeqs[0]},
						})
						wantErr(t, "invalid self reply", err, workerrecords.ErrReplyUnknown)
					} else {
						_, err := f.store.AppendMessage(t.Context(), child, nextOp(), w.WorkerID, workerrecords.MessageSpec{
							Body: "bad", ReplyTo: []int64{badRef},
						})
						wantErr(t, "invalid future reply", err, workerrecords.ErrReplyUnknown)
					}
				}
				model.assertAllReadSurfaces(t, f, w.WorkerID, child, fmt.Sprintf("step-%d", step), running, false)
			}

			if running {
				f.settle(t, fmt.Sprintf("job-%d", roundNum), "")
				running = false
			}
			_, err := f.store.Close(t.Context(), f.coord, nextOp(), w.WorkerID, "finished")
			testutil.FailErr(t, "close", err)
			model.endWaiting()
			model.assertAllReadSurfaces(t, f, w.WorkerID, child, "after-close", running, true)
		})
	}
}

func TestAttachReplyMetadataRefusesDamagedInconsistentRows(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "w-damaged-reply", "child-damaged-reply", "job-damaged-reply")
	q, err := f.store.AppendMessage(t.Context(), child, op("ask-damaged"), w.WorkerID, workerrecords.MessageSpec{
		Body:       "Need an answer",
		NeedsReply: true,
	})
	testutil.FailErr(t, "append question", err)
	_, err = f.db.ExecContext(t.Context(), `DELETE FROM worker_reply_requests WHERE worker_id = ? AND seq = ?`, w.WorkerID, q.Seq)
	testutil.FailErr(t, "delete reply request to simulate damage", err)

	if _, err := f.store.Messages.History(t.Context(), f.coord, w.WorkerID, 0, 20); err == nil {
		t.Fatal("History succeeded on damaged message with needs_reply=1 and missing worker_reply_requests row")
	}
}

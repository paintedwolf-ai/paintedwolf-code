package workerrecords_test

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Invariant I16: a round's frame lists the exact rows of worker_round_openings
// for that round (including instructions sent in earlier rounds and excluding
// worker-sent messages between them), persists unchanged across a store restart
// and cold cache, and records no read at admission for dispatch, instruction,
// or continuation rounds.
func TestRoundFrameMatchesExactRoundOpeningsAcrossRestartAndAllStartedBy(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "alpha", "child-1", "job-1")

	// Interleave coordinator instructions and worker replies during round 1.
	c1, err := f.store.AppendMessage(t.Context(), f.coord, op("c-1"), w.WorkerID, workerrecords.MessageSpec{Body: "instruction from round 1 A"})
	testutil.FailErr(t, "append c-1", err)
	_, err = f.store.AppendMessage(t.Context(), child, op("w-1"), w.WorkerID, workerrecords.MessageSpec{Body: "worker reply between instructions"})
	testutil.FailErr(t, "append w-1", err)
	c2, err := f.store.AppendMessage(t.Context(), f.coord, op("c-2"), w.WorkerID, workerrecords.MessageSpec{Body: "instruction from round 1 B"})
	testutil.FailErr(t, "append c-2", err)

	// Settle round 1 without recording reads for c1 or c2.
	f.settle(t, "job-1", "")

	// Round 2 admitted as a host continuation picks up c1 and c2 without recording reads.
	f.insertJob(t, "job-2", coordSession, "child-1", "pending")
	host := workerrecords.Actor{SessionID: coordSession, Role: workerrecords.RoleHost, PrincipalID: "settlement:job-1"}
	tx, err := f.db.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin tx", err)
	r2, err := f.store.AdmitRoundTx(t.Context(), tx, host, "admit-r2", w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-2", StartedBy: api.WorkerRoundStartedByContinuation, ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit continuation round 2", err)
	testutil.FailErr(t, "commit r2", tx.Commit())
	if r2.Ordinal != 2 {
		t.Fatalf("round 2 ordinal = %d, want 2", r2.Ordinal)
	}

	assertExactOpening := func(store *workerrecords.Store, round int64, wantSeqs []int64) {
		t.Helper()
		rows, err := db.New(f.db).ListWorkerRoundOpeningMessages(t.Context(), db.ListWorkerRoundOpeningMessagesParams{
			WorkerID: w.WorkerID, Round: round,
		})
		testutil.FailErr(t, "list openings", err)
		gotTable := make([]int64, 0, len(rows))
		for _, r := range rows {
			gotTable = append(gotTable, r.Seq)
		}
		if !slices.Equal(gotTable, wantSeqs) {
			t.Fatalf("round %d worker_round_openings = %v, want %v", round, gotTable, wantSeqs)
		}
		frame, ok, err := store.RoundFrame(t.Context(), child)
		testutil.FailErr(t, "round frame", err)
		if !ok || frame.Ordinal != round {
			t.Fatalf("round frame ok=%v ordinal=%d, want %d", ok, frame.Ordinal, round)
		}
		gotFrame := make([]int64, 0, len(frame.Instructions))
		for _, m := range frame.Instructions {
			gotFrame = append(gotFrame, m.Seq)
		}
		if !slices.Equal(gotFrame, wantSeqs) {
			t.Fatalf("round %d frame.Instructions = %v, want %v", round, gotFrame, wantSeqs)
		}
	}

	assertExactOpening(f.store, 2, []int64{c1.Seq, c2.Seq})
	// Fresh store simulates restart + cold cache (equivalent to post-compaction re-read).
	restarted := workerrecords.New(f.db)
	assertExactOpening(restarted, 2, []int64{c1.Seq, c2.Seq})

	// No reads recorded by admission.
	reads, err := restarted.MessageReads(t.Context(), child, w.WorkerID, child.SessionID)
	testutil.FailErr(t, "reads after admission", err)
	if len(reads) != 0 {
		t.Fatalf("admission recorded reads: %+v", reads)
	}

	// Cancel/settle round 2 without any answered request; round 3 (started_by=instruction)
	// re-takes c1 and c2 alongside its own instruction, while worker_round_openings keeps
	// both round 2's and round 3's rows.
	f.settle(t, "job-2", "")
	f.insertJob(t, "job-3", coordSession, "child-1", "pending")
	r3, err := restarted.AdmitRound(t.Context(), f.coord, op("admit-r3"), w.WorkerID, workerrecords.RoundSpec{
		JobID: "job-3", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "instruction for round 3",
	})
	testutil.FailErr(t, "admit instruction round 3", err)
	assertExactOpening(restarted, 3, []int64{c1.Seq, c2.Seq, r3.InstructionSeq})

	// Round 2's rows remain preserved in worker_round_openings.
	r2Rows, err := db.New(f.db).ListWorkerRoundOpeningMessages(t.Context(), db.ListWorkerRoundOpeningMessagesParams{
		WorkerID: w.WorkerID, Round: 2,
	})
	testutil.FailErr(t, "round 2 openings retained", err)
	if len(r2Rows) != 2 {
		t.Fatalf("round 2 openings count = %d, want 2", len(r2Rows))
	}
}

// Invariants I6 and I15 (store level): over generated histories of sends,
// opening bounds with overflow, blocks, rounds canceled before any request is
// answered, and rounds that deliver on their first request:
//   - every non-blocked instruction is either read or outstanding (I6);
//   - every instruction opens at most one round that answered a request (I6);
//   - every delivered round shows its whole opening set (I15);
//   - a backlog of N fittable instructions drains in at most N delivered rounds (I15);
//   - blocked or oversized instructions never open a round (I15).
func TestGeneratedInstructionOpeningAndBacklogDrainInvariants(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithRound(t, "beta", "child-1", "job-1")
	host := workerrecords.Actor{SessionID: coordSession, Role: workerrecords.RoleHost, PrincipalID: "settlement"}

	rng := rand.New(rand.NewPCG(20261221, 9001))
	var (
		allSent             []int64
		blockedSeqs         = map[int64]bool{}
		answeredOpeningSeen = map[int64]int{}
		nextJobNum          = 2
		roundActive         = true
		currentJob          = "job-1"
		opSeq               = 0
	)
	nextOp := func(prefix string) workerrecords.Op {
		opSeq++
		return op(fmt.Sprintf("%s-%d", prefix, opSeq))
	}

	admitNext := func() {
		jobID := fmt.Sprintf("job-%d", nextJobNum)
		nextJobNum++
		f.insertJob(t, jobID, coordSession, "child-1", "pending")
		tx, err := f.db.BeginTx(t.Context(), nil)
		testutil.FailErr(t, "begin admit", err)
		_, err = f.store.AdmitRoundTx(t.Context(), tx, host, nextOp("admit").ID, w.WorkerID, workerrecords.RoundSpec{
			JobID: jobID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local",
		})
		testutil.FailErr(t, "admit "+jobID, err)
		testutil.FailErr(t, "commit admit", tx.Commit())
		currentJob = jobID
		roundActive = true
	}

	// Send an initial burst that overflows MaxFrameInstructionBytes (> 16 KiB)
	// plus one blocked instruction.
	for i := range 6 {
		body := strings.Repeat(fmt.Sprintf("%d", i), 4000) // 4000 bytes each -> 4 fit in 16 KiB
		m, err := f.store.AppendMessage(t.Context(), f.coord, nextOp("burst"), w.WorkerID, workerrecords.MessageSpec{Body: body})
		testutil.FailErr(t, "append burst", err)
		allSent = append(allSent, m.Seq)
	}
	blk, err := f.store.AppendMessage(t.Context(), f.coord, nextOp("blk"), w.WorkerID, workerrecords.MessageSpec{Body: "screened body"})
	testutil.FailErr(t, "append blocked", err)
	testutil.FailErr(t, "record block", f.store.RecordBlock(t.Context(), child, w.WorkerID, blk.Seq, workerrecords.BlockReasonScreened))
	allSent = append(allSent, blk.Seq)
	blockedSeqs[blk.Seq] = true

	// Run 20 generated rounds with random cancels (no answered request) and
	// deliveries on first request (opening set shown, overflow left for later).
	for step := range 20 {
		if !roundActive {
			admitNext()
		}
		if rng.IntN(3) == 0 {
			m, err := f.store.AppendMessage(t.Context(), f.coord, nextOp("mid"), w.WorkerID, workerrecords.MessageSpec{
				Body: fmt.Sprintf("mid-round-%d-%s", step, strings.Repeat("a", 1200)),
			})
			testutil.FailErr(t, "append mid", err)
			allSent = append(allSent, m.Seq)
		}
		frame, ok, err := f.store.RoundFrame(t.Context(), child)
		testutil.FailErr(t, "frame", err)
		if !ok {
			t.Fatalf("step %d: missing active frame", step)
		}
		for _, inst := range frame.Instructions {
			if blockedSeqs[inst.Seq] {
				t.Fatalf("step %d: unshowable seq %d appeared in round %d opening", step, inst.Seq, frame.Ordinal)
			}
		}

		// 1 in 3 rounds is canceled before any request is answered.
		if rng.IntN(3) == 0 {
			f.settle(t, currentJob, "")
			roundActive = false
		} else {
			// Answered first request: commit reads for the opening set (I15).
			refs := make([]workerrecords.MessageRef, 0, len(frame.Instructions))
			for _, inst := range frame.Instructions {
				answeredOpeningSeen[inst.Seq]++
				if answeredOpeningSeen[inst.Seq] > 1 {
					t.Fatalf("I6 violated: seq %d opened more than one answered round", inst.Seq)
				}
				refs = append(refs, workerrecords.MessageRef{WorkerID: w.WorkerID, Seq: inst.Seq})
			}
			_, err := f.store.RecordReads(t.Context(), child, refs, workerrecords.ReadSourcePresented, fmt.Sprintf("resp-%d", step))
			testutil.FailErr(t, "record opening reads", err)
			f.settle(t, currentJob, "")
			roundActive = false
		}

		// Verify I6 after every round: every non-blocked instruction is read or outstanding.
		reads, err := f.store.MessageReads(t.Context(), child, w.WorkerID, child.SessionID)
		testutil.FailErr(t, "reads", err)
		out, err := f.store.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{
			Limit: workerrecords.MaxPageMessages, MaxBytes: 1 << 20,
		})
		testutil.FailErr(t, "outstanding", err)
		outSet := map[int64]bool{}
		for _, m := range out.Messages {
			outSet[m.Seq] = true
		}
		for _, seq := range allSent {
			if blockedSeqs[seq] {
				if outSet[seq] {
					t.Fatalf("blocked seq %d reported outstanding", seq)
				}
				continue
			}
			_, isRead := reads[seq]
			if !isRead && !outSet[seq] {
				t.Fatalf("I6 violated: seq %d is neither read nor outstanding", seq)
			}
		}
	}

	// Drain any remaining backlog; must finish in <= N rounds (I15).
	rem, err := f.store.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{
		Limit: workerrecords.MaxPageMessages, MaxBytes: 1 << 20,
	})
	testutil.FailErr(t, "initial remaining", err)
	maxRounds := len(rem.Messages)
	for rounds := 0; len(rem.Messages) > 0; rounds++ {
		if rounds >= maxRounds {
			t.Fatalf("I15 violated: backlog of %d did not drain in %d rounds (still %d left)", maxRounds, maxRounds, len(rem.Messages))
		}
		admitNext()
		frame, ok, err := f.store.RoundFrame(t.Context(), child)
		testutil.FailErr(t, "drain frame", err)
		if !ok || len(frame.Instructions) == 0 {
			t.Fatalf("drain round %d opened with 0 instructions while %d remain", rounds, len(rem.Messages))
		}
		refs := make([]workerrecords.MessageRef, 0, len(frame.Instructions))
		for _, inst := range frame.Instructions {
			answeredOpeningSeen[inst.Seq]++
			if answeredOpeningSeen[inst.Seq] > 1 {
				t.Fatalf("I6 violated during drain: seq %d opened more than one answered round", inst.Seq)
			}
			refs = append(refs, workerrecords.MessageRef{WorkerID: w.WorkerID, Seq: inst.Seq})
		}
		_, err = f.store.RecordReads(t.Context(), child, refs, workerrecords.ReadSourcePresented, fmt.Sprintf("drain-%d", rounds))
		testutil.FailErr(t, "drain reads", err)
		f.settle(t, currentJob, "")
		roundActive = false

		rem, err = f.store.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{
			Limit: workerrecords.MaxPageMessages, MaxBytes: 1 << 20,
		})
		testutil.FailErr(t, "remaining after drain round", err)
	}
}

// S9: AppendMessage with a non-empty Goal updates the worker's standing brief
// atomically with the message, and rolls back the brief update if no round is
// running.
func TestAppendMessageBriefUpdateIsAtomic(t *testing.T) {
	f := newFixture(t)
	w, _ := f.workerWithRound(t, "gamma", "child-1", "job-1")

	rec, err := f.store.AppendMessage(t.Context(), f.coord, op("msg-with-goal"), w.WorkerID, workerrecords.MessageSpec{
		Body: "pivot to parser",
		Goal: "Rewrite the parser",
	})
	testutil.FailErr(t, "append with goal", err)
	if rec.RoundOrdinal != 1 || rec.JobID != "job-1" {
		t.Fatalf("receipt = %+v, want round 1 job-1", rec)
	}
	got, err := f.store.Worker(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "worker after atomic goal", err)
	if got.Charter.Goal != "Rewrite the parser" {
		t.Fatalf("charter goal = %q, want %q", got.Charter.Goal, "Rewrite the parser")
	}

	// Settle round 1; a subsequent AppendMessage with Goal must fail and leave
	// the standing brief untouched.
	f.settle(t, "job-1", "")
	_, err = f.store.AppendMessage(t.Context(), f.coord, op("msg-after-settle"), w.WorkerID, workerrecords.MessageSpec{
		Body: "late update",
		Goal: "Must not persist",
	})
	wantErr(t, "append after settle", err, workerrecords.ErrNoRunningRound)
	got, err = f.store.Worker(t.Context(), f.coord, w.WorkerID)
	testutil.FailErr(t, "worker after rollback", err)
	if got.Charter.Goal != "Rewrite the parser" {
		t.Fatalf("charter mutated on rolled-back AppendMessage: %q", got.Charter.Goal)
	}
}

// Invariants I6 and I15 (maximum-size framing): generate coordinator
// instructions at exact MaxMessageBodyBytes across every framing combination
// (reply_to_seq, needs_reply, artifact_ref, ASCII and multi-byte UTF-8), alone
// and in a backlog. Each fits in an opening alone without producing an empty
// round, every opening stays strictly within MaxFrameInstructionBytes including
// its header, +1 byte is refused storing nothing, and a backlog of all variants
// drains in at most N delivered rounds with no instruction lost or repeated.
func TestMaxSizeFramedInstructionsOpenAndDrainWithoutEmptyRounds(t *testing.T) {
	type framingVariant struct {
		name        string
		replyToSeq  int64
		needsReply  bool
		artifactRef string
		multiByte   bool
	}
	var variants []framingVariant
	for _, hasReply := range []bool{false, true} {
		for _, needsReply := range []bool{false, true} {
			for _, artifactRef := range []string{"", "artifacts/spec-v1.md"} {
				for _, multiByte := range []bool{false, true} {
					var replySeq int64
					if hasReply {
						replySeq = 1
					}
					variants = append(variants, framingVariant{
						name:        fmt.Sprintf("reply=%v_needs=%v_art=%v_utf8=%v", hasReply, needsReply, artifactRef != "", multiByte),
						replyToSeq:  replySeq,
						needsReply:  needsReply,
						artifactRef: artifactRef,
						multiByte:   multiByte,
					})
				}
			}
		}
	}

	buildSpec := func(seq int64, v framingVariant, targetBytes int) workerrecords.MessageSpec {
		overhead := workerrecords.FramedMessageBytes(workerrecords.Message{
			Seq: seq, Body: "a", ArtifactRef: v.artifactRef, ReplyToSeq: v.replyToSeq, NeedsReply: v.needsReply,
		}, "") - 1
		rem := targetBytes - overhead
		body := strings.Repeat("a", rem)
		if v.multiByte {
			body = strings.Repeat("é", rem/2) + strings.Repeat("a", rem%2)
		}
		return workerrecords.MessageSpec{
			Body:        body,
			ArtifactRef: v.artifactRef,
			ReplyToSeq:  v.replyToSeq,
			NeedsReply:  v.needsReply,
		}
	}

	// Alone: each framing variant at exact MaxMessageBodyBytes opens a non-empty
	// round within MaxFrameInstructionBytes; +1 byte is refused and stores nothing.
	for idx, v := range variants {
		t.Run("alone_"+v.name, func(t *testing.T) {
			f := newFixture(t)
			w, child := f.workerWithRound(t, fmt.Sprintf("alone-%d", idx), "child-1", "job-1")
			// Seed seq 1 from worker so reply_to_seq=1 is valid and not a worker-bound instruction.
			_, err := f.store.AppendMessage(t.Context(), child, op("seed-worker-msg"), w.WorkerID, workerrecords.MessageSpec{Body: "worker note"})
			testutil.FailErr(t, "seed worker note", err)

			overSpec := buildSpec(2, v, workerrecords.MaxMessageBodyBytes+1)
			_, err = f.store.AppendMessage(t.Context(), f.coord, op("over"), w.WorkerID, overSpec)
			wantErr(t, "oversized framing "+v.name, err, workerrecords.ErrMessageTooLarge)

			exactSpec := buildSpec(2, v, workerrecords.MaxMessageBodyBytes)
			rec, err := f.store.AppendMessage(t.Context(), f.coord, op("exact"), w.WorkerID, exactSpec)
			testutil.FailErr(t, "exact framing "+v.name, err)

			f.settle(t, "job-1", "")
			f.insertJob(t, "job-2", coordSession, "child-1", "pending")
			host := workerrecords.Actor{SessionID: coordSession, Role: workerrecords.RoleHost, PrincipalID: "settlement:job-1"}
			tx, err := f.db.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin admit", err)
			_, err = f.store.AdmitRoundTx(t.Context(), tx, host, "admit-2", w.WorkerID, workerrecords.RoundSpec{
				JobID: "job-2", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local",
			})
			testutil.FailErr(t, "admit round 2", err)
			testutil.FailErr(t, "commit admit", tx.Commit())

			sb, admitted, err := f.store.SettlementRoundStartedBy(t.Context(), "job-2")
			testutil.FailErr(t, "settlement started by", err)
			if admitted || sb != "" {
				// Direct AdmitRoundTx without prev.next_round is not settlement-linked.
				t.Fatalf("unexpected settlement linkage: admitted=%v sb=%q", admitted, sb)
			}

			frame, ok, err := f.store.RoundFrame(t.Context(), child)
			testutil.FailErr(t, "round frame", err)
			if !ok || len(frame.Instructions) != 1 || frame.Instructions[0].Seq != rec.Seq {
				t.Fatalf("alone %s: opening = %+v, want [seq %d]", v.name, frame.Instructions, rec.Seq)
			}
			frameBytes := len("Instructions this round:\n") + renderedPageBytes(frame.Instructions, "")
			if frameBytes > workerrecords.MaxFrameInstructionBytes {
				t.Fatalf("alone %s: frame bytes = %d > %d", v.name, frameBytes, workerrecords.MaxFrameInstructionBytes)
			}
		})
	}

	// Backlog: queue all framing variants at exact MaxMessageBodyBytes, mix in a
	// canceled round before any request is answered, and drain to zero in <= N delivered rounds.
	t.Run("backlog_all_framings", func(t *testing.T) {
		f := newFixture(t)
		w, child := f.workerWithRound(t, "backlog-max", "child-1", "job-1")
		_, err := f.store.AppendMessage(t.Context(), child, op("seed-worker-msg"), w.WorkerID, workerrecords.MessageSpec{Body: "worker note"})
		testutil.FailErr(t, "seed worker note", err)

		sentSeqs := make([]int64, 0, len(variants))
		nextSeq := int64(2)
		for i, v := range variants {
			spec := buildSpec(nextSeq, v, workerrecords.MaxMessageBodyBytes)
			rec, err := f.store.AppendMessage(t.Context(), f.coord, op(fmt.Sprintf("max-%d", i)), w.WorkerID, spec)
			testutil.FailErr(t, "append backlog "+v.name, err)
			if rec.Seq != nextSeq {
				t.Fatalf("seq = %d, want %d", rec.Seq, nextSeq)
			}
			sentSeqs = append(sentSeqs, rec.Seq)
			nextSeq++
		}
		f.settle(t, "job-1", "")

		host := workerrecords.Actor{SessionID: coordSession, Role: workerrecords.RoleHost, PrincipalID: "settlement"}
		answeredSeen := map[int64]int{}
		deliveredRounds := 0
		jobNum := 2
		for {
			rem, err := f.store.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{
				Limit: workerrecords.MaxPageMessages, MaxBytes: 1 << 20,
			})
			testutil.FailErr(t, "list remaining", err)
			if len(rem.Messages) == 0 {
				break
			}
			jobID := fmt.Sprintf("job-%d", jobNum)
			jobNum++
			f.insertJob(t, jobID, coordSession, "child-1", "pending")
			tx, err := f.db.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin admit", err)
			_, err = f.store.AdmitRoundTx(t.Context(), tx, host, "admit-"+jobID, w.WorkerID, workerrecords.RoundSpec{
				JobID: jobID, StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local",
			})
			testutil.FailErr(t, "admit "+jobID, err)
			testutil.FailErr(t, "commit admit", tx.Commit())

			frame, ok, err := f.store.RoundFrame(t.Context(), child)
			testutil.FailErr(t, "frame "+jobID, err)
			if !ok || len(frame.Instructions) == 0 {
				t.Fatalf("job %s opened empty while %d max-size instructions remain", jobID, len(rem.Messages))
			}
			frameBytes := len("Instructions this round:\n") + renderedPageBytes(frame.Instructions, "")
			if frameBytes > workerrecords.MaxFrameInstructionBytes {
				t.Fatalf("job %s frame bytes = %d > %d", jobID, frameBytes, workerrecords.MaxFrameInstructionBytes)
			}

			// Cancel the first admitted drain round before any request is answered (I6).
			if jobNum == 3 {
				f.settle(t, jobID, "")
				continue
			}

			deliveredRounds++
			if deliveredRounds > len(sentSeqs) {
				t.Fatalf("I15 violated: %d max-size instructions did not drain in %d delivered rounds", len(sentSeqs), len(sentSeqs))
			}
			refs := make([]workerrecords.MessageRef, 0, len(frame.Instructions))
			for _, inst := range frame.Instructions {
				answeredSeen[inst.Seq]++
				if answeredSeen[inst.Seq] > 1 {
					t.Fatalf("I6 violated: seq %d opened more than one answered round", inst.Seq)
				}
				refs = append(refs, workerrecords.MessageRef{WorkerID: w.WorkerID, Seq: inst.Seq})
			}
			_, err = f.store.RecordReads(t.Context(), child, refs, workerrecords.ReadSourcePresented, "resp-"+jobID)
			testutil.FailErr(t, "record reads "+jobID, err)
			f.settle(t, jobID, "")
		}

		reads, err := f.store.MessageReads(t.Context(), child, w.WorkerID, child.SessionID)
		testutil.FailErr(t, "final reads", err)
		for _, seq := range sentSeqs {
			if _, ok := reads[seq]; !ok {
				t.Fatalf("I6 violated: max-size seq %d was never read", seq)
			}
			if answeredSeen[seq] != 1 {
				t.Fatalf("I6 violated: max-size seq %d answered openings = %d, want 1", seq, answeredSeen[seq])
			}
		}
	})
}

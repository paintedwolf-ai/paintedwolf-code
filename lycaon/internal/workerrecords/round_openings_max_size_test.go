package workerrecords_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type framingVariant struct {
	name        string
	replyTo     []int64
	needsReply  bool
	artifactRef string
	multiByte   bool
}

// framingVariants is every combination of what a page prints around a body.
func framingVariants() []framingVariant {
	var variants []framingVariant
	for _, replyTo := range [][]int64{nil, {1}} {
		for _, needsReply := range []bool{false, true} {
			for _, artifactRef := range []string{"", "artifacts/spec-v1.md"} {
				for _, multiByte := range []bool{false, true} {
					variants = append(variants, framingVariant{
						name:        fmt.Sprintf("reply=%v_needs=%v_art=%v_utf8=%v", replyTo, needsReply, artifactRef != "", multiByte),
						replyTo:     replyTo,
						needsReply:  needsReply,
						artifactRef: artifactRef,
						multiByte:   multiByte,
					})
				}
			}
		}
	}
	return variants
}

// spec builds a message whose framed size at seq is exactly targetBytes.
func (v framingVariant) spec(seq int64, targetBytes int) workerrecords.MessageSpec {
	overhead := workerrecords.FramedMessageBytes(workerrecords.Message{
		Seq: seq, Body: "a", ArtifactRef: v.artifactRef, ReplyTo: v.replyTo, NeedsReply: v.needsReply,
	}, "") - 1
	rem := targetBytes - overhead
	body := strings.Repeat("a", rem)
	if v.multiByte {
		body = strings.Repeat("é", rem/2) + strings.Repeat("a", rem%2)
	}
	return workerrecords.MessageSpec{
		Body:        body,
		ArtifactRef: v.artifactRef,
		ReplyTo:     v.replyTo,
		NeedsReply:  v.needsReply,
	}
}

// workerWithNote starts a worker whose own message is sequence 1, so a reply to
// it is valid and it is not an instruction.
func (f *fixture) workerWithNote(t *testing.T, alias string) (workerrecords.WorkerReceipt, workerrecords.Actor) {
	t.Helper()
	w, child := f.workerWithRound(t, alias, "child-1", "job-1")
	_, err := f.store.AppendMessage(t.Context(), child, op("worker-note"), w.WorkerID, workerrecords.MessageSpec{Body: "worker note"})
	testutil.FailErr(t, "append worker note", err)
	return w, child
}

// openInstructionRound admits a round for jobID and returns its opening, which
// must hold an instruction and stay within the frame's bound.
func (f *fixture) openInstructionRound(t *testing.T, w workerrecords.WorkerReceipt, child workerrecords.Actor, jobID string) []workerrecords.Message {
	t.Helper()
	f.insertJob(t, jobID, coordSession, "child-1", "pending")
	host := workerrecords.Actor{SessionID: coordSession, Role: workerrecords.RoleHost, PrincipalID: "settlement"}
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
		t.Fatalf("%s opened without an instruction", jobID)
	}
	frameBytes := len("Instructions this round:\n") + renderedPageBytes(frame.Instructions, "")
	if frameBytes > workerrecords.MaxFrameInstructionBytes {
		t.Fatalf("%s opening = %d bytes, bound %d", jobID, frameBytes, workerrecords.MaxFrameInstructionBytes)
	}
	return frame.Instructions
}

// An instruction of the largest size allowed opens a round by itself, whatever
// is printed around it, and one byte more is refused and stores nothing.
func TestMaxSizeInstructionOpensRoundAlone(t *testing.T) {
	for _, v := range framingVariants() {
		t.Run(v.name, func(t *testing.T) {
			f := newFixture(t)
			w, child := f.workerWithNote(t, "alone")
			_, err := f.store.AppendMessage(t.Context(), f.coord, op("over"), w.WorkerID, v.spec(2, workerrecords.MaxMessageBodyBytes+1))
			wantErr(t, "oversized framing", err, workerrecords.ErrMessageTooLarge)
			rec, err := f.store.AppendMessage(t.Context(), f.coord, op("exact"), w.WorkerID, v.spec(2, workerrecords.MaxMessageBodyBytes))
			testutil.FailErr(t, "exact framing", err)

			f.settle(t, "job-1", "")
			opening := f.openInstructionRound(t, w, child, "job-2")
			if len(opening) != 1 || opening[0].Seq != rec.Seq {
				t.Fatalf("opening = %+v, want [seq %d]", opening, rec.Seq)
			}
		})
	}
}

// A backlog of the largest instructions drains in at most one delivered round
// each, every one opening exactly one answered round, although the first round
// is canceled before it shows anything.
func TestMaxSizeInstructionBacklogDrains(t *testing.T) {
	f := newFixture(t)
	w, child := f.workerWithNote(t, "backlog")
	sent := make([]int64, 0, len(framingVariants()))
	for i, v := range framingVariants() {
		seq := int64(i + 2)
		rec, err := f.store.AppendMessage(t.Context(), f.coord, op(fmt.Sprintf("max-%d", i)), w.WorkerID, v.spec(seq, workerrecords.MaxMessageBodyBytes))
		testutil.FailErr(t, "append "+v.name, err)
		if rec.Seq != seq {
			t.Fatalf("seq = %d, want %d", rec.Seq, seq)
		}
		sent = append(sent, rec.Seq)
	}
	f.settle(t, "job-1", "")
	_ = f.openInstructionRound(t, w, child, "job-canceled")
	f.settle(t, "job-canceled", "")

	opened := map[int64]int{}
	for delivered := 0; ; delivered++ {
		rem, err := f.store.Messages.ListOutstanding(t.Context(), child, w.WorkerID, workerrecords.OutstandingOptions{
			Limit: workerrecords.MaxPageMessages, MaxBytes: 1 << 20,
		})
		testutil.FailErr(t, "list remaining", err)
		if len(rem.Messages) == 0 {
			break
		}
		if delivered == len(sent) {
			t.Fatalf("%d instructions left after %d delivered rounds", len(rem.Messages), delivered)
		}
		jobID := fmt.Sprintf("job-delivered-%d", delivered)
		opening := f.openInstructionRound(t, w, child, jobID)
		refs := make([]workerrecords.MessageRef, 0, len(opening))
		for _, inst := range opening {
			opened[inst.Seq]++
			refs = append(refs, workerrecords.MessageRef{WorkerID: w.WorkerID, Seq: inst.Seq})
		}
		_, err = f.store.Messages.RecordOutcomes(t.Context(), child, workerrecords.MessageOutcomes{Presented: refs}, "resp-"+jobID)
		testutil.FailErr(t, "record reads", err)
		f.settle(t, jobID, "")
	}

	reads, err := f.store.Messages.Reads(t.Context(), child, w.WorkerID, child.SessionID)
	testutil.FailErr(t, "final reads", err)
	for _, seq := range sent {
		if _, read := reads[seq]; !read || opened[seq] != 1 {
			t.Fatalf("seq %d: read=%v, answered openings=%d, want read once", seq, read, opened[seq])
		}
	}
}

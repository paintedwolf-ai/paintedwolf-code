package guidancedelivery

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
)

// roundReads answers whether a round runs, with an error while unread.
type roundReads struct {
	RoundNotices
	running bool
	unread  error
}

func (r *roundReads) RoundRunning(context.Context, string) (bool, error) { return r.running, r.unread }

func TestARoundsNoticeOutlivesAFailedReadOfItsRound(t *testing.T) {
	for _, running := range []bool{true, false} {
		h := newWorkerKickReplayHarness(t, false)
		reads := &roundReads{running: running, unread: errors.New("the round cannot be read")}
		h.svc.rounds = reads
		h.svc.Emit(t.Context(), h.sess.ID, anchor.WorkerRoundNotice, anchor.Envelope{Subject: "job-1"})
		notice := anchor.InformRender(anchor.WorkerRoundNotice)
		if pending := h.svc.PendingIDs(t.Context(), h.sess.ID); !slices.Contains(pending, notice) {
			t.Fatalf("a round that could not be read lost its notice: %v", pending)
		}
		reads.unread = nil
		for turn, want := range []int{1, 0} {
			before, err := h.st.Transcript.GetMessages(t.Context(), h.sess.ID)
			testutil.FailErr(t, "read the chat", err)
			testutil.FailErr(t, "open the turn", h.svc.DeliverPending(t.Context(), h.sess.ID))
			after, err := h.st.Transcript.GetMessages(t.Context(), h.sess.ID)
			testutil.FailErr(t, "read the chat", err)
			if !running {
				want = 0
			}
			if told := len(after) - len(before); told != want {
				t.Fatalf("with running=%t turn %d opened with %d notices, want %d", running, turn, told, want)
			}
		}
	}
}

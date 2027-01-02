package history

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingSessions struct {
	Sessions
	gets atomic.Int32
}

func (s *countingSessions) Get(ctx context.Context, id string) (*api.Session, error) {
	s.gets.Add(1)
	return s.Sessions.Get(ctx, id)
}

func TestPreparationHistoryDoesNotScheduleStaleCompaction(t *testing.T) {
	service, data := newCompactionManager(t, compaction.DefaultCompactionConfig())
	sess, err := data.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append history", data.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{ID: "req-1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Known request"}))
	canonical, err := data.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read canonical history", err)

	// Persist a real compaction view and let the transcript run past what the
	// view may lag, so ReadHistorySnapshot returns it as stale. An edit of a
	// covered row would delete it instead.
	testutil.FailErr(t, "put compaction view", data.Compaction.PutCompactionView(t.Context(), sess.ID, store.CompactionView{
		Generation:        1,
		CoveredThroughOrd: canonical[0].Ord,
		CoveredThroughID:  canonical[0].ID,
		SourceSeq:         canonical[0].Seq,
		Messages:          []api.Message{{ID: "sum-1", Role: api.MessageRoleAssistant, Content: "Summary"}},
	}))
	_, err = data.DB().ExecContext(t.Context(), "UPDATE sessions SET transcript_seq = ? WHERE id = ?",
		canonical[0].Seq+messageview.MaxCompactionRevisionLag+1, sess.ID)
	testutil.FailErr(t, "advance transcript past the view", err)

	snap, err := data.Compaction.ReadHistorySnapshot(t.Context(), sess.ID, UncompactedLimit)
	testutil.FailErr(t, "read stale history snapshot", err)
	if snap.View == nil || snap.ViewCurrent {
		t.Fatalf("expected real stale view from ReadHistorySnapshot, got view=%v current=%v", snap.View != nil, snap.ViewCurrent)
	}

	countedSessions := &countingSessions{Sessions: data.Sessions}
	service.sessionStore = countedSessions
	gate := service.Gate
	// Scheduling requires admission; idle Project must never enter it.
	service.Gate = nil
	rows, err := service.Project(t.Context(), sess)
	testutil.FailErr(t, "project stale view", err)
	if len(rows) != 1 || rows[0].Content != "Known request" || sess.CompactionGeneration != 0 {
		t.Fatalf("projection changed history or session: rows=%+v generation=%d", rows, sess.CompactionGeneration)
	}
	if got := countedSessions.gets.Load(); got != 0 {
		t.Fatalf("Project scheduled background compaction (session gets=%d, want 0)", got)
	}

	// Contrast with Load on the exact same stale snapshot: Load must schedule refresh.
	service.Gate = gate
	loaded, err := service.Load(t.Context(), sess)
	testutil.FailErr(t, "load stale view", err)
	testutil.FailErr(t, "wait runner", service.Runner.WaitContext(t.Context()))
	if len(loaded) != 1 || loaded[0].Content != "Known request" {
		t.Fatalf("loaded stale history = %+v, want Known request", loaded)
	}
	if got := countedSessions.gets.Load(); got == 0 {
		t.Fatal("Load did not schedule background compaction on the same stale snapshot")
	}
}

func TestPreparationHistoryRequiresASession(t *testing.T) {
	service, _ := newCompactionManager(t, compaction.DefaultCompactionConfig())
	if _, err := service.Project(t.Context(), nil); err == nil {
		t.Fatal("projection accepted a missing session")
	}
}

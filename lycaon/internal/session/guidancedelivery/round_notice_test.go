package guidancedelivery

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/pkg/api"
)

// roundReads answers whether a round runs, with an error while unread.
type roundReads struct {
	running bool
	unread  error
}

func (r *roundReads) RoundRunning(context.Context, string) (bool, error) { return r.running, r.unread }

func TestARoundsNoticeOutlivesAFailedReadOfItsRound(t *testing.T) {
	const session = "sess-1"
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, SessionMode: "agent"},
		prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, Declared: true})
	testutil.FailErr(t, "declare the reader", err)
	for _, running := range []bool{true, false} {
		reads := &roundReads{running: running, unread: errors.New("the round cannot be read")}
		var told recordedSignals
		svc := New(stubSessions{sess: &api.Session{ID: session}}, stubTranscriptStore{}, &told, stubCycleState{}, reads, nil)
		svc.SetRequestReader(func(context.Context, *api.Session, []api.Message) (prompts.Reader, error) { return reader, nil })
		kicks := &kick.KickEngine{}
		kicks.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()}))
		bus := anchor.NewBus(kicks)
		bus.SetSessions(testutil.ChatSession)
		svc.Bind(kicks, bus)
		testutil.FailErr(t, "install anchor registry", svc.InstallAnchorRegistry())

		svc.Emit(t.Context(), session, anchor.WorkerRoundNotice, anchor.Envelope{Subject: "job-1"})
		if pending := svc.PendingIDs(t.Context(), session); !slices.Contains(pending, anchor.InformRender(anchor.WorkerRoundNotice)) {
			t.Fatalf("a round that could not be read lost its notice: %v", pending)
		}
		if err := svc.DeliverPending(t.Context(), session, nil); !errors.Is(err, reads.unread) || !errors.Is(err, owedresults.ErrUnread) || len(told) != 0 {
			t.Fatalf("a turn opened on an unread round told %d notices with error %v", len(told), err)
		}
		reads.unread = nil
		want := 0
		if running {
			want = 1
		}
		for turn := range 2 {
			testutil.FailErr(t, "open the turn", svc.DeliverPending(t.Context(), session, nil))
			if len(told) != want {
				t.Fatalf("with running=%t the chat has %d notices after turn %d, want %d", running, len(told), turn, want)
			}
		}
	}
}

package promptloop

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// Every streamed row outside a worker carries the live draft status Den reads,
// whichever tool profile the turn runs under (coordinator, editor actions, agents)
// and whether a person or the host started it. Model rounds and closeout turns
// both stream through runAssistantStreamTurn.
func TestStreamedRowCarriesLiveDraftStatusOutsideWorkers(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		t.Fatalf("load tool profiles: %v", err)
	}
	sessions := []*api.Session{
		{ID: "session-1", ProjectID: "project-1"},
		{ID: "worker-1", ProjectID: "project-1", ParentSessionID: "session-1"},
	}
	for _, profile := range profiles {
		for _, sess := range sessions {
			for _, hostTurn := range []bool{false, true} {
				var appended, projected []api.Message
				loop := NewPromptLoopForTest(PromptLoopDeps{
					Model: ModelDeps{LLM: successStreamLLM{}},
					Context: ContextDeps{
						BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
							return history, nil
						},
					},
					Projection: ProjectionDeps{
						AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
							appended = append(appended, msgs...)
							return nil
						},
						Streams: &testMessageStreams{
							project: func(_ context.Context, _ string, msg api.Message) error {
								projected = append(projected, msg)
								return nil
							},
						},
						UpdateMessage: func(context.Context, string, string, api.Message) error { return nil },
					},
				})
				_, _, err := loop.Model.runAssistantStreamTurn(
					t.Context(), sess.ID, sess, nil, &promptLoopTurnState{}, profile.ID, 0, 3, hostTurn,
				)
				if err != nil {
					t.Fatalf("%s/%s: stream: %v", profile.ID, sess.ID, err)
				}
				want := api.DraftStatus("")
				if !sess.IsWorkerChild() {
					want = api.DraftStatusLive
				}
				rows := append(appended, projected...)
				if len(rows) == 0 {
					t.Fatalf("%s/%s: no streamed row", profile.ID, sess.ID)
				}
				for _, row := range rows {
					if row.Role == api.MessageRoleAssistant && row.DraftStatus != want {
						t.Fatalf("%s/%s/host=%v: streamed row draft_status = %q, want %q", profile.ID, sess.ID, hostTurn, row.DraftStatus, want)
					}
				}
			}
		}
	}
}

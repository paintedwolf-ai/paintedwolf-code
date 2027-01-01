package promptsource

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/session/history"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	sessionlimits "github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestModelBuildWiresContextOverflowAndTokenObservationCallbacks(t *testing.T) {
	sessionStore := storetest.New(t, "project-1")
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{
		ProviderID: "openai-compatible",
		Model:      "qwen",
	}, "project-1")
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "append message", sessionStore.Transcript.AppendMessages(t.Context(), sess.ID, api.Message{
		ID: "m1", Role: api.MessageRoleUser, Content: "hello",
	}))
	lim := sessionlimits.New(settings.DefaultSessionLimits(), nil)
	hist := history.New(sessionStore.Sessions, sessionStore.Transcript, sessionStore.Compaction, lifecycle.New(sessionStore.Sessions), nil, lim, nil, func(context.Context, *api.Session) bool { return false })
	hist.SetCompactor(compaction.NewSimpleCompactor(compaction.DefaultCompactionConfig(), nil))
	m := &Model{History: hist, Limits: lim}
	deps := m.Build()

	deps.RecordCompactionTokenObservation(sess.ID, "openai-compatible", "qwen", 4096, 3500)
	cal := hist.Calibration(t.Context(), sess)
	if cal.ReportedPromptTokens != 4096 || cal.TranscriptEstimate != 3500 {
		t.Fatalf("saved token observation = %+v, want reported=4096 estimate=3500", cal)
	}
	if rows, err := deps.CompactAfterContextOverflow(t.Context(), nil, []api.Message{{ID: "m0"}}, 16384); err != nil || len(rows) != 1 {
		t.Fatalf("nil session CompactAfterContextOverflow = (%v, %v)", rows, err)
	}
	rows, err := deps.CompactAfterContextOverflow(t.Context(), sess, []api.Message{{ID: "m1", Role: api.MessageRoleUser, Content: "hello"}}, 16384)
	testutil.FailErr(t, "CompactAfterContextOverflow", err)
	if len(rows) == 0 || rows[0].ID != "m1" {
		t.Fatalf("unexpected rows after CompactAfterContextOverflow: %+v", rows)
	}
}

func TestProjectionBuildForwardsSettledModelOutputIteration(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, "project-1")
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{}, "project-1")
	testutil.FailErr(t, "create session", err)
	turn, err := sessionStore.Turns.BeginTurn(ctx, store.TurnStart{
		SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
		SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, sessionStore.DB(), sess.ID, string(store.TurnOriginUser))},
	})
	testutil.FailErr(t, "begin turn", err)

	projection := &Projection{TranscriptStore: sessionStore.Transcript, TurnStore: sessionStore.Turns, Transcript: transcript.New(sessionStore.Sessions, sessionStore.Transcript, sessionStore.Turns, sessionStore.People, nil)}
	deps := projection.Build()
	iter, err := deps.SettledModelOutputIteration(ctx, turn.Attempt.ID)
	testutil.FailErr(t, "initial settled iteration", err)
	if iter != 0 {
		t.Fatalf("initial settled iteration = %d, want 0", iter)
	}
	_, err = deps.SettleModelOutput(ctx, store.ModelOutput{
		ID: "out-1", TurnAttemptID: turn.Attempt.ID, SessionID: sess.ID,
		Iteration: 2, MessageID: "msg-1", Content: "Done.",
	})
	testutil.FailErr(t, "settle model output", err)
	iter, err = deps.SettledModelOutputIteration(ctx, turn.Attempt.ID)
	testutil.FailErr(t, "settled iteration after output", err)
	if iter != 2 {
		t.Fatalf("settled iteration = %d, want 2", iter)
	}
}

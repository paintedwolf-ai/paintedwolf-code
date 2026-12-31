package execution

import (
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A live draft whose model output never settled holds no reply; recovery
// withdraws it from prompt history and keeps a draft whose output settled.
func TestRecoveryWithdrawsUnsettledLiveDrafts(t *testing.T) {
	for _, fixture := range []struct {
		name string
		open func(*testing.T) *store.Repositories
	}{
		{name: "sql", open: func(t *testing.T) *store.Repositories {
			database := testdbfixture.Open(t, "recover-drafts.db")
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			return store.NewSQL(database)
		}},
	} {
		for _, scope := range []string{"boot", "session"} {
			t.Run(fixture.name+"/"+scope, func(t *testing.T) {
				ctx := t.Context()
				st := fixture.open(t)
				recovery := NewRecovery(st.Sessions, st.Turns, transcript.New(st.Sessions, st.Transcript, st.Turns, st.People, nil), NewStatus(st.Sessions, st.Transcript), nil, nil)
				sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create session", err)
				turn, err := st.Turns.BeginTurn(ctx, store.TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), sess.ID, string(store.TurnOriginUser))}})
				testutil.FailErr(t, "begin turn", err)
				live := func(id string) api.Message {
					return api.Message{ID: id, Role: api.MessageRoleAssistant, DraftStatus: api.DraftStatusLive, Visibility: api.MessageVisibilityInternal}
				}
				testutil.FailErr(t, "append drafts", st.Transcript.AppendMessages(ctx, sess.ID, live("settled"), live("unsettled")))
				_, err = st.Turns.SettleModelOutput(ctx, store.ModelOutput{
					ID: "output-1", TurnAttemptID: turn.Attempt.ID, SessionID: sess.ID, Iteration: 1,
					MessageID: "settled", Content: "Reading.", ToolCallsJSON: "[]", ReasoningJSON: "null", CreatedAt: time.Now().UTC(),
				})
				testutil.FailErr(t, "settle output", err)

				for range 2 {
					if scope == "boot" {
						testutil.FailErr(t, "recover", recovery.RecoverOrphanedTurns(ctx))
					} else {
						testutil.FailErr(t, "recover session", recovery.RecoverOrphanedTurnsForSession(ctx, sess.ID))
					}
				}
				for id, wantPrompt := range map[string]bool{"settled": true, "unsettled": false} {
					msg, err := st.Transcript.GetMessage(ctx, sess.ID, id)
					testutil.FailErr(t, "read "+id, err)
					if api.IsPromptHistoryMessage(msg) != wantPrompt {
						t.Errorf("draft %s in prompt history = %v, want %v (status %q)", id, !wantPrompt, wantPrompt, msg.DraftStatus)
					}
				}
			})
		}
	}
}

func TestRecoveryWithdrawsDraftAfterFencingUnpublishedOutput(t *testing.T) {
	for _, scenario := range []struct {
		name          string
		sessionOnly   bool
		terminalFirst bool
	}{
		{name: "boot"},
		{name: "boot after fencing", terminalFirst: true},
		{name: "session panic", sessionOnly: true},
		{name: "session panic after fencing", sessionOnly: true, terminalFirst: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			database := testdbfixture.Open(t, "recover-unpublished-draft.db")
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			st := store.NewSQL(database)
			recovery := NewRecovery(st.Sessions, st.Turns, transcript.New(st.Sessions, st.Transcript, st.Turns, st.People, nil), NewStatus(st.Sessions, st.Transcript), nil, nil)
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			testutil.FailErr(t, "mark session busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
			turn, err := st.Turns.BeginTurn(ctx, store.TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), sess.ID, string(store.TurnOriginUser))}})
			testutil.FailErr(t, "begin turn", err)
			placeholder := api.Message{ID: "unpublished-draft", Role: api.MessageRoleAssistant, DraftStatus: api.DraftStatusLive, Visibility: api.MessageVisibilityInternal}
			testutil.FailErr(t, "append streamed reservation", st.Transcript.AppendMessages(ctx, sess.ID, placeholder))
			marker := fmt.Sprintf(`{"provider_completed_attempt_id":%q,"provider_completed_output_id":"unpublished-output"}`, turn.Attempt.ID)
			testutil.FailErr(t, "record completion marker", st.Turns.CheckpointTurn(ctx, turn.Turn.ID, turn.Attempt.ID, store.TurnPhaseModel, marker))

			var otherID string
			if scenario.sessionOnly {
				other, err := st.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create other session", err)
				otherID = other.ID
				testutil.FailErr(t, "mark other session busy", st.Sessions.SetSessionStatus(ctx, otherID, api.SessionStatusBusy))
				otherDraft := placeholder
				otherDraft.ID = "other-live-draft"
				testutil.FailErr(t, "append other live draft", st.Transcript.AppendMessages(ctx, otherID, otherDraft))
			}
			if scenario.terminalFirst {
				recovering, err := st.Turns.RecoverTurnsForSession(ctx, sess.ID)
				testutil.FailErr(t, "fence turn before draft recovery", err)
				if len(recovering) != 0 {
					t.Fatalf("unpublished turn offered for replay: %v", recovering)
				}
			}

			var seq int64
			for range 2 {
				if scenario.sessionOnly {
					testutil.FailErr(t, "recover session", recovery.RecoverOrphanedTurnsForSession(ctx, sess.ID))
				} else {
					testutil.FailErr(t, "recover boot", recovery.RecoverOrphanedTurns(ctx))
				}
				head, err := st.Turns.LatestTurnHeadState(ctx, sess.ID)
				status := head.Status
				testutil.FailErr(t, "read fenced turn", err)
				state, err := st.Sessions.Get(ctx, sess.ID)
				testutil.FailErr(t, "read recovered session", err)
				draft, err := st.Transcript.GetMessage(ctx, sess.ID, placeholder.ID)
				testutil.FailErr(t, "read acknowledged draft", err)
				if status != store.TurnStatusInterrupted || state.Status != api.SessionStatusIdle || draft.DraftStatus != api.DraftStatusWithdrawn || api.IsPromptHistoryMessage(draft) {
					t.Fatalf("recovered turn=%s session=%s draft=%s in prompt=%t", status, state.Status, draft.DraftStatus, api.IsPromptHistoryMessage(draft))
				}
				if seq != 0 && draft.Seq != seq {
					t.Fatalf("repeated recovery advanced draft sequence from %d to %d", seq, draft.Seq)
				}
				seq = draft.Seq
			}
			if otherID != "" {
				other, err := st.Sessions.Get(ctx, otherID)
				testutil.FailErr(t, "read other session", err)
				draft, err := st.Transcript.GetMessage(ctx, otherID, "other-live-draft")
				testutil.FailErr(t, "read other session draft", err)
				if other.Status != api.SessionStatusBusy || draft.DraftStatus != api.DraftStatusLive {
					t.Fatalf("scoped recovery changed other session=%s draft=%s", other.Status, draft.DraftStatus)
				}
			}
		})
	}
}

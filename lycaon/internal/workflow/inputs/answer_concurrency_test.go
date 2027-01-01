package inputs

import (
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/publication"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestTheAnswerStoredFirstStaysOnTheCard(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "sessions.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	repos := store.NewSQL(database)
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testdbseed.InsertWorkflowRun(t, database, "run", sess.ID, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "append card", repos.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: "card", Role: api.MessageRoleAssistant, Content: "Which one?", WorkflowRunID: "run",
		WorkflowFeedback: &api.WorkflowFeedbackMeta{PhaseID: "choose", Prompt: "Which one?", ResponseType: api.FeedbackResponseSingleChoice},
	}))
	cardsOn := func(st *store.Repositories) *Cards {
		return &Cards{SessionStore: st.Sessions, TranscriptStore: st.Transcript,
			Transcript: &publication.Messages{SessionStore: st.Sessions, TranscriptStore: st.Transcript}}
	}
	contended := store.NewSQL(testdbfixture.BeforeWrite(database, func() {
		cardsOn(repos).StampFeedbackAnswer(ctx, sess.ID, "run", "choose", "card", "first", "person-1")
	}))
	cardsOn(contended).StampFeedbackAnswer(ctx, sess.ID, "run", "choose", "card", "second", "person-2")

	card, err := repos.Transcript.GetMessage(ctx, sess.ID, "card")
	testutil.FailErr(t, "read card", err)
	if got := card.WorkflowFeedback; got.Answer != "first" || got.ResolvedByPersonID != "person-1" {
		t.Fatalf("answer = %q by %q, want the first one", got.Answer, got.ResolvedByPersonID)
	}
}

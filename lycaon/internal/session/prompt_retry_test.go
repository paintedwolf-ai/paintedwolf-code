package session

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/recovery"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func promptMessages(t *testing.T, st *store.Repositories, sessionID string) []api.Message {
	t.Helper()
	history, err := st.Transcript.GetMessages(t.Context(), sessionID)
	testutil.FailErr(t, "read messages", err)
	var asked []api.Message
	for _, message := range history {
		if api.IsUserInstructionMessage(message) {
			asked = append(asked, message)
		}
	}
	return asked
}

// A failed turn is asked again whole after a restart, and once per Retry,
// whatever it was made of and however often it fails.
func TestRetryAfterARestartAsksTheWholePromptOnce(t *testing.T) {
	texts := []string{"Read main.go.", "Then go.mod.", "Then the tests."}
	attached := []api.MessageContentPart{
		{Content: "Read this.", Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted},
		{Content: "The attached text.", Origin: api.MessageOriginAttachment, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted},
	}
	failing := failingTurnClient{&failure.ProviderEmptyCompletionError{ProviderID: "fixture"}}
	for _, prompt := range []struct {
		name   string
		linked int
		parts  []api.MessageContentPart
	}{{"one", 1, nil}, {"two linked", 2, nil}, {"three linked", 3, nil}, {"attachment", 1, attached}} {
		for failures := range 3 {
			t.Run(fmt.Sprintf("%s, %d failed retries", prompt.name, failures), func(t *testing.T) {
				ctx := t.Context()
				mgr, st := newTestManager(t)
				mgr.Coordinator.Model.LLM = failing
				sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
				testutil.FailErr(t, "create chat", err)
				ids := make([]string, prompt.linked)
				for i := range ids {
					in := promptinput.Input{TurnKind: turnkind.User, Text: texts[i], ContentParts: prompt.parts}
					row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), texts[i], in)
					testutil.FailErr(t, "admit prompt", err)
					ids[i] = row.ID
					if prompt.linked > 1 {
						testutil.FailErr(t, "place draft", mgr.Submissions.RouteDraft(ctx, row, texts[i]))
					}
				}
				if prompt.linked > 1 {
					draft := mgr.Chats.Drafts.Snapshot(sess.ID)
					_, err = mgr.Chats.Drafts.Link(ctx, sess.ID, draft.Revision, ids)
					testutil.FailErr(t, "link drafts", err)
					_, err = mgr.Submissions.DrainNext(ctx, sess.ID)
					testutil.FailErr(t, "run linked prompts", err)
				} else if _, err = mgr.Submissions.RunPromptSubmission(ctx, ids[0]); err == nil {
					t.Fatal("the turn succeeded without a model")
				}
				asked := promptMessages(t, st, sess.ID)
				if len(asked) != 1 {
					t.Fatalf("the failed turn asked %d messages", len(asked))
				}
				for attempt := range failures + 1 {
					mgr = newTestManagerWithStore(t, st)
					last := attempt == failures
					if !last {
						mgr.Coordinator.Model.LLM = failing
					}
					if got := readTurnOutcome(t, st, sess.ID); got != api.SessionIdleDispositionTurnError {
						t.Fatalf("the chat states %q before retry %d", got, attempt+1)
					}
					history, err := st.Transcript.GetMessages(ctx, sess.ID)
					testutil.FailErr(t, "read messages", err)
					retry := promptinput.Input{
						TurnKind: turnkind.Recovery, Text: "the window's copy",
						Recovery: &api.PromptRecovery{Action: "retry", AfterMessageID: history[len(history)-1].ID},
					}
					row, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), retry, retry)
					testutil.FailErr(t, "admit retry", err)
					if _, _, err := mgr.Submissions.AdmitPrompt(ctx, sess.ID, uuid.NewString(), retry, retry); !errors.Is(err, recovery.ErrStale) {
						t.Fatalf("a second retry of the same turn = %v", err)
					}
					if _, err := mgr.Submissions.RunPromptSubmission(ctx, row.ID); (err == nil) != last {
						t.Fatalf("retry %d = %v", attempt+1, err)
					}
				}
				repeated := promptMessages(t, st, sess.ID)
				if len(repeated) != failures+2 {
					t.Fatalf("%d retries asked %d messages", failures+1, len(repeated)-1)
				}
				for i, message := range repeated[1:] {
					if message.Content != asked[0].Content || !reflect.DeepEqual(message.ContentParts, asked[0].ContentParts) {
						t.Errorf("retry %d asked %q, want %q", i+1, message.Content, asked[0].Content)
					}
				}
				if got := readTurnOutcome(t, st, sess.ID); got != api.SessionIdleDispositionCompleted {
					t.Errorf("the chat states %q after a retry that finished", got)
				}
			})
		}
	}
}
